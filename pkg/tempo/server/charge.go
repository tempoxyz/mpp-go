package chargeserver

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	mppserver "github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/rpccache"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

const receiptRetryDelay = 500 * time.Millisecond
const receiptRetryAttempts = 20

// receiptWaitBudget bounds the post-broadcast receipt wait, which runs
// detached from the request context.
const receiptWaitBudget = receiptRetryAttempts*receiptRetryDelay + 5*time.Second

// Verification steps reported with mpp.WithPaymentStage, named as in mppx's
// Tempo charge so the server's PaymentFailed hook can tell where a payment
// failed (mpp.PaymentStage).
const (
	stageTryClaim                      = "tryClaim"
	stageSimulateTempoTransaction      = "simulateTempoTransaction"
	stagePreflightSponsorship          = "preflightSponsorship"
	stagePrepareSponsoredTransaction   = "prepareSponsoredTransaction"
	stageFillHostedFeePayerTransaction = "fillHostedFeePayerTransaction"
	stageAssertTransactionPolicy       = "assertTransactionPolicy"
	stageSendRawTransaction            = "sendRawTransaction"
)

type sourceDID struct {
	chainID int64
	address string
}

// IntentConfig configures Tempo charge verification.
type IntentConfig struct {
	// RPC overrides the Tempo JSON-RPC client used for verification.
	RPC tempo.RPCClient
	// RPCURL is used to build an RPC client when RPC is nil.
	RPCURL string
	// FeePayerSigner co-signs sponsored transactions locally when provided.
	FeePayerSigner *temposigner.Signer
	// FeePayerPrivateKey constructs FeePayerSigner when FeePayerSigner is nil.
	FeePayerPrivateKey string
	// AllowedFeeTokens lists the fee tokens this verifier will sponsor, as in
	// mppx. With a local fee payer, they are the fee tokens it may pay gas in,
	// tried in this order and independent of the charge currency. A hosted fee
	// payer chooses its own fee token, which must be listed when this list is
	// set; when nil, a hosted fee payer's choice is not restricted, as in
	// mppx. When nil, a local fee payer pays in OUSD, the chain's default
	// currency (USDC.e on mainnet), then pathUSD, as in mppx. A non-nil list
	// must name at least one valid address.
	AllowedFeeTokens []string
	// FeePayerPolicy sets the sponsorship limits applied to every allowed fee
	// token, as mppx's feePayerPolicy does. Nil fields keep the defaults
	// (100 gwei max fee and priority fee per gas, 0.05 total fee); a nil
	// MaxPriorityFeePerGas is lowered to a MaxFeePerGas set below its default.
	FeePayerPolicy *FeePayerPolicy
	// FeeToken fixes the fee token a local fee payer pays gas in. When empty,
	// the local fee payer uses the first allowed fee token whose balance
	// covers the transaction's gas budget (gas times maxFeePerGas), else the
	// first it holds any balance of, else the first allowed fee token
	// (pathUSD in place of a leading OUSD), as in mppx. It must be an allowed
	// fee token (New
	// and NewIntent reject one missing from AllowedFeeTokens) and is ignored
	// for a hosted fee payer.
	FeeToken string
	// FeePayerURL sponsors charges through a hosted fee-payer service at this
	// JSON-RPC URL; it is shorthand for HostedFeePayer{URL: FeePayerURL}, as
	// mppx's feePayer: '<url>'. It cannot be combined with HostedFeePayer or
	// a local FeePayerSigner.
	FeePayerURL string
	// HostedFeePayer sponsors charges through a hosted fee-payer service, as
	// mppx's feePayer: {url, headers}; see HostedFeePayer. It cannot be
	// combined with FeePayerURL or a local FeePayerSigner.
	HostedFeePayer *HostedFeePayer
	// Store is required to verify payments. Use a persistent store shared by all
	// replicas, with no eviction of replay keys, such as redisstore or
	// sqlstore. It must implement tempo.AtomicStore (an atomic Update).
	// Replay keys are claimed with store.TryClaim and released with
	// store.ReleaseClaim, as in mppx, so a store that implements
	// store.Claimer must also implement store.ClaimReleaser. Replay keys
	// earlier releases wrote with PutIfAbsent still count as claimed. An
	// explicit tempo.NewMemoryStore() is only suitable for single-process
	// development.
	Store tempo.Store
	// ExpireReplayKeys lets replay keys expire ten minutes after their
	// challenge's expiry instead of keeping them forever (until mppx's
	// largest expiry). It is only safe when every credential reaches this
	// Intent through server.Mpp, which verifies the challenge ID's HMAC,
	// including its expiry, before settlement: Verify and Broadcast called
	// directly trust the credential's echoed expiry, so an expired key would
	// let the same hash, proof or transaction settle again. A hash or
	// transaction whose transfers carry no attribution memo for the challenge
	// (no memo, another memo or a server-set methodDetails.memo) is not bound
	// to it, so its replay keys are still kept forever.
	ExpireReplayKeys bool
	// CredentialGrace is how long after its challenge expires a hash or zone
	// credential is still accepted, for a transaction or withdrawal that
	// settled on Tempo before the challenge expired, as mppx's
	// credentialGraceMs. It lets a payer whose payment settled late in the
	// challenge's lifetime redeem it on retry instead of paying again. Other
	// credential types get no grace. It must be between zero (the default)
	// and MaxCredentialGrace (5 minutes). With it set, issued challenges carry
	// the HMAC-bound _mppx_expiry_grace marker, and only a challenge carrying
	// it gets the grace: a hash credential only for the marker this release
	// issues, since earlier releases claimed transaction hashes only until
	// the expiry. It can't be combined with a Relay.
	//
	// Set it once no replica on an earlier release verifies credentials with
	// the same secret and Store, as mppx requires: such a replica refuses a
	// late zone credential for a challenge this release marked, and with
	// ExpireReplayKeys holds a transaction hash claim only ten minutes past
	// the expiry, which clock skew between it and this verifier could let a
	// late hash credential outlive.
	//
	// Replay keys outlast it: they are kept forever, or with ExpireReplayKeys
	// until ten minutes after the longest grace (MaxCredentialGrace) ends.
	CredentialGrace time.Duration
	// ZoneCredentialGrace sets CredentialGrace when CredentialGrace is zero.
	//
	// Deprecated: Use CredentialGrace, which also covers hash credentials.
	ZoneCredentialGrace time.Duration
	// PrepareBroadcast receives a transaction credential's exact final
	// serialized bytes before broadcast (the co-signed envelope for a
	// sponsored transaction), for example to persist a broadcast fence, as
	// mppx's prepareBroadcast. It runs beside the final pre-broadcast
	// simulation and must not broadcast; the broadcast waits for both, and an
	// error stops the payment before anything is broadcast. Hash, proof and
	// zone credentials never call it. It can't be combined with a Relay.
	PrepareBroadcast func(ctx context.Context, serializedTransaction string) error
	// SimulateBeforeBroadcast set to false skips the pre-broadcast
	// simulations of transactions the payer funds itself, for payers whose
	// sender state the caller has already proven, as mppx's
	// simulateBeforeBroadcast. Sponsored transactions are always simulated,
	// since the fee payer pays gas for a revert, and so is a credential
	// checked with Validate. Settlement always waits for the confirmed
	// receipt; a reverted receipt fails with verification-failed
	// ("transaction reverted") and Details["revertedTransaction"] set to the
	// final hash. Nil means true. It can't be combined with a Relay.
	SimulateBeforeBroadcast *bool
}

// MaxCredentialGrace is the longest CredentialGrace a verifier accepts, and
// how long after a challenge's expiry a Zone client stops resuming its
// withdrawal.
const MaxCredentialGrace = zone.RedemptionGrace

// MaxZoneCredentialGrace is MaxCredentialGrace.
//
// Deprecated: Use MaxCredentialGrace.
const MaxZoneCredentialGrace = MaxCredentialGrace

// resolveCredentialGrace returns the configured credential grace:
// credentialGrace when set, else the deprecated zoneCredentialGrace.
func resolveCredentialGrace(credentialGrace, zoneCredentialGrace time.Duration) time.Duration {
	if credentialGrace != 0 {
		return credentialGrace
	}
	return zoneCredentialGrace
}

// Intent verifies Tempo charge Credentials and returns Receipts.
type Intent struct {
	rpc            tempo.RPCClient
	rpcURL         string
	feePayerSigner *temposigner.Signer
	feePayerPolicy map[string]FeePayerPolicy
	// feeTokens lists configured allowed fee tokens in deterministic order;
	// nil selects the per-chain defaults.
	feeTokens []common.Address
	feeToken  common.Address
	// hostedFeePayer sponsors charges when no local feePayerSigner is set.
	hostedFeePayer *HostedFeePayer
	// sponsorPolicy is the sponsorship policy every fee token shares.
	sponsorPolicy FeePayerPolicy
	store         tempo.AtomicStore
	// expireReplayKeys lets replay claims expire; see
	// IntentConfig.ExpireReplayKeys.
	expireReplayKeys bool
	// credentialGrace is IntentConfig.CredentialGrace.
	credentialGrace time.Duration
	// prepareBroadcast is IntentConfig.PrepareBroadcast.
	prepareBroadcast func(ctx context.Context, serializedTransaction string) error
	// skipBroadcastSimulation is IntentConfig.SimulateBeforeBroadcast set
	// to false.
	skipBroadcastSimulation bool
	// rpcClients holds the RPC clients built from URLs, so each is built
	// once rather than per credential.
	rpcClients *rpccache.Cache
	// now is the clock for fee payer deadlines; nil means time.Now.
	now func() time.Time
}

var (
	_ mppserver.BroadcastingIntent = (*Intent)(nil)
	_ mppserver.ExpiryGraceIntent  = (*Intent)(nil)
	_ mppserver.ExpiryGraceIssuer  = (*Intent)(nil)
	_ paymentreplay.Recoverer      = (*Intent)(nil)
)

// ExpiryGrace returns how long after its challenge expires credential is
// still accepted: IntentConfig.CredentialGrace for a hash or zone
// credential, whose transaction validateHash or validateZone then requires to
// predate the expiry, and none for every other credential type.
func (i *Intent) ExpiryGrace(credential *mpp.Credential) time.Duration {
	if credential == nil || i.credentialGrace <= 0 {
		return 0
	}
	// Only a challenge issued with the grace on carries the marker, bound by
	// its HMAC: one issued without it, by an earlier release whose replay
	// claims end at the expiry or with no grace, gets none. A hash credential
	// gets none for the marker an earlier release issued, since that release
	// claimed transaction hashes only until the expiry.
	opaque := credential.Challenge.Opaque
	switch {
	case isZoneCredential(credential) && challengemeta.HasExpiryGrace(opaque):
		return i.credentialGrace
	case isHashCredential(credential) && challengemeta.HasHashExpiryGrace(opaque):
		return i.credentialGrace
	}
	return 0
}

// IssuesExpiryGrace reports whether the challenges issued for this intent
// carry the expiry grace marker (_mppx_expiry_grace) that ExpiryGrace
// requires: whenever IntentConfig.CredentialGrace is set. It implements
// server.ExpiryGraceIssuer.
func (i *Intent) IssuesExpiryGrace() bool {
	return i.credentialGrace > 0
}

// expiryGraceKey is the opaque metadata key of the expiry grace marker that
// server.Mpp sets on challenges issued for an intent whose IssuesExpiryGrace
// reports true, as mppx's _mppx_expiry_grace.
const expiryGraceKey = challengemeta.ExpiryGraceKey

// isProofCredential reports whether credential is a zero-amount proof, whose
// replay key is its challenge ID rather than a transaction hash.
func isProofCredential(credential *mpp.Credential) bool {
	kind, _ := credential.Payload["type"].(string)
	return kind == string(tempo.CredentialTypeProof)
}

// isHashCredential reports whether credential pays with a transaction the
// client broadcast itself.
func isHashCredential(credential *mpp.Credential) bool {
	kind, _ := credential.Payload["type"].(string)
	return kind == string(tempo.CredentialTypeHash)
}

// isZoneCredential reports whether credential pays with a Zone withdrawal.
func isZoneCredential(credential *mpp.Credential) bool {
	kind, _ := credential.Payload["type"].(string)
	return kind == string(tempo.CredentialTypeZone)
}

type validatedChargeCredential struct {
	payload tempo.ChargeCredentialPayload
	request tempo.ChargeRequest
	rpc     tempo.RPCClient
	sender  common.Address
	source  *sourceDID
	tx      *tempotx.Tx
	// feeToken is the token a local fee payer pays gas in.
	feeToken common.Address
	// altFeeTokens are the other allowed tokens a local fee payer without a
	// configured FeeToken may have paid gas in on an earlier attempt.
	altFeeTokens []common.Address
	// challengeBound is set when the credential cannot pay any other
	// challenge: a proof, or a payment carrying this challenge's attribution
	// memo. Only then may its replay keys expire; see replayClaimExpiry.
	challengeBound bool
}

func hasReplayStore(s tempo.Store) bool {
	if s == nil {
		return false
	}
	value := reflect.ValueOf(s)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !value.IsNil()
	default:
		return true
	}
}

// NewIntent constructs a Tempo charge verifier.
func NewIntent(config IntentConfig) (*Intent, error) {
	if !hasReplayStore(config.Store) {
		return nil, fmt.Errorf("tempo server: a shared persistent replay Store is required; use MemoryStore only for single-process development")
	}
	return newIntent(config)
}

// newIntent also builds relay metadata; relay verification owns its replay store.
func newIntent(config IntentConfig) (*Intent, error) {
	feePayerPrivateKey := config.FeePayerPrivateKey
	feePayerSigner := config.FeePayerSigner
	if feePayerSigner == nil && feePayerPrivateKey != "" {
		resolved, err := temposigner.NewSigner(feePayerPrivateKey)
		if err != nil {
			return nil, err
		}
		feePayerSigner = resolved
	}
	credentialGrace := resolveCredentialGrace(config.CredentialGrace, config.ZoneCredentialGrace)
	if credentialGrace < 0 || credentialGrace > MaxCredentialGrace {
		return nil, fmt.Errorf("tempo server: CredentialGrace must be between 0 and %s", MaxCredentialGrace)
	}
	var replayStore tempo.AtomicStore
	if config.Store != nil {
		atomic, ok := config.Store.(tempo.AtomicStore)
		if !ok {
			return nil, fmt.Errorf("tempo server: the replay Store must implement tempo.AtomicStore (an atomic Update) to claim replay keys")
		}
		replayStore = atomic
	}
	// As in mppx, a store with its own TryClaim must release owned claims
	// atomically: the verifier releases the claims of a failed settlement.
	if _, claims := replayStore.(store.Claimer); claims {
		if _, releases := replayStore.(store.ClaimReleaser); !releases {
			return nil, fmt.Errorf("tempo server: Tempo charge requires a Store with atomic ReleaseClaim support when it implements TryClaim")
		}
	}
	feePayerPolicy, feeTokens, err := resolveFeePayerPolicies(config)
	if err != nil {
		return nil, err
	}
	hosted := config.HostedFeePayer
	if config.FeePayerURL != "" {
		if hosted != nil {
			return nil, fmt.Errorf("tempo server: configure either FeePayerURL or HostedFeePayer, not both")
		}
		hosted = &HostedFeePayer{URL: config.FeePayerURL}
	}
	if hosted != nil {
		if hosted.URL == "" {
			return nil, fmt.Errorf("tempo server: HostedFeePayer requires a URL")
		}
		if parsed, err := url.Parse(hosted.URL); err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return nil, fmt.Errorf("tempo server: invalid hosted fee payer URL %q", hosted.URL)
		}
		if feePayerSigner != nil {
			return nil, fmt.Errorf("tempo server: configure either a local fee payer (FeePayerSigner or FeePayerPrivateKey) or a hosted fee payer (FeePayerURL or HostedFeePayer), not both")
		}
		copied := *hosted
		copied.Headers = maps.Clone(hosted.Headers)
		hosted = &copied
	}
	var feeToken common.Address
	if config.FeeToken != "" {
		if !common.IsHexAddress(config.FeeToken) {
			return nil, fmt.Errorf("tempo server: invalid fee token %q", config.FeeToken)
		}
		if feePayerSigner == nil {
			return nil, fmt.Errorf("tempo server: FeeToken requires a local fee payer signer")
		}
		feeToken = common.HexToAddress(config.FeeToken)
		// Every sponsored request would fail later with a FeeToken the
		// explicit allowlist does not name, so refuse it now.
		if config.AllowedFeeTokens != nil && !slices.Contains(feeTokens, feeToken) {
			return nil, fmt.Errorf("tempo server: FeeToken %s is not in AllowedFeeTokens", feeToken.Hex())
		}
	}
	return &Intent{
		rpc:              config.RPC,
		rpcURL:           config.RPCURL,
		rpcClients:       new(rpccache.Cache),
		feePayerSigner:   feePayerSigner,
		feePayerPolicy:   feePayerPolicy,
		feeTokens:        feeTokens,
		feeToken:         feeToken,
		hostedFeePayer:   hosted,
		sponsorPolicy:    resolveSponsorPolicy(config),
		store:            replayStore,
		expireReplayKeys: config.ExpireReplayKeys,
		credentialGrace:  credentialGrace,

		prepareBroadcast:        config.PrepareBroadcast,
		skipBroadcastSimulation: config.SimulateBeforeBroadcast != nil && !*config.SimulateBeforeBroadcast,
	}, nil
}

// Name returns the intent token handled by this verifier.
func (i *Intent) Name() string {
	return tempo.IntentCharge
}

// Validate checks a Tempo charge Credential without consuming replay state,
// signing a sponsored transaction, or broadcasting.
func (i *Intent) Validate(
	ctx context.Context,
	credential *mpp.Credential,
	requestMap map[string]any,
) (*mppserver.Validation, error) {
	// Standalone validation always simulates.
	validated, err := i.validateCredential(ctx, credential, requestMap, true)
	if err != nil {
		return nil, err
	}
	// Broadcast checks the fee payer deadline only after it looks up whether
	// a retry of a transaction this server broadcast already landed, so a
	// late retry of a paid request still settles. Validate never settles, so
	// it reports the deadline here.
	if validated.payload.Type == tempo.CredentialTypeTransaction && validated.request.MethodDetails.FeePayer {
		tx, _, err := deserializeTransactionCredential(validated.payload.Signature)
		if err != nil {
			return nil, mpp.ErrInvalidPayload("failed to deserialize transaction payload")
		}
		if err := validateFeePayerDeadline(tx.ValidBefore, i.clock()); err != nil {
			return nil, err
		}
	}
	mode := string(tempo.ChargeModePull)
	switch validated.payload.Type {
	case tempo.CredentialTypeHash, tempo.CredentialTypeZone:
		mode = string(tempo.ChargeModePush)
	case tempo.CredentialTypeProof:
		mode = string(tempo.CredentialTypeProof)
	}
	details := map[string]any{"mode": mode}
	if validated.sender != (common.Address{}) {
		details["sender"] = validated.sender.Hex()
	}
	if validated.payload.Type == tempo.CredentialTypeHash || validated.payload.Type == tempo.CredentialTypeTransaction {
		details["transfers"] = validationTransferDetails(validated.request, validated.payload.Type == tempo.CredentialTypeHash)
	}
	if validated.payload.Type == tempo.CredentialTypeTransaction {
		details["serializedTransaction"] = validated.payload.Signature
	}
	source := credential.Source
	return &mppserver.Validation{
		Challenge:  credential.Challenge,
		Credential: credential,
		Details:    details,
		Intent:     tempo.IntentCharge,
		Method:     tempo.MethodName,
		Request:    requestMap,
		Source:     source,
	}, nil
}

func validationTransferDetails(request tempo.ChargeRequest, push bool) []map[string]any {
	transfers := expectedTransfers(request)
	if push {
		transfers = expectedPushTransfers(request)
	}
	details := make([]map[string]any, 0, len(transfers))
	for _, transfer := range transfers {
		detail := map[string]any{
			"amount":    transfer.amount,
			"recipient": transfer.recipient,
		}
		if transfer.memo != "" {
			detail["memo"] = transfer.memo
		} else if transfer.requireAttribution {
			detail["requireAttribution"] = true
		} else if transfer.allowAnyMemo {
			detail["allowAnyMemo"] = true
		}
		details = append(details, detail)
	}
	return details
}

// Broadcast revalidates and settles a Tempo charge Credential.
func (i *Intent) Broadcast(
	ctx context.Context,
	credential *mpp.Credential,
	requestMap map[string]any,
) (*mpp.Receipt, error) {
	validated, err := i.validateCredential(ctx, credential, requestMap, !i.skipBroadcastSimulation)
	if err != nil {
		return nil, err
	}
	if err := validateChallengeExpiry(credential, i.ExpiryGrace(credential)); err != nil {
		return nil, err
	}
	receipt, err := i.broadcastCredential(ctx, credential, validated)
	if err != nil {
		return nil, err
	}
	// Proof credentials stay single use: only a payment keeps its Receipt
	// for recovery.
	if request, ok := paymentreplay.Recoverable(ctx); ok && validated.payload.Type != tempo.CredentialTypeProof {
		i.saveSettled(context.WithoutCancel(ctx), credential, request, receipt)
	}
	return receipt, nil
}

// Verify is the backwards-compatible combined validation and broadcast path.
func (i *Intent) Verify(
	ctx context.Context,
	credential *mpp.Credential,
	requestMap map[string]any,
) (*mpp.Receipt, error) {
	return i.Broadcast(ctx, credential, requestMap)
}

func (i *Intent) resolveRPC(request tempo.ChargeRequest) (tempo.RPCClient, error) {
	if i.rpc != nil {
		return i.rpc, nil
	}
	if i.rpcURL != "" {
		return i.rpcClients.Get(i.rpcURL), nil
	}
	// Without a chain ID, RPCURLForChain(0) is mainnet.
	var chainID int64
	if request.MethodDetails.ChainID != nil {
		chainID = *request.MethodDetails.ChainID
	}
	rpcURL, err := tempo.RPCURLForChain(chainID)
	if err != nil {
		return nil, fmt.Errorf("tempo server: %w; configure Intent.RPC or Intent.RPCURL explicitly", err)
	}
	return i.rpcClients.Get(rpcURL), nil
}

func resolveChallengeChainID(ctx context.Context, rpc tempo.RPCClient, request tempo.ChargeRequest) (int64, error) {
	if request.MethodDetails.ChainID != nil {
		return *request.MethodDetails.ChainID, nil
	}
	chainID, err := rpc.GetChainID(ctx)
	if err != nil {
		return 0, mpp.ErrVerificationFailed("failed to resolve proof chain id")
	}
	return int64(chainID), nil //nolint:gosec // G115: Tempo chain IDs fit in int64
}

// clock returns i.now() when set, else time.Now().
func (i *Intent) clock() time.Time {
	if i.now != nil {
		return i.now()
	}
	return time.Now()
}

func chargeChainID(ctx context.Context, rpc tempo.RPCClient, request tempo.ChargeRequest) (int64, error) {
	if request.MethodDetails.ChainID != nil {
		return *request.MethodDetails.ChainID, nil
	}
	chainID, err := rpc.GetChainID(ctx)
	if err != nil {
		return 0, mpp.ErrVerificationFailed("failed to resolve chain id")
	}
	return int64(chainID), nil //nolint:gosec // G115: Tempo chain IDs fit in int64
}

func parseSourceDID(source string) (*sourceDID, error) {
	if source == "" {
		return nil, nil
	}
	parts := strings.Split(source, ":")
	if len(parts) != 5 || parts[0] != "did" || parts[1] != "pkh" || parts[2] != "eip155" {
		return nil, fmt.Errorf("invalid source format")
	}
	if parts[3] == "" || (len(parts[3]) > 1 && parts[3][0] == '0') {
		return nil, fmt.Errorf("invalid source chain id")
	}
	chainID, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return nil, err
	}
	if chainID < 0 {
		return nil, fmt.Errorf("invalid source chain id")
	}
	if !common.IsHexAddress(parts[4]) {
		return nil, fmt.Errorf("invalid source address")
	}
	return &sourceDID{chainID: chainID, address: common.HexToAddress(parts[4]).Hex()}, nil
}

func parseExpires(value string) (time.Time, error) {
	return mpp.ParseExpires(value)
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	default:
		return fmt.Sprintf("%v", value)
	}
}

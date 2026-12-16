package chargeserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	mppserver "github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/feetoken"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/rpccache"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/txsend"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

const receiptRetryDelay = 500 * time.Millisecond
const receiptRetryAttempts = 20

// receiptWaitBudget bounds the post-broadcast receipt wait, which runs
// detached from the request context.
const receiptWaitBudget = receiptRetryAttempts*receiptRetryDelay + 5*time.Second

// replayClaimExpiryGrace extends replay keys past their challenge's expiry to
// absorb clock skew between verifiers and the store.
const replayClaimExpiryGrace = 10 * time.Minute

// Sponsor policy caps for fee-payer transactions. Tempo fee tokens are TIP-20
// assets, so the fee budget uses the chain's shared 18-decimal fee accounting.
var feePayerMaxGas = uint64(2_000_000)

var feePayerMaxFeePerGas = big.NewInt(100_000_000_000)

var feePayerMaxPriorityFeePerGas = big.NewInt(100_000_000_000)

var feePayerMaxTotalFee = big.NewInt(50_000_000_000_000_000)

var feeControllerAddress = common.HexToAddress("0xfeec000000000000000000000000000000000000")

// balanceOfSelector is the TIP-20 balanceOf(address) selector.
const balanceOfSelector = "70a08231"

const feePayerMaxValidityWindow = 15 * time.Minute
const feePayerMinValidityWindow = tempo.FeePayerMinRemainingValidity

func validateFeePayerDeadline(validBefore uint64, now time.Time) error {
	minimum := uint64(now.Add(feePayerMinValidityWindow).Unix())
	if now.Nanosecond() != 0 {
		minimum++
	}
	if validBefore < minimum {
		return mpp.ErrVerificationFailed("fee payer transaction needs at least 15 seconds of remaining validity")
	}
	return nil
}

type sourceDID struct {
	chainID int64
	address string
}

// FeePayerPolicy configures sponsored transaction limits for one TIP-20 fee token.
type FeePayerPolicy struct {
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
	MaxTotalFee          *big.Int
	// RejectKeyAuthorization rejects sponsored transactions that install a new
	// access key (carry a keyAuthorization). The default allows them.
	RejectKeyAuthorization bool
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
	// replicas, with atomic PutIfAbsent and no eviction of replay keys.
	// An explicit tempo.NewMemoryStore() is only suitable for single-process development.
	Store tempo.Store
	// ExpireReplayKeys lets replay keys expire ten minutes after their
	// challenge's expiry instead of keeping them forever. Store must implement
	// tempo.ExpiringStore, whose PutIfAbsentUntil then replaces PutIfAbsent
	// for replay claims. It is only safe when every credential reaches this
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
	store         tempo.Store
	// expireReplayKeys claims replay keys with tempo.ExpiringStore; see
	// IntentConfig.ExpireReplayKeys.
	expireReplayKeys bool
	// credentialGrace is IntentConfig.CredentialGrace.
	credentialGrace time.Duration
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

func hasReplayStore(store tempo.Store) bool {
	if store == nil {
		return false
	}
	value := reflect.ValueOf(store)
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
	store := config.Store
	if config.ExpireReplayKeys {
		if _, ok := store.(tempo.ExpiringStore); !ok {
			return nil, fmt.Errorf("tempo server: ExpireReplayKeys requires a Store that implements tempo.ExpiringStore")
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
		store:            store,
		expireReplayKeys: config.ExpireReplayKeys,
		credentialGrace:  credentialGrace,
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
	validated, err := i.validateCredential(ctx, credential, requestMap)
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
	validated, err := i.validateCredential(ctx, credential, requestMap)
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

func (i *Intent) validateCredential(
	ctx context.Context,
	credential *mpp.Credential,
	requestMap map[string]any,
) (*validatedChargeCredential, error) {
	if credential == nil {
		return nil, mpp.ErrMalformedCredential("credential is required")
	}
	if !hasReplayStore(i.store) {
		return nil, fmt.Errorf("tempo server: configure a shared persistent replay Store before verifying payments; MemoryStore is only suitable for single-process development")
	}
	request, err := tempo.ParseChargeRequest(requestMap)
	if err != nil {
		return nil, mpp.ErrBadRequest(err.Error())
	}
	payload, err := tempo.ParseChargeCredentialPayload(credential.Payload)
	if err != nil {
		return nil, mpp.ErrInvalidPayload(err.Error())
	}
	// Nothing binds a zone credential's source to the withdrawal, which pays
	// from a Zone sender the server cannot see, so a source on one could name
	// any account as the payer. Zone clients send none (mppx reports
	// payer: undefined for zone credentials), so refuse one that does.
	if payload.Type == tempo.CredentialTypeZone && credential.Source != "" {
		return nil, mpp.ErrInvalidPayload("zone credentials must not carry a source")
	}
	source, err := parseSourceDID(credential.Source)
	if err != nil {
		return nil, mpp.ErrInvalidPayload("credential source is invalid")
	}
	if source != nil && request.MethodDetails.ChainID != nil && source.chainID != *request.MethodDetails.ChainID {
		return nil, mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// As in mppx, a zero-amount charge is paid only with a proof, sponsored
	// or not; a sponsored charge accepts a push (hash) credential, which the
	// client broadcast and paid fees for itself.
	if request.Amount == "0" && payload.Type != tempo.CredentialTypeProof {
		return nil, mpp.ErrInvalidPayload("zero-amount challenges require a proof credential")
	}
	if !request.Allows(payload.Type) {
		if payload.Type == tempo.CredentialTypeZone {
			return nil, mpp.ErrVerificationFailed("zone credentials are not supported for this challenge")
		}
		return nil, mpp.ErrInvalidPayload(fmt.Sprintf("credential type %q is not allowed for this challenge", payload.Type))
	}
	// Push (hash, zone) and proof credentials are bound only to the challenge
	// ID. Without a per-issuance nonce every requester of the route holds that
	// ID and could redeem someone else's payment, so, as in mppx, only pull
	// (transaction) credentials are accepted for such a challenge.
	if payload.Type != tempo.CredentialTypeTransaction && !hasChallengeNonce(credential.Challenge) {
		return nil, mpp.ErrInvalidChallenge(credential.Challenge.ID, fmt.Sprintf("%s credentials need a challenge with a nonce", payload.Type))
	}
	if payload.Type == tempo.CredentialTypeZone {
		// Check what the challenge allows before any RPC, as mppx does.
		if !tempo.ZoneAccepted(request.MethodDetails.Zones, payload.ZoneID) {
			return nil, mpp.ErrVerificationFailed(fmt.Sprintf("zone is not accepted for this challenge (zoneId %d)", payload.ZoneID))
		}
		if len(request.MethodDetails.Splits) > 0 {
			return nil, mpp.ErrVerificationFailed("zone credentials do not support split payments")
		}
	}

	rpc, err := i.resolveRPC(request)
	if err != nil {
		return nil, err
	}

	validated := &validatedChargeCredential{
		payload: payload,
		request: request,
		rpc:     rpc,
		source:  source,
	}
	switch payload.Type {
	case tempo.CredentialTypeHash:
		if err := i.validateHash(ctx, credential, validated); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeProof:
		if err := i.validateProof(ctx, credential, validated); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeTransaction:
		if err := i.validateTransaction(ctx, credential, validated); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeZone:
		if err := i.validateZone(ctx, credential, validated); err != nil {
			return nil, err
		}
	default:
		return nil, mpp.ErrInvalidPayload(fmt.Sprintf("unsupported credential type %q", payload.Type))
	}
	return validated, nil
}

func (i *Intent) validateHash(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	source := validated.source
	// A configured memo is shared by every payer on the route, so it cannot
	// tie an unsigned hash to this challenge: servers never offer push mode
	// with methodDetails.memo, and refuse hash credentials for it.
	if request.MethodDetails.Memo != "" {
		return mpp.ErrVerificationFailed("hash credentials are not accepted when methodDetails.memo is set")
	}
	// A sponsored charge is paid only with a transaction the fee payer
	// co-signs (req-tempo-charge-031): a hash names a transaction the client
	// broadcast and paid fees for itself.
	if request.MethodDetails.FeePayer {
		return mpp.ErrVerificationFailed("hash credentials are not accepted when methodDetails.feePayer is true")
	}
	if source == nil {
		return mpp.ErrInvalidPayload("hash credential must include a source")
	}
	// A challenge without a chainId is bound to the chain the RPC serves, as
	// in mppx.
	chainID, err := resolveChallengeChainID(ctx, validated.rpc, request)
	if err != nil {
		return err
	}
	if source.chainID != chainID {
		return mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// Replays are answered before the receipt lookup; Broadcast still claims
	// the hash atomically.
	if err := i.rejectUsedCredential(ctx, tempo.ChargeStoreKey(validated.payload.Hash), "transaction hash already used"); err != nil {
		return err
	}
	// Refuse a credential past its grace before any RPC.
	if err := validateChallengeExpiry(credential, i.ExpiryGrace(credential)); err != nil {
		return err
	}
	receiptMap, err := fetchReceipt(ctx, validated.rpc, validated.payload.Hash)
	if err != nil {
		return err
	}
	// A Zone portal's settlement transaction settles many withdrawals, each
	// paid for by its own zone credential, whose replay key is the sender
	// tag. Redeeming it as a hash credential too would pay twice for one
	// withdrawal, so a receipt with a WithdrawalProcessed event, from any
	// address, is refused, as in mpp-rs.
	if hasZoneSettlementLog(receiptMap) {
		return mpp.ErrVerificationFailed("zone settlement transactions can't be redeemed as hash credentials; use a zone credential")
	}
	transfers, ok := receiptTransfers(receiptMap, request, source.address)
	if !ok {
		return mpp.ErrVerificationFailed("transaction receipt does not satisfy the charge request")
	}
	// Built once per verification: it hashes the realm and challenge ID.
	binding := newMemoBinding(credential.Challenge.Realm, credential.Challenge.ID)
	matched, skipped, err := matchPushTransfers(transfers, expectedPushTransfers(request), binding)
	if err != nil {
		return err
	}
	// A counted transfer without this challenge's attribution memo (a plain
	// split, or one carrying its configured memo) isn't tied to it, so
	// another challenge paid in the same transaction could count it again
	// once this hash's replay key expires. Count such a transfer only when
	// the source's transfers pay no other challenge. Other senders'
	// transfers don't matter: a hash credential counts only its own source's.
	if skipped {
		for _, transfer := range matched {
			if !transfer.hasMemo || !binding.bound(transfer.memo) {
				return errMemoNotBound()
			}
		}
	}
	// A credential presented after its challenge expired is accepted only for
	// a transaction mined before then; see IntentConfig.CredentialGrace.
	if err := validateSettledBeforeExpiry(ctx, validated.rpc, credential, receiptMap, i.clock()); err != nil {
		return err
	}
	// The primary transfer carries this challenge's attribution memo.
	validated.challengeBound = true
	validated.sender = common.HexToAddress(source.address)
	return nil
}

// hasZoneSettlementLog reports whether a receipt has a log whose first topic
// is the Zone portal WithdrawalProcessed event signature.
func hasZoneSettlementLog(receipt map[string]any) bool {
	logs, _ := receipt["logs"].([]any)
	for _, rawLog := range logs {
		entry, ok := rawLog.(map[string]any)
		if !ok {
			continue
		}
		topics, ok := entry["topics"].([]any)
		if ok && len(topics) > 0 && strings.EqualFold(asString(topics[0]), zone.ProcessedTopic.Hex()) {
			return true
		}
	}
	return false
}

// validateZone verifies a payment that a Zone withdrawal settled on Tempo,
// as mppx's validateZoneCredential: the Zone's portal emitted
// WithdrawalProcessed for the sender tag in the settlement transaction, the
// payout succeeded, and the withdrawal in that transaction's
// processWithdrawals calldata pays the request's amount of its currency to its
// recipient, without a callback, with a memo bound to this challenge. The
// event carries no memo, so the calldata shows what was paid and for which
// challenge. validateCredential has already checked the Zone and mode.
func (i *Intent) validateZone(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	payload := validated.payload
	portal := zone.PortalAddress(payload.ZoneID)
	senderTag := common.HexToHash(payload.SenderTag)
	// Refuse a credential past its grace before any RPC.
	if err := validateChallengeExpiry(credential, i.ExpiryGrace(credential)); err != nil {
		return err
	}
	receipt, err := fetchReceipt(ctx, validated.rpc, payload.Hash)
	if err != nil {
		if isTransactionReverted(err) {
			return mpp.ErrVerificationFailed("settlement transaction reverted")
		}
		// fetchReceipt passes a JSON-RPC error's text on; keep the upstream
		// node's message out of the client's problem response.
		return mpp.ErrVerificationFailed("failed to fetch settlement receipt")
	}
	event, ok := zone.FindProcessedEvent(receipt, portal, senderTag)
	if !ok {
		return mpp.ErrVerificationFailed("zone withdrawal not settled")
	}
	if !event.CallbackSuccess {
		return mpp.ErrVerificationFailed("zone withdrawal bounced")
	}
	response, err := validated.rpc.SendRequest(ctx, "eth_getTransactionByHash", payload.Hash)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement transaction")
	}
	if err := response.CheckError(); err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement transaction")
	}
	transaction, _ := response.Result.(map[string]any)
	var calls []any
	if rawCalls, ok := transaction["calls"].([]any); ok {
		calls = rawCalls
	} else if to := asString(transaction["to"]); to != "" {
		calls = []any{map[string]any{"to": to, "input": transaction["input"]}}
	}
	withdrawal, ok := zone.FindWithdrawal(calls, portal, senderTag)
	if !ok ||
		withdrawal.GasLimit != 0 ||
		!strings.EqualFold(withdrawal.To.Hex(), request.Recipient) ||
		!strings.EqualFold(withdrawal.Token.Hex(), request.Currency) ||
		withdrawal.Amount.String() != request.Amount {
		return mpp.ErrVerificationFailed("zone withdrawal not found")
	}
	memo := hexutil.Encode(withdrawal.Memo[:])
	if !tempo.VerifyAttributionServer(memo, credential.Challenge.Realm) || !tempo.VerifyAttributionChallenge(memo, credential.Challenge.ID) {
		// As in mppx, a push payment without this challenge's attribution memo
		// fails verification.
		return mpp.ErrVerificationFailed("memo is not bound to this challenge")
	}
	// The withdrawal's attribution memo names this challenge, so no other
	// challenge accepts it and its replay key may expire with the challenge.
	validated.challengeBound = true
	// A credential presented after its challenge expired is accepted only for
	// a withdrawal that settled before then; see
	// IntentConfig.CredentialGrace.
	return validateSettledBeforeExpiry(ctx, validated.rpc, credential, receipt, i.clock())
}

// validateSettledBeforeExpiry rejects a hash or zone credential presented
// after its challenge expired unless the block of its transaction's receipt
// was produced before the expiry. A credential presented before the expiry
// needs no lookup.
func validateSettledBeforeExpiry(ctx context.Context, rpc tempo.RPCClient, credential *mpp.Credential, receipt map[string]any, now time.Time) error {
	expiresValue := credential.Challenge.Expires
	expires, err := parseExpires(expiresValue)
	if err != nil || now.Before(expires) {
		return nil
	}
	blockNumber := asString(receipt["blockNumber"])
	if blockNumber == "" {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	response, err := rpc.SendRequest(ctx, "eth_getBlockByNumber", blockNumber, false)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	if err := response.CheckError(); err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	block, _ := response.Result.(map[string]any)
	timestamp, err := hexutil.DecodeUint64(asString(block["timestamp"]))
	if err != nil || timestamp > math.MaxInt64 {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	if !time.Unix(int64(timestamp), 0).Before(expires) {
		return mpp.ErrPaymentExpired(expiresValue)
	}
	return nil
}

func (i *Intent) validateProof(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	source := validated.source
	if request.Amount != "0" {
		return mpp.ErrInvalidPayload("proof credentials are only valid for zero-amount challenges")
	}
	// Replays are answered before the signature is verified, as the
	// specification orders it; Broadcast still claims the proof atomically.
	if err := i.rejectUsedCredential(ctx, tempo.ChargeProofStoreKey(credential.Challenge.ID), "proof credential already used"); err != nil {
		return err
	}
	if source == nil {
		return mpp.ErrInvalidPayload("proof credential must include a source")
	}
	chainID, err := resolveChallengeChainID(ctx, validated.rpc, request)
	if err != nil {
		return err
	}
	if source.chainID != chainID {
		return mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// Bind the digest to the claimed payer so a proof cannot be replayed
	// against a different account (e.g. via a shared access key).
	proofHash, err := tempo.ProofTypedDataHash(chainID, common.HexToAddress(source.address), credential.Challenge.ID, credential.Challenge.Realm)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to construct proof payload")
	}
	proofSigner, err := recoverProofSigner(proofHash, validated.payload.Signature, common.HexToAddress(source.address))
	if err != nil {
		return mpp.ErrInvalidPayload("proof signature is invalid")
	}
	if strings.EqualFold(proofSigner.Hex(), source.address) {
		// As mppx: the source's own key counts only while the account has no
		// TIP-1107 config commitment, since registering a config retires the
		// root key. A failed read is never taken to be zero, and is reported
		// as a failed read rather than as a bad signature.
		retired, err := hasConfigCommitment(ctx, validated.rpc, proofSigner)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to fetch config commitment")
		}
		if retired {
			return mpp.ErrInvalidPayload("proof signature does not match source")
		}
	} else {
		active, err := isActiveAccessKey(ctx, validated.rpc, common.HexToAddress(source.address), proofSigner)
		if err != nil || !active {
			return mpp.ErrInvalidPayload("proof signature does not match source")
		}
	}
	// A proof's replay key is its challenge ID.
	validated.challengeBound = true
	validated.sender = common.HexToAddress(source.address)
	return nil
}

func (i *Intent) validateTransaction(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	tx, feePayerForm, err := deserializeTransactionCredential(validated.payload.Signature)
	if err != nil {
		return mpp.ErrInvalidPayload("failed to deserialize transaction payload")
	}
	transfers, ok := transactionTransfers(tx, request)
	if !ok || !matchTransfers(transfers, expectedTransactionTransfers(request, credential.Challenge.Digest), credential.Challenge.Realm, credential.Challenge.ID) {
		return mpp.ErrInvalidPayload("transaction does not contain a matching Tempo transfer")
	}
	validated.challengeBound = boundToChallenge(transfers, ��h��.���z�������=ם��׬���i���k�{^w_7߮�׬�v���]��Z��-u�불��jw�j���r�^�������\o�s]>�v����������o�Z�K?n�|��⋭��a�Wl��
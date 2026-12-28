// Package chargeclient creates Tempo charge Credentials for MPP HTTP clients.
package chargeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/internal/tempoproof"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/feetoken"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/rpccache"
)

// feePayerMarker is the legacy sponsored-transaction suffix recognized by
// tempo-go during deserialize.
const feePayerMarker = "feefeefeefee"

// Config configures a Tempo charge client method.
type Config struct {
	// Signer signs Tempo transactions and proof payloads.
	Signer *temposigner.Signer
	// AccessKey signs as a Tempo access key on behalf of a root account
	// instead of Signer or PrivateKey, as an mppx client with a viem access
	// key account does.
	AccessKey *AccessKey
	// PrivateKey constructs Signer when Signer is nil.
	PrivateKey string
	// RPC overrides the Tempo JSON-RPC client used for signing flows.
	RPC tempo.RPCClient
	// RPCURL is used to build an RPC client when RPC is nil.
	RPCURL string
	// ChainID constrains the challenge to a specific Tempo chain when set,
	// such as tempo.ChainIDMainnet or tempo.ChainIDModerato.
	ChainID int64
	// ClientID is folded into automatically generated attribution memos.
	ClientID string
	// CredentialType selects transaction, hash, or proof credentials.
	CredentialType tempo.CredentialType
	// PaymentPolicy must authorize every nonzero payment before signing or broadcasting.
	// Nil rejects paid challenges. When set, it also authorizes zero-amount
	// proofs (with amount "0"), as mppx's client policy does, so a chain,
	// currency or recipient allowlist applies to them too. Check the normalized amount (including splits),
	// currency, recipient, and verified RPC chain; enforce cumulative budgets atomically if needed.
	// The callback may run concurrently and must not mutate the request.
	// For a payment from a Zone balance (Config.Zone), it runs once the
	// withdrawal fee is known, with the amount plus that fee, the total the
	// withdrawal debits, so MaxAmount and MaxAtomicAmount cap the fee too.
	//
	// Build it from the PaymentPolicy helpers, for example at most 0.50 OUSD
	// per payment on mainnet:
	//
	//	PaymentPolicy: charge.AllPolicies(
	//		charge.MaxAmount(tempo.OUSDAddress, "0.50", 6),
	//		charge.AllowChainIDs(tempo.ChainIDMainnet),
	//	),
	PaymentPolicy func(context.Context, tempo.ChargeRequest) error
	// TrustedProofRealms lets the method sign zero-amount proofs for a realm
	// that differs from the hostname of the server sending the challenge. A
	// proof authenticates the payer at the challenge realm, so by default
	// the method signs one only when an HTTPS server on the default port
	// names its own hostname as the realm, which over MCP is the HTTPS
	// endpoint the session connected to.
	TrustedProofRealms []TrustedProofRealm
	// FeeToken is the TIP-20 token address the payer pays its transaction fee
	// in when the challenge is not fee-sponsored, as mppx's charge client
	// feeToken option. Empty pays the fee in the payer's fee-token preference
	// (read from the fee manager) when set, else in the charge currency, or,
	// when the payer's balance of a default fee token currency (OUSD, the
	// chain's default currency, pathUSD) does not cover the amount plus 0.05
	// of gas, in the first other default fee token whose balance covers the
	// gas, as mppx does. An access key always pays in the charge currency. Set it for
	// an access key whose spending limits do not cover the charge currency's
	// fee, such as a key limited to OUSD fees paying a USDC.e charge.
	// Sponsored transactions ignore it: the fee payer chooses the fee token.
	FeeToken string
	// Zone pays from a Zone balance instead of the account's Tempo balance
	// when a challenge accepts that Zone (methodDetails.zones), as mppx's
	// zone option. Other challenges, and split payments, are paid on Tempo
	// as usual. See Zone.
	Zone *Zone
}

// Zone configures payments from a Zone balance. The method withdraws the
// charge from the Zone to the recipient with a challenge-bound memo, waits for
// the withdrawal to settle on Tempo, and sends a zone credential naming the
// settlement. A Zone payment is a push payment: it is used only when the
// challenge allows push and Config.CredentialType is empty or hash.
type Zone struct {
	// RPC is the Zone chain's JSON-RPC client. Zone RPCs authorize the
	// paying account: build it with tempo.NewRPCClientWithOptions and the
	// Zone's authorization token header.
	RPC tempo.RPCClient
	// ChainID is the Zone chain ID. It is required.
	ChainID int64
	// ZoneID is the Zone ID. When zero, it is derived from ChainID.
	ZoneID uint32
	// ParentChainID is the Tempo chain the Zone settles on. When zero, it is
	// derived from ChainID. Zone IDs are unique per parent chain, so the
	// method pays from the Zone only for challenges on this chain.
	ParentChainID int64
	// Signer signs the withdrawal on the Zone. When nil, Config.Signer or
	// Config.PrivateKey signs it; with Config.AccessKey, set it.
	Signer *temposigner.Signer
	// SettlementTimeout bounds the wait for the withdrawal to settle on
	// Tempo, cut short at the challenge expiry. Zero waits
	// zone.DefaultSettlementTimeout (60 seconds); it must not be negative.
	SettlementTimeout time.Duration
	// MaxWithdrawalFee, when set, caps the Zone outbox fee a withdrawal may
	// pay on top of the charge amount, in base units of the charge currency.
	// PaymentPolicy also sees the amount plus the fee; this caps the fee on
	// its own. A higher fee fails with
	// ErrZoneWithdrawalFeeTooHigh before anything is signed. It must not be
	// negative.
	MaxWithdrawalFee *big.Int
}

// zoneConfig is a validated Zone.
type zoneConfig struct {
	rpc               tempo.RPCClient
	chainID           int64
	id                uint32
	parentChainID     int64
	signer            *temposigner.Signer
	settlementTimeout time.Duration
	maxWithdrawalFee  *big.Int
	// nonceLock, a one-slot semaphore, serializes withdrawals from the
	// signer on the Zone chain (one per zoneConfig, and so per Method): it is
	// held from the nonce lookup until the send's outcome is known, so
	// concurrent payments of different challenges never sign with one nonce.
	nonceLock chan struct{}
}

// AccessKey is a Tempo access key that pays on behalf of Account. Payments
// come from Account, which is also the credential source: the key signs
// transactions with Keychain V2 signatures (keccak256(0x04 || hash ||
// Account)) and zero-amount proofs with a Keychain V2 envelope naming
// Account, byte-identical to viem's.
type AccessKey struct {
	// Signer is the access key's secp256k1 signer.
	Signer *temposigner.Signer
	// Account is the root account the key acts for.
	Account common.Address
	// KeyAuthorization is the root account's signed authorization of the key,
	// as keychain.KeyAuthorization.Sign returns it. When set, each
	// transaction carries it until the AccountKeychain reports the key
	// authorized, so the first payment authorizes the key. Nil when the key
	// is already authorized.
	KeyAuthorization []interface{}
}

// TrustedProofRealm trusts a server to request zero-amount proofs for Realm.
type TrustedProofRealm struct {
	// Origin is the scheme://host[:port] origin of the HTTP server or MCP
	// Streamable HTTP endpoint, such as "http://localhost:8080". Empty trusts
	// Realm on transports without an origin, such as MCP over stdio, which the
	// MCP client pays proofs on only when its Config.ValidateTempoProofSession
	// authorizes the session.
	Origin string
	// Realm is the challenge realm, compared exactly.
	Realm string
}

// Method implements Tempo charge credential creation for the generic MPP client.
type Method struct {
	// now is the clock used for sponsored validity; nil means time.Now.
	now func() time.Time

	signer         *temposigner.Signer
	accessKey      *AccessKey
	rpc            tempo.RPCClient
	rpcURL         string
	chainID        int64
	clientID       string
	credentialType tempo.CredentialType
	paymentPolicy  func(context.Context, tempo.ChargeRequest) error
	trustedRealms  []TrustedProofRealm
	// feeToken pays unsponsored transaction fees; nil uses the charge currency.
	feeToken *common.Address
	// rpcClients reuses the RPC clients built from chain RPC URLs.
	rpcClients rpccache.Cache

	signingMu sync.Mutex
	signing   map[string]*signingCall

	// zone pays from a Zone balance; nil pays on Tempo only.
	zone *zoneConfig
	// zoneReceiptTimeout bounds the wait for a Zone withdrawal's receipt;
	// zero means zoneReceiptTimeout.
	zoneReceiptTimeout time.Duration
	// zoneSenderTagReadTimeout bounds the outbox reads that derive candidate
	// sender tags; zero means zoneSenderTagReadTimeout.
	zoneSenderTagReadTimeout time.Duration
	zoneMu                   sync.Mutex
	// zoneWithdrawals holds Zone withdrawals sent for a challenge, by the
	// challenge's JSON, so a retry resumes them instead of paying again.
	zoneWithdrawals map[string]*zoneWithdrawal
}

// signingCall is one in-flight CreateCredential shared by concurrent callers.
type signingCall struct {
	origin     string
	done       chan struct{}
	waiters    int
	credential *mpp.Credential
	err        error
}

var (
	_ mppclient.Method          = (*Method)(nil)
	_ mppclient.OriginValidator = (*Method)(nil)
)

// New constructs a Tempo charge client method.
func New(config Config) (*Method, error) {
	switch config.CredentialType {
	case "", tempo.CredentialTypeTransaction, tempo.CredentialTypeHash, tempo.CredentialTypeProof:
	default:
		return nil, fmt.Errorf("tempo client: unsupported credential type %q", config.CredentialType)
	}
	if config.RPC == nil && config.RPCURL == "" && config.ChainID != 0 && !tempo.IsKnownChainID(config.ChainID) {
		return nil, fmt.Errorf("tempo client: unknown chain id %d; configure RPC or RPCURL explicitly", config.ChainID)
	}
	signer := config.Signer
	var accessKey *AccessKey
	if config.AccessKey != nil {
		if config.Signer != nil || config.PrivateKey != "" {
			return nil, fmt.Errorf("tempo client: configure either AccessKey or Signer/PrivateKey, not both")
		}
		if config.AccessKey.Signer == nil {
			return nil, fmt.Errorf("tempo client: AccessKey requires a Signer")
		}
		if config.AccessKey.Account == (common.Address{}) {
			return nil, fmt.Errorf("tempo client: AccessKey requires an Account")
		}
		copied := *config.AccessKey
		copied.KeyAuthorization = slices.Clone(config.AccessKey.KeyAuthorization)
		accessKey = &copied
		signer = copied.Signer
	}
	if signer == nil {
		if config.PrivateKey == "" {
			return nil, fmt.Errorf("tempo client: signer or private key is required")
		}
		resolved, err := temposigner.NewSigner(config.PrivateKey)
		if err != nil {
			return nil, err
		}
		signer = resolved
	}
	chainID := config.ChainID
	if chainID == 0 {
		chainID = tempo.InferChainIDFromRPCURL(config.RPCURL)
	}
	trustedRealms := make([]TrustedProofRealm, len(config.TrustedProofRealms))
	for i, trusted := range config.TrustedProofRealms {
		trustedRealms[i] = TrustedProofRealm{Origin: tempoproof.NormalizeOrigin(trusted.Origin), Realm: trusted.Realm}
	}
	var feeToken *common.Address
	if config.FeeToken != "" {
		if !common.IsHexAddress(config.FeeToken) {
			return nil, fmt.Errorf("tempo client: invalid FeeToken address %q", config.FeeToken)
		}
		address := common.HexToAddress(config.FeeToken)
		feeToken = &address
	}
	zoneSettings, err := resolveZone(config.Zone, signer, accessKey != nil)
	if err != nil {
		return nil, err
	}
	rpc := config.RPC
	if rpc == nil && config.RPCURL != "" {
		// Build the client once rather than per credential.
		rpc = tempo.NewRPCClient(config.RPCURL)
	}
	return &Method{
		signer:         signer,
		accessKey:      accessKey,
		rpc:            rpc,
		rpcURL:         config.RPCURL,
		chainID:        chainID,
		clientID:       config.ClientID,
		credentialType: config.CredentialType,
		paymentPolicy:  config.PaymentPolicy,
		trustedRealms:  trustedRealms,
		feeToken:       feeToken,
		zone:           zoneSettings,
	}, nil
}

// ValidateOrigin implements client.OriginValidator. It refuses a zero-amount
// charge challenge, which the method pays with a proof that authenticates
// the payer at the challenge realm, unless origin is an HTTPS URL on the
// default port whose hostname is the realm, or Config.TrustedProofRealms
// trusts the realm for origin. origin is nil on transports without one, such
// as MCP over stdio. Other challenges pass.
func (m *Method) ValidateOrigin(origin *url.URL, challenge *mpp.Challenge) error {
	if !tempoproof.IsProofChallenge(challenge) || tempoproof.OriginOwnsRealm(origin, challenge.Realm) {
		return nil
	}
	from := tempoproof.Origin(origin)
	for _, trusted := range m.trustedRealms {
		if trusted.Origin == from && trusted.Realm == challenge.Realm {
			return nil
		}
	}
	return tempoproof.RealmError(challenge.Realm, from, "trust it with Config.TrustedProofRealms")
}

// Name returns the method token used in Challenges and Credentials.
func (m *Method) Name() string {
	return tempo.MethodName
}

// Intent returns the charge intent handled by this method.
func (m *Method) Intent() string {
	return tempo.IntentCharge
}

// CreateCredential turns a Tempo charge Challenge into a Tempo Credential.
//
// It refuses, with mpp.ErrLegacyUnicodeEscapedChallenge and before signing
// anything, a challenge parsed with a legacy \uXXXX escape in an ID-bound
// auth-param (mpp.Challenge.LegacyUnicodeEscape).
//
// For a hash push, it waits for a successful transaction receipt. If the
// broadcast outcome is unknown, reconcile the TransactionHash on the
// client.PaymentOutcomeUnknownError before trying another payment.
//
// Concurrent calls for the same challenge share one in-flight signing, so they
// cannot produce two independently settleable transactions. Once that signing
// finishes, successfully or not, a later call signs afresh. Calls share a
// signing only when every challenge field matches, and each caller gets its own
// copy of the credential.
func (m *Method) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if challenge == nil {
		return nil, fmt.Errorf("tempo client: challenge is required")
	}
	// The server would reject a Credential for this challenge, after a hash
	// or zone payment had already been broadcast.
	if challenge.LegacyUnicodeEscape() {
		return nil, fmt.Errorf("tempo client: %w", mpp.ErrLegacyUnicodeEscapedChallenge)
	}
	encoded, err := json.Marshal(challenge)
	if err != nil {
		return nil, fmt.Errorf("tempo client: encoding challenge: %w", err)
	}
	key := string(encoded)
	for {
		m.signingMu.Lock()
		call, ok := m.signing[key]
		if !ok {
			break
		}
		call.waiters++
		m.signingMu.Unlock()
		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if call.err != nil {
			// A push may already be on chain even if the leading caller
			// timed out. Never sign a second transfer in that case.
			var unknown *mppclient.PaymentOutcomeUnknownError
			if errors.As(call.err, &unknown) {
				return nil, call.err
			}
			// The leading call's own context ended. Ours is still live, so
			// sign again (or join a newer signing) instead of failing with it.
			if (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded) || errors.Is(call.err, errPushDeadline)) && ctx.Err() == nil {
				continue
			}
			var pending *ZoneSettlementPendingError
			origin := zoneOrigin(paymentctx.Origin(ctx))
			if errors.As(call.err, &pending) && (origin == "" || origin != call.origin) {
				redacted := *pending
				redacted.TransactionHash, redacted.SenderTag, redacted.SenderTags, redacted.Err = "", "", nil, nil
				return nil, &redacted
			}
			return nil, call.err
		}
		return cloneCredential(call.credential), nil
	}
	call := &signingCall{done: make(chan struct{}), origin: zoneOrigin(paymentctx.Origin(ctx))}
	if m.signing == nil {
		m.signing = map[string]*signingCall{}
	}
	m.signing[key] = call
	m.signingMu.Unlock()
	completed := false
	defer func() {
		if !completed {
			// createCredential panicked: the panic continues in this goroutine,
			// and joining calls fail instead of reading a nil credential.
			call.credential, call.err = nil, errSigningPanicked
		}
		m.signingMu.Lock()
		delete(m.signing, key)
		m.signingMu.Unlock()
		close(call.done)
	}()
	credential, err := m.createCredential(ctx, challenge)
	if err == nil && credential == nil {
		err = fmt.Errorf("tempo client: no credential created")
	}
	call.credential, call.err = credential, err
	completed = true
	if err != nil {
		return nil, err
	}
	return cloneCredential(credential), nil
}

var errSigningPanicked = errors.New("tempo client: shared credential signing panicked")

// cloneCredential copies the credential's maps so callers sharing a signing
// never share mutable state.
func cloneCredential(credential *mpp.Credential) *mpp.Credential {
	clone := *credential
	clone.Payload = maps.Clone(credential.Payload)
	clone.Challenge.Opaque = maps.Clone(credential.Challenge.Opaque)
	return &clone
}

var errPushDeadline = errors.New("tempo client: caller deadline too soon to confirm a push payment")

// Reserve one second for presenting the Credential and require at least
// one second to submit and confirm. Longer waits are capped at 15 seconds.
const (
	pushPresentation    = time.Second
	pushPollInterval    = 100 * time.Millisecond
	pushMinConfirmation = time.Second + pushPollInterval
	pushMaxConfirmation = 15 * time.Second
)

// ValidBefore is a whole Unix second. Check the signed lifetime, not
// just the unrounded time available for confirmation.
func pushFits(now time.Time, window time.Duration) bool {
	return window >= pushMinConfirmation && now.Add(window-pushPollInterval).Truncate(time.Second).Sub(now) >= time.Second
}

func (m *Method) pushWindow(expires string) (time.Duration, error) {
	if expires == "" {
		return pushMaxConfirmation, nil
	}
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return 0, err
	}
	now := m.clock()
	window := expiry.Add(-pushPresentation).Sub(now)
	if !pushFits(now, window) {
		return 0, errors.New("tempo client: challenge expires too soon to confirm a push payment")
	}
	return min(window, pushMaxConfirmation), nil
}

func (m *Method) pushBudget(ctx context.Context, expires string) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	window, err := m.pushWindow(expires)
	if err != nil {
		return 0, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		window = min(window, time.Until(deadline)-pushPresentation)
		if !pushFits(m.clock(), window) {
			return 0, errPushDeadline
		}
	}
	return window, nil
}

// submitPush broadcasts once. A server can look up the hash as soon as it
// receives the Credential, so submission alone is not enough.
func (m *Method) submitPush(ctx context.Context, rpc tempo.RPCClient, challenge *mpp.Challenge, rawTx string) (string, error) {
	signed, err := tempotx.ComputeHash(rawTx)
	if err != nil {
		return "", fmt.Errorf("tempo client: compute transaction hash: %w", err)
	}
	hash := signed.Hex()
	unknown := func(cause error) error {
		return &mppclient.PaymentOutcomeUnknownError{Challenge: challenge, TransactionHash: hash, Err: cause}
	}
	// Check again after signing: preparation can consume either budget.
	window, err := m.pushBudget(ctx, challenge.Expires)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	// A lost or malformed reply does not rule out inclusion. Reserve
	// time to look up the locally signed hash without broadcasting again.
	sendCtx, cancelSend := context.WithTimeout(ctx, window-window/3)
	sent, sendErr := rpc.SendRawTransaction(sendCtx, rawTx)
	cancelSend()
	if sendErr == nil && !strings.EqualFold(sent, hash) {
		sendErr = errors.New("tempo client: unexpected transaction hash")
	}
	receipt := waitForReceipt(ctx, rpc, hash, window, pushPollInterval, min(2*time.Second, window/3), func(r map[string]any) bool {
		status, valid := receiptStatus(r["status"])
		return valid && status <= 1 && strings.EqualFold(stringValue(r["transactionHash"]), hash)
	})
	if receipt == nil {
		if sendErr != nil {
			return "", unknown(errors.Join(sendErr, ctx.Err()))
		}
		if ctx.Err() != nil {
			return "", unknown(ctx.Err())
		}
		return "", unknown(errors.New("tempo client: could not confirm transaction receipt"))
	}
	if status, _ := receiptStatus(receipt["status"]); status == 0 {
		return "", errors.New("tempo client: push transaction reverted")
	}
	// The payment is confirmed. A merchant may accept it during
	// its grace period; never discard the hash or pay again here.
	return hash, nil
}

func (m *Method) createCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if challenge.Method != tempo.MethodName {
		return nil, fmt.Errorf("tempo client: unsupported challenge method %q", challenge.Method)
	}
	if challenge.Intent != tempo.IntentCharge {
		return nil, fmt.Errorf("tempo client: unsupported challenge intent %q", challenge.Intent)
	}

	request, err := tempo.ParseChargeRequest(challenge.Request)
	if err != nil {
		return nil, err
	}
	// A paid charge calls its currency to transfer it, at the payer's gas
	// cost unless sponsored: only a TIP-20 token, whose transfer cost the
	// protocol fixes, may be that call target. A zero-amount proof calls
	// nothing.
	if request.Amount != "0" && !isTIP20Address(request.Currency) {
		return nil, fmt.Errorf("%w: %s", errNonTIP20Currency, request.Currency)
	}

	credentialType := m.resolveCredentialType(request)
	expectedChainID, err := m.expectedChainID(request)
	if err != nil {
		return nil, err
	}

	rpc, rpcURL, err := m.resolveRPC(request)
	if err != nil {
		return nil, err
	}
	if rpc == nil {
		rpc = m.rpcClients.Get(rpcURL)
	}

	rpcChainID, err := rpc.GetChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("tempo client: get chain id: %w", err)
	}
	if rpcChainID > math.MaxInt64 {
		return nil, fmt.Errorf("tempo client: invalid chain id %d", rpcChainID)
	}
	chainID := int64(rpcChainID)
	if expectedChainID != 0 && chainID != expectedChainID {
		return nil, fmt.Errorf("tempo client: chain id mismatch (rpc=%d, expected=%d)", chainID, expectedChainID)
	}
	if request.Amount == "0" {
		if err := paymentctx.Authorize(ctx, nil); err != nil {
			return nil, err
		}
		// As mppx's assertChallengePolicy, a configured policy (chain,
		// currency, recipient) also gates zero-amount proofs; without one
		// they are signed.
		if m.paymentPolicy != nil {
			policyRequest := request
			verifiedChainID := chainID
			policyRequest.MethodDetails.ChainID = &verifiedChainID
			if err := m.paymentPolicy(paymentctx.WithAuthorize(ctx, nil), policyRequest); err != nil {
				return nil, policyError(err)
			}
		}
		signature, err := m.signProof(chainID, challenge.ID, challenge.Realm)
		if err != nil {
			return nil, err
		}
		return &mpp.Credential{
			Challenge: challenge.ToEcho(),
			Payload: tempo.ChargeCredentialPayload{
				Type:      tempo.CredentialTypeProof,
				Signature: signature,
			}.Map(),
			Source: tempo.ProofSource(chainID, m.account()),
		}, nil
	}
	origin := zoneOrigin(paymentctx.Origin(ctx))
	fromZone, err := m.paysFromZoneFrom(challenge, request, chainID, origin, true)
	if err != nil {
		return nil, err
	}
	if !fromZone && m.zone != nil && request.Amount != "0" && chainID == m.zone.parentChainID {
		// A retry the Zone cannot pay (pull only, without the Zone, with
		// splits or a memo) is still the same payment as an unresolved
		// withdrawal for other terms to its recipient, so it is not paid on
		// Tempo either.
		if withdrawal, err := m.findZoneWithdrawalFrom(challenge, origin); withdrawal == nil && err != nil {
			return nil, err
		}
	}
	if fromZone {
		// The policy authorizes only a withdrawal about to be sent, under the
		// claim on the challenge: a resumed payment does not reserve the same
		// charge again, and no new withdrawal is sent without it. It sees the
		// amount plus the withdrawal fee, the total the withdrawal debits.
		authorize := func(ctx context.Context, total *big.Int) error {
			charged := request
			charged.Amount = total.String()
			amount, _ := new(big.Int).SetString(request.Amount, 10)
			if err := m.authorizePayment(ctx, charged, chainID, new(big.Int).Sub(total, amount)); err != nil {
				return fmt.Errorf("tempo client: charge amount plus Zone withdrawal fee (%s): %w", total, err)
			}
			return nil
		}
		return m.createZoneCredential(ctx, rpc, challenge, request, authorize)
	}
	// A memo the server sets is shared by every payer of the route, so it
	// can't bind a transfer the client broadcasts to this challenge: servers
	// refuse hash credentials for it, so never push and pay into a rejection.
	if request.MethodDetails.Memo != "" {
		if credentialType == tempo.CredentialTypeHash {
			return nil, fmt.Errorf("tempo client: hash (push) credentials are not supported for a challenge with methodDetails.memo")
		}
		if !request.Allows(tempo.CredentialTypeTransaction) {
			return nil, fmt.Errorf("tempo client: challenge sets methodDetails.memo but does not allow pull mode")
		}
	}
	// Servers refuse hash credentials for a sponsored charge
	// (req-tempo-charge-031), so never push and pay into a rejection.
	if request.MethodDetails.FeePayer {
		if credentialType == tempo.CredentialTypeHash {
			return nil, fmt.Errorf("tempo client: hash (push) credentials are not supported for a challenge with methodDetails.feePayer")
		}
		if !request.Allows(tempo.CredentialTypeTransaction) {
			return nil, fmt.Errorf("tempo client: challenge sets methodDetails.feePayer but does not allow pull mode")
		}
	}
	if !request.Allows(credentialType) {
		return nil, fmt.Errorf("tempo client: credential type %q is not allowed for this challenge", credentialType)
	}
	if credentialType == tempo.CredentialTypeProof {
		return nil, fmt.Errorf("tempo client: proof credentials are only valid for zero-amount challenges")
	}
	// Only a pull (transaction) credential is sponsored: a push credential's
	// transaction is broadcast, and its fees paid, by the client itself, as in
	// mppx.
	sponsored := request.MethodDetails.FeePayer && credentialType == tempo.CredentialTypeTransaction
	if sponsored {
		// Refuse a too-short sponsored challenge before authorizing payment.
		// valid_before itself is computed just before signing, after the
		// payment policy and gas RPCs, so their latency does not eat into it.
		if _, err := sponsoredValidBefore(challenge.Expires, m.clock()); err != nil {
			return nil, err
		}
	}

	if err := m.authorizePayment(ctx, request, chainID, nil); err != nil {
		return nil, err
	}
	// A server-set methodDetails.memo must be carried exactly; otherwise the
	// primary transfer carries an attribution memo binding it to the challenge.
	memo := request.MethodDetails.Memo
	if memo == "" {
		memo = tempo.EncodeAttribution(challenge.Realm, m.clientID, challenge.ID)
	}

	rawTx, err := m.buildTransfer(ctx, rpc, request, memo, chainID, challenge.Expires, credentialType)
	if err != nil {
		return nil, err
	}

	payload := tempo.ChargeCredentialPayload{Type: credentialType}
	if credentialType == tempo.CredentialTypeHash {
		// A transaction hash is 32 bytes, encoded as 0x-prefixed hex.
		//
		// The preflight assumes the server accepts the same 64 KiB Authorization
		// limit as this client and mppx. mpp-go servers released before that
		// limit reject credentials over 16 KiB only after this payment has been
		// broadcast, so upgrade servers before clients.
		preflight := &mpp.Credential{
			Challenge: challenge.ToEcho(),
			Payload:   tempo.ChargeCredentialPayload{Type: credentialType, Hash: "0x" + strings.Repeat("0", 64)}.Map(),
			Source:    tempo.ProofSource(chainID, m.account()),
		}
		if _, err := mpp.FormatCredential(preflight); err != nil {
			return nil, err
		}
		hash, err := m.submitPush(ctx, rpc, challenge, rawTx)
		if err != nil {
			return nil, err
		}
		payload.Hash = hash
	} else {
		payload.Signature = rawTx
	}

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   payload.Map(),
		Source:    tempo.ProofSource(chainID, m.account()),
	}
	if _, err := mpp.FormatCredential(credential); err != nil {
		return nil, err
	}
	return credential, nil
}

// ResumesPayment reports whether challenge would resume a Zone withdrawal
// already sent, or fail closed on one, rather than pay anew. The HTTP
// client then leaves its spending approval (client.WithAuthorize) to
// authorizePayment, which runs only before a new payment, so a resumed
// withdrawal is not approved again. A challenge that only a withdrawal for
// other terms holds back resumes nothing: one the Zone would pay leaves its
// approval to the method through AddsFee, with the fee, and any other, such
// as a pull-only one, is approved up front, where a refusal fails the
// request rather than paying a later offer.
func (m *Method) ResumesPayment(_ paymentctx.Marker, challenge *mpp.Challenge) bool {
	if m.zone == nil || challenge == nil {
		return false
	}
	_, withdrawal, _ := m.findZoneWithdrawal(challenge)
	return withdrawal != nil
}

// authorizePayment runs the client's spending approval, for the amount plus
// fee (nil when the payment adds none), then Config.PaymentPolicy, on a
// nonzero payment, with the chain ID verified against the RPC.
func (m *Method) authorizePayment(ctx context.Context, request tempo.ChargeRequest, chainID int64, fee *big.Int) error {
	if err := paymentctx.Authorize(ctx, fee); err != nil {
		return err
	}
	if m.paymentPolicy == nil {
		return fmt.Errorf("tempo client: a PaymentPolicy is required to authorize nonzero payments")
	}
	policyRequest := request
	verifiedChainID := chainID
	policyRequest.MethodDetails.ChainID = &verifiedChainID
	// The policy's context carries no approval, so a payment it makes
	// itself is never approved by this one.
	if err := m.paymentPolicy(paymentctx.WithAuthorize(ctx, nil), policyRequest); err != nil {
		return policyError(err)
	}
	return nil
}

// policyError reports a PaymentPolicy rejection. An error that wraps
// ErrPaymentPolicy already says so; any other gets its text as a prefix but
// does not match it.
func policyError(err error) error {
	if errors.Is(err, ErrPaymentPolicy) {
		return err
	}
	return fmt.Errorf("%s: %w", ErrPaymentPolicy.Error(), err)
}

func (m *Method) buildTransfer(
	ctx context.Context,
	rpc tempo.RPCClient,
	request tempo.ChargeRequest,
	memo string,
	chainID int64,
	challengeExpires string,
	credentialType tempo.CredentialType,
) (string, error) {
	sponsored := request.MethodDetails.FeePayer && credentialType == tempo.CredentialTypeTransaction
	transfers, err := buildTransfers(request, memo)
	if err != nil {
		return "", err
	}

	gasPrice, err := m.gasPrice(ctx, rpc)
	if err != nil {
		return "", err
	}
	token := common.HexToAddress(request.Currency)
	gasLimit := tempo.DefaultGasLimit
	if len(transfers) == 1 {
		dataHex := transferDataHex(transfers[0])
		// Name the signing access key in the estimate so the node checks its
		// spending limits, as viem does. A key this transaction still has to
		// authorize is not on the keychain yet, so its estimate runs as the
		// account. The authorization is read again just before signing.
		var estimateKey *common.Address
		if m.accessKey != nil {
			pending, err := m.pendingKeyAuthorization(ctx, rpc)
			if err != nil {
				return "", err
			}
			if pending == nil {
				estimateKey = m.accessKeyAddress()
			}
		}
		estimated, err := m.estimateGas(ctx, rpc, token.Hex(), dataHex, estimateKey)
		if err != nil {
			// The estimate simulates the transfer as the signing key. A
			// spending-limit or balance revert there would also revert on
			// chain, at the fee payer's cost when sponsored, so stop before
			// signing, as mppx does. Other estimate failures keep the default
			// gas limit.
			if simulated := simulationError(err, m.account(), m.accessKeyAddress()); simulated != nil {
				return "", simulated
			}
		} else if estimated+5_000 > gasLimit {
			gasLimit = estimated + 5_000
		}
	}

	builder := tempotx.NewBuilder(big.NewInt(chainID)).
		SetMaxFeePerGas(gasPrice).
		SetMaxPriorityFeePerGas(new(big.Int).Set(gasPrice)).
		SetGas(gasLimit).
		SetNonceKey(big.NewInt(0))
	for _, transfer := range transfers {
		builder.AddCall(token, big.NewInt(0), common.FromHex(transferDataHex(transfer)))
	}

	var validBefore uint64
	if sponsored {
		validBefore, err = sponsoredValidBefore(challengeExpires, m.clock())
		if err != nil {
			return "", err
		}
		builder.
			SetSponsored(true).
			SetNonceKey(new(big.Int).Set(tempo.ExpiringNonceKey)).
			SetNonce(0).
			SetValidBefore(validBefore)
	} else {
		nonce, err := rpc.GetTransactionCount(ctx, m.account().Hex())
		if err != nil {
			return "", fmt.Errorf("tempo client: get nonce: %w", err)
		}
		feeToken := token
		if m.feeToken != nil {
			feeToken = *m.feeToken
		} else if m.accessKey == nil {
			// The payer's fee-token preference wins. Otherwise paying gas in
			// the payment currency needs the amount plus gas; when the payer's
			// balance does not cover both, pay gas in another supported fee
			// token that covers it, as mppx does. An access key keeps the
			// payment currency, which its spending limits cover.
			amount, _ := new(big.Int).SetString(request.Amount, 10)
			feeToken = feetoken.Payer(ctx, rpc, m.account(), chainID, token, amount)
		}
		builder.SetNonce(nonce).SetFeeToken(feeToken)
		if challengeExpires != "" && credentialType != tempo.CredentialTypeHash {
			validBefore, err := unsponsoredValidBefore(challengeExpires, m.clock())
			if err != nil {
				return "", err
			}
			builder.SetValidBefore(validBefore)
		}
	}
	tx, err := builder.BuildAndValidate()
	if err != nil {
		return "", fmt.Errorf("tempo client: build transaction: %w", err)
	}

	if m.accessKey != nil {
		authorization, err := m.pendingKeyAuthorization(ctx, rpc)
		if err != nil {
			return "", err
		}
		tx.KeyAuthorization = authorization
	}
	var pushExpiry int64
	if credentialType == tempo.CredentialTypeHash {
		// Sign only for the period in which we can still observe inclusion,
		// even if the server supplied no expiry. Round down to whole seconds.
		now := m.clock()
		window, err := m.pushBudget(ctx, challengeExpires)
		if err != nil {
			return "", err
		}
		pushExpiry = now.Add(window - pushPollInterval).Unix()
		if pushExpiry <= 0 || !pushFits(now, window) {
			return "", errors.New("tempo client: invalid push expiry")
		}
		tx.ValidBefore = uint64(pushExpiry)
	}
	if sponsored {
		// Preparation (gas and keychain RPCs) is asynchronous: check again
		// immediately before signing, against both the challenge expiry and
		// the valid_before fixed before preparation, which the fee payer checks.
		if err := checkSponsoredSignable(challengeExpires, validBefore, m.clock()); err != nil {
			return "", err
		}
	}
	if m.accessKey != nil {
		if err := keychain.SignWithAccessKey(tx, m.signer, m.accessKey.Account); err != nil {
			return "", fmt.Errorf("tempo client: sign transaction: %w", err)
		}
	} else if err := tempotx.SignTransaction(tx, m.signer); err != nil {
		return "", fmt.Errorf("tempo client: sign transaction: %w", err)
	}

	if credentialType == tempo.CredentialTypeHash && m.clock().Unix() >= pushExpiry {
		return "", errors.New("tempo client: push transaction expired during signing")
	}
	serialized, err := tempotx.Serialize(tx, nil)
	if err != nil {
		return "", fmt.Errorf("tempo client: serialize transaction: %w", err)
	}
	if sponsored {
		return serialized + strings.TrimPrefix(strings.ToLower(m.account().Hex()), "0x") + feePayerMarker, nil
	}
	return serialized, nil
}

// tip20AddressPrefix starts every TIP-20 token address (hex, without 0x).
const tip20AddressPrefix = "20c000000000000000000000"

// errNonTIP20Currency refuses a paid charge whose currency is not a TIP-20
// token address, which the Tempo charge spec requires it to be.
var errNonTIP20Currency = errors.New("tempo client: charge currency is not a TIP-20 token address")

// isTIP20Address reports whether address, a 0x-prefixed hex address, has the
// TIP-20 token address prefix.
func isTIP20Address(address string) bool {
	return strings.HasPrefix(strings.TrimPrefix(strings.ToLower(address), "0x"), tip20AddressPrefix)
}

// ErrSponsoredChallengeExpiresTooSoon reports a sponsored (fee-payer) charge
// challenge that expires less than tempo.FeePayerMinRemainingValidity from
// now. The client refuses it before signing or broadcasting anything, since a
// server would reject the sponsored transaction for too little validity.
var ErrSponsoredChallengeExpiresTooSoon = errors.New("tempo client: sponsored challenge expires too soon")

// ErrSponsoredPreparationTooSlow reports a sponsored (fee-payer) charge
// transaction whose valid_before has less than
// tempo.FeePayerMinRemainingValidity left once it is prepared, such as after
// slow RPCs. The client refuses to sign it, since the fee payer would reject
// it; request a new challenge and try again.
var ErrSponsoredPreparationTooSlow = errors.New("tempo client: sponsored transaction preparation took too long")

// checkSponsoredSignable refuses to sign a sponsored transaction once the
// challenge or the transaction's valid_before has less than
// tempo.FeePayerMinRemainingValidity left at now, as mppx's pre-sign check
// does.
func checkSponsoredSignable(expires string, validBefore uint64, now time.Time) error {
	if expires != "" {
		expiry, err := mpp.ParseExpires(expires)
		if err != nil {
			return fmt.Errorf("tempo client: invalid challenge expires %q: %w", expires, err)
		}
		if remaining := expiry.Sub(now); remaining < tempo.FeePayerMinRemainingValidity {
			return fmt.Errorf("%w: %s left before %s, need at least %s",
				ErrSponsoredChallengeExpiresTooSoon, remaining.Truncate(time.Millisecond), expires, tempo.FeePayerMinRemainingValidity)
		}
	}
	// A valid_before past int64 seconds is unbounded for this check.
	if validBefore > math.MaxInt64 {
		return nil
	}
	if remaining := time.Unix(int64(validBefore), 0).Sub(now); remaining < tempo.FeePayerMinRemainingValidity {
		return fmt.Errorf("%w: %s of its validity left, need at least %s",
			ErrSponsoredPreparationTooSlow, remaining.Truncate(time.Millisecond), tempo.FeePayerMinRemainingValidity)
	}
	return nil
}

// CanHandleChallenge skips a paid charge challenge whose currency is not a
// TIP-20 token address, and a sponsored one that expires too soon to sign,
// so a transport offered other challenges can pay with one of those instead
// of failing on this one.
func (m *Method) CanHandleChallenge(challenge *mpp.Challenge) bool {
	request, err := tempo.ParseChargeRequest(challenge.Request)
	if err != nil {
		return true
	}
	// createCredential pays only a TIP-20 currency: leave any other for
	// another offer.
	if request.Amount != "0" && !isTIP20Address(request.Currency) {
		return false
	}
	// A challenge with a server memo can't be paid by push, so one that takes
	// only push can't be paid at all: leave it for another offer, as mppx.
	if request.Amount != "0" && request.MethodDetails.Memo != "" && !request.Allows(tempo.CredentialTypeTransaction) {
		return false
	}
	// Likewise a sponsored charge is paid only with a transaction credential
	// (req-tempo-charge-031), or from a Zone, whose withdrawal uses no fee
	// payer: skip one this method would answer by push, so a transport can
	// pay another offer.
	if request.Amount != "0" && request.MethodDetails.FeePayer {
		if m.mayPayFromZone(challenge, request) {
			return true
		}
		if !request.Allows(tempo.CredentialTypeTransaction) || m.resolveCredentialType(request) != tempo.CredentialTypeTransaction {
			return false
		}
	}
	if request.Amount != "0" && m.resolveCredentialType(request) == tempo.CredentialTypeHash && !m.mayPayFromZone(challenge, request) {
		_, err = m.pushWindow(challenge.Expires)
		return err == nil
	}
	if !request.MethodDetails.FeePayer || request.Amount == "0" ||
		m.resolveCredentialType(request) != tempo.CredentialTypeTransaction {
		return true
	}
	_, err = sponsoredValidBefore(challenge.Expires, m.clock())
	return !errors.Is(err, ErrSponsoredChallengeExpiresTooSoon)
}

// mayPayFromZone reports whether createCredential would pay challenge from
// the configured Zone, as paysFromZone decides without reading the chain: it
// resumes an outstanding withdrawal, or a new one can settle before expiry.
func (m *Method) mayPayFromZone(challenge *mpp.Challenge, request tempo.ChargeRequest) bool {
	if m.zone == nil || request.Amount == "0" {
		return false
	}
	if m.credentialType != "" && m.credentialType != tempo.CredentialTypeHash {
		return false
	}
	if chainID := request.MethodDetails.ChainID; chainID != nil && *chainID != m.zone.parentChainID {
		return false
	}
	if request.MethodDetails.Memo != "" ||
		!request.Allows(tempo.CredentialTypeZone) ||
		!tempo.ZoneAccepted(request.MethodDetails.Zones, m.zone.id) ||
		len(request.MethodDetails.Splits) > 0 {
		return false
	}
	if _, withdrawal, err := m.findZoneWithdrawal(challenge); withdrawal != nil || err != nil {
		return true
	}
	return !m.expired(challenge.Expires) && m.settlesBeforeExpiry(challenge.Expires)
}

// resolveCredentialType returns the credential type to pay request with:
// Config.CredentialType when set, otherwise a pull (transaction) credential,
// or the first mode the challenge's methodDetails.supportedModes lists when
// it does not allow pull, as mppx's client chooses its mode.
func (m *Method) resolveCredentialType(request tempo.ChargeRequest) tempo.CredentialType {
	if m.credentialType != "" {
		return m.credentialType
	}
	// A challenge with methodDetails.memo or methodDetails.feePayer is paid
	// only by pull.
	if request.MethodDetails.Memo != "" || request.MethodDetails.FeePayer || request.Allows(tempo.CredentialTypeTransaction) {
		return tempo.CredentialTypeTransaction
	}
	if request.MethodDetails.SupportedModes[0] == tempo.ChargeModePush {
		return tempo.CredentialTypeHash
	}
	return tempo.CredentialTypeTransaction
}

func (m *Method) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// sponsoredValidBefore returns the expiring-nonce valid_before for a sponsored
// charge: now + tempo.SponsoredValidBeforeWindow, capped at
// tempo.FeePayerMinRemainingValidity past the second after the challenge
// expiry. Servers require that much validity left on arrival and accept a
// valid_before up to a minute past the challenge expiry, so with this cap any
// credential that arrives before the challenge expires keeps enough validity.
// It refuses challenges that expire less than
// tempo.FeePayerMinRemainingValidity from now.
// unsponsoredValidBefore returns the valid_before bound for an unsponsored
// charge whose challenge carries expires: now + 25s (matching mppx and mpp-rs),
// capped at the second after the challenge expiry.
func unsponsoredValidBefore(expires string, now time.Time) (uint64, error) {
	const defaultWindow = 25 * time.Second
	validBefore := now.Add(defaultWindow).Unix()
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return 0, fmt.Errorf("tempo client: invalid challenge expires %q: %w", expires, err)
	}
	// validBefore is an exclusive whole-second bound, so cap at the second
	// after a (possibly fractional) expiry to stay valid as long as the challenge.
	challengeMax := expiry.Unix() + 1
	if challengeMax < 1 {
		challengeMax = 1
	}
	if challengeMax < validBefore {
		validBefore = challengeMax
	}
	return uint64(validBefore), nil
}

func sponsoredValidBefore(expires string, now time.Time) (uint64, error) {
	validBefore := now.Add(tempo.SponsoredValidBeforeWindow).Unix()
	if expires == "" {
		return uint64(validBefore), nil
	}
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return 0, fmt.Errorf("tempo client: invalid challenge expires %q: %w", expires, err)
	}
	if remaining := expiry.Sub(now); remaining < tempo.FeePayerMinRemainingValidity {
		return 0, fmt.Errorf("%w: %s left before %s, need at least %s",
			ErrSponsoredChallengeExpiresTooSoon, remaining.Truncate(time.Millisecond), expires, tempo.FeePayerMinRemainingValidity)
	}
	challengeMax := expiry.Unix() + 1 + int64(tempo.FeePayerMinRemainingValidity/time.Second)
	if challengeMax < validBefore {
		validBefore = challengeMax
	}
	return uint64(validBefore), nil
}

// accessKeyAddress returns the address of the access key that signs, or nil
// when the account signs for itself.
func (m *Method) accessKeyAddress() *common.Address {
	if m.accessKey == nil {
		return nil
	}
	address := m.signer.Address()
	return &address
}

// account is the address that pays and is named as the credential source:
// the access key's root account, or the signer's address.
func (m *Method) account() common.Address {
	if m.accessKey != nil {
		return m.accessKey.Account
	}
	return m.signer.Address()
}

// keychainV2Hash is the digest a Keychain V2 access key signs for hash on
// behalf of account: keccak256(0x04 || hash || account).
func keychainV2Hash(hash common.Hash, account common.Address) common.Hash {
	return crypto.Keccak256Hash([]byte{keychain.KeychainSignatureType}, hash.Bytes(), account.Bytes())
}

// pendingKeyAuthorization returns the access key's authorization while the
// AccountKeychain does not report the key authorized for its account.
func (m *Method) pendingKeyAuthorization(ctx context.Context, rpc tempo.RPCClient) ([]interface{}, error) {
	if m.accessKey == nil || m.accessKey.KeyAuthorization == nil {
		return nil, nil
	}
	data := keychain.GetKeySelector +
		strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(m.accessKey.Account.Hex()), "0x") +
		strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(m.signer.Address().Hex()), "0x")
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   keychain.AccountKeychainAddress,
		"data": data,
	}, "latest")
	if err != nil {
		return nil, fmt.Errorf("tempo client: read access key: %w", err)
	}
	if err := response.CheckError(); err != nil {
		return nil, fmt.Errorf("tempo client: read access key: %w", err)
	}
	result, ok := response.Result.(string)
	if !ok {
		return nil, fmt.Errorf("tempo client: unexpected eth_call result %T", response.Result)
	}
	raw, err := hexutil.Decode(result)
	if err != nil || len(raw) < 64 {
		return nil, fmt.Errorf("tempo client: invalid getKey result")
	}
	// KeyInfo is (signatureType, keyId, expiry, enforceLimits, isRevoked):
	// a zero keyId means the key is not authorized yet.
	if common.BytesToAddress(raw[32:64]) != (common.Address{}) {
		return nil, nil
	}
	return slices.Clone(m.accessKey.KeyAuthorization), nil
}

func (m *Method) signProof(chainID int64, challengeID, realm string) (string, error) {
	// Bind the proof to the signing wallet, echoed as the credential source.
	hash, err := tempo.ProofTypedDataHash(chainID, m.account(), challengeID, realm)
	if err != nil {
		return "", fmt.Errorf("tempo client: build proof payload: %w", err)
	}
	if m.accessKey != nil {
		signature, err := m.signer.Sign(keychainV2Hash(hash, m.accessKey.Account))
		if err != nil {
			return "", fmt.Errorf("tempo client: sign proof payload: %w", err)
		}
		envelope, err := keychain.BuildKeychainSignature(signature, m.accessKey.Account)
		if err != nil {
			return "", fmt.Errorf("tempo client: build keychain proof: %w", err)
		}
		return hexutil.Encode(envelope), nil
	}
	signature, err := m.signer.Sign(hash)
	if err != nil {
		return "", fmt.Errorf("tempo client: sign proof payload: %w", err)
	}
	raw := make([]byte, 65)
	signature.R.FillBytes(raw[:32])
	signature.S.FillBytes(raw[32:64])
	raw[64] = signature.YParity
	return hexutil.Encode(raw), nil
}

type transfer struct {
	amount    *big.Int
	memo      string
	recipient string
}

func buildTransfers(request tempo.ChargeRequest, memo string) ([]transfer, error) {
	totalAmount, ok := new(big.Int).SetString(request.Amount, 10)
	if !ok {
		return nil, fmt.Errorf("tempo client: invalid amount %q", request.Amount)
	}
	primaryAmount := new(big.Int).Set(totalAmount)
	transfers := make([]transfer, 0, len(request.MethodDetails.Splits)+1)
	for _, split := range request.MethodDetails.Splits {
		splitAmount, ok := new(big.Int).SetString(split.Amount, 10)
		if !ok {
			return nil, fmt.Errorf("tempo client: invalid split amount %q", split.Amount)
		}
		primaryAmount.Sub(primaryAmount, splitAmount)
		transfers = append(transfers, transfer{
			amount:    splitAmount,
			memo:      split.Memo,
			recipient: split.Recipient,
		})
	}
	transfers = append([]transfer{{
		amount:    primaryAmount,
		memo:      memo,
		recipient: request.Recipient,
	}}, transfers...)
	return transfers, nil
}

func transferDataHex(transfer transfer) string {
	if transfer.memo != "" {
		dataHex, _ := tempo.EncodeTransferWithMemo(transfer.recipient, transfer.amount, transfer.memo)
		return dataHex
	}
	return tempo.EncodeTransfer(transfer.recipient, transfer.amount)
}

// TODO(tempo-go): replace these JSON-RPC helpers with shared transaction-prep
// helpers once tempo-go exposes gas/estimation convenience methods.
func (m *Method) gasPrice(ctx context.Context, rpc tempo.RPCClient) (*big.Int, error) {
	response, err := rpc.SendRequest(ctx, "eth_gasPrice")
	if err != nil {
		return nil, fmt.Errorf("tempo client: eth_gasPrice: %w", err)
	}
	if err := response.CheckError(); err != nil {
		return nil, err
	}
	value, ok := response.Result.(string)
	if !ok {
		return nil, fmt.Errorf("tempo client: unexpected eth_gasPrice result %T", response.Result)
	}
	parsed, err := tempo.ParseHexBigInt(value)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func (m *Method) estimateGas(
	ctx context.Context,
	rpc tempo.RPCClient,
	to string,
	data string,
	keyID *common.Address,
) (uint64, error) {
	request := map[string]any{
		"from": m.account().Hex(),
		"to":   to,
		"data": data,
	}
	if keyID != nil {
		request["keyId"] = keyID.Hex()
	}
	response, err := rpc.SendRequest(ctx, "eth_estimateGas", request)
	if err != nil {
		return 0, err
	}
	if err := response.CheckError(); err != nil {
		return 0, err
	}
	value, ok := response.Result.(string)
	if !ok {
		return 0, fmt.Errorf("tempo client: unexpected eth_estimateGas result %T", response.Result)
	}
	return tempo.ParseHexUint64(value)
}

func (m *Method) expectedChainID(request tempo.ChargeRequest) (int64, error) {
	if request.MethodDetails.ChainID != nil {
		challengeChainID := *request.MethodDetails.ChainID
		if m.chainID != 0 && challengeChainID != m.chainID {
			return 0, fmt.Errorf("tempo client: challenge chain id mismatch (challenge=%d, expected=%d)", challengeChainID, m.chainID)
		}
		return challengeChainID, nil
	}
	return m.chainID, nil
}

func (m *Method) resolveRPC(request tempo.ChargeRequest) (tempo.RPCClient, string, error) {
	if m.rpc != nil {
		return m.rpc, m.rpcURL, nil
	}
	if m.rpcURL != "" {
		return nil, m.rpcURL, nil
	}
	if request.MethodDetails.ChainID != nil {
		rpcURL, err := tempo.RPCURLForChain(*request.MethodDetails.ChainID)
		if err != nil {
			return nil, "", fmt.Errorf("tempo client: %w; configure RPC or RPCURL explicitly", err)
		}
		return nil, rpcURL, nil
	}
	if m.chainID != 0 {
		rpcURL, err := tempo.RPCURLForChain(m.chainID)
		if err != nil {
			return nil, "", fmt.Errorf("tempo client: %w; configure RPC or RPCURL explicitly", err)
		}
		return nil, rpcURL, nil
	}
	// Without a chain ID, RPCURLForChain(0) is mainnet.
	rpcURL, err := tempo.RPCURLForChain(0)
	if err != nil {
		return nil, "", fmt.Errorf("tempo client: %w", err)
	}
	return nil, rpcURL, nil
}

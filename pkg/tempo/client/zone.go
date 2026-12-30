package chargeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gowebpki/jcs"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/internal/bodydigest"
	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/internal/tempoproof"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

// zoneSubmissionMargin is the time the method allows for sending a Zone
// withdrawal before it waits for settlement.
const zoneSubmissionMargin = 15 * time.Second

// zoneReceiptTimeout bounds the wait for a Zone withdrawal's receipt,
// including after its send response fails.
const zoneReceiptTimeout = 15 * time.Second

// zoneSenderTagReadTimeout bounds the outbox reads that derive a Zone
// withdrawal's candidate sender tags when the Zone RPC hid its tag.
const zoneSenderTagReadTimeout = 10 * time.Second

// zoneReceiptPollInterval is the time between polls for a Zone receipt.
const zoneReceiptPollInterval = 500 * time.Millisecond

// zoneReceiptLookupTimeout bounds the one receipt lookup after the Zone
// answers a send with an error.
const zoneReceiptLookupTimeout = 5 * time.Second

// zoneWithdrawalGas is the gas limit of a Zone withdrawal transaction, as
// viem's Actions.zone.requestWithdrawal.
const zoneWithdrawalGas = 10_000_000

// approveSelector is the TIP-20 approve(address,uint256) selector.
const approveSelector = "095ea7b3"

// ZoneSettlementPendingError reports a Zone withdrawal that paid a challenge
// but did not settle on Tempo before the method stopped waiting. The
// withdrawal cannot be undone and may still settle: pass Challenge to the same
// Method's CreateCredential to resume waiting without withdrawing again, or
// find the settlement by SenderTag (or one of SenderTags) on the Zone's portal. A new challenge with
// the same terms from the same origin resumes it too; the method never pays
// those terms again while the withdrawal is outstanding.
//
// It is also returned without any network call for a
// challenge whose terms an outstanding withdrawal already pays when the
// challenge came from another origin, or one the caller did not verify, and
// for a fresh challenge whose matching withdrawal is past its redemption
// window, or whose credential was returned after its challenge expired: the
// method fails closed rather than withdraw again, even after that window
// ends, since expiry does not prove the withdrawal failed. SenderTag,
// SenderTags and TransactionHash are omitted for another or unverified
// origin. Retry the original Challenge to reconcile its receipt and
// settlement without another withdrawal. After manually reconciling
// settlement and redemption, use Method.ResetZoneWithdrawal to permit a new
// payment with the same terms.
type ZoneSettlementPendingError struct {
	// Challenge is the challenge the withdrawal pays.
	Challenge *mpp.Challenge
	// ChallengeID is the ID of the challenge the withdrawal pays.
	ChallengeID string
	// TransactionHash identifies the withdrawal for manual reconciliation and reset.
	// It is omitted when refusing a replacement from another or unverified origin.
	TransactionHash string
	// SenderTag identifies the withdrawal in the portal's
	// WithdrawalProcessed event. It is empty when a Zone RPC hid it and more
	// than one candidate remains: see SenderTags.
	SenderTag string
	// SenderTags are the sender tags the withdrawal may carry: its tag alone
	// when known, else every candidate derived from the Zone outbox.
	SenderTags []string
	// ZoneID is the Zone the withdrawal left.
	ZoneID uint32
	// Err is the error that ended the wait.
	Err error
}

// newZoneSettlementPendingError returns the ZoneSettlementPendingError for a
// withdrawal paying challenge that may carry any of senderTags.
func newZoneSettlementPendingError(challenge *mpp.Challenge, zoneID uint32, senderTags []common.Hash, err error) *ZoneSettlementPendingError {
	pending := &ZoneSettlementPendingError{
		Challenge:   challenge,
		ChallengeID: challenge.ID,
		ZoneID:      zoneID,
		Err:         err,
	}
	for _, tag := range senderTags {
		pending.SenderTags = append(pending.SenderTags, tag.Hex())
	}
	if len(pending.SenderTags) == 1 {
		pending.SenderTag = pending.SenderTags[0]
	}
	return pending
}

// Error implements error.
func (e *ZoneSettlementPendingError) Error() string {
	withdrawal := "withdrawal"
	tags := e.SenderTags
	if len(tags) == 0 && e.SenderTag != "" {
		tags = []string{e.SenderTag}
	}
	switch {
	case len(tags) == 1:
		withdrawal += " " + tags[0]
	case len(tags) > 1:
		withdrawal += " with sender tag " + strings.Join(tags, " or ")
	}
	return fmt.Sprintf("tempo client: Zone %d %s for challenge %q has not settled on Tempo yet; retry the challenge to resume waiting instead of paying again",
		e.ZoneID, withdrawal, e.ChallengeID)
}

// Is makes the error match the settlement-pending sentinel the HTTP Transport
// and the MCP client retry on: they create the Credential again for the same
// challenge, which resumes waiting.
func (e *ZoneSettlementPendingError) Is(target error) bool {
	return target == paymentctx.ErrSettlementPending
}

// Unwrap returns the error that ended the wait.
func (e *ZoneSettlementPendingError) Unwrap() error {
	return e.Err
}

// ZoneWithdrawalUnknownError reports a Zone withdrawal for a challenge that
// may have been sent but whose receipt the method could not find. Passing
// Challenge to the same Method's CreateCredential looks for the transaction's
// receipt again without withdrawing twice: once it shows the withdrawal, the
// call resumes it and waits for settlement; once it shows a revert, the
// challenge may be paid again; while it is missing, the call returns this
// error again. Find the transaction by TransactionHash on the Zone before
// paying the challenge another way.
type ZoneWithdrawalUnknownError struct {
	// Challenge is the challenge the withdrawal would pay.
	Challenge *mpp.Challenge
	// TransactionHash is the hash of the signed withdrawal transaction.
	TransactionHash string
	// ZoneID is the Zone the withdrawal would leave.
	ZoneID uint32
	// Err is the send error, if any.
	Err error
}

// Error implements error.
func (e *ZoneWithdrawalUnknownError) Error() string {
	message := fmt.Sprintf("tempo client: Zone withdrawal outcome is unknown: transaction %s may have been sent; retrying this challenge does not withdraw again", e.TransactionHash)
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

// Is makes the error match the sentinel for funds that may have moved.
func (e *ZoneWithdrawalUnknownError) Is(target error) bool {
	return target == paymentctx.ErrFundsMoved
}

// Unwrap returns the send error.
func (e *ZoneWithdrawalUnknownError) Unwrap() error {
	return e.Err
}

// ZoneWithdrawalBouncedError reports a Zone withdrawal for a challenge that
// settled on Tempo but whose payout bounced: the portal's WithdrawalProcessed
// event reports callbackSuccess false, so the amount went back to the payer's
// Zone balance and the challenge is unpaid, while the withdrawal's fees are
// spent. The server would reject a credential naming it, so none is created.
// Paying the challenge again with the same Method withdraws again; callers
// choosing among several offers should not fall back to another one on this
// error, since each attempt spends another withdrawal's fees.
type ZoneWithdrawalBouncedError struct {
	// ChallengeID is the ID of the challenge the withdrawal paid.
	ChallengeID string
	// SenderTag identifies the withdrawal in the portal's
	// WithdrawalProcessed event.
	SenderTag string
	// ZoneID is the Zone the withdrawal left.
	ZoneID uint32
}

// Error implements error.
func (e *ZoneWithdrawalBouncedError) Error() string {
	return fmt.Sprintf("tempo client: Zone %d withdrawal %s for challenge %q bounced on Tempo: its amount was returned to the payer's Zone balance",
		e.ZoneID, e.SenderTag, e.ChallengeID)
}

// ErrZoneChallengeExpiresTooSoon reports a challenge that, once its Zone
// withdrawal is signed and ready to send, expires too soon for the withdrawal
// to settle on Tempo before it: the authorization, fee, gas price and nonce
// lookups took the time the check before them allowed. The method sends
// nothing, so the challenge may be paid another way.
var ErrZoneChallengeExpiresTooSoon = errors.New("tempo client: challenge expires too soon for a Zone withdrawal to settle")

// ErrZoneWithdrawalFeeTooHigh reports a Zone withdrawal fee above
// Zone.MaxWithdrawalFee: the method sends nothing, so the challenge may be
// paid another way.
var ErrZoneWithdrawalFeeTooHigh = errors.New("tempo client: Zone withdrawal fee too high")

// ErrZoneDeadlineTooSoon reports a request context whose deadline is too
// close for a Zone withdrawal to be sent and its receipt found: none is sent.
var ErrZoneDeadlineTooSoon = errors.New("tempo client: request deadline too soon to send a Zone withdrawal")

// zoneWithdrawal is a Zone withdrawal for a challenge. While it is being
// sent, done is open and calls for the same withdrawal key wait on it. Once
// done is closed, sent reports whether the transaction may have reached the
// Zone; if so, receipt holds what its receipt showed (its sender tag, or what
// derives it when the Zone RPC hid it), or err the error that left its
// outcome unknown. hash is the signed
// transaction's hash, kept so a retry can look for a receipt that was missing.
// settlementStart, guarded by Method.zoneMu, is the Tempo block the first
// settlement wait searched from, so a resumed wait searches from it too.
// settlementFrom is that first block, kept so a wait for other candidate
// sender tags searches again from it. candidates, guarded by Method.zoneMu,
// are the sender tags last derived from the Zone outbox when the receipt hid
// the tag.
//
// challenge is the challenge the withdrawal pays, bound to it by its memo;
// origin the origin that issued it ("" when unknown); terms what another
// challenge must ask for to be paid by this withdrawal ("" never matches).
//
// waiters counts the calls waiting on it for a credential right now: a
// withdrawal another call waits on is a payment in flight, which a new
// challenge with the same terms does not resume. redeemedLate reports that
// its credential was returned after its challenge expired: only a retry of
// that challenge gets the credential again while redeemable. Other challenges
// with the same terms fail closed, since the server may have redeemed or
// refused it; expiry does not resolve that ambiguity. settledTag is the
// sender tag of a settlement observed after its challenge expired.
// Method.zoneMu guards all three.
type zoneWithdrawal struct {
	challenge       *mpp.Challenge
	origin          string
	terms           string
	done            chan struct{}
	sent            bool
	hash            string
	receipt         sentZoneWithdrawal
	err             error
	settlementStart *uint64
	settlementFrom  *uint64
	candidates      []common.Hash
	waiters         int
	redeemedLate    bool
	settledTag      common.Hash
}

// sentZoneWithdrawal is what a sent Zone withdrawal's receipt showed:
// senderTags holds its sender tag when the receipt carried the outbox's
// WithdrawalRequested event, and is empty when a Zone RPC redacted it; then
// the transaction's blockNumber and sender derive the candidate tags
// (zone.SenderTagCandidates), as mppx's ZoneWithdrawal.
type sentZoneWithdrawal struct {
	senderTags  []common.Hash
	blockNumber uint64
	sender      common.Address
}

// ZoneWithdrawalTransactionHash returns a retained attempt's Zone transaction
// hash for trusted caller-local reconciliation. Use the original Challenge,
// including after a successful late Credential or an originless MCP payment.
// A replacement challenge with matching terms does not identify the attempt.
// The boolean is false if the attempt is absent or its send/lookup is in flight.
// Do not expose this administrative lookup to untrusted payment issuers.
func (m *Method) ZoneWithdrawalTransactionHash(challenge *mpp.Challenge) (string, bool) {
	if challenge == nil {
		return "", false
	}
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	withdrawal := m.zoneWithdrawals[zoneWithdrawalKey(challenge)]
	if withdrawal == nil || !finished(withdrawal) || withdrawal.hash == "" {
		return "", false
	}
	return withdrawal.hash, true
}

// ResetZoneWithdrawal forgets a retained withdrawal after the caller manually
// reconciles its transaction, settlement, and any redeemed Credential. Do not
// reset while its outcome remains unknown. Reset permits another payment
// with matching terms; resetting an unresolved or
// already paid withdrawal can pay twice. It performs no network verification.
//
// Pass the original Challenge and TransactionHash from the pending or unknown
// error, or use ZoneWithdrawalTransactionHash after a late success. The hash must match the retained attempt, and no credential creation
// or receipt lookup may still be running. A missing record is a no-op.
func (m *Method) ResetZoneWithdrawal(challenge *mpp.Challenge, transactionHash string) error {
	if challenge == nil || transactionHash == "" {
		return errors.New("tempo client: reset requires the original challenge and withdrawal transaction hash")
	}
	key := zoneWithdrawalKey(challenge)
	if key == "" {
		return errors.New("tempo client: invalid withdrawal challenge")
	}
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	withdrawal := m.zoneWithdrawals[key]
	if withdrawal == nil {
		return nil
	}
	if !finished(withdrawal) || withdrawal.waiters != 0 {
		return errors.New("tempo client: cannot reset a Zone withdrawal while a payment or lookup is in flight")
	}
	if withdrawal.hash != transactionHash {
		return errors.New("tempo client: withdrawal transaction hash does not match the retained attempt")
	}
	delete(m.zoneWithdrawals, key)
	return nil
}

// unknown reports whether a finished withdrawal's receipt was missing, so a
// retry may look for it again.
func (w *zoneWithdrawal) unknown() bool {
	var unknown *ZoneWithdrawalUnknownError
	return w.sent && w.hash != "" && errors.As(w.err, &unknown)
}

// resolveZone validates Config.Zone, rejecting options that would fail only
// after an irreversible withdrawal.
func resolveZone(config *Zone, signer *temposigner.Signer, accessKey bool) (*zoneConfig, error) {
	if config == nil {
		return nil, nil
	}
	if config.RPC == nil {
		return nil, fmt.Errorf("tempo client: Zone requires an RPC client")
	}
	if config.ChainID <= 0 {
		return nil, fmt.Errorf("tempo client: Zone requires its ChainID")
	}
	if config.SettlementTimeout < 0 {
		return nil, fmt.Errorf("tempo client: Zone.SettlementTimeout must not be negative")
	}
	if config.MaxWithdrawalFee != nil && config.MaxWithdrawalFee.Sign() < 0 {
		return nil, fmt.Errorf("tempo client: Zone.MaxWithdrawalFee must not be negative")
	}
	resolved := &zoneConfig{
		rpc:               config.RPC,
		chainID:           config.ChainID,
		id:                config.ZoneID,
		parentChainID:     config.ParentChainID,
		signer:            config.Signer,
		settlementTimeout: config.SettlementTimeout,
		nonceLock:         make(chan struct{}, 1),
	}
	if config.MaxWithdrawalFee != nil {
		resolved.maxWithdrawalFee = new(big.Int).Set(config.MaxWithdrawalFee)
	}
	if resolved.settlementTimeout == 0 {
		resolved.settlementTimeout = zone.DefaultSettlementTimeout
	}
	if resolved.signer == nil {
		if accessKey {
			return nil, fmt.Errorf("tempo client: Zone requires a Signer with AccessKey")
		}
		resolved.signer = signer
	}
	// Only chain IDs that follow a known Zone scheme name their Zone.
	parentChainID, known := zone.ParentChainIDFromChainID(config.ChainID)
	if known {
		derived, err := zone.IDFromChainID(config.ChainID)
		if err != nil {
			return nil, fmt.Errorf("tempo client: %w", err)
		}
		if resolved.id == 0 {
			resolved.id = derived
		} else if resolved.id != derived {
			return nil, fmt.Errorf("tempo client: Zone.ZoneID %d does not match Zone %d of chain %d", resolved.id, derived, config.ChainID)
		}
		if resolved.parentChainID == 0 {
			resolved.parentChainID = parentChainID
		} else if resolved.parentChainID != parentChainID {
			return nil, fmt.Errorf("tempo client: Zone.ParentChainID %d does not match parent chain %d of Zone chain %d", resolved.parentChainID, parentChainID, config.ChainID)
		}
	}
	if resolved.id == 0 {
		return nil, fmt.Errorf("tempo client: cannot derive a Zone ID from chain ID %d; set Zone.ZoneID", config.ChainID)
	}
	if !zone.IsID(resolved.id) {
		return nil, fmt.Errorf("tempo client: invalid Zone ID %d", resolved.id)
	}
	if resolved.parentChainID == 0 {
		return nil, fmt.Errorf("tempo client: cannot derive the parent chain of Zone chain %d; set Zone.ParentChainID", config.ChainID)
	}
	return resolved, nil
}

// paysFromZone is paysFromZoneFrom asked before the call's origin is known,
// as AddsFee asks it.
func (m *Method) paysFromZone(challenge *mpp.Challenge, request tempo.ChargeRequest, chainID int64) (bool, error) {
	return m.paysFromZoneFrom(challenge, request, chainID, "", false)
}

// paysFromZoneFrom reports whether to pay a nonzero charge from the configured
// Zone: the challenge is on the Zone's parent chain, allows push payments,
// accepts the Zone and has no splits; Config.CredentialType asks for no other
// mode; and a new withdrawal can settle before the challenge expires, since an
// expired challenge would invite another payment. A challenge whose terms an
// outstanding withdrawal pays always resumes it, or fails with the error
// resumable returns for it, and so does one a withdrawal for other terms
// holds back for a call from origin, the call's verified origin ("" when
// none), as claimZoneWithdrawal sees it; originKnown is false when the call's
// origin is not known yet (see findZoneWithdrawal). With nothing outstanding,
// an expired challenge fails with mpp.ErrPaymentExpired before anything is
// paid: its server refuses any credential for it, so a payment on Tempo would
// be lost.
func (m *Method) paysFromZoneFrom(challenge *mpp.Challenge, request tempo.ChargeRequest, chainID int64, origin string, originKnown bool) (bool, error) {
	if m.zone == nil || request.IsZeroAmount() || m.zone.parentChainID != chainID {
		return false, nil
	}
	if m.credentialType != "" && m.credentialType != tempo.CredentialTypeHash {
		return false, nil
	}
	// A Zone payment is a push payment, which a challenge with a server memo
	// never takes.
	if request.MethodDetails.Memo != "" ||
		!request.Allows(tempo.CredentialTypeZone) ||
		!tempo.ZoneAccepted(request.MethodDetails.Zones, m.zone.id) ||
		len(request.MethodDetails.Splits) > 0 {
		return false, nil
	}
	var withdrawal *zoneWithdrawal
	var err error
	if originKnown {
		withdrawal, err = m.findZoneWithdrawalFrom(challenge, origin)
	} else {
		_, withdrawal, err = m.findZoneWithdrawal(challenge)
	}
	if withdrawal != nil || err != nil {
		return true, nil
	}
	if m.expired(challenge.Expires) {
		return false, mpp.ErrPaymentExpired(challenge.Expires)
	}
	return m.settlesBeforeExpiry(challenge.Expires), nil
}

// AddsFee implements paymentctx.FeeAdder: a new payment of challenge from
// the configured Zone debits the Zone's withdrawal fee on top of the amount,
// so the client's spending options (client.WithMaxPayment,
// client.WithAuthorize) approve the total once the fee is read, just before
// the withdrawal is sent, as PaymentPolicy does. It makes no network call: a
// challenge that names no chain may pay from the Zone, as the RPC decides.
func (m *Method) AddsFee(_ paymentctx.Marker, challenge *mpp.Challenge) bool {
	if m.zone == nil || challenge == nil || challenge.Method != tempo.MethodName || challenge.Intent != tempo.IntentCharge {
		return false
	}
	request, err := tempo.ParseChargeRequest(challenge.Request)
	if err != nil {
		return false
	}
	chainID, err := m.expectedChainID(request)
	if err != nil {
		return false
	}
	if chainID == 0 {
		chainID = m.zone.parentChainID
	}
	fromZone, err := m.paysFromZone(challenge, request, chainID)
	return err == nil && fromZone
}

// settlesBeforeExpiry reports whether a Zone withdrawal can be sent and
// waited on for the whole settlement timeout before expires.
func (m *Method) settlesBeforeExpiry(expires string) bool {
	if expires == "" {
		return true
	}
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return false
	}
	return expiry.Sub(m.clock()) > m.zone.settlementTimeout+zoneSubmissionMargin
}

// settlementTimeout returns how long to wait for settlement: the configured
// timeout, cut short at expires. After expires it is zero, a single look:
// only a settlement from before then can still be redeemed.
func (m *Method) settlementTimeout(expires string) time.Duration {
	timeout := m.zone.settlementTimeout
	if expires == "" {
		return timeout
	}
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return 0
	}
	return max(0, min(timeout, expiry.Sub(m.clock())))
}

// zoneWithdrawalKey keys a Zone withdrawal by its challenge's echo: the ID
// and every field its HMAC binds, so a challenge from another realm or
// request with the same ID never matches, while fields outside the binding,
// such as the description, cannot make the same challenge miss its pending
// withdrawal and pay again.
func zoneWithdrawalKey(challenge *mpp.Challenge) string {
	encoded, err := json.Marshal(challenge.ToEcho())
	if err != nil {
		return ""
	}
	return string(encoded)
}

// zoneWithdrawalTerms keys what challenge asks a Zone withdrawal to pay: its
// realm, method, intent, request, digest and route metadata (its opaque
// metadata without challengemeta.ReservedKeys: the issuance nonces and the
// expiry grace marker), everything a server compares when it accepts another
// challenge's credential, but not its ID or expiry, as mppx's zone terms. It is "" when they can't be encoded, which matches no
// other challenge.
func zoneWithdrawalTerms(challenge *mpp.Challenge, zoneID uint32) string {
	var meta map[string]string
	if challenge.Opaque != nil {
		meta = make(map[string]string, len(challenge.Opaque))
		for key, value := range challenge.Opaque {
			if !challengemeta.IsReserved(key) {
				meta[key] = value
			}
		}
	}
	encoded, err := json.Marshal(map[string]any{
		"digest":  bodydigest.Normalize(challenge.Digest),
		"intent":  challenge.Intent,
		"meta":    meta,
		"method":  challenge.Method,
		"realm":   challenge.Realm,
		"request": challenge.Request,
		"zoneId":  zoneID,
	})
	if err != nil {
		return ""
	}
	canonical, err := jcs.Transform(encoded)
	if err != nil {
		return ""
	}
	return string(canonical)
}

// pendingZoneWithdrawal returns the withdrawal stored under key, if any.
func (m *Method) pendingZoneWithdrawal(key string) *zoneWithdrawal {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	return m.zoneWithdrawals[key]
}

// findZoneWithdrawal returns the outstanding withdrawal that pays challenge,
// and its key: its own, or, for a new challenge with the same terms, one an
// earlier challenge started and no call is still waiting on. A withdrawal
// stays outstanding until it produces a credential before its challenge
// expires: it may have settled, so paying its terms again could pay twice.
// Expiry cannot establish that a withdrawal failed: one past its redemption
// window, or whose credential was returned after its challenge expired, no
// longer pays other challenges but keeps blocking them (resumable builds the
// error) until Method.ResetZoneWithdrawal forgets it. A resumable match is
// preferred over a blocking one. With no match, a withdrawal for other terms
// to the same recipient fails the challenge (see
// otherTermsZoneWithdrawalLocked). It is asked before the caller's origin is
// known, so such a withdrawal fails the challenge only when it would for a
// call from any origin; findZoneWithdrawalFrom also knows the origin.
func (m *Method) findZoneWithdrawal(challenge *mpp.Challenge) (string, *zoneWithdrawal, error) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	return m.findZoneWithdrawalLocked(challenge, zoneWithdrawalKey(challenge), zoneWithdrawalTerms(challenge, m.zone.id), "", false)
}

// findZoneWithdrawalFrom is findZoneWithdrawal for a call made for challenge
// from origin ("" when not verified), as claimZoneWithdrawal will look.
func (m *Method) findZoneWithdrawalFrom(challenge *mpp.Challenge, origin string) (*zoneWithdrawal, error) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	_, withdrawal, err := m.findZoneWithdrawalLocked(challenge, zoneWithdrawalKey(challenge), zoneWithdrawalTerms(challenge, m.zone.id), origin, true)
	return withdrawal, err
}

// findZoneWithdrawalLocked is findZoneWithdrawal for a call made for
// challenge from origin, with Method.zoneMu held. originKnown is false when
// the call's origin is not known yet.
func (m *Method) findZoneWithdrawalLocked(challenge *mpp.Challenge, key, terms, origin string, originKnown bool) (string, *zoneWithdrawal, error) {
	if withdrawal := m.zoneWithdrawals[key]; withdrawal != nil {
		return key, withdrawal, nil
	}
	if terms == "" {
		return "", nil, m.otherTermsZoneWithdrawalLocked(challenge, terms, origin, originKnown)
	}
	var blocked *zoneWithdrawal
	var blockedKey string
	for other, withdrawal := range m.zoneWithdrawals {
		if withdrawal.terms != terms {
			continue
		}
		if withdrawal.redeemedLate || !m.redeemable(withdrawal.challenge.Expires) {
			// Keep scanning for a resumable withdrawal before failing closed.
			// resumable builds the error, so the caller's origin decides what
			// it reveals about the withdrawal.
			if blocked == nil || other < blockedKey {
				blocked, blockedKey = withdrawal, other
			}
			continue
		}
		// A call still waiting on it is another payment in flight.
		if withdrawal.waiters > 0 {
			continue
		}
		return other, withdrawal, nil
	}
	if blocked != nil {
		return blockedKey, blocked, nil
	}
	return "", nil, m.otherTermsZoneWithdrawalLocked(challenge, terms, origin, originKnown)
}

// otherTermsZoneWithdrawalLocked fails a call made for challenge, whose terms
// are terms, from origin while a withdrawal for other terms to the same
// recipient may have paid it: a retry whose challenge changed terms (amount,
// metadata, digest) is still the same payment, so withdrawing for it could
// pay the recipient twice, as mpp-rs does. One that another call still waits
// on before its redemption window ends is another payment in flight, and one
// issued by another known origin is another payment. One never sent moved
// nothing, and one whose credential was returned after its challenge expired
// was already reported. Otherwise it blocks until it produces a credential
// or Method.ResetZoneWithdrawal forgets it. Only the origin that issued it
// sees its transaction hash and sender tags. When originKnown is false, the
// call's origin is not known yet, so only a withdrawal with no origin, which
// fails a call from any origin, counts. Method.zoneMu must be held.
func (m *Method) otherTermsZoneWithdrawalLocked(challenge *mpp.Challenge, terms, origin string, originKnown bool) error {
	recipient := zoneRecipient(challenge)
	if recipient == "" {
		return nil
	}
	var blocked *zoneWithdrawal
	var blockedKey string
	for key, withdrawal := range m.zoneWithdrawals {
		if terms != "" && withdrawal.terms == terms {
			continue
		}
		if zoneRecipient(withdrawal.challenge) != recipient {
			continue
		}
		if !originKnown && withdrawal.origin != "" {
			continue
		}
		if origin != "" && withdrawal.origin != "" && origin != withdrawal.origin {
			continue
		}
		if withdrawal.redeemedLate || (!withdrawal.sent && withdrawal.hash == "" && finished(withdrawal)) {
			continue
		}
		if withdrawal.waiters > 0 && m.redeemable(withdrawal.challenge.Expires) {
			continue
		}
		if blocked == nil || key < blockedKey {
			blocked, blockedKey = withdrawal, key
		}
	}
	if blocked == nil {
		return nil
	}
	if origin != "" && origin == blocked.origin {
		return m.blockedZoneWithdrawalError(blocked)
	}
	return &ZoneSettlementPendingError{
		Challenge:   blocked.challenge,
		ChallengeID: blocked.challenge.ID,
		ZoneID:      m.zone.id,
	}
}

// zoneRecipient returns the address challenge's request pays, in one
// spelling for every form tempo.ParseChargeRequest accepts, or "" when it
// names none.
func zoneRecipient(challenge *mpp.Challenge) string {
	if challenge == nil {
		return ""
	}
	recipient, _ := challenge.Request["recipient"].(string)
	if !common.IsHexAddress(recipient) {
		return ""
	}
	return common.HexToAddress(recipient).Hex()
}

// resumable refuses to resume withdrawal for a call made for a challenge from
// origin. A withdrawal started for an earlier challenge (foreign) pays only
// that challenge, so its credential goes only back to the origin that issued
// it, which the caller must have verified; its own challenge is refused only
// from a known origin other than the one that issued it. A foreign withdrawal
// past its redemption window, or whose credential was returned after its
// challenge expired, blocks the call, even from its own origin. Past its
// redemption window, only the original challenge can reconcile an already
// sent withdrawal; it cannot send a new payment or return an expired
// credential, and once a settlement was observed it fails without a network
// call. Only a foreign withdrawal's verified origin sees its transaction hash
// and sender tags in the error. Method.zoneMu must be held.
func (m *Method) resumable(withdrawal *zoneWithdrawal, foreign bool, origin string) error {
	refused := origin != "" && withdrawal.origin != "" && origin != withdrawal.origin
	if foreign {
		refused = origin == "" || origin != withdrawal.origin
	}
	expired := !m.redeemable(withdrawal.challenge.Expires)
	settled := withdrawal.settledTag != (common.Hash{})
	switch {
	case refused:
	case foreign && (expired || withdrawal.redeemedLate):
		return m.blockedZoneWithdrawalError(withdrawal)
	case expired && settled:
		return zoneSettledExpiredError(withdrawal.settledTag, withdrawal.challenge.Expires)
	case expired && !withdrawal.sent && withdrawal.hash == "":
	default:
		return nil
	}
	return &ZoneSettlementPendingError{
		Challenge:   withdrawal.challenge,
		ChallengeID: withdrawal.challenge.ID,
		ZoneID:      m.zone.id,
	}
}

// blockedZoneWithdrawalError is the error a withdrawal that can no longer pay
// other challenges fails a new challenge for its terms with, from the origin
// that issued it: *ZoneWithdrawalUnknownError while its receipt is missing,
// else *ZoneSettlementPendingError naming its sender tags and, once its send
// or lookup finished, its transaction hash. Method.zoneMu must be held.
func (m *Method) blockedZoneWithdrawalError(withdrawal *zoneWithdrawal) error {
	settled := withdrawal.settledTag != (common.Hash{})
	if !settled && withdrawal.hash != "" && len(withdrawal.receipt.senderTags) == 0 && withdrawal.receipt.blockNumber == 0 {
		return &ZoneWithdrawalUnknownError{Challenge: withdrawal.challenge, TransactionHash: withdrawal.hash, ZoneID: m.zone.id, Err: withdrawal.err}
	}
	senderTags := withdrawal.receipt.senderTags
	if len(senderTags) == 0 {
		senderTags = withdrawal.candidates
	}
	if settled {
		senderTags = []common.Hash{withdrawal.settledTag}
	}
	pending := newZoneSettlementPendingError(withdrawal.challenge, m.zone.id, senderTags, nil)
	if finished(withdrawal) {
		pending.TransactionHash = withdrawal.hash
	}
	return pending
}

// zoneSettledExpiredError reports a withdrawal that settled with senderTag
// after its challenge, expiring at expires, could no longer be redeemed. It
// stays retained: paying its terms again would pay twice.
func zoneSettledExpiredError(senderTag common.Hash, expires string) error {
	return paymentctx.FundsMoved(fmt.Errorf("tempo client: Zone withdrawal %s settled, but its credential can no longer be redeemed; reconcile it before resetting it with ResetZoneWithdrawal: %w", senderTag.Hex(), mpp.ErrPaymentExpired(expires)))
}

// redeemable reports whether a credential for a challenge expiring at expires
// may still be redeemed: until zone.RedemptionGrace, the longest grace a
// server allows, after it expires.
func (m *Method) redeemable(expires string) bool {
	if expires == "" {
		return true
	}
	expiry, err := mpp.ParseExpires(expires)
	return err != nil || m.clock().Before(expiry.Add(zone.RedemptionGrace))
}

// expired reports whether a challenge expiring at expires has expired.
func (m *Method) expired(expires string) bool {
	if expires == "" {
		return false
	}
	expiry, err := mpp.ParseExpires(expires)
	return err == nil && !m.clock().Before(expiry)
}

// claimZoneWithdrawal returns the outstanding withdrawal that pays challenge,
// its own or one with the same terms (see findZoneWithdrawal), or claims a
// new one for challenge: under one lock, it either finds the withdrawal or
// records a new one being sent, so concurrent calls for challenges with one
// withdrawal key or the same terms never both send. A withdrawal that
// resumable refuses fails the call before any network call. A call that
// finds a withdrawal being sent waits for its send; if that sent nothing,
// the call looks again and may claim a new one. A new withdrawal is claimed
// only when it can settle before challenge expires. A call that finds a sent
// withdrawal whose receipt was missing claims it to look for the receipt
// again: the claimed withdrawal then carries the earlier one's hash, and
// concurrent calls wait on that one lookup. claimed reports that the caller
// must send the withdrawal, or look up its receipt when it has a hash, and
// then call finishZoneWithdrawal with key.
func (m *Method) claimZoneWithdrawal(ctx context.Context, challenge *mpp.Challenge, origin string) (withdrawal *zoneWithdrawal, key string, claimed bool, err error) {
	own := zoneWithdrawalKey(challenge)
	terms := zoneWithdrawalTerms(challenge, m.zone.id)
	for {
		m.zoneMu.Lock()
		key, withdrawal, err = m.findZoneWithdrawalLocked(challenge, own, terms, origin, true)
		if err != nil {
			m.zoneMu.Unlock()
			return nil, "", false, err
		}
		if withdrawal != nil {
			if err := m.resumable(withdrawal, key != own, origin); err != nil {
				m.zoneMu.Unlock()
				return nil, "", false, err
			}
		}
		if withdrawal != nil && finished(withdrawal) && withdrawal.unknown() {
			withdrawal = &zoneWithdrawal{
				challenge:       withdrawal.challenge,
				origin:          withdrawal.origin,
				terms:           withdrawal.terms,
				done:            make(chan struct{}),
				hash:            withdrawal.hash,
				err:             withdrawal.err,
				settlementStart: withdrawal.settlementStart,
				settlementFrom:  withdrawal.settlementFrom,
				redeemedLate:    withdrawal.redeemedLate,
				waiters:         1,
			}
			m.zoneWithdrawals[key] = withdrawal
			m.zoneMu.Unlock()
			return withdrawal, key, true, nil
		}
		if withdrawal == nil {
			// With nothing outstanding, an expired challenge can't be paid:
			// its server refuses any credential for it.
			if m.expired(challenge.Expires) {
				m.zoneMu.Unlock()
				return nil, "", false, mpp.ErrPaymentExpired(challenge.Expires)
			}
			if !m.settlesBeforeExpiry(challenge.Expires) {
				m.zoneMu.Unlock()
				return nil, "", false, fmt.Errorf("%w: challenge %q expires at %s, and a withdrawal needs more than %s",
					ErrZoneChallengeExpiresTooSoon, challenge.ID, challenge.Expires, m.zone.settlementTimeout+zoneSubmissionMargin)
			}
			// Stored before it is sent, so concurrent and later calls for
			// the challenge or its terms share it.
			withdrawal = &zoneWithdrawal{challenge: challenge, origin: origin, terms: terms, done: make(chan struct{}), waiters: 1}
			if m.zoneWithdrawals == nil {
				m.zoneWithdrawals = map[string]*zoneWithdrawal{}
			}
			m.zoneWithdrawals[own] = withdrawal
			m.zoneMu.Unlock()
			return withdrawal, own, true, nil
		}
		// Counted from the find, before the wait, so a concurrent call for
		// another challenge with the same terms sees this one waiting.
		withdrawal.waiters++
		m.zoneMu.Unlock()
		select {
		case <-withdrawal.done:
		case <-ctx.Done():
			m.releaseZoneWithdrawal(withdrawal)
			return nil, "", false, ctx.Err()
		}
		if withdrawal.sent {
			return withdrawal, key, false, nil
		}
		m.releaseZoneWithdrawal(withdrawal)
	}
}

// releaseZoneWithdrawal ends a call's wait on withdrawal, which
// claimZoneWithdrawal counted in its waiters.
func (m *Method) releaseZoneWithdrawal(withdrawal *zoneWithdrawal) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	withdrawal.waiters--
}

// finished reports whether withdrawal's send or lookup has finished.
func finished(withdrawal *zoneWithdrawal) bool {
	select {
	case <-withdrawal.done:
		return true
	default:
		return false
	}
}

// finishZoneWithdrawal records the outcome of sending a claimed withdrawal
// and wakes the calls waiting on it. A withdrawal that sent nothing is
// forgotten, so the challenge may be paid again.
func (m *Method) finishZoneWithdrawal(key string, withdrawal *zoneWithdrawal) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if !withdrawal.sent && m.zoneWithdrawals[key] == withdrawal {
		delete(m.zoneWithdrawals, key)
	}
	close(withdrawal.done)
}

// markZoneWithdrawalRedeemedLate records that a withdrawal's credential,
// naming senderTag, was returned after its challenge expired.
func (m *Method) markZoneWithdrawalRedeemedLate(key string, withdrawal *zoneWithdrawal, senderTag common.Hash) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if m.zoneWithdrawals[key] == withdrawal {
		withdrawal.redeemedLate = true
		withdrawal.settledTag = senderTag
	}
}

// recordZoneWithdrawalSettled records that a withdrawal settled, naming
// senderTag, after its challenge could no longer be redeemed.
func (m *Method) recordZoneWithdrawalSettled(key string, withdrawal *zoneWithdrawal, senderTag common.Hash) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if m.zoneWithdrawals[key] == withdrawal {
		withdrawal.settledTag = senderTag
	}
}

// zoneOrigin returns origin when it is an HTTP(S) origin, and "" otherwise.
// Every other scheme has an opaque origin, which can't tell two servers
// apart, so it never counts as a verified origin for resuming a withdrawal.
func zoneOrigin(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return tempoproof.Origin(u)
	}
	return ""
}

// forgetZoneWithdrawal drops a settled withdrawal.
func (m *Method) forgetZoneWithdrawal(key string, withdrawal *zoneWithdrawal) {
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if m.zoneWithdrawals[key] == withdrawal {
		delete(m.zoneWithdrawals, key)
	}
}

// createZoneCredential pays a challenge from the Zone balance: it requests a
// withdrawal to the recipient with the challenge-bound memo, or resumes the
// one already sent for the challenge, waits for it to settle on Tempo, and
// returns a zone credential naming it by sender tag and the Tempo
// transaction that settled it. Calls for challenges with one withdrawal key
// share one withdrawal, so they never send two for one challenge, and a
// challenge with the same terms as an outstanding withdrawal resumes it
// (see claimZoneWithdrawal): the credential then pays the challenge that
// withdrawal was sent for.
//
// authorize runs only before a new withdrawal is sent, while this call holds
// the challenge's claim, with the amount plus the withdrawal fee; its error
// refuses the payment and sends nothing.
func (m *Method) createZoneCredential(ctx context.Context, rpc tempo.RPCClient, challenge *mpp.Challenge, request tempo.ChargeRequest, authorize func(context.Context, *big.Int) error) (*mpp.Credential, error) {
	// Refuse a credential too large to send before withdrawing: the
	// settlement hash and sender tag are 32 bytes each.
	placeholder := "0x" + strings.Repeat("0", 64)
	if _, err := mpp.FormatCredential(zoneCredential(challenge, placeholder, placeholder, m.zone.id)); err != nil {
		return nil, err
	}
	expected, err := m.zoneWithdrawalRequest(challenge, request)
	if err != nil {
		return nil, err
	}
	pending, key, claimed, err := m.claimZoneWithdrawal(ctx, challenge, zoneOrigin(paymentctx.Origin(ctx)))
	if err != nil {
		return nil, err
	}
	defer m.releaseZoneWithdrawal(pending)
	// The withdrawal pays the challenge it was sent for: this one, or an
	// earlier one with the same terms, whose memo names that challenge.
	paid := pending.challenge
	if paid != challenge {
		expected.memo = common.HexToHash(tempo.EncodeAttribution(paid.Realm, m.clientID, paid.ID))
	}
	if claimed {
		finished := false
		// Whether a withdrawal may have been sent by the time a panic
		// unwinds: one resumed already was, while one the policy or the
		// start-block lookup refused was not, and its challenge stays payable.
		sending := pending.hash != ""
		defer func() {
			if !finished {
				m.zoneMu.Lock()
				pending.sent, pending.err = sending, errZoneWithdrawalPanicked
				if pending.hash != "" {
					pending.err = &ZoneWithdrawalUnknownError{Challenge: pending.challenge, TransactionHash: pending.hash, ZoneID: m.zone.id, Err: errZoneWithdrawalPanicked}
				}
				m.zoneMu.Unlock()
				m.finishZoneWithdrawal(key, pending)
			}
		}()
		var (
			receipt sentZoneWithdrawal
			hash    string
			sent    bool
			sendErr error
		)
		if pending.hash != "" {
			// An earlier call sent this withdrawal but found no receipt:
			// look for it again instead of sending another.
			receipt, hash, sent, sendErr = m.resumeZoneWithdrawal(ctx, paid, expected, pending.hash, pending.err)
		} else {
			// Settlement is searched for from the Tempo head before the
			// send, so a retry long after it still finds the settlement.
			var start uint64
			if start, sendErr = zone.SettlementStartBlock(ctx, rpc); sendErr == nil {
				m.zoneMu.Lock()
				pending.settlementStart, pending.settlementFrom = &start, &start
				m.zoneMu.Unlock()
				// Nothing is sent before the hash is recorded, so a panic up
				// to then leaves the challenge payable.
				beforeSend := func(hash string) {
					m.zoneMu.Lock()
					pending.hash = hash
					m.zoneMu.Unlock()
					sending = true
				}
				receipt, hash, sent, sendErr = m.requestZoneWithdrawal(ctx, paid, expected, authorize, beforeSend)
			}
		}
		// Only a failure before the transaction was sent, or a revert, is
		// safe to retry. After that, the withdrawal may have gone through,
		// so retries of this challenge do not send it again.
		m.zoneMu.Lock()
		pending.sent, pending.hash, pending.receipt, pending.err = sent || sendErr == nil, hash, receipt, sendErr
		m.zoneMu.Unlock()
		finished = true
		m.finishZoneWithdrawal(key, pending)
		if sendErr != nil {
			return nil, sendErr
		}
	}
	if pending.err != nil {
		return nil, pending.err
	}
	// The withdrawal was sent and did not revert: a failure from here on moved
	// funds, unless the payout bounced.
	senderTags, err := m.zoneSenderTags(ctx, paid, expected, pending)
	if err != nil {
		return nil, paymentctx.FundsMoved(err)
	}

	recipient := expected.to
	start, err := m.zoneSettlementStart(ctx, rpc, pending)
	if err == nil {
		var settlement zone.Settlement
		settlement, err = zone.WaitForSettledWithdrawal(ctx, rpc, zone.PortalAddress(m.zone.id), senderTags, &recipient, start, m.settlementTimeout(paid.Expires), func(next uint64) {
			m.zoneMu.Lock()
			defer m.zoneMu.Unlock()
			if pending.settlementStart == nil || next > *pending.settlementStart {
				pending.settlementStart = &next
			}
		})
		if err == nil && settlement.Bounced {
			// The payout bounced back to the payer's Zone balance and paid
			// nothing, so the server would reject its credential: fail
			// without one, and forget the withdrawal so paying the challenge
			// again withdraws again.
			m.forgetZoneWithdrawal(key, pending)
			return nil, &ZoneWithdrawalBouncedError{
				ChallengeID: paid.ID,
				SenderTag:   settlement.SenderTag.Hex(),
				ZoneID:      m.zone.id,
			}
		}
		if err == nil {
			if !m.redeemable(paid.Expires) {
				// Its funds moved, so the withdrawal keeps blocking its
				// terms until ResetZoneWithdrawal: a new payment would pay
				// twice.
				m.recordZoneWithdrawalSettled(key, pending, settlement.SenderTag)
				return nil, zoneSettledExpiredError(settlement.SenderTag, paid.Expires)
			}
			credential := zoneCredential(paid, common.HexToHash(settlement.Hash).Hex(), settlement.SenderTag.Hex(), m.zone.id)
			if _, err := mpp.FormatCredential(credential); err != nil {
				return nil, paymentctx.FundsMoved(err)
			}
			// The credential pays once: a later challenge with the same
			// terms is a new payment. One made after its challenge expired
			// is accepted only by a server that grants a grace period
			// (CredentialGrace), so the withdrawal stays for a retry of
			// its own challenge, which would otherwise pay again, and a
			// later challenge for its terms fails closed even after its
			// redemption window ends. Expiry cannot undo a settled payment.
			if m.expired(paid.Expires) {
				m.markZoneWithdrawalRedeemedLate(key, pending, settlement.SenderTag)
			} else {
				m.forgetZoneWithdrawal(key, pending)
			}
			return credential, nil
		}
	}
	m.zoneMu.Lock()
	hash := pending.hash
	m.zoneMu.Unlock()
	settlementPending := newZoneSettlementPendingError(paid, m.zone.id, senderTags, err)
	settlementPending.TransactionHash = hash
	return nil, settlementPending
}

// zoneSenderTags returns the sender tags a sent withdrawal may carry: its tag
// when its receipt showed it, else the candidates derived from the Zone
// outbox (zone.SenderTagCandidates). The candidates are derived on every
// attempt, as mppx does, after the receipt is looked up again once, so a
// receipt that now carries the WithdrawalRequested event gives the tag
// itself. The reads are bounded by zoneSenderTagReadTimeout. When they fail,
// the candidates an earlier attempt derived are used; with none, the call
// fails and the withdrawal stays pending for the challenge, so a retry does
// not withdraw again. When the candidates change, the settlement search
// starts again from its first block, since earlier ranges were searched for
// other tags.
func (m *Method) zoneSenderTags(ctx context.Context, challenge *mpp.Challenge, expected zoneWithdrawalRequest, pending *zoneWithdrawal) ([]common.Hash, error) {
	m.zoneMu.Lock()
	receipt, hash, previous := pending.receipt, pending.hash, pending.candidates
	m.zoneMu.Unlock()
	if len(receipt.senderTags) > 0 {
		return receipt.senderTags, nil
	}
	// Only a successful receipt counts: one still missing or not matching
	// the signed withdrawal leaves what the first receipt showed.
	if fresh, err := lookupZoneTransaction(ctx, m.zone.rpc, "eth_getTransactionReceipt", hash); err == nil && fresh != nil {
		if outcome, _, _, err := m.zoneWithdrawalOutcome(challenge, expected, fresh, hash); err == nil {
			receipt = outcome
			m.zoneMu.Lock()
			pending.receipt = outcome
			m.zoneMu.Unlock()
			if len(outcome.senderTags) > 0 {
				return outcome.senderTags, nil
			}
		}
	}
	timeout := m.zoneSenderTagReadTimeout
	if timeout == 0 {
		timeout = zoneSenderTagReadTimeout
	}
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tags, err := zone.SenderTagCandidates(readCtx, m.zone.rpc, receipt.blockNumber, receipt.sender, common.HexToHash(hash))
	if err != nil {
		if len(previous) > 0 {
			return previous, nil
		}
		if errors.Is(err, zone.ErrSenderTagsUnresolved) {
			// Reading again gives the same nonces, so retrying does not
			// help; the withdrawal still stays pending so it is never paid
			// twice.
			return nil, fmt.Errorf("tempo client: Zone withdrawal transaction %s was sent, but the Zone outbox does not identify its sender tag; find its settlement by transaction hash before paying the challenge again: %w", hash, err)
		}
		return nil, fmt.Errorf("tempo client: Zone withdrawal transaction %s was sent, but its sender tag could not be read from the Zone; retry the challenge to resume without withdrawing again: %w", hash, err)
	}
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if pending.candidates != nil && !slices.Equal(pending.candidates, tags) && pending.settlementFrom != nil {
		from := *pending.settlementFrom
		pending.settlementStart = &from
	}
	pending.candidates = tags
	return tags, nil
}

// zoneSettlementStart returns the next Tempo block the withdrawal's settlement
// search must inspect. Completed historical ranges are checkpointed, while the
// most recent range is rechecked on retry.
func (m *Method) zoneSettlementStart(ctx context.Context, rpc tempo.RPCClient, withdrawal *zoneWithdrawal) (uint64, error) {
	m.zoneMu.Lock()
	start := withdrawal.settlementStart
	m.zoneMu.Unlock()
	if start != nil {
		return *start, nil
	}
	block, err := zone.SettlementStartBlock(ctx, rpc)
	if err != nil {
		return 0, err
	}
	m.zoneMu.Lock()
	defer m.zoneMu.Unlock()
	if withdrawal.settlementStart == nil {
		withdrawal.settlementStart, withdrawal.settlementFrom = &block, &block
	}
	return *withdrawal.settlementStart, nil
}

var errZoneWithdrawalPanicked = errors.New("tempo client: Zone withdrawal panicked; its outcome is unknown")

// zoneCredential returns the zone credential paying challenge.
func zoneCredential(challenge *mpp.Challenge, hash, senderTag string, zoneID uint32) *mpp.Credential {
	return &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload: tempo.ChargeCredentialPayload{
			Type:      tempo.CredentialTypeZone,
			Hash:      hash,
			SenderTag: senderTag,
			ZoneID:    zoneID,
		}.Map(),
	}
}

// zoneWithdrawalRequest is the withdrawal a challenge's Zone payment
// requests: what the method signs and what the receipt's WithdrawalRequested
// event must show.
type zoneWithdrawalRequest struct {
	sender common.Address
	token  common.Address
	to     common.Address
	amount *big.Int
	memo   common.Hash
}

// zoneWithdrawalRequest returns the withdrawal that pays challenge from the
// Zone: the challenge amount of its currency to its recipient, from the Zone
// signer, bound to the challenge by its memo.
func (m *Method) zoneWithdrawalRequest(challenge *mpp.Challenge, request tempo.ChargeRequest) (zoneWithdrawalRequest, error) {
	terms, err := request.Terms()
	if err != nil {
		return zoneWithdrawalRequest{}, err
	}
	return zoneWithdrawalRequest{
		sender: m.zone.signer.Address(),
		token:  terms.Currency.Common(),
		to:     terms.Recipient.Common(),
		amount: terms.Amount.Atomic(),
		memo:   common.HexToHash(tempo.EncodeAttribution(challenge.Realm, m.clientID, challenge.ID)),
	}, nil
}

// matches reports whether event is the withdrawal w requests.
func (w zoneWithdrawalRequest) matches(event zone.Requested) bool {
	return event.Sender == w.sender && event.Token == w.token && event.To == w.to &&
		event.Amount != nil && event.Amount.Cmp(w.amount) == 0 && event.Memo == w.memo
}

// requestZoneWithdrawal sends the withdrawal that pays challenge, bound to
// it by its memo, and returns what its receipt showed: the withdrawal's
// sender tag, or what derives it when the Zone RPC hid it. sent reports
// whether the transaction may have reached the Zone: a failure after that
// leaves the withdrawal's outcome unknown, except a revert, which moved
// nothing.
//
// authorize, called with the amount plus the withdrawal fee once the fee is
// read, must allow the payment before anything is prepared or signed.
func (m *Method) requestZoneWithdrawal(ctx context.Context, challenge *mpp.Challenge, expected zoneWithdrawalRequest, authorize func(context.Context, *big.Int) error, beforeSend func(string)) (sentZoneWithdrawal, string, bool, error) {
	rpc := m.zone.rpc
	signer := m.zone.signer
	amount := expected.amount
	currency := expected.token
	recipient := expected.to
	memo := expected.memo

	// The outbox pulls the amount plus its withdrawal fee.
	fee, err := zoneWithdrawalFee(ctx, rpc)
	if err != nil {
		return sentZoneWithdrawal{}, "", false, err
	}
	// Refuse a fee above the configured ceiling before signing, so nothing
	// is sent.
	if m.zone.maxWithdrawalFee != nil && fee.Cmp(m.zone.maxWithdrawalFee) > 0 {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("%w: fee %s exceeds Zone.MaxWithdrawalFee %s", ErrZoneWithdrawalFeeTooHigh, fee, m.zone.maxWithdrawalFee)
	}
	// The payment debits the amount plus the fee, so that total is what the
	// payment policy's limits must allow, as mppx checks it against
	// maxAmount and maxAtomicAmount.
	total := new(big.Int).Add(amount, fee)
	if err := authorize(ctx, total); err != nil {
		return sentZoneWithdrawal{}, "", false, err
	}
	approve := fmt.Sprintf("0x%s%064x%064x", approveSelector, zone.OutboxAddress.Big(), total)
	// A bounced payout refunds the payer, not the payee's Zone address.
	withdrawal, err := zone.OutboxABI.Pack("requestWithdrawal", currency, recipient, amount, [32]byte(memo), uint64(0), signer.Address(), []byte{}, []byte{})
	if err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: encode Zone withdrawal: %w", err)
	}
	// Prepare and sign first: a failure there sent nothing, so the challenge
	// may be retried.
	gasPrice, err := m.gasPrice(ctx, rpc)
	if err != nil {
		return sentZoneWithdrawal{}, "", false, err
	}
	// Hold the signer's Zone nonce lock from the nonce lookup until the
	// send's outcome is known, so a concurrent payment of another challenge
	// reads the nonce after this transaction took it. Waiting for the lock
	// sent nothing, so a canceled wait may be retried.
	select {
	case m.zone.nonceLock <- struct{}{}:
	case <-ctx.Done():
		return sentZoneWithdrawal{}, "", false, ctx.Err()
	}
	defer func() { <-m.zone.nonceLock }()
	nonce, err := rpc.GetTransactionCount(ctx, signer.Address().Hex())
	if err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: get Zone nonce: %w", err)
	}
	// Gas is paid in the configured fee token; the withdrawal itself always
	// approves and moves the charge currency.
	feeToken := currency
	if m.feeToken != nil {
		feeToken = *m.feeToken
	}
	validBefore, err := zoneValidBefore(challenge.Expires, m.zone.settlementTimeout)
	if err != nil {
		return sentZoneWithdrawal{}, "", false, err
	}
	tx, err := tempotx.NewBuilder(big.NewInt(m.zone.chainID)).
		SetValidBefore(validBefore).
		SetMaxFeePerGas(gasPrice).
		SetMaxPriorityFeePerGas(new(big.Int).Set(gasPrice)).
		SetGas(zoneWithdrawalGas).
		SetNonceKey(big.NewInt(0)).
		SetNonce(nonce).
		SetFeeToken(feeToken).
		AddCall(currency, big.NewInt(0), common.FromHex(approve)).
		AddCall(zone.OutboxAddress, big.NewInt(0), withdrawal).
		BuildAndValidate()
	if err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: build Zone withdrawal: %w", err)
	}
	if err := tempotx.SignTransaction(tx, signer); err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: sign Zone withdrawal: %w", err)
	}
	serialized, err := tempotx.Serialize(tx, nil)
	if err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: serialize Zone withdrawal: %w", err)
	}
	serialized, err = canonicalSignedTransaction(serialized)
	if err != nil {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("tempo client: serialize Zone withdrawal: %w", err)
	}
	// The signed transaction fixes its hash, so a lost send response can
	// still be recovered from the Zone.
	hash := crypto.Keccak256Hash(common.FromHex(serialized)).Hex()

	// Preparation made RPCs, and may have waited for the nonce lock, after
	// paysFromZoneFrom checked the expiry: check it again, so a withdrawal that
	// can no longer settle before the challenge expires is never sent.
	if !m.settlesBeforeExpiry(challenge.Expires) {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("%w: challenge %q expires at %s, and a withdrawal needs more than %s",
			ErrZoneChallengeExpiresTooSoon, challenge.ID, challenge.Expires, m.zone.settlementTimeout+zoneSubmissionMargin)
	}
	// Nor is one sent when the caller's deadline leaves no time to find its
	// receipt.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= zoneSubmissionMargin {
		return sentZoneWithdrawal{}, "", false, fmt.Errorf("%w: the request deadline leaves less than %s to send the withdrawal",
			ErrZoneDeadlineTooSoon, zoneSubmissionMargin)
	}

	// The receipt is looked up, and must match, by the hash of the signed
	// transaction, whatever hash the Zone answers the send with.
	beforeSend(hash)
	var receipt map[string]any
	if sentHash, sendErr := rpc.SendRawTransaction(ctx, serialized); sendErr == nil && sentHash != "" && !strings.EqualFold(sentHash, hash) {
		err = fmt.Errorf("zone answered the send with transaction hash %s", sentHash)
	} else if sendErr != nil {
		// Whatever the error, another node behind a load-balanced or lagging
		// Zone RPC may have taken the transaction while this one refused it
		// and does not show it, so a send error never proves nothing was
		// withdrawn, as in mppx: wait for the receipt below, and leave the
		// outcome unknown without one, so a retry of the challenge looks for
		// the receipt again rather than withdrawing again.
		err = sendErr
	}
	if receipt == nil {
		receipt = m.waitForZoneReceipt(ctx, rpc, hash)
	}
	if receipt == nil {
		return sentZoneWithdrawal{}, hash, true, &ZoneWithdrawalUnknownError{
			Challenge:       challenge,
			TransactionHash: hash,
			ZoneID:          m.zone.id,
			Err:             err,
		}
	}
	return m.zoneWithdrawalOutcome(challenge, expected, receipt, hash)
}

// zoneValidBefore returns the valid_before of a Zone withdrawal paying a
// challenge that expires at expires: the challenge expiry less the settlement
// timeout, so a withdrawal the Zone includes late, after the method checked
// the expiry and sent it, can no longer move funds once its settlement could
// not finish before the challenge expires. A challenge without an expiry gets
// none (zero).
func zoneValidBefore(expires string, settlementTimeout time.Duration) (uint64, error) {
	if expires == "" {
		return 0, nil
	}
	expiry, err := mpp.ParseExpires(expires)
	if err != nil {
		return 0, fmt.Errorf("tempo client: invalid challenge expiry %q: %w", expires, err)
	}
	validBefore := expiry.Add(-settlementTimeout).Unix()
	if validBefore <= 0 {
		return 0, fmt.Errorf("%w: challenge expires at %s", ErrZoneChallengeExpiresTooSoon, expires)
	}
	return uint64(validBefore), nil
}

// resumeZoneWithdrawal looks up the receipt of a withdrawal an earlier call
// sent but found no receipt for, once, and returns what its receipt showed
// as requestZoneWithdrawal does. A receipt still missing returns
// *ZoneWithdrawalUnknownError again, with the lookup's error or else the
// earlier one's.
func (m *Method) resumeZoneWithdrawal(ctx context.Context, challenge *mpp.Challenge, expected zoneWithdrawalRequest, hash string, previous error) (sentZoneWithdrawal, string, bool, error) {
	receipt, err := lookupZoneTransaction(ctx, m.zone.rpc, "eth_getTransactionReceipt", hash)
	if receipt == nil {
		var unknown *ZoneWithdrawalUnknownError
		if err == nil && errors.As(previous, &unknown) {
			err = unknown.Err
		}
		return sentZoneWithdrawal{}, hash, true, &ZoneWithdrawalUnknownError{
			Challenge:       challenge,
			TransactionHash: hash,
			ZoneID:          m.zone.id,
			Err:             err,
		}
	}
	return m.zoneWithdrawalOutcome(challenge, expected, receipt, hash)
}

// zoneWithdrawalOutcome returns what requestZoneWithdrawal returns for the
// withdrawal expected, signed as transaction hash, whose receipt is receipt.
// A receipt for another transaction, one whose status is neither 0 nor 1 or
// missing, or a successful one whose WithdrawalRequested event does not match
// expected leaves the outcome unknown, so a retry of the challenge looks for
// the receipt again rather than withdrawing again. A successful receipt
// without the outbox's WithdrawalRequested log, which a Zone RPC that redacts
// other contracts' logs leaves out, returns the transaction's block and
// sender instead of a sender tag, as mppx does: the tag is then derived from
// the outbox (zone.SenderTagCandidates).
func (m *Method) zoneWithdrawalOutcome(challenge *mpp.Challenge, expected zoneWithdrawalRequest, receipt map[string]any, hash string) (sentZoneWithdrawal, string, bool, error) {
	unknown := func(err error) (sentZoneWithdrawal, string, bool, error) {
		return sentZoneWithdrawal{}, hash, true, &ZoneWithdrawalUnknownError{
			Challenge:       challenge,
			TransactionHash: hash,
			ZoneID:          m.zone.id,
			Err:             err,
		}
	}
	if receiptHash := stringValue(receipt["transactionHash"]); !strings.EqualFold(receiptHash, hash) {
		return unknown(fmt.Errorf("receipt transaction hash %q is not %s", receiptHash, hash))
	}
	status, ok := receiptStatus(receipt["status"])
	if !ok || status > 1 {
		return unknown(fmt.Errorf("receipt status %v is not 0 or 1", receipt["status"]))
	}
	if status == 0 {
		// A reverted withdrawal moved nothing, so the challenge may be retried.
		return sentZoneWithdrawal{}, hash, false, fmt.Errorf("tempo client: Zone withdrawal transaction %s reverted", hash)
	}
	if !zone.HasRequestedLog(receipt) {
		// No transaction is in the genesis block, so 0 is a missing number.
		block, err := tempo.ParseHexUint64(stringValue(receipt["blockNumber"]))
		if err != nil || block == 0 {
			return unknown(fmt.Errorf("receipt has no WithdrawalRequested event and block number %v is not a quantity", receipt["blockNumber"]))
		}
		return sentZoneWithdrawal{blockNumber: block, sender: expected.sender}, hash, true, nil
	}
	events := zone.RequestedEvents(receipt)
	if len(events) == 0 {
		return unknown(errors.New("receipt's WithdrawalRequested event does not decode"))
	}
	for _, event := range events {
		if expected.matches(event) {
			return sentZoneWithdrawal{
				senderTags: []common.Hash{zone.SenderTag(event.Sender, common.HexToHash(hash), event.FallbackNonce)},
			}, hash, true, nil
		}
	}
	return unknown(errors.New("receipt's WithdrawalRequested event does not match the signed withdrawal"))
}

// receiptStatus parses a receipt's status, a JSON-RPC quantity such as
// "0x1" or "0x01", or a JSON number. ok is false when it is missing or not
// a quantity.
func receiptStatus(value any) (uint64, bool) {
	switch status := value.(type) {
	case string:
		if len(status) < 3 || (status[:2] != "0x" && status[:2] != "0X") {
			return 0, false
		}
		parsed, err := strconv.ParseUint(status[2:], 16, 64)
		return parsed, err == nil
	case float64:
		if status < 0 || status != math.Trunc(status) || status > math.MaxUint32 {
			return 0, false
		}
		return uint64(status), true
	case json.Number:
		parsed, err := strconv.ParseUint(status.String(), 10, 64)
		return parsed, err == nil
	}
	return 0, false
}

// lookupZoneTransaction calls method (eth_getTransactionReceipt or
// eth_getTransactionByHash) once for a transaction, without polling, even
// when ctx has ended. It returns nil and no error when the Zone answers that
// it knows no such transaction, and an error when the lookup failed.
func lookupZoneTransaction(ctx context.Context, rpc tempo.RPCClient, method, hash string) (map[string]any, error) {
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), zoneReceiptLookupTimeout)
	defer cancel()
	response, err := rpc.SendRequest(lookupCtx, method, hash)
	if err != nil {
		return nil, err
	}
	if err := response.CheckError(); err != nil {
		return nil, err
	}
	if result, ok := response.Result.(map[string]any); ok && len(result) > 0 {
		return result, nil
	}
	return nil, nil
}

// waitForZoneReceipt polls the Zone for a transaction's receipt until
// zoneReceiptTimeout and returns nil when none appears.
func (m *Method) waitForZoneReceipt(ctx context.Context, rpc tempo.RPCClient, hash string) map[string]any {
	timeout := m.zoneReceiptTimeout
	if timeout == 0 {
		timeout = zoneReceiptTimeout
	}
	return waitForReceipt(ctx, rpc, hash, timeout, zoneReceiptPollInterval, timeout+zoneReceiptLookupTimeout, nil)
}

func waitForReceipt(ctx context.Context, rpc tempo.RPCClient, hash string, timeout, interval, lookupTimeout time.Duration, complete func(map[string]any) bool) map[string]any {
	deadline := time.Now().Add(timeout)
	// Bound each lookup too, so a stalled Zone RPC cannot hold the wait past
	// its timeout; the last lookup gets zoneReceiptLookupTimeout to answer.
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(zoneReceiptLookupTimeout))
	defer cancel()
	for {
		lookup, cancelLookup := context.WithTimeout(ctx, lookupTimeout)
		response, err := rpc.SendRequest(lookup, "eth_getTransactionReceipt", hash)
		// Increase the allowance for a slow RPC without handing the
		// entire remaining budget to the first retry.
		if lookupTimeout < timeout && errors.Is(lookup.Err(), context.DeadlineExceeded) {
			lookupTimeout = min(2*lookupTimeout, timeout)
		}
		cancelLookup()
		if err == nil && response != nil && response.CheckError() == nil {
			if receipt, ok := response.Result.(map[string]any); ok && len(receipt) > 0 && (complete == nil || complete(receipt)) {
				return receipt
			}
		}
		if !time.Now().Add(interval).Before(deadline) {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// zoneWithdrawalFee reads the ZoneOutbox fee of a withdrawal without a
// callback.
func zoneWithdrawalFee(ctx context.Context, rpc tempo.RPCClient) (*big.Int, error) {
	data, err := zone.OutboxABI.Pack("calculateWithdrawalFee", uint64(0))
	if err != nil {
		return nil, err
	}
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   zone.OutboxAddress.Hex(),
		"data": hexutil.Encode(data),
	}, "latest")
	if err != nil {
		return nil, fmt.Errorf("tempo client: read Zone withdrawal fee: %w", err)
	}
	if err := response.CheckError(); err != nil {
		return nil, fmt.Errorf("tempo client: read Zone withdrawal fee: %w", err)
	}
	result, ok := response.Result.(string)
	if !ok {
		return nil, fmt.Errorf("tempo client: unexpected eth_call result %T", response.Result)
	}
	return tempo.ParseHexBigInt(result)
}

// canonicalSignedTransaction rewrites the recovery ID of a transaction's
// secp256k1 signature, its last byte, from 0/1 to 27/28. Tempo nodes encode
// signatures that way when deriving the transaction hash (see the charge
// server's canonicalBroadcastTransaction), so sending this encoding makes its
// keccak256 the hash the Zone reports.
func canonicalSignedTransaction(serialized string) (string, error) {
	raw, err := hexutil.Decode(serialized)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", errors.New("empty transaction")
	}
	if last := raw[len(raw)-1]; last <= 1 {
		raw[len(raw)-1] = last + 27
	}
	return hexutil.Encode(raw), nil
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

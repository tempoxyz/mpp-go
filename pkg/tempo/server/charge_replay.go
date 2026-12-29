package chargeserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tempoxyz/mpp-go/internal/expiring"
	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/internal/replayledger"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

// replayClaimExpiryGrace extends replay keys past their challenge's expiry to
// absorb clock skew between verifiers and the store.
const replayClaimExpiryGrace = 10 * time.Minute

// replays is the replay ledger over the Intent's Store, which holds every
// replay claim of the charge: transaction hashes, proofs, sponsored
// transactions and Zone withdrawals.
func (i *Intent) replays() *replayledger.Ledger {
	return replayledger.New(i.store)
}

// Replay claim namespaces and keys, in the key formats mppx writes and
// earlier releases of this SDK wrote (tempo.Charge*StoreKey): each is a
// namespace plus the normalized identifier, so Key.String() is the stored key.
const (
	proofNamespace   = tempo.ReplayKeyPrefix + "proof:"
	sponsorNamespace = tempo.ReplayKeyPrefix + "sponsor:"
	zoneNamespace    = tempo.ReplayKeyPrefix + "zone:"
	settledNamespace = tempo.ReplayKeyPrefix + "settled:"
)

// hashKey is the claim of a transaction hash (tempo.ChargeStoreKey).
func hashKey(hash string) replayledger.Key {
	return replayledger.Key{Namespace: tempo.ReplayKeyPrefix, ID: strings.TrimPrefix(tempo.ChargeStoreKey(hash), tempo.ReplayKeyPrefix)}
}

// proofKey is the claim of a proof credential, by challenge ID
// (tempo.ChargeProofStoreKey).
func proofKey(challengeID string) replayledger.Key {
	return replayledger.Key{Namespace: proofNamespace, ID: challengeID}
}

// sponsoredKey is the claim of a sponsored transaction, by its sender-signed
// hash (tempo.ChargeSponsoredTransactionStoreKey).
func sponsoredKey(hash string) replayledger.Key {
	return replayledger.Key{Namespace: sponsorNamespace, ID: strings.ToLower(hash)}
}

// zoneWithdrawalKey is the claim of a Zone withdrawal, by portal and sender
// tag (tempo.ChargeZoneWithdrawalStoreKey).
func zoneWithdrawalKey(portal, senderTag string) replayledger.Key {
	return replayledger.Key{Namespace: zoneNamespace, ID: strings.ToLower(portal) + ":" + strings.ToLower(senderTag)}
}

// claimReplayKey atomically records first use of a replay key in the ledger,
// as mppx's charge server does with tryClaim. Claims made through attempt
// are owned by it, so releasing the attempt frees only them; without one the
// claim is unowned. With IntentConfig.ExpireReplayKeys, the claim of a
// credential bound to its challenge lapses once the credential can no longer
// be accepted; see replayClaimExpiry. Otherwise it lasts until neverExpires.
// Any value at key that is not a lapsed claim, such as a replay key an
// earlier release wrote with PutIfAbsent, refuses the claim.
func (i *Intent) claimReplayKey(ctx context.Context, credential *mpp.Credential, validated *validatedChargeCredential, key replayledger.Key, attempt *replayledger.Attempt) (bool, error) {
	deadline := i.replayClaimDeadline(credential, validated)
	var result replayledger.ClaimResult
	var err error
	if attempt != nil {
		result, err = attempt.Claim(ctx, key, deadline)
	} else {
		result, err = i.replays().Claim(ctx, key, replayledger.Unowned, deadline)
	}
	return result == replayledger.Claimed, mpp.WithPaymentStage(err, stageTryClaim)
}

// replayClaimDeadline returns when a replay claim for credential lapses.
func (i *Intent) replayClaimDeadline(credential *mpp.Credential, validated *validatedChargeCredential) time.Time {
	if !i.expireReplayKeys || !validated.challengeBound {
		return neverExpires
	}
	expiresAt, ok := replayClaimExpiry(credential)
	if !ok {
		return neverExpires
	}
	// Held through the grace too, while the credential can still be
	// presented. A zone withdrawal, and a transaction hash paying a
	// challenge issued with this release's grace marker, is held through the
	// longest grace any verifier may grant, not only this one's, so a late
	// hash credential, or a verifier with a longer grace on the same store,
	// can't accept it again.
	grace := i.ExpiryGrace(credential)
	if isZoneCredential(credential) ||
		(!isProofCredential(credential) && challengemeta.HasHashExpiryGrace(credential.Challenge.Opaque)) {
		grace = MaxCredentialGrace
	}
	return expiresAt.Add(grace)
}

// neverExpires is the deadline of replay claims kept forever: mppx's largest
// expiry (8.64e15 ms, the largest JavaScript Date), which mppx servers
// sharing the store also read as a live claim.
var neverExpires = time.UnixMilli(expiring.Never)

// replayClaimExpiry returns when a replay key claimed for credential may
// expire: its challenge's expiry plus replayClaimExpiryGrace.
//
// It applies only to credentials bound to their challenge
// (validatedChargeCredential.challengeBound): a proof, whose key is the
// challenge ID, a hash or transaction credential with a transfer carrying
// an attribution memo for the challenge's realm and ID, which every other
// challenge rejects, or a zone credential, whose withdrawal must carry that
// attribution memo. The attribution memo is optional on transfers, so a
// payment without one could pay a later challenge once its key expired:
// claimReplayKey keeps those keys until neverExpires. The challenge ID is an
// HMAC over the challenge's expiry, which server.Mpp verifies before settlement, and
// credentials are only accepted before that expiry (a zone credential until
// IntentConfig.CredentialGrace after it, which claimReplayKey adds), so
// after it no challenge can accept the same bound proof, transaction or hash
// again. The grace absorbs clock skew between verifier replicas and the
// store.
func replayClaimExpiry(credential *mpp.Credential) (time.Time, bool) {
	if credential == nil || credential.Challenge.Expires == "" {
		return time.Time{}, false
	}
	expires, err := parseExpires(credential.Challenge.Expires)
	if err != nil {
		return time.Time{}, false
	}
	return expires.Add(replayClaimExpiryGrace), true
}

func withReplayReleaseError(settlementErr, releaseErr error) error {
	detail := fmt.Sprintf("failed to release replay claim: %v", releaseErr)
	if settlementErr == nil {
		return mpp.ErrVerificationFailed(detail)
	}
	if paymentErr, ok := settlementErr.(*mpp.PaymentError); ok { //nolint:errorlint // only a direct PaymentError keeps its type
		combined := *paymentErr
		combined.Detail += "; " + detail
		return &combined
	}
	return fmt.Errorf("%w; %s", settlementErr, detail)
}

// recordBroadcast records, before this server sends the transaction with
// hash, that it broadcasts it for the credential's challenge, so a retry of
// that credential can settle it from its receipt once it lands
// (rejectIncludedTransaction). The record lives in the replay Store until
// the challenge can no longer be accepted, with ExpireReplayKeys, and
// otherwise until it is deleted. For a sponsored transaction, clientHash,
// its sender-signed hash, also records which broadcast hash a retry looks up
// first. A transaction this
// server already broadcast for another challenge, which a retry must not
// settle twice, is refused. It reports which records this call created.
func (i *Intent) recordBroadcast(ctx context.Context, credential *mpp.Credential, hash, clientHash string) (hashCreated, clientCreated bool, err error) {
	challengeID := credential.Challenge.ID
	key := broadcastStoreKey(hash)
	hashCreated, err = i.putIfAbsent(ctx, credential, key, challengeID)
	if err != nil {
		return false, false, err
	}
	if !hashCreated {
		recorded, exists, err := i.store.Get(ctx, key)
		if err != nil {
			return false, false, err
		}
		if !exists {
			return false, false, mpp.ErrVerificationFailed("failed to record the transaction broadcast")
		}
		if recorded != challengeID {
			return false, false, mpp.ErrVerificationFailed("transaction was broadcast for another challenge")
		}
	}
	if clientHash == "" {
		return hashCreated, false, nil
	}
	// The first broadcast hash is kept: a retry looks it up first, and
	// rejectIncludedTransaction checks any other one when it is re-signed
	// identically.
	clientCreated, err = i.putIfAbsent(ctx, credential, broadcastSponsoredStoreKey(clientHash), challengeID+" "+strings.ToLower(hash))
	if err != nil {
		if hashCreated {
			i.forgetBroadcast(ctx, hash, "")
		}
		return false, false, err
	}
	return hashCreated, clientCreated, nil
}

// forgetBroadcast removes broadcast records, for hash and clientHash when
// not empty, once their transaction settled or the node refused it.
// Failures are ignored: a record left after settlement lets only this
// challenge's credential reach that transaction, whose replay key then
// refuses it, and with ExpireReplayKeys it expires with the challenge.
func (i *Intent) forgetBroadcast(ctx context.Context, hash, clientHash string) {
	if hash != "" {
		_ = i.store.Delete(ctx, broadcastStoreKey(hash))
	}
	if clientHash != "" {
		_ = i.store.Delete(ctx, broadcastSponsoredStoreKey(clientHash))
	}
}

// putIfAbsent stores value at key when the key is unused, in one
// store.Update, and reports whether it did. The value is kept as is, as
// earlier releases wrote it. With ExpireReplayKeys a Put then gives it a TTL
// ending when the credential's challenge can no longer be accepted;
// otherwise it is kept until it is deleted.
func (i *Intent) putIfAbsent(ctx context.Context, credential *mpp.Credential, key, value string) (bool, error) {
	created, err := store.Update[bool](ctx, i.store, key, func(_ string, exists bool) (store.Change, error) {
		if exists {
			return store.Change{Result: false}, nil
		}
		return store.Change{Op: store.ChangeSet, Value: value, Result: true}, nil
	})
	if err != nil || !created || !i.expireReplayKeys {
		return created, err
	}
	expiresAt, ok := replayClaimExpiry(credential)
	if !ok {
		return true, nil
	}
	if ttl := time.Until(expiresAt); ttl > 0 {
		if err := i.store.Put(ctx, key, value, store.PutOptions{TTL: ttl}); err != nil {
			_ = i.store.Delete(ctx, key)
			return false, err
		}
	}
	return true, nil
}

// broadcastStoreKey is the replay Store key recording that this server
// broadcast the transaction with hash.
func broadcastStoreKey(hash string) string {
	return tempo.ReplayKeyPrefix + "broadcast:" + strings.ToLower(hash)
}

// broadcastSponsoredStoreKey is the replay Store key recording the
// transaction this server broadcast for a sponsored transaction with
// sender-signed hash clientHash.
func broadcastSponsoredStoreKey(clientHash string) string {
	return tempo.ReplayKeyPrefix + "broadcast:sponsor:" + strings.ToLower(clientHash)
}

// legacySponsoredChallengeStoreKey returns the reservation key sponsored
// charges used before they were keyed by the payer-signed transaction
// (tempo.ChargeSponsoredTransactionStoreKey). Verification still rejects a
// Challenge reserved under it.
func legacySponsoredChallengeStoreKey(challengeID string) string {
	return legacySponsoredChallengeKey(challengeID).String()
}

// legacySponsoredChallengeKey is legacySponsoredChallengeStoreKey as a
// replay ledger key.
func legacySponsoredChallengeKey(challengeID string) replayledger.Key {
	return replayledger.Key{Namespace: sponsorNamespace, ID: challengeID}
}

// settledRecordType marks a settledRecord, as mppx's mppx:settled.
const settledRecordType = "mppx:settled"

// settledRecord is the Receipt of a settled payment, kept through its
// challenge's expiry plus the longest Zone redemption grace any server
// grants, so that the same Credential sent again for the same request (such
// as after a lost response) recovers it once. It is deleted when that replay
// uses it or when it is read after it expired; a Store with no expiry of its
// own keeps one that is never read again.
type settledRecord struct {
	ChallengeID string `json:"challengeId"`
	// Expires is when the record stops recovering, in Unix milliseconds.
	Expires int64 `json:"expires"`
	// Receipt is the Payment-Receipt header value.
	Receipt string `json:"receipt"`
	// Request is the paymentreplay.Request digest of the request's method
	// and URL. The Challenge binds its body digest, if any.
	Request string `json:"request"`
	Type    string `json:"type"`
}

// settledStoreKey is the replay Store key of the payment credential settled:
// one per Challenge, payload and source, so one transaction paying several
// Challenges keeps a record for each.
func settledStoreKey(credential *mpp.Credential) (string, bool) {
	var source any
	if credential.Source != "" {
		source = credential.Source
	}
	id, err := json.Marshal([]any{credential.Challenge.ID, credential.Payload, source})
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(id)
	return tempo.ReplayKeyPrefix + "settled:0x" + hex.EncodeToString(sum[:]), true
}

// saveSettled records the receipt of a payment settled for request, for one
// replay, with a Put whose TTL ends at the Challenge's expiry plus
// zone.RedemptionGrace, as mppx's put with ttlMs. A failed write does not
// fail the payment.
func (i *Intent) saveSettled(ctx context.Context, credential *mpp.Credential, request paymentreplay.Request, receipt *mpp.Receipt) {
	key, ok := settledStoreKey(credential)
	if !ok {
		return
	}
	expires, err := parseExpires(credential.Challenge.Expires)
	if err != nil {
		return
	}
	header, err := mpp.FormatReceiptWithError(receipt)
	if err != nil {
		return
	}
	expiresAt := expires.Add(zone.RedemptionGrace)
	value, err := json.Marshal(settledRecord{
		ChallengeID: credential.Challenge.ID,
		Expires:     expiresAt.UnixMilli(),
		Receipt:     header,
		Request:     request.Digest(),
		Type:        settledRecordType,
	})
	if err != nil {
		return
	}
	// As in mppx, the record expires with its redemption window: past it the
	// record could never be used.
	ttl := time.Until(expiresAt)
	if ttl <= 0 {
		return
	}
	// The record keeps its own expiry, which every reader checks: the SDK's
	// stores set only their backend's expiry and store it as is, as mppx's
	// ownExpiry, so servers that predate expiring records still read it.
	_ = i.store.Put(expiring.WithOwnExpiry(ctx), key, string(value), store.PutOptions{TTL: ttl})
}

// TakeSettledPayment returns the Receipt of the payment credential settled
// for request, and uses its one replay: the record is deleted, in one
// store.Update, as mppx's takeSettled, so concurrent copies of the Credential
// recover it once. A record read after it expired is deleted and recovers
// nothing, and so do Store errors. It implements paymentreplay.Recoverer for
// server.Mpp.
//
// Releases before store.Update instead claimed the use key settledUseKey
// before deleting the record, so a live record's use key is claimed first
// too (claimSettledUse), before anything is deleted: while such a release
// shares the Store, whichever server claims it first recovers the payment,
// and the other recovers nothing. A claim that fails leaves the record in
// place for a retry.
func (i *Intent) TakeSettledPayment(ctx context.Context, credential *mpp.Credential, request paymentreplay.Request) *mpp.Receipt {
	key, ok := settledStoreKey(credential)
	if !ok {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	digest := request.Digest()
	value, exists, err := i.store.Get(ctx, key)
	if err != nil || !exists {
		return nil
	}
	var record settledRecord
	if json.Unmarshal([]byte(value), &record) != nil || record.Type != settledRecordType {
		return nil
	}
	expiresAt := time.UnixMilli(record.Expires)
	live := time.Now().Before(expiresAt)
	if live && (record.ChallengeID != credential.Challenge.ID || record.Request != digest) {
		return nil
	}
	if live && !i.claimSettledUse(ctx, key, expiresAt) {
		return nil
	}
	receipt, err := store.Update[*mpp.Receipt](ctx, i.store, key, func(value string, exists bool) (store.Change, error) {
		if !exists {
			return store.Change{}, nil
		}
		var record settledRecord
		if json.Unmarshal([]byte(value), &record) != nil || record.Type != settledRecordType {
			return store.Change{}, nil
		}
		if !time.Now().Before(time.UnixMilli(record.Expires)) {
			return store.Change{Op: store.ChangeDelete}, nil
		}
		if record.ChallengeID != credential.Challenge.ID || record.Request != digest {
			return store.Change{}, nil
		}
		receipt, err := mpp.ParseReceipt(record.Receipt)
		if err != nil {
			return store.Change{}, nil
		}
		return store.Change{Op: store.ChangeDelete, Result: receipt}, nil
	})
	if err != nil {
		return nil
	}
	return receipt
}

// settledUseKey is the key releases before store.Update claimed (with
// PutIfAbsent) to use the settled record at key once.
func settledUseKey(key string) replayledger.Key {
	return replayledger.Key{Namespace: settledNamespace, ID: strings.TrimPrefix(key, settledNamespace) + ":used"}
}

// claimSettledUse claims the settled record's use key, reporting whether
// this server may take the replay: it claimed the key, or the key holds a
// ReplayMarker, which only this release writes, such as one left by an
// earlier attempt whose claim committed but reported an error. Taking the
// record is what uses the replay once. A key an earlier release claimed (a
// raw value) refuses it, and so does a Store error. As in earlier releases,
// the claim expires with the record only with ExpireReplayKeys and is
// otherwise kept forever (neverExpires), so without ExpireReplayKeys it needs
// no expiring Store command, such as SET PXAT, which needs Redis 6.2.
func (i *Intent) claimSettledUse(ctx context.Context, key string, expiresAt time.Time) bool {
	deadline := neverExpires
	if i.expireReplayKeys {
		deadline = expiresAt
	}
	useKey := settledUseKey(key)
	claimed, err := i.replays().Claim(ctx, useKey, replayledger.Unowned, deadline)
	if err == nil && claimed == replayledger.Claimed {
		return true
	}
	value, exists, err := i.store.Get(ctx, useKey.String())
	if err != nil || !exists {
		return false
	}
	_, isMarker := store.MarkerExpiry(value)
	return isMarker
}

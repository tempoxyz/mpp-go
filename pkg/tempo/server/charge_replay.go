package chargeserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

// replayClaimExpiryGrace extends replay keys past their challenge's expiry to
// absorb clock skew between verifiers and the store.
const replayClaimExpiryGrace = 10 * time.Minute

// claimReplayKey atomically records first use of a replay key. With
// IntentConfig.ExpireReplayKeys, the key of a credential bound to its
// challenge expires once the credential can no longer be accepted; see
// replayClaimExpiry. Otherwise it is kept forever.
func (i *Intent) claimReplayKey(ctx context.Context, credential *mpp.Credential, validated *validatedChargeCredential, key, value string) (bool, error) {
	if store, ok := i.store.(tempo.ExpiringStore); ok && i.expireReplayKeys && validated.challengeBound {
		if expiresAt, ok := replayClaimExpiry(credential); ok {
			// Held through the grace too, while the credential can still be
			// presented. A zone withdrawal, and a transaction hash paying a
			// challenge issued with this release's grace marker, is held
			// through the longest grace any verifier may grant, not only
			// this one's, so a late hash credential, or a verifier with a
			// longer grace on the same store, can't accept it again.
			grace := i.ExpiryGrace(credential)
			if isZoneCredential(credential) ||
				(!isProofCredential(credential) && challengemeta.HasHashExpiryGrace(credential.Challenge.Opaque)) {
				grace = MaxCredentialGrace
			}
			accepted, err := store.PutIfAbsentUntil(ctx, key, value, expiresAt.Add(grace))
			return accepted, mpp.WithPaymentStage(err, stageTryClaim)
		}
	}
	accepted, err := i.store.PutIfAbsent(ctx, key, value)
	return accepted, mpp.WithPaymentStage(err, stageTryClaim)
}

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
// claimReplayKey keeps those keys forever. The challenge ID is an HMAC over
// the challenge's expiry, which server.Mpp verifies before settlement, and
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
// the challenge can no longer be accepted, when the Store supports expiry.
// For a sponsored transaction, clientHash, its sender-signed hash, also
// records which broadcast hash a retry looks up first. A transaction this
// server already broadcast for another challenge, which a retry must not
// settle twice, is refused. It reports which records this call created.
func (i *Intent) recordBroadcast(ctx context.Context, credential *mpp.Credential, hash, clientHash string) (hashCreated, clientCreated bool, err error) {
	challengeID := credential.Challenge.ID
	key := broadcastStoreKey(hash)
	hashCreated, err = i.putUntilChallengeExpiry(ctx, credential, key, challengeID)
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
	clientCreated, err = i.putUntilChallengeExpiry(ctx, credential, broadcastSponsoredStoreKey(clientHash), challengeID+" "+strings.ToLower(hash))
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
// refuses it, and it expires with the challenge when the Store supports
// expiry.
func (i *Intent) forgetBroadcast(ctx context.Context, hash, clientHash string) {
	if hash != "" {
		_ = i.store.Delete(ctx, broadcastStoreKey(hash))
	}
	if clientHash != "" {
		_ = i.store.Delete(ctx, broadcastSponsoredStoreKey(clientHash))
	}
}

// putUntilChallengeExpiry stores value under key when the key is unused,
// until the credential's challenge can no longer be accepted when the Store
// supports expiry, and otherwise until it is deleted.
func (i *Intent) putUntilChallengeExpiry(ctx context.Context, credential *mpp.Credential, key, value string) (bool, error) {
	// Expiring writes need ExpireReplayKeys, as for replay claims: a Store
	// may implement them with commands its backend lacks (redisstore's SET
	// EXAT needs Redis 6.2).
	if store, ok := i.store.(tempo.ExpiringStore); ok && i.expireReplayKeys {
		if expiresAt, ok := replayClaimExpiry(credential); ok {
			return store.PutIfAbsentUntil(ctx, key, value, expiresAt)
		}
	}
	return i.store.PutIfAbsent(ctx, key, value)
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
	return tempo.ReplayKeyPrefix + "sponsor:" + challengeID
}

// settledRecordType marks a settledRecord, as mppx's mppx:settled.
const settledRecordType = "mppx:settled"

// settledRecord is the Receipt of a settled payment, kept through its
// challenge's expiry plus the longest Zone redemption grace any server
// grants, so that the same Credential sent again for the same request (such
// as after a lost response) recovers it once. With ExpireReplayKeys it is
// written with that expiry to a tempo.ExpiringPutStore, so the Store reclaims
// it, and it is deleted when
// that replay uses it or when it is read after it expired; a Store with no
// expiry of its own keeps one that is never read again.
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
// replay. A failed write does not fail the payment.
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
	// Past its expiry the record could never be used.
	if !expiresAt.After(time.Now()) {
		return
	}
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
	// The record keeps its own expiry, which TakeSettledPayment checks: the
	// Store's expiry only reclaims it, as mppx writes it with ttlMs. Expiring
	// writes need ExpireReplayKeys, as for replay claims: a Store may
	// implement them with commands its backend lacks (redisstore's SET EXAT
	// needs Redis 6.2). A failed expiring write falls back to Put.
	if i.expireReplayKeys {
		if store, ok := i.store.(tempo.ExpiringPutStore); ok {
			if store.PutUntil(ctx, key, string(value), expiresAt) == nil {
				return
			}
		} else if store, ok := i.store.(tempo.ExpiringStore); ok {
			_, _ = store.PutIfAbsentUntil(ctx, key, string(value), expiresAt)
			return
		}
	}
	_ = i.store.Put(ctx, key, string(value))
}

// TakeSettledPayment returns the Receipt of the payment credential settled
// for request, and uses its one replay: the record is deleted. A record read
// after it expired is deleted and recovers nothing, and so do Store errors.
// It implements paymentreplay.Recoverer for server.Mpp.
func (i *Intent) TakeSettledPayment(ctx context.Context, credential *mpp.Credential, request paymentreplay.Request) *mpp.Receipt {
	key, ok := settledStoreKey(credential)
	if !ok {
		return nil
	}
	value, exists, err := i.store.Get(ctx, key)
	if err != nil || !exists {
		return nil
	}
	var record settledRecord
	if json.Unmarshal([]byte(value), &record) != nil || record.Type != settledRecordType {
		return nil
	}
	expiresAt := time.UnixMilli(record.Expires)
	if !time.Now().Before(expiresAt) {
		_ = i.store.Delete(context.WithoutCancel(ctx), key)
		return nil
	}
	if record.ChallengeID != credential.Challenge.ID || record.Request != request.Digest() {
		return nil
	}
	receipt, err := mpp.ParseReceipt(record.Receipt)
	if err != nil {
		return nil
	}
	// The Store has no atomic read-and-delete: claiming a use key keeps
	// concurrent copies of the Credential to one replay.
	claimed, err := i.claimSettledUse(ctx, key+":used", record.ChallengeID, expiresAt)
	if err != nil || !claimed {
		return nil
	}
	_ = i.store.Delete(context.WithoutCancel(ctx), key)
	return receipt
}

// claimSettledUse claims the one replay of a settled record, until it expires
// when the Store supports expiry, and otherwise until it is deleted.
func (i *Intent) claimSettledUse(ctx context.Context, key, value string, expiresAt time.Time) (bool, error) {
	if store, ok := i.store.(tempo.ExpiringStore); ok && i.expireReplayKeys {
		return store.PutIfAbsentUntil(ctx, key, value, expiresAt)
	}
	return i.store.PutIfAbsent(ctx, key, value)
}

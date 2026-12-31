package chargeserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/replayledger"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/stripe"
)

// Charge record types, as mppx's stripe charge records.
const (
	recordReserved = "mppx:stripe:reserved"
	recordPending  = "mppx:stripe:pending"
	recordServed   = "mppx:stripe:served"
)

const (
	// retryAfter is how long a client waits before sending a Credential with
	// an unknown outcome again.
	retryAfter = 2 * time.Second
	// leaseDuration is how long a reservation stands for its request while it
	// waits on Stripe. Past it, the reservation counts as pending.
	leaseDuration = 90 * time.Second
	// recordGrace is how long a record outlives its Challenge.
	recordGrace = time.Minute
	// idempotencyWindow is how long Stripe keeps an idempotency key's result.
	idempotencyWindow = 24 * time.Hour
)

// chargeRecord is a Credential's charge record as stored, in mppx's JSON
// shape: reserved by the request sending it to Stripe until its lease runs
// out, pending once its outcome is unknown, and served once a success paid
// for a request. Expires and Lease are Unix milliseconds.
type chargeRecord struct {
	Expires       int64   `json:"expires"`
	Lease         int64   `json:"lease,omitempty"`
	Owner         string  `json:"owner,omitempty"`
	PaymentIntent string  `json:"paymentIntent,omitempty"`
	SDK           *string `json:"sdk,omitempty"`
	StripeAccount string  `json:"stripeAccount,omitempty"`
	Type          string  `json:"type"`
	// malformedAccount is the stored stripeAccount when it is not a string, so
	// the account the charge was sent to is unknown. It is written back as is.
	malformedAccount json.RawMessage
}

func (r chargeRecord) encode() string {
	var record any = r
	if r.malformedAccount != nil {
		record = struct {
			chargeRecord
			StripeAccount json.RawMessage `json:"stripeAccount"`
		}{r, r.malformedAccount}
	}
	value, _ := json.Marshal(record)
	return string(value)
}

// parseRecord decodes a charge record, as mppx's isLive, reporting false
// when value is not one or has expired at now. An sdk that is not a string
// is left out.
func parseRecord(value string, now time.Time) (chargeRecord, bool) {
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(value), &raw) != nil {
		return chargeRecord{}, false
	}
	var record chargeRecord
	var expires float64
	if json.Unmarshal(raw["expires"], &expires) != nil || expires <= float64(now.UnixMilli()) {
		return chargeRecord{}, false
	}
	record.Expires = int64(expires)
	_ = json.Unmarshal(raw["type"], &record.Type)
	_ = json.Unmarshal(raw["paymentIntent"], &record.PaymentIntent)
	// null, as mppx reads it, is no account.
	if account := raw["stripeAccount"]; len(account) > 0 && json.Unmarshal(account, &record.StripeAccount) != nil {
		record.malformedAccount = account
	}
	// Only a JSON string is an SDK identifier: null, as mppx reads it, is none.
	if value := raw["sdk"]; len(value) > 0 && value[0] == '"' {
		var sdk string
		if json.Unmarshal(value, &sdk) == nil {
			record.SDK = &sdk
		}
	}
	switch record.Type {
	case recordPending, recordServed:
	case recordReserved:
		var lease float64
		if json.Unmarshal(raw["lease"], &lease) != nil || json.Unmarshal(raw["owner"], &record.Owner) != nil {
			return chargeRecord{}, false
		}
		record.Lease = int64(lease)
	default:
		return chargeRecord{}, false
	}
	return record, true
}

// chargeKey is the Store key of one Credential's charge: its Challenge and a
// digest of its Shared Payment Token, the scope of its idempotency key.
func chargeKey(challengeID, spt string) string {
	sum := sha256.Sum256([]byte(challengeID + ":" + spt))
	return "mppx:stripe:charge:0x" + hex.EncodeToString(sum[:])
}

// recordExpiry is when a charge record expires: a minute after the
// Challenge does, but no later than Stripe keeps the idempotency key.
func recordExpiry(challengeExpires string, now time.Time) time.Time {
	limit := now.Add(idempotencyWindow)
	expires, err := mpp.ParseExpires(challengeExpires)
	if err != nil || expires.Add(recordGrace).After(limit) {
		return limit
	}
	return expires.Add(recordGrace)
}

// reservation is a reserved charge: this request's own reservation (owner
// set), or a charge an earlier request left pending (owner empty), with the
// PaymentIntent, SDK identifier and Connect account recorded for it.
type reservation struct {
	expires       time.Time
	owner         string
	lease         time.Time
	paymentIntent string
	sdk           *string
	stripeAccount string
}

// newOwner returns a random request ID.
func newOwner() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// chargeData is what a charge record keeps besides its state: the
// PaymentIntent, SDK identifier and Connect account recorded for the charge.
type chargeData struct {
	paymentIntent string
	sdk           *string
	stripeAccount string
	// malformedAccount is the record's account when it is not a string.
	malformedAccount json.RawMessage
}

// chargeCodec is the replayledger.Codec of mppx's charge record JSON.
type chargeCodec struct{}

func (chargeCodec) Encode(e replayledger.Entry[chargeData]) string {
	record := chargeRecord{
		Expires:       e.Expires.UnixMilli(),
		PaymentIntent: e.Data.paymentIntent,
		SDK:           e.Data.sdk,
		StripeAccount: e.Data.stripeAccount,

		malformedAccount: e.Data.malformedAccount,
	}
	switch e.State {
	case replayledger.StateReserved:
		record.Type = recordReserved
		record.Lease = e.Lease.UnixMilli()
		record.Owner = e.Owner
	case replayledger.StatePending:
		record.Type = recordPending
	default:
		record.Type = recordServed
	}
	return record.encode()
}

func (chargeCodec) Decode(value string, now time.Time) (replayledger.Entry[chargeData], bool) {
	record, live := parseRecord(value, now)
	if !live {
		return replayledger.Entry[chargeData]{}, false
	}
	entry := replayledger.Entry[chargeData]{
		Expires: time.UnixMilli(record.Expires),
		Data: chargeData{
			paymentIntent:    record.PaymentIntent,
			sdk:              record.SDK,
			stripeAccount:    record.StripeAccount,
			malformedAccount: record.malformedAccount,
		},
	}
	switch record.Type {
	case recordReserved:
		// A reservation has no PaymentIntent: it is sent to Stripe after.
		entry.State, entry.Owner, entry.Lease = replayledger.StateReserved, record.Owner, time.UnixMilli(record.Lease)
		entry.Data.paymentIntent = ""
	case recordPending:
		entry.State = replayledger.StatePending
	default:
		entry.State = replayledger.StateServed
	}
	return entry, true
}

// records is the replay ledger of the Intent's charge records.
func (i *Intent) records() *replayledger.Records[chargeData] {
	return replayledger.NewRecords[chargeData](i.store, chargeCodec{})
}

// reserve reserves a Credential's charge before it is sent to Stripe, in one
// store.Update, as mppx's reserve. It returns this request's reservation, or
// the pending charge an earlier request left: the only case in which
// Stripe's replayed result can pay for this request. A Credential already
// served is a replay, one reserved by a request still in flight is already
// being processed, and a Store error stops the charge before Stripe sees it.
// A reservation whose lease ran out (its request crashed, or couldn't record
// a success) becomes pending.
func (i *Intent) reserve(ctx context.Context, key, challengeID, challengeExpires, stripeAccount, sdk string) (*reservation, error) {
	expires := recordExpiry(challengeExpires, time.Now())
	owner, err := newOwner()
	if err != nil {
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}
	lease := time.Now().Add(leaseDuration)
	entry, disposition, err := i.records().Reserve(ctx, key, owner, lease, expires, chargeData{sdk: &sdk, stripeAccount: stripeAccount})
	if err != nil {
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}
	switch disposition {
	case replayledger.Reserved:
		return &reservation{expires: entry.Expires, owner: owner, lease: lease, sdk: &sdk, stripeAccount: stripeAccount}, nil
	case replayledger.Recovering:
		if entry.Data.malformedAccount != nil {
			// The record can't name the account to read the charge on, and the
			// platform isn't it: the charge stays pending, its account kept,
			// without asking Stripe, as in mppx.
			return nil, chargeFailure(challengeID, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, nil))
		}
		return &reservation{
			expires:       entry.Expires,
			paymentIntent: entry.Data.paymentIntent,
			sdk:           entry.Data.sdk,
			stripeAccount: entry.Data.stripeAccount,
		}, nil
	case replayledger.AlreadyServed:
		return nil, mpp.ErrCredentialReplayed("Payment has already been processed")
	default:
		return nil, mpp.ErrCredentialReplayed("Payment is already being processed")
	}
}

// release deletes a Credential's record once Stripe has definitively not
// charged for it, as mppx's release: this request's own reservation (owner
// set) or, when recovering, the pending record.
func (i *Intent) release(ctx context.Context, key, owner string) {
	i.records().Release(ctx, key, owner)
}

// unsettled answers a charge whose outcome is unknown with
// payment-outcome-unknown caused by err, and records the charge as pending
// in one store.Update, with its PaymentIntent when known, so the same
// Credential sent again recovers Stripe's result, as mppx's unsettled. The
// answer carries Retry-After when the record was written and a retry can
// land before the Challenge or the record expires. A pending record keeps
// its expiry, the Connect account the charge was first sent to, the SDK
// identifier its create was sent with and any PaymentIntent it has; a lost
// record is rebuilt from this request's (r's expiry, stripeAccount and
// sentSDK).
func (i *Intent) unsettled(ctx context.Context, key string, r *reservation, stripeAccount string, sentSDK *string, challenge mpp.ChallengeEcho, err *ChargeError) error {
	answer := chargeFailure(challenge.ID, err)
	kept, updateErr := i.records().MarkUnknown(ctx, key, func(current replayledger.Entry[chargeData], live bool) replayledger.Entry[chargeData] {
		pending := replayledger.Entry[chargeData]{
			Expires: r.expires,
			Data:    chargeData{sdk: sentSDK, stripeAccount: stripeAccount},
		}
		if live {
			pending.Expires, pending.Data = current.Expires, current.Data
			pending.Data.paymentIntent = ""
		}
		if live && current.State == replayledger.StatePending {
			pending.Data.paymentIntent = current.Data.paymentIntent
		}
		if pending.Data.paymentIntent == "" {
			pending.Data.paymentIntent = err.Stripe.PaymentIntent
		}
		return pending
	})
	if updateErr != nil || kept.IsZero() {
		return answer
	}
	i.dropExpired(key, kept)
	return withRetryAfter(answer, retryAfter, challenge.Expires, kept)
}

// claim claims a success for its request, once, as mppx's claim: the
// Credential's record becomes served unless it already is, which makes this
// request a replay, and a served record is given its expiry in the Store's
// backend (mppx's expireServed). When the record can't be written, the
// request gets payment-outcome-unknown with Retry-After for when its record
// can be recovered: after the reservation's lease, or at once when the charge
// was already pending.
func (i *Intent) claim(ctx context.Context, key string, r *reservation, paymentIntentID string, challenge mpp.ChallengeEcho) error {
	claimed, err := i.records().Commit(ctx, key, r.expires)
	if err != nil {
		i.dropExpired(key, r.expires)
		wait := retryAfter
		if r.owner != "" {
			wait = time.Until(r.lease)
		}
		answer := chargeFailure(challenge.ID, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{
			PaymentIntent: paymentIntentID,
			Status:        "succeeded",
		}, err))
		return withRetryAfter(answer, wait, challenge.Expires, r.expires)
	}
	if !claimed {
		return mpp.ErrCredentialReplayed("Payment has already been processed")
	}
	return nil
}

// dropExpired, with a store.MemoryStore, deletes a record left
// pending or reserved once it expires, as mppx's dropExpired. Other Stores
// keep it until the key is written again or their own cleanup runs.
func (i *Intent) dropExpired(key string, expires time.Time) {
	if !i.inMemory {
		return
	}
	i.records().DropAfter(key, expires)
}

// withRetryAfter adds Retry-After to answer when a retry after wait can
// still land before the Challenge and the record expire.
func withRetryAfter(answer *mpp.PaymentError, wait time.Duration, challengeExpires string, recordExpires time.Time) error {
	wait = max(wait, 0)
	deadline := recordExpires
	if expires, err := mpp.ParseExpires(challengeExpires); err == nil && expires.Before(deadline) {
		deadline = expires
	}
	seconds := (wait + time.Second - 1) / time.Second * time.Second
	if !time.Now().Add(seconds).Before(deadline) {
		return answer
	}
	return answer.WithRetryAfter(wait)
}

// statusError is the error for a PaymentIntent that did not succeed: unknown
// while it may still charge.
func statusError(id, status string, err error) *ChargeError {
	code := CodeOutcomeUnknown
	if notChargedStatuses[status] {
		code = CodePaymentFailed
	}
	return newChargeError(code, ChargeErrorDetails{PaymentIntent: id, Status: status}, err)
}

// settles reports whether a refusal answering a resent Credential also
// settles the earlier request's charge as not made: Stripe replayed the
// earlier request's refusal, or ran this request (a 400 or 402), which it
// would not do had the earlier request run with the same idempotency key.
func settles(err *ChargeError) bool {
	return err.Outcome == OutcomeNotCharged &&
		(err.Stripe.Replayed || err.Stripe.StatusCode == http.StatusBadRequest || err.Stripe.StatusCode == http.StatusPaymentRequired)
}

// retrievePaymentIntent reads a PaymentIntent's current status on the
// Connect account it was created on (empty for the platform).
func (i *Intent) retrievePaymentIntent(ctx context.Context, id, stripeAccount string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, i.apiBase+"/v1/payment_intents/"+url.PathEscape(id), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(i.secretKey+":")))
	req.Header.Set("Stripe-Version", stripe.PreviewVersion)
	if stripeAccount != "" {
		req.Header.Set("Stripe-Account", stripeAccount)
	}
	resp, err := i.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("stripe PaymentIntent retrieve failed: HTTP %d", resp.StatusCode)
	}
	var intent paymentIntent
	if err := json.Unmarshal(body, &intent); err != nil || intent.Status == "" {
		return "", errors.New("malformed Stripe PaymentIntent response")
	}
	return intent.Status, nil
}

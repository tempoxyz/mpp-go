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

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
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
}

func (r chargeRecord) encode() string {
	value, _ := json.Marshal(r)
	return string(value)
}

// parseRecord decodes a charge record, reporting false when value is not
// one or has expired at now. An sdk that is not a string is left out.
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
	_ = json.Unmarshal(raw["stripeAccount"], &record.StripeAccount)
	// Only a JSON string is an SDK identifier: null, as mppx reads it, is none.
	if value := raw["sdk"]; len(value) > 0 && value[0] == '"' {
		var sdk string
		if json.Unmarshal(value, &sdk) == nil {
			record.SDK = &sdk
		}
	}
	switch record.Type {
	case recordPending, recordServed:
		_ = json.Unmarshal(raw["owner"], &record.Owner)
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

// servedKey is the key whose putIfAbsent claims a Credential's success for
// one request.
func servedKey(key string) string {
	return key + ":served"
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

// put stores a record with a TTL ending at expires, as mppx's put with
// ttlMs, or without one when expires has passed.
func (i *Intent) put(ctx context.Context, key, value string, expires time.Time) error {
	return i.store.Put(ctx, key, value, recordTTL(expires)...)
}

// putIfAbsent stores a record only when key is unused, in one store.Update,
// and reports whether it did. A record it stores is then given its TTL with
// put; if that write fails, the record keeps its own expiry, which every
// reader checks.
func (i *Intent) putIfAbsent(ctx context.Context, key, value string, expires time.Time) (bool, error) {
	stored, err := store.Update[bool](ctx, i.store, key, func(_ string, exists bool) (store.Change, error) {
		if exists {
			return store.Change{Result: false}, nil
		}
		return store.Change{Op: store.ChangeSet, Value: value, Result: true}, nil
	})
	if err != nil || !stored {
		return stored, err
	}
	_ = i.put(ctx, key, value, expires)
	return true, nil
}

// recordTTL returns the Put options that expire a record at expires, or none
// when expires has passed.
func recordTTL(expires time.Time) []store.PutOptions {
	if ttl := time.Until(expires); ttl > 0 {
		return []store.PutOptions{{TTL: ttl}}
	}
	return nil
}

// reserve reserves a Credential's charge before it is sent to Stripe, as
// mppx's reserve. It returns this request's reservation, or the pending
// charge an earlier request left: the only case in which Stripe's replayed
// result can pay for this request. A reservation whose lease ran out counts
// as pending; it is left as stored rather than rewritten from a snapshot,
// which could erase a PaymentIntent its request records meanwhile. A
// Credential already served is a replay, one reserved by a request still in
// flight is already being processed, and a Store error stops the charge
// before Stripe sees it. A record that expired is answered as an expired
// payment and left for the Store's expiry or a later write to remove.
func (i *Intent) reserve(ctx context.Context, key, challengeExpires, stripeAccount, sdk string) (*reservation, error) {
	expires := recordExpiry(challengeExpires, time.Now())
	owner, err := newOwner()
	if err != nil {
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}
	lease := time.Now().Add(leaseDuration)
	value := chargeRecord{
		Expires:       expires.UnixMilli(),
		Lease:         lease.UnixMilli(),
		Owner:         owner,
		SDK:           &sdk,
		StripeAccount: stripeAccount,
		Type:          recordReserved,
	}.encode()
	// A record removed before it could be read is reserved again.
	for range 3 {
		reserved, err := i.putIfAbsent(ctx, key, value, expires)
		if err != nil {
			return nil, mpp.ErrInternalPayment().WithCause(err)
		}
		if reserved {
			return &reservation{expires: expires, owner: owner, lease: lease, sdk: &sdk, stripeAccount: stripeAccount}, nil
		}
		current, exists, err := i.store.Get(ctx, key)
		if err != nil {
			return nil, mpp.ErrInternalPayment().WithCause(err)
		}
		if !exists {
			continue
		}
		now := time.Now()
		record, live := parseRecord(current, now)
		if !live {
			return nil, mpp.ErrPaymentExpired(challengeExpires)
		}
		recordExpires := time.UnixMilli(record.Expires)
		switch record.Type {
		case recordServed:
			return nil, mpp.ErrCredentialReplayed("Payment has already been processed")
		case recordReserved:
			if record.Owner == owner {
				// The write reported an error but stored this reservation.
				return &reservation{expires: expires, owner: owner, lease: lease, sdk: &sdk, stripeAccount: stripeAccount}, nil
			}
			if now.Before(time.UnixMilli(record.Lease)) {
				return nil, mpp.ErrCredentialReplayed("Payment is already being processed")
			}
			return &reservation{expires: recordExpires, sdk: record.SDK, stripeAccount: record.StripeAccount}, nil
		default:
			return &reservation{expires: recordExpires, paymentIntent: record.PaymentIntent, sdk: record.SDK, stripeAccount: record.StripeAccount}, nil
		}
	}
	return nil, mpp.ErrInternalPayment().WithCause(errors.New("stripe charge: the charge record kept changing"))
}

// release deletes a Credential's record once Stripe has definitively not
// charged for it: this request's own reservation (owner set) or, when
// recovering, the pending record or a reservation whose lease ran out.
func (i *Intent) release(ctx context.Context, key, owner string) {
	current, exists, err := i.store.Get(ctx, key)
	if err != nil || !exists {
		return
	}
	now := time.Now()
	record, live := parseRecord(current, now)
	if !live {
		return
	}
	if owner != "" && (record.Type != recordReserved || record.Owner != owner) {
		return
	}
	lapsed := record.Type == recordReserved && !now.Before(time.UnixMilli(record.Lease))
	if owner == "" && record.Type != recordPending && !lapsed {
		return
	}
	_ = i.store.Delete(ctx, key)
}

// unsettled answers a charge whose outcome is unknown with
// payment-outcome-unknown caused by err, and records the charge as pending,
// with its PaymentIntent when known, so the same Credential sent again
// recovers Stripe's result. The answer carries Retry-After when the record
// was written and a retry can land before the Challenge or the record
// expires. A pending record keeps its expiry, Connect account, SDK
// identifier and PaymentIntent, and takes this request's PaymentIntent only
// when it names the account the charge was sent to (r.stripeAccount); a lost
// record is rebuilt from this request's, on that account.
func (i *Intent) unsettled(ctx context.Context, key string, r *reservation, sentSDK *string, challenge mpp.ChallengeEcho, err *ChargeError) error {
	answer := chargeFailure(challenge.ID, err)
	record := chargeRecord{
		Expires:       r.expires.UnixMilli(),
		PaymentIntent: err.Stripe.PaymentIntent,
		SDK:           sentSDK,
		StripeAccount: r.stripeAccount,
		Type:          recordPending,
	}
	current, exists, getErr := i.store.Get(ctx, key)
	if getErr != nil {
		return answer
	}
	if exists {
		if live, ok := parseRecord(current, time.Now()); ok {
			if live.Type == recordServed {
				return answer
			}
			if live.StripeAccount != r.stripeAccount {
				record.PaymentIntent = ""
			}
			record.Expires, record.SDK, record.StripeAccount = live.Expires, live.SDK, live.StripeAccount
			if live.Type == recordPending && live.PaymentIntent != "" {
				record.PaymentIntent = live.PaymentIntent
			}
		}
	}
	expires := time.UnixMilli(record.Expires)
	if i.put(ctx, key, record.encode(), expires) != nil {
		return answer
	}
	return withRetryAfter(answer, retryAfter, challenge.Expires, expires)
}

// claim claims a success for its request, once, as mppx's claim: the first
// putIfAbsent of the Credential's served key wins, and any later one makes
// the request a replay. A claim whose write did not report success but
// stored this request's owner is still won. A success that arrives after its
// record expired is still claimed, with a marker kept for recordGrace, as
// mppx's claim writes it. When the claim can't be written, the charge is
// recorded as pending with its PaymentIntent and the request gets
// payment-outcome-unknown with Retry-After, so a resend reads the
// PaymentIntent and is served once; if that write fails too, Retry-After
// waits for the reservation's lease.
func (i *Intent) claim(ctx context.Context, key string, r *reservation, paymentIntentID string, challenge mpp.ChallengeEcho) error {
	owner, err := newOwner()
	if err == nil {
		expires := r.expires
		if floor := time.Now().Add(recordGrace); expires.Before(floor) {
			expires = floor
		}
		served := chargeRecord{Expires: expires.UnixMilli(), Owner: owner, Type: recordServed}.encode()
		var claimed bool
		claimed, err = i.putIfAbsent(ctx, servedKey(key), served, expires)
		if err != nil || !claimed {
			if current, exists, getErr := i.store.Get(ctx, servedKey(key)); getErr == nil && exists {
				if record, ok := parseRecord(current, time.Now()); ok && record.Owner == owner {
					claimed, err = true, nil
				}
			}
		}
		if err == nil {
			if !claimed {
				return mpp.ErrCredentialReplayed("Payment has already been processed")
			}
			// The record refuses later copies of the Credential before they
			// reach Stripe. The served key already decided the claim.
			_ = i.put(ctx, key, chargeRecord{Expires: expires.UnixMilli(), Type: recordServed}.encode(), expires)
			return nil
		}
	}
	answer := chargeFailure(challenge.ID, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{
		PaymentIntent: paymentIntentID,
		Status:        "succeeded",
	}, err))
	wait := retryAfter
	pending := chargeRecord{
		Expires:       r.expires.UnixMilli(),
		PaymentIntent: paymentIntentID,
		SDK:           r.sdk,
		StripeAccount: r.stripeAccount,
		Type:          recordPending,
	}
	if i.put(ctx, key, pending.encode(), r.expires) != nil && r.owner != "" {
		wait = time.Until(r.lease)
	}
	return withRetryAfter(answer, wait, challenge.Expires, r.expires)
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

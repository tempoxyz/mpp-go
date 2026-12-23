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
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/tempoxyz/mpp-go/internal/expiring"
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

// reserve reserves a Credential's charge before it is sent to Stripe, in one
// store.Update, as mppx's reserve. It returns this request's reservation, or
// the pending charge an earlier request left: the only case in which
// Stripe's replayed result can pay for this request. A Credential already
// served is a replay, one reserved by a request still in flight is already
// being processed, and a Store error stops the charge before Stripe sees it.
// A reservation whose lease ran out (its request crashed, or couldn't record
// a success) becomes pending.
func (i *Intent) reserve(ctx context.Context, key, challengeExpires, stripeAccount, sdk string) (*reservation, error) {
	expires := recordExpiry(challengeExpires, time.Now())
	owner, err := newOwner()
	if err != nil {
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}
	lease := time.Now().Add(leaseDuration)
	state, err := i.store.Update(ctx, key, func(current string, _ bool) (store.Change, error) {
		now := time.Now()
		record, live := parseRecord(current, now)
		switch {
		case !live:
			return store.Change{
				Op: store.ChangeSet,
				Value: chargeRecord{
					Expires:       expires.UnixMilli(),
					Lease:         lease.UnixMilli(),
					Owner:         owner,
					SDK:           &sdk,
					StripeAccount: stripeAccount,
					Type:          recordReserved,
				}.encode(),
				Result: &reservation{expires: expires, owner: owner, lease: lease, sdk: &sdk, stripeAccount: stripeAccount},
			}, nil
		case record.Type == recordReserved && record.Lease <= now.UnixMilli():
			return store.Change{
				Op: store.ChangeSet,
				Value: chargeRecord{
					Expires:       record.Expires,
					SDK:           record.SDK,
					StripeAccount: record.StripeAccount,
					Type:          recordPending,
				}.encode(),
				Result: &reservation{expires: time.UnixMilli(record.Expires), sdk: record.SDK, stripeAccount: record.StripeAccount},
			}, nil
		case record.Type == recordPending:
			return store.Change{Result: &reservation{
				expires:       time.UnixMilli(record.Expires),
				paymentIntent: record.PaymentIntent,
				sdk:           record.SDK,
				stripeAccount: record.StripeAccount,
			}}, nil
		default:
			return store.Change{Result: record.Type}, nil
		}
	})
	if err != nil {
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}
	switch state := state.(type) {
	case *reservation:
		return state, nil
	case string:
		if state == recordServed {
			return nil, mpp.ErrCredentialReplayed("Payment has already been processed")
		}
		return nil, mpp.ErrCredentialReplayed("Payment is already being processed")
	default:
		return nil, mpp.ErrInternalPayment().WithCause(fmt.Errorf("stripe charge: unexpected reservation result %T", state))
	}
}

// release deletes a Credential's record once Stripe has definitively not
// charged for it, as mppx's release: this request's own reservation (owner
// set) or, when recovering, the pending record.
func (i *Intent) release(ctx context.Context, key, owner string) {
	_, _ = i.store.Update(ctx, key, func(current string, _ bool) (store.Change, error) {
		record, live := parseRecord(current, time.Now())
		mine := record.Type == recordPending
		if owner != "" {
			mine = record.Type == recordReserved && record.Owner == owner
		}
		if live && mine {
			return store.Change{Op: store.ChangeDelete}, nil
		}
		return store.Change{}, nil
	})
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
	kept, updateErr := store.Update[time.Time](ctx, i.store, key, func(current string, _ bool) (store.Change, error) {
		record, live := parseRecord(current, time.Now())
		if live && record.Type == recordServed {
			return store.Change{}, nil
		}
		pending := chargeRecord{
			Expires:       r.expires.UnixMilli(),
			SDK:           sentSDK,
			StripeAccount: stripeAccount,
			Type:          recordPending,
		}
		if live {
			pending.Expires, pending.SDK, pending.StripeAccount = record.Expires, record.SDK, record.StripeAccount
		}
		if live && record.Type == recordPending {
			pending.PaymentIntent = record.PaymentIntent
		}
		if pending.PaymentIntent == "" {
			pending.PaymentIntent = err.Stripe.PaymentIntent
		}
		return store.Change{Op: store.ChangeSet, Value: pending.encode(), Result: time.UnixMilli(pending.Expires)}, nil
	})
	if updateErr != nil || kept.IsZero() {
		return answer
	}
	i.dropExpired(key, kept)
	return withRetryAfter(answer, retryAfter, challenge.Expires, kept)
}

// claim claims a success for its request, once, as mppx's claim: the
// Credential's record becomes served unless it already is, which makes this
// request a replay. When the record can't be written, the request gets
// payment-outcome-unknown with Retry-After for when its record can be
// recovered: after the reservation's lease, or at once when the charge was
// already pending.
func (i *Intent) claim(ctx context.Context, key string, r *reservation, paymentIntentID string, challenge mpp.ChallengeEcho) error {
	served := chargeRecord{Expires: r.expires.UnixMilli(), Type: recordServed}.encode()
	claimed, err := store.Update[bool](ctx, i.store, key, func(current string, _ bool) (store.Change, error) {
		if record, live := parseRecord(current, time.Now()); live && record.Type == recordServed {
			return store.Change{Result: false}, nil
		}
		return store.Change{Op: store.ChangeSet, Value: served, Result: true}, nil
	})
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
	i.expireServed(ctx, key, served, r.expires)
	return nil
}

// expireServed gives a served record its expiry in the Store's backend, so
// the Store can reclaim it, as mppx's expireServed. Served is final (nothing
// moves a record out of it), so writing it again can't undo a transition.
func (i *Intent) expireServed(ctx context.Context, key, served string, expires time.Time) {
	ttl := time.Until(expires)
	if ttl <= 0 {
		return
	}
	if err := i.store.Put(expiring.WithOwnExpiry(ctx), key, served, store.PutOptions{TTL: ttl}); err != nil {
		slog.Error("mpp: stripe charge record failed", "error", err)
	}
}

// dropExpired, with the default in-memory Store, deletes a record left
// pending or reserved once it expires, as mppx's dropExpired. Other Stores
// keep it until the key is written again or their own cleanup runs.
func (i *Intent) dropExpired(key string, expires time.Time) {
	if !i.defaultStore {
		return
	}
	time.AfterFunc(time.Until(expires)+time.Millisecond, func() {
		_, _ = i.store.Update(context.Background(), key, func(current string, ok bool) (store.Change, error) {
			if _, live := parseRecord(current, time.Now()); ok && !live {
				return store.Change{Op: store.ChangeDelete}, nil
			}
			return store.Change{}, nil
		})
	})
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

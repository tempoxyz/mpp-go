package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// The Limit of a client.PaymentLimitExceededError whose Reason is "count".
const (
	limitMaxPayments = "maxPayments"
	limitMaxResends  = "maxResends"
)

type (
	maxPaymentsKey struct{}
	maxResendsKey  struct{}
)

// WithMaxPayments returns a context whose tool calls use n instead of the
// configured Config.MaxPayments, as mppx's per-call maxPayments option. Each
// call counts afresh. A negative n fails the call before the tool is called.
func WithMaxPayments(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, maxPaymentsKey{}, n)
}

// WithMaxResends returns a context whose tool calls use n instead of the
// configured Config.MaxResends, as mppx's per-call maxResends option. Each
// call counts afresh. A negative n fails the call before the tool is called.
func WithMaxResends(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, maxResendsKey{}, n)
}

// callLimits counts the new and resent Credentials of one tool call against
// its limits, as mppx's McpClient. createCredential changes it only while it
// holds its lock.
type callLimits struct {
	maxPayments, maxResends *int

	// payments counts the Credentials created in the call, or that failed to
	// be created after funds may have moved, and those a hook returned.
	payments int
	// resends counts the Credentials sent again in the call.
	resends int
	// sent holds the Credentials sent in the call and not refused, by the key
	// of the Challenge each pays. It is only filled when a limit is set.
	sent map[string]*mpp.Credential
	// own and ownErr are what the method created for the Challenge being
	// paid: own is a copy, since a hook may change the one it gets.
	own    *mpp.Credential
	ownErr error
	// exceeded names the limit that stopped the call.
	exceeded string
	// unsent is a Credential created but not sent when a limit stopped the
	// call.
	unsent *mpp.Credential
}

// callLimits returns the limits of a tool call made with ctx: its innermost
// WithMaxPayments and WithMaxResends, else the configured ones.
func (config *Config) callLimits(ctx context.Context) (*callLimits, error) {
	limits := &callLimits{maxPayments: config.MaxPayments, maxResends: config.MaxResends}
	if err := limits.check(); err != nil {
		return nil, err
	}
	if n, ok := ctx.Value(maxPaymentsKey{}).(int); ok {
		limits.maxPayments = &n
	}
	if n, ok := ctx.Value(maxResendsKey{}).(int); ok {
		limits.maxResends = &n
	}
	if err := limits.check(); err != nil {
		return nil, err
	}
	if limits.limited() {
		limits.sent = map[string]*mpp.Credential{}
	}
	return limits, nil
}

func (l *callLimits) check() error {
	if l.maxPayments != nil && *l.maxPayments < 0 {
		return fmt.Errorf("mpp: MaxPayments must be a non-negative integer, got %d", *l.maxPayments)
	}
	if l.maxResends != nil && *l.maxResends < 0 {
		return fmt.Errorf("mpp: MaxResends must be a non-negative integer, got %d", *l.maxResends)
	}
	return nil
}

func (l *callLimits) limited() bool { return l.maxPayments != nil || l.maxResends != nil }

// mayPay reports whether the call may make another payment, and otherwise
// records that maxPayments stopped it.
func (l *callLimits) mayPay() bool {
	if l.maxPayments != nil && l.payments >= *l.maxPayments {
		l.exceeded = limitMaxPayments
		return false
	}
	return true
}

// resend counts a Credential about to be sent again. It reports false, and
// records that maxResends stopped the call, when the call may send none.
func (l *callLimits) resend() bool {
	if l.maxResends != nil && l.resends >= *l.maxResends {
		l.exceeded = limitMaxResends
		return false
	}
	l.resends++
	return true
}

// create runs create, which creates the method's Credential, counting the
// payment from the moment it starts. One that failed is not counted, unless
// funds may have moved, so an OnChallenge hook may replace it.
func (l *callLimits) create(create func(failed func(error)) (*mpp.Credential, error)) (*mpp.Credential, error) {
	l.payments++
	moved := false
	credential, err := create(func(err error) { moved = moved || mayHaveMovedFunds(err) })
	if err != nil {
		if !moved {
			l.payments--
		}
		l.ownErr = err
		return credential, err
	}
	if l.limited() && credential != nil {
		// An error here is reported when the Credential is sent.
		l.own, _ = canonicalCredential(credential)
	}
	return credential, nil
}

// mayHaveMovedFunds reports whether funds may have moved although creating a
// Credential failed with err.
func mayHaveMovedFunds(err error) bool {
	var unknown *mppclient.PaymentOutcomeUnknownError
	return errors.Is(err, paymentctx.ErrSettlementPending) || errors.Is(err, paymentctx.ErrFundsMoved) || errors.As(err, &unknown)
}

// send records credential, in canonical form, as the one about to be sent for
// the Challenge key names. One an OnChallenge hook supplied counts as a
// payment of its own, unless it is the method's, however the hook encoded it.
// It reports false when that payment is over maxPayments: the method's
// Credential, or the error creating it, is then the one to reconcile.
func (l *callLimits) send(key string, credential *mpp.Credential) bool {
	if !l.limited() {
		return true
	}
	if l.own == nil || !samePayment(l.own, credential) {
		if !l.mayPay() {
			l.unsent = l.own
			return false
		}
		l.payments++
	}
	l.sent[key] = credential
	return true
}

// refuse forgets credential, which the server refused, so it is not sent
// again for its Challenge.
func (l *callLimits) refuse(credential *mpp.Credential) {
	maps.DeleteFunc(l.sent, func(_ string, sent *mpp.Credential) bool { return sent == credential })
}

// end returns the error a call ends with: err, or, when a limit stopped the
// call, a *client.PaymentLimitExceededError caused by err. last is the
// Credential the call sent last.
func (l *callLimits) end(err error, last *mpp.Credential) error {
	if l.exceeded == "" {
		return err
	}
	credential := last
	if l.unsent != nil {
		credential = l.unsent
	}
	return &mppclient.PaymentLimitExceededError{Limit: l.exceeded, Reason: "count", Credential: credential, Cause: err}
}

// canonicalCredential returns credential as its wire form reads.
func canonicalCredential(credential *mpp.Credential) (*mpp.Credential, error) {
	authorization, err := mpp.FormatCredential(credential)
	if err != nil {
		return nil, err
	}
	return mpp.ParseCredential(authorization)
}

// samePayment reports whether two canonical Credentials pay the same
// Challenge with the same payload.
func samePayment(a, b *mpp.Credential) bool {
	aKey, aErr := echoCredentialKey(a.Challenge)
	bKey, bErr := echoCredentialKey(b.Challenge)
	if aErr != nil || bErr != nil || aKey != bKey {
		return false
	}
	aPayload, aErr := json.Marshal(a.Payload)
	bPayload, bErr := json.Marshal(b.Payload)
	return aErr == nil && bErr == nil && bytes.Equal(aPayload, bPayload)
}

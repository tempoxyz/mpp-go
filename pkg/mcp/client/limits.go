package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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

// callCounts is what one tool call paid and sent. Payment layers stacked on
// one client share it, through the context of the call each hands the next, so
// the limits bound the call rather than each layer: the tightest one holds.
type callCounts struct {
	session *mcp.ClientSession

	mu                      sync.Mutex
	maxPayments, maxResends *int
	// payments counts the Credentials created in the call, or that failed to
	// be created after funds may have moved, and those a hook returned.
	payments int
	// resends counts the Credentials sent again in the call.
	resends int
	// sent holds the Credentials sent in the call, the caller's included, and
	// not refused, by the key of the Challenge each pays.
	sent map[string]sentCredential
	// last is the Credential the call sent last, the caller's included, which
	// the server's answer is about whichever layer sent it.
	last *mpp.Credential
}

// sentCredential is a Credential a tool call sent. attached reports that the
// caller set it on the call, rather than a payment layer creating it.
type sentCredential struct {
	*mpp.Credential
	attached bool
}

type callCountsKey struct{}

// callLimits checks one payment layer's part of a tool call against the
// call's limits, as mppx's McpClient. createCredential changes it only while
// it holds its lock.
type callLimits struct {
	counts *callCounts
	// given is the Credential on the call this layer got, from the caller or
	// an outer layer, as counts.sent holds it.
	given *mpp.Credential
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
// WithMaxPayments and WithMaxResends, else the configured ones. It joins the
// counts of the payment layer that handed the call to this one, if any. own is
// ctx for this layer's hooks and methods, whose tool calls count afresh, and
// next is ctx for the rest of this call.
func (config *Config) callLimits(ctx context.Context, session *mcp.ClientSession) (limits *callLimits, own, next context.Context, err error) {
	maxPayments, maxResends := config.MaxPayments, config.MaxResends
	if err := checkLimits(maxPayments, maxResends); err != nil {
		return nil, nil, nil, err
	}
	if n, ok := ctx.Value(maxPaymentsKey{}).(int); ok {
		maxPayments = &n
	}
	if n, ok := ctx.Value(maxResendsKey{}).(int); ok {
		maxResends = &n
	}
	if err := checkLimits(maxPayments, maxResends); err != nil {
		return nil, nil, nil, err
	}
	own = ctx
	counts, _ := ctx.Value(callCountsKey{}).(*callCounts)
	if counts != nil {
		own = context.WithValue(ctx, callCountsKey{}, (*callCounts)(nil))
	}
	if counts == nil || counts.session != session {
		counts = &callCounts{session: session, sent: map[string]sentCredential{}}
	}
	counts.mu.Lock()
	defer counts.mu.Unlock()
	counts.maxPayments = tightest(counts.maxPayments, maxPayments)
	counts.maxResends = tightest(counts.maxResends, maxResends)
	return &callLimits{counts: counts}, own, context.WithValue(own, callCountsKey{}, counts), nil
}

func checkLimits(maxPayments, maxResends *int) error {
	if maxPayments != nil && *maxPayments < 0 {
		return fmt.Errorf("mpp: MaxPayments must be a non-negative integer, got %d", *maxPayments)
	}
	if maxResends != nil && *maxResends < 0 {
		return fmt.Errorf("mpp: MaxResends must be a non-negative integer, got %d", *maxResends)
	}
	return nil
}

// tightest returns the lower of two limits, nil meaning none.
func tightest(a, b *int) *int {
	if a == nil || (b != nil && *b < *a) {
		return b
	}
	return a
}

// mayPay reports whether the call may make another payment, and otherwise
// records that maxPayments stopped it.
func (l *callLimits) mayPay() bool {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	return l.mayPayLocked()
}

func (l *callLimits) mayPayLocked() bool {
	if l.counts.maxPayments != nil && l.counts.payments >= *l.counts.maxPayments {
		l.exceeded = limitMaxPayments
		return false
	}
	return true
}

// pay counts a payment, unless mayPay reports false.
func (l *callLimits) pay() bool {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	if !l.mayPayLocked() {
		return false
	}
	l.counts.payments++
	return true
}

// release uncounts n payments that moved no funds.
func (l *callLimits) release(n int) {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	l.counts.payments -= n
}

// resend counts a Credential about to be sent again. It reports false, and
// records that maxResends stopped the call, when the call may send none.
func (l *callLimits) resend() bool {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	if l.counts.maxResends != nil && l.counts.resends >= *l.counts.maxResends {
		l.exceeded = limitMaxResends
		return false
	}
	l.counts.resends++
	return true
}

// create runs create, which creates the method's Credential, counting the
// payment from the moment it starts. One that failed is not counted, unless
// funds may have moved, so an OnChallenge hook may replace it. create calls
// failed with the error of each attempt, or nil.
func (l *callLimits) create(ctx context.Context, create func(ctx context.Context, failed func(error)) (*mpp.Credential, error)) (*mpp.Credential, error) {
	errReached := errors.New("mpp: tool call reached maxPayments")
	if !l.pay() {
		return nil, errReached
	}
	// A method asked again while its payment settles resumes that payment,
	// but makes another when it can't, such as when another call used it. It
	// asks for approval before each new payment: every one after the first
	// counts too. counted is how many of them the current attempt holds.
	counted, paying := 1, false
	ctx = paymentctx.WithAuthorize(ctx, func(context.Context, *big.Int) error {
		if paying {
			if !l.pay() {
				return errReached
			}
			counted++
		}
		paying = true
		return nil
	})
	var moved error
	credential, err := create(ctx, func(err error) {
		switch {
		case err == nil:
			return
		case mayHaveMovedFunds(err):
			moved = err
		default:
			l.release(counted)
		}
		counted = 0
	})
	if err != nil {
		// Nothing is left counted here unless no attempt was made.
		l.release(counted)
		if l.exceeded != "" && moved != nil {
			// Keep the payment left settling, which is the one to reconcile.
			err = errors.Join(err, moved)
		}
		l.ownErr = err
		return credential, err
	}
	if credential != nil {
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
	if (l.own == nil || !samePayment(l.own, credential)) && !l.pay() {
		l.unsent = l.own
		return false
	}
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	l.counts.sent[key] = sentCredential{Credential: credential}
	return true
}

// sentFor returns the Credential to send again for the Challenge key names:
// with a limit set, the one the call sent for it and the server did not
// refuse, else nil.
func (l *callLimits) sentFor(key string) *mpp.Credential {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	if l.counts.maxPayments == nil && l.counts.maxResends == nil {
		return nil
	}
	return l.counts.sent[key].Credential
}

// attachedFor reports whether credential, about to be sent for the Challenge
// key names, is one this layer did not create but got on its call, or the
// caller's: its unknown outcome is not this layer's to resend.
func (l *callLimits) attachedFor(key string, credential *mpp.Credential) bool {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	sent := l.counts.sent[key]
	return sent.Credential == credential && (sent.attached || credential == l.given)
}

// sending records credential as the one the call sent last.
func (l *callLimits) sending(credential *mpp.Credential) {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	l.counts.last = credential
}

// attached records credential, set on the call this layer got, as sent for the
// Challenge key names. It is no new payment. One no outer layer sent is the
// caller's.
func (l *callLimits) attached(key string, credential *mpp.Credential) {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	if sent, ok := l.counts.sent[key]; ok && samePayment(sent.Credential, credential) {
		l.given = sent.Credential
	} else {
		l.given = credential
		l.counts.sent[key] = sentCredential{Credential: credential, attached: true}
	}
	l.counts.last = l.given
}

// refuse forgets the Credential the call sent last, which the server refused,
// so it is not sent again for its Challenge.
func (l *callLimits) refuse() {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	if l.counts.last == nil {
		return
	}
	maps.DeleteFunc(l.counts.sent, func(_ string, sent sentCredential) bool { return samePayment(sent.Credential, l.counts.last) })
}

// end returns the error a call ends with: err, or, when a limit stopped the
// call, a *client.PaymentLimitExceededError caused by err, holding the
// Credential the call sent last, or the unsent one.
func (l *callLimits) end(err error) error {
	if l.exceeded == "" {
		return err
	}
	credential := l.unsent
	if credential == nil {
		l.counts.mu.Lock()
		credential = l.counts.last
		l.counts.mu.Unlock()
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

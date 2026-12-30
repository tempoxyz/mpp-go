package mcp_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	mcpclient "github.com/tempoxyz/mpp-go/pkg/mcp/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// numberedPayer numbers the Credentials it creates, so a Credential sent
// again is told apart from a new one for the same Challenge.
type numberedPayer struct {
	testClientMethod
	created int
	err     error
}

func (*numberedPayer) Name() string { return "tempo" }

func (p *numberedPayer) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	p.created++
	if p.err != nil {
		return nil, p.err
	}
	return challenge.NewCredential(map[string]any{"type": "transaction", "signature": fmt.Sprint(p.created)}), nil
}

// limitSession connects a client with config to a server that gives each call
// the next answer, and a result once they run out. sent returns the signature
// of each Credential the server got.
func limitSession(t *testing.T, config mcpclient.Config, answers ...error) (session *mcp.ClientSession, payer *numberedPayer, sent func() []string) {
	t.Helper()
	payer = &numberedPayer{}
	config.Methods = []client.Method{payer}
	var calls int
	var signatures []string
	srv := newServer(func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if credential, ok := req.Params.Meta[mpp.MCPCredentialMetaKey].(map[string]any); ok {
			payload, _ := credential["payload"].(map[string]any)
			signatures = append(signatures, fmt.Sprint(payload["signature"]))
		}
		calls++
		if calls <= len(answers) {
			return nil, answers[calls-1]
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "paid"}}}, nil
	})
	return connect(t, srv, mcpclient.Wrap(newClient(), config)), payer, func() []string { return signatures }
}

func requireLimit(t *testing.T, err error, limit string) *client.PaymentLimitExceededError {
	t.Helper()
	require.ErrorIs(t, err, client.ErrPaymentLimitExceeded)
	var exceeded *client.PaymentLimitExceededError
	require.ErrorAs(t, err, &exceeded)
	assert.Equal(t, limit, exceeded.Limit)
	assert.Equal(t, "count", exceeded.Reason)
	assert.ErrorContains(t, err, limit)
	return exceeded
}

func TestMCPCallLimits(t *testing.T) {
	a, b := roundChallenge(realm, "10000", "a"), roundChallenge(realm, "10000", "b")
	// The same ID with other terms.
	raised := roundChallenge(realm, "20000", "a")
	raised.ID = a.ID
	described := *a
	described.Description = "Pay again"

	ask := func(challenges ...*mpp.Challenge) error { return paymentRequiredError(t, "", challenges...) }
	problem := func(problemType mpp.ErrorType, challenges ...*mpp.Challenge) error {
		return paymentRequiredError(t, string(problemType), challenges...)
	}
	refusedByCode := func(challenge *mpp.Challenge) error {
		err := ask(challenge).(*jsonrpc.Error) //nolint:errorlint // built above
		err.Code = mpp.MCPPaymentVerificationFailedCode
		return err
	}

	for _, tt := range []struct {
		name                 string
		payments, resends    *int
		answers              []error
		wantSent             []string
		wantCreated          int
		wantLimit            string // "" when the call succeeds
		wantCredential       string // the signature the error holds
		wantReconciliation   bool
		wantHooks            int
		wantDefaultSignature []string // sent with no limits set
	}{
		{name: "same Challenge is a resend under maxPayments", payments: new(1), answers: []error{ask(a), ask(a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantHooks: 1, wantDefaultSignature: []string{"1", "2"}},
		{name: "same Challenge is a resend under maxResends", resends: new(1), answers: []error{ask(a), ask(a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantHooks: 1, wantDefaultSignature: []string{"1", "2"}},
		{name: "display fields are not terms", payments: new(1), answers: []error{ask(a), ask(&described)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantHooks: 1},
		{name: "payment-required problem is a resend", payments: new(1), answers: []error{ask(a), problem(mpp.ErrorTypePaymentRequired, a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantHooks: 1},
		{name: "maxResends reached", resends: new(1), answers: []error{ask(a), ask(a), ask(a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantLimit: "maxResends", wantCredential: "1", wantHooks: 1, wantDefaultSignature: []string{"1", "2", "3"}},
		{name: "new Challenge is a payment", payments: new(1), answers: []error{ask(a), ask(b)}, wantSent: []string{"1"}, wantCreated: 1, wantLimit: "maxPayments", wantCredential: "1", wantHooks: 1, wantDefaultSignature: []string{"1", "2"}},
		{name: "new Challenge is paid with only maxResends", resends: new(0), answers: []error{ask(a), ask(b)}, wantSent: []string{"1", "2"}, wantCreated: 2, wantHooks: 2},
		{name: "same ID with other terms is a payment", payments: new(1), answers: []error{ask(a), ask(raised)}, wantSent: []string{"1"}, wantCreated: 1, wantLimit: "maxPayments", wantCredential: "1", wantHooks: 1},
		{name: "same ID with other terms is not a resend", payments: new(2), resends: new(0), answers: []error{ask(a), ask(raised)}, wantSent: []string{"1", "2"}, wantCreated: 2, wantHooks: 2},
		{name: "refused Credential is replaced", payments: new(2), resends: new(0), answers: []error{ask(a), problem(mpp.ErrorTypeVerificationFailed, a)}, wantSent: []string{"1", "2"}, wantCreated: 2, wantHooks: 2},
		{name: "refused Credential needs a payment", payments: new(1), answers: []error{ask(a), problem(mpp.ErrorTypeVerificationFailed, a)}, wantSent: []string{"1"}, wantCreated: 1, wantLimit: "maxPayments", wantCredential: "1", wantHooks: 1},
		{name: "Credential refused by code is replaced", payments: new(2), resends: new(0), answers: []error{ask(a), refusedByCode(a)}, wantSent: []string{"1", "2"}, wantCreated: 2, wantHooks: 2},
		{name: "earlier Credential goes again", payments: new(2), answers: []error{ask(a), ask(b), ask(a)}, wantSent: []string{"1", "2", "1"}, wantCreated: 2, wantHooks: 2},
		{name: "refusing one Credential keeps another", payments: new(2), resends: new(1), answers: []error{ask(a), ask(b), problem(mpp.ErrorTypeVerificationFailed, a)}, wantSent: []string{"1", "2", "1"}, wantCreated: 2, wantHooks: 2},
		{name: "refused Credential stays refused", payments: new(2), answers: []error{ask(a), problem(mpp.ErrorTypeVerificationFailed, b), ask(a)}, wantSent: []string{"1", "2"}, wantCreated: 2, wantLimit: "maxPayments", wantCredential: "2", wantHooks: 2},
		{name: "maxPayments 0 pays nothing", payments: new(0), answers: []error{ask(a)}, wantLimit: "maxPayments"},
		{name: "resend after payment-expired", payments: new(1), resends: new(1), answers: []error{ask(a), problem(mpp.ErrorTypePaymentExpired, a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantHooks: 1},
		{name: "maxResends stops payment-expired", resends: new(0), answers: []error{ask(a), problem(mpp.ErrorTypePaymentExpired, a)}, wantSent: []string{"1"}, wantCreated: 1, wantLimit: "maxResends", wantCredential: "1", wantReconciliation: true, wantHooks: 1, wantDefaultSignature: []string{"1", "1"}},
		{name: "maxResends stops payment-outcome-unknown", resends: new(0), answers: []error{ask(a), problem(mpp.ErrorTypePaymentOutcomeUnknown)}, wantSent: []string{"1"}, wantCreated: 1, wantLimit: "maxResends", wantCredential: "1", wantReconciliation: true, wantHooks: 1, wantDefaultSignature: []string{"1", "1"}},
		{name: "maxResends stops a later offer after payment-outcome-unknown", resends: new(1), answers: []error{ask(a), problem(mpp.ErrorTypePaymentOutcomeUnknown), ask(a)}, wantSent: []string{"1", "1"}, wantCreated: 1, wantLimit: "maxResends", wantCredential: "1", wantReconciliation: true, wantHooks: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hooks := 0
			session, payer, sent := limitSession(t, mcpclient.Config{
				MaxPayments: tt.payments,
				MaxResends:  tt.resends,
				OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					hooks++
					return nil, nil
				},
			}, tt.answers...)

			result, err := callPremium(t.Context(), session, nil)
			if tt.wantLimit == "" {
				require.NoError(t, err)
				require.False(t, result.IsError)
			} else {
				exceeded := requireLimit(t, err, tt.wantLimit)
				var wireErr *jsonrpc.Error
				require.ErrorAs(t, exceeded.Cause, &wireErr, "the server's answer is the cause")
				if tt.wantCredential == "" {
					assert.Nil(t, exceeded.Credential)
				} else {
					require.NotNil(t, exceeded.Credential)
					assert.Equal(t, tt.wantCredential, exceeded.Credential.Payload["signature"])
				}
				var reconciliation *mcpclient.ReconciliationError
				if assert.Equal(t, tt.wantReconciliation, errors.As(err, &reconciliation)) && tt.wantReconciliation {
					assert.Equal(t, exceeded.Credential, reconciliation.Credential)
				}
			}
			assert.Equal(t, tt.wantSent, sent())
			assert.Equal(t, tt.wantCreated, payer.created)
			assert.Equal(t, tt.wantHooks, hooks, "a limit is checked before the hook runs")

			if tt.wantDefaultSignature != nil {
				session, _, sent := limitSession(t, mcpclient.Config{}, tt.answers...)
				_, err := callPremium(t.Context(), session, nil)
				require.NoError(t, err)
				assert.Equal(t, tt.wantDefaultSignature, sent(), "unchanged without limits")
			}
		})
	}
}

// Three Credentials at most are sent whatever the limits.
func TestMCPCallLimitsKeepRoundLimit(t *testing.T) {
	a := roundChallenge(realm, "10000", "a")
	ask := paymentRequiredError(t, "", a)
	session, payer, sent := limitSession(t, mcpclient.Config{MaxPayments: new(9), MaxResends: new(9)}, ask, ask, ask, ask, ask)
	_, err := callPremium(t.Context(), session, nil)
	require.True(t, mcpclient.IsPaymentRequiredError(err))
	assert.NotErrorIs(t, err, client.ErrPaymentLimitExceeded)
	assert.Equal(t, []string{"1", "1", "1"}, sent())
	assert.Equal(t, 1, payer.created)
}

func TestMCPCallLimitsPerCall(t *testing.T) {
	a, b := roundChallenge(realm, "10000", "a"), roundChallenge(realm, "10000", "b")
	askA, askB := paymentRequiredError(t, "", a), paymentRequiredError(t, "", b)

	t.Run("override the configured limits and count afresh", func(t *testing.T) {
		limit := 1
		session, payer, sent := limitSession(t, mcpclient.Config{MaxPayments: &limit}, askA, askB, askA, askB)
		limit = 9 // the configuration was copied
		_, err := callPremium(t.Context(), session, nil)
		requireLimit(t, err, "maxPayments")
		assert.Len(t, sent(), 1)

		ctx := mcpclient.WithMaxPayments(mcpclient.WithMaxPayments(t.Context(), 0), 2)
		_, err = callPremium(ctx, session, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, payer.created)
		assert.Len(t, sent(), 3)
	})

	t.Run("an unset limit falls back to the configured one", func(t *testing.T) {
		session, _, _ := limitSession(t, mcpclient.Config{MaxPayments: new(1)}, askA, askB)
		_, err := callPremium(mcpclient.WithMaxResends(t.Context(), 5), session, nil)
		requireLimit(t, err, "maxPayments")
	})

	t.Run("maxResends", func(t *testing.T) {
		session, _, sent := limitSession(t, mcpclient.Config{MaxResends: new(1)}, askA, askA)
		_, err := callPremium(mcpclient.WithMaxResends(t.Context(), 0), session, nil)
		requireLimit(t, err, "maxResends")
		assert.Equal(t, []string{"1"}, sent())
	})

	t.Run("negative limits fail before the tool is called", func(t *testing.T) {
		session, _, _ := limitSession(t, mcpclient.Config{}, askA)
		_, err := callPremium(mcpclient.WithMaxPayments(t.Context(), -1), session, nil)
		require.EqualError(t, err, "mpp: MaxPayments must be a non-negative integer, got -1")
		_, err = callPremium(mcpclient.WithMaxResends(t.Context(), -2), session, nil)
		require.EqualError(t, err, "mpp: MaxResends must be a non-negative integer, got -2")

		session, _, _ = limitSession(t, mcpclient.Config{MaxResends: new(-1)}, askA)
		_, err = callPremium(mcpclient.WithMaxResends(t.Context(), 1), session, nil)
		require.EqualError(t, err, "mpp: MaxResends must be a non-negative integer, got -1")
	})
}

func TestMCPCallLimitsCountHookCredentials(t *testing.T) {
	a, b := roundChallenge(realm, "10000", "a"), roundChallenge(realm, "10000", "b")
	askA, askB := paymentRequiredError(t, "", a), paymentRequiredError(t, "", b)
	type createFunc = func(context.Context) (*mpp.Credential, error)
	hookCredential := func(challenge *mpp.Challenge) *mpp.Credential {
		return challenge.NewCredential(map[string]any{"type": "transaction", "signature": "hook"})
	}

	t.Run("a hook's own Credential", func(t *testing.T) {
		hooks := 0
		session, payer, sent := limitSession(t, mcpclient.Config{
			MaxPayments: new(1),
			OnChallenge: func(_ context.Context, challenge *mpp.Challenge, _ createFunc) (*mpp.Credential, error) {
				hooks++
				return hookCredential(challenge), nil
			},
		}, askA, askA, askB)
		_, err := callPremium(t.Context(), session, nil)
		exceeded := requireLimit(t, err, "maxPayments")
		assert.Equal(t, "hook", exceeded.Credential.Payload["signature"])
		assert.Equal(t, []string{"hook", "hook"}, sent(), "sent again for the same Challenge")
		assert.Equal(t, 1, hooks)
		assert.Zero(t, payer.created)
	})

	t.Run("the created Credential encoded again counts once", func(t *testing.T) {
		session, _, sent := limitSession(t, mcpclient.Config{
			MaxPayments: new(1),
			OnChallenge: func(ctx context.Context, challenge *mpp.Challenge, create createFunc) (*mpp.Credential, error) {
				created, err := create(ctx)
				if err != nil {
					return nil, err
				}
				return challenge.NewCredential(map[string]any{"signature": created.Payload["signature"], "type": "transaction"}), nil
			},
		}, askA)
		_, err := callPremium(t.Context(), session, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"1"}, sent())
	})

	for name, replace := range map[string]func(challenge *mpp.Challenge, created *mpp.Credential) *mpp.Credential{
		"another Credential": func(challenge *mpp.Challenge, _ *mpp.Credential) *mpp.Credential { return hookCredential(challenge) },
		"the created one changed in place": func(_ *mpp.Challenge, created *mpp.Credential) *mpp.Credential {
			created.Payload["signature"] = "changed"
			return created
		},
	} {
		t.Run("a created Credential replaced by "+name+" counts twice", func(t *testing.T) {
			session, _, sent := limitSession(t, mcpclient.Config{
				MaxPayments: new(1),
				OnChallenge: func(ctx context.Context, challenge *mpp.Challenge, create createFunc) (*mpp.Credential, error) {
					created, err := create(ctx)
					if err != nil {
						return nil, err
					}
					return replace(challenge, created), nil
				},
			}, askA)
			_, err := callPremium(t.Context(), session, nil)
			exceeded := requireLimit(t, err, "maxPayments")
			require.NotNil(t, exceeded.Credential)
			assert.Equal(t, "1", exceeded.Credential.Payload["signature"], "the created Credential is the one to reconcile")
			assert.Empty(t, sent())
		})
	}

	for _, tt := range []struct {
		name  string
		err   error
		moved bool
	}{
		{name: "nothing moved", err: errors.New("insufficient balance")},
		{name: "still settling", err: fmt.Errorf("zone: %w", paymentctx.ErrSettlementPending), moved: true},
		{name: "funds may have moved", err: paymentctx.FundsMoved(errors.New("receipt missing")), moved: true},
	} {
		t.Run("a failed creation: "+tt.name, func(t *testing.T) {
			session, payer, sent := limitSession(t, mcpclient.Config{
				MaxPayments: new(1),
				OnChallenge: func(ctx context.Context, challenge *mpp.Challenge, create createFunc) (*mpp.Credential, error) {
					_, err := create(ctx)
					if err == nil {
						return nil, errors.New("created")
					}
					return hookCredential(challenge), nil
				},
			}, askA)
			payer.err = tt.err
			_, err := callPremium(t.Context(), session, nil)
			if !tt.moved {
				require.NoError(t, err)
				assert.Equal(t, []string{"hook"}, sent())
				return
			}
			exceeded := requireLimit(t, err, "maxPayments")
			require.ErrorIs(t, exceeded.Cause, tt.err)
			assert.Empty(t, sent())
		})
	}
}

// repayingPayer pays anew, asking for approval as the Tempo client does, on
// each of its first two attempts, and leaves the first payment settling.
type repayingPayer struct{ numberedPayer }

func (p *repayingPayer) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if err := paymentctx.Authorize(ctx, nil); err != nil {
		return nil, err
	}
	credential, err := p.numberedPayer.CreateCredential(ctx, challenge)
	if p.created == 1 {
		return nil, fmt.Errorf("first payment: %w", paymentctx.ErrSettlementPending)
	}
	return credential, err
}

// A method asked again while its payment settles that pays anew, rather than
// resuming that payment, makes another payment.
func TestMCPCallLimitsCountRepeatedPayments(t *testing.T) {
	ask := paymentRequiredError(t, "", roundChallenge(realm, "10000", "a"))
	for name, tt := range map[string]struct {
		limit *int
		paid  int
	}{
		"no limit": {paid: 2},
		"allowed":  {limit: new(2), paid: 2},
		"refused":  {limit: new(1), paid: 1},
	} {
		t.Run(name, func(t *testing.T) {
			payer := &repayingPayer{}
			server := &roundServer{}
			session := connect(t, server.serve(func(_ int, id string) error {
				if id == "" {
					return ask
				}
				return nil
			}), mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}, MaxPayments: tt.limit}))
			_, err := callPremium(t.Context(), session, nil)
			assert.Equal(t, tt.paid, payer.created)
			if tt.paid == 2 {
				require.NoError(t, err)
				return
			}
			exceeded := requireLimit(t, err, "maxPayments")
			require.ErrorContains(t, exceeded.Cause, "first payment", "the payment left settling is kept")
			assert.Len(t, server.received(), 1)
		})
	}
}

// failingRetryPayer leaves its first payment settling, then is approved to pay
// anew and fails before sending anything.
type failingRetryPayer struct{ repayingPayer }

func (p *failingRetryPayer) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	_, err := p.repayingPayer.CreateCredential(ctx, challenge)
	if err == nil {
		err = errors.New("insufficient balance")
	}
	return nil, err
}

// A later attempt that moved nothing gives back only its own count, so a
// hook's replacement needs a slot besides the payment left settling.
func TestMCPCallLimitsReleaseFailedRepeatedPayment(t *testing.T) {
	ask := paymentRequiredError(t, "", roundChallenge(realm, "10000", "a"))
	for limit, sends := range map[int]int{1: 0, 2: 1} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			payer := &failingRetryPayer{}
			server := &roundServer{}
			session := connect(t, server.serve(func(_ int, id string) error {
				if id == "" {
					return ask
				}
				return nil
			}), mcpclient.Wrap(newClient(), mcpclient.Config{
				Methods:     []client.Method{payer},
				MaxPayments: &limit,
				OnChallenge: func(ctx context.Context, challenge *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					if _, err := create(ctx); err == nil {
						return nil, errors.New("created")
					}
					return challenge.NewCredential(map[string]any{"type": "transaction", "signature": "hook"}), nil
				},
			}))
			_, err := callPremium(t.Context(), session, nil)
			assert.Len(t, server.received(), 1+sends)
			if sends == 1 {
				require.NoError(t, err)
				return
			}
			exceeded := requireLimit(t, err, "maxPayments")
			assert.ErrorContains(t, exceeded.Cause, "first payment", "the payment left settling is kept")
		})
	}
}

// A call canceled before the method is asked counts nothing.
func TestMCPCallLimitsReleaseUnattemptedPayment(t *testing.T) {
	ask := paymentRequiredError(t, "", roundChallenge(realm, "10000", "a"))
	session, payer, sent := limitSession(t, mcpclient.Config{
		MaxPayments: new(1),
		OnChallenge: func(ctx context.Context, challenge *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := create(canceled); err == nil {
				return nil, errors.New("created")
			}
			return challenge.NewCredential(map[string]any{"type": "transaction", "signature": "hook"}), nil
		},
	}, ask)
	_, err := callPremium(t.Context(), session, nil)
	require.NoError(t, err)
	assert.Zero(t, payer.created)
	assert.Equal(t, []string{"hook"}, sent())
}

// A Credential the caller attached is no new payment, and goes again for its
// Challenge as one the client sent does.
func TestMCPCallLimitsCallerCredential(t *testing.T) {
	a := roundChallenge(realm, "10000", "a")
	ask := paymentRequiredError(t, "", a)
	refusal := paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), a)
	for name, tt := range map[string]struct {
		config    mcpclient.Config
		answer    error
		wantSent  []string
		wantLimit string
	}{
		"no limits pay anew":           {answer: ask, wantSent: []string{"caller", "1"}},
		"sent again under maxPayments": {config: mcpclient.Config{MaxPayments: new(0)}, answer: ask, wantSent: []string{"caller", "caller"}},
		"maxResends stops it":          {config: mcpclient.Config{MaxResends: new(0)}, answer: ask, wantSent: []string{"caller"}, wantLimit: "maxResends"},
		"replaced once refused":        {config: mcpclient.Config{MaxPayments: new(1), MaxResends: new(0)}, answer: refusal, wantSent: []string{"caller", "1"}},
		"replacing it is a payment":    {config: mcpclient.Config{MaxPayments: new(0)}, answer: refusal, wantSent: []string{"caller"}, wantLimit: "maxPayments"},
	} {
		t.Run(name, func(t *testing.T) {
			session, _, sent := limitSession(t, tt.config, tt.answer)
			credential := a.NewCredential(map[string]any{"type": "transaction", "signature": "caller"})
			_, err := callPremium(t.Context(), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})
			if tt.wantLimit == "" {
				require.NoError(t, err)
			} else {
				exceeded := requireLimit(t, err, tt.wantLimit)
				require.NotNil(t, exceeded.Credential)
				assert.Equal(t, "caller", exceeded.Credential.Payload["signature"])
			}
			assert.Equal(t, tt.wantSent, sent())
		})
	}
}

// The caller's Credential stays the caller's when the client sends it again:
// an unknown outcome ends the call instead of sending it once more.
func TestMCPCallLimitsCallerCredentialOutcomeUnknown(t *testing.T) {
	a, b := roundChallenge(realm, "10000", "a"), roundChallenge(realm, "10000", "b")
	askA, askB := paymentRequiredError(t, "", a), paymentRequiredError(t, "", b)
	unknown := paymentRequiredError(t, string(mpp.ErrorTypePaymentOutcomeUnknown))
	for name, tt := range map[string]struct {
		answers  []error
		wantSent []string
	}{
		"sent last":              {answers: []error{askA, unknown}, wantSent: []string{"caller", "caller"}},
		"after another payment":  {answers: []error{askB, askA, unknown}, wantSent: []string{"caller", "1", "caller"}},
		"not the caller's again": {answers: []error{askB, unknown}, wantSent: []string{"caller", "1", "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			session, _, sent := limitSession(t, mcpclient.Config{MaxPayments: new(1)}, tt.answers...)
			credential := a.NewCredential(map[string]any{"type": "transaction", "signature": "caller"})
			_, err := callPremium(t.Context(), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})
			if name == "not the caller's again" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
				var reconciliation *mcpclient.ReconciliationError
				require.ErrorAs(t, err, &reconciliation)
				assert.Equal(t, "caller", reconciliation.Credential.Payload["signature"])
			}
			assert.Equal(t, tt.wantSent, sent())
		})
	}
}

// A zero-amount proof counts as a payment.
func TestMCPCallLimitsCountProofs(t *testing.T) {
	proof, charge := roundChallenge(realm, "0", "1"), roundChallenge(realm, "10000", "2")
	server := &roundServer{}
	payer := &roundPayer{}
	config := roundConfig(payer)
	config.MaxPayments = new(1)
	session := connect(t, server.serve(func(_ int, id string) error {
		if id == "" {
			return paymentRequiredError(t, "", proof)
		}
		return paymentRequiredError(t, creditInsufficientType, charge)
	}), mcpclient.Wrap(newClient(), config))
	_, err := callPremium(t.Context(), session, nil)
	requireLimit(t, err, "maxPayments")
	assert.Equal(t, []string{proof.ID}, payer.paidIDs())
}

// A push Credential sent again counts against maxResends, and the call still
// reports the payment to reconcile.
func TestMCPCallLimitsCountPushResends(t *testing.T) {
	charge := roundChallenge(realm, "10000", "1")
	server := &roundServer{}
	payer := &pushRoundPayer{}
	config := roundConfig(payer)
	config.MaxResends = new(0)
	session := connect(t, server.serve(func(int, string) error {
		return paymentRequiredError(t, "", charge)
	}), mcpclient.Wrap(newClient(), config))
	_, err := callPremium(t.Context(), session, nil)
	requireLimit(t, err, "maxResends")
	require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
	assert.Len(t, server.received(), 2)
}

// Payment layers stacked on one client share a tool call's counts, whichever
// layer sets the limit.
func TestStackedMiddleware_LayersShareCallLimits(t *testing.T) {
	a := roundChallenge(realm, "10000", "a")
	// Only the outer layer can pay b.
	b := mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1"})
	for name, tt := range map[string]struct {
		inner, outer *int
		ctx          func(context.Context) context.Context
		paid         int
	}{
		"no limit":    {paid: 2},
		"per call":    {ctx: func(ctx context.Context) context.Context { return mcpclient.WithMaxPayments(ctx, 1) }, paid: 1},
		"inner limit": {inner: new(1), paid: 1},
		"outer limit": {outer: new(1), paid: 1},
		"tightest":    {inner: new(5), outer: new(1), paid: 1},
		"both allow":  {inner: new(2), outer: new(2), paid: 2},
	} {
		t.Run(name, func(t *testing.T) {
			server := &roundServer{}
			inner, outer := &roundPayer{}, &trackingMethod{token: "outer"}
			innerConfig, outerConfig := roundConfig(inner), roundConfig(outer)
			innerConfig.MaxPayments, outerConfig.MaxPayments = tt.inner, tt.outer
			c := newClient()
			c.AddSendingMiddleware(mcpclient.Middleware(innerConfig))
			c.AddSendingMiddleware(mcpclient.Middleware(outerConfig))
			session := connect(t, server.serve(func(_ int, id string) error {
				switch id {
				case "":
					return paymentRequiredError(t, "", a)
				case a.ID:
					return paymentRequiredError(t, "", b)
				}
				return nil
			}), c)
			ctx := t.Context()
			if tt.ctx != nil {
				ctx = tt.ctx(ctx)
			}
			_, err := callPremium(ctx, session, nil)
			if tt.paid == 1 {
				exceeded := requireLimit(t, err, "maxPayments")
				require.NotNil(t, exceeded.Credential, "the inner layer's Credential is the one to reconcile")
				assert.Equal(t, a.ID, exceeded.Credential.Challenge.ID)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.paid, len(inner.paidIDs())+int(outer.calls.Load()))
			assert.Len(t, server.received(), 1+tt.paid)
		})
	}
}

// A Credential the server refused in one layer is not sent again by another.
func TestStackedMiddleware_RefusedCredentialStaysRefused(t *testing.T) {
	a := roundChallenge(realm, "10000", "a")
	refused := paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), a)
	inner, outer := &numberedPayer{}, &numberedPayer{created: 10}
	var sent []string
	srv := newServer(func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if credential, ok := req.Params.Meta[mpp.MCPCredentialMetaKey].(map[string]any); ok {
			sent = append(sent, fmt.Sprint(credential["payload"].(map[string]any)["signature"]))
		}
		if len(sent) == 5 {
			return &mcp.CallToolResult{}, nil
		}
		return nil, refused
	})
	c := newClient()
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{Methods: []client.Method{inner}}))
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{Methods: []client.Method{outer}}))
	session := connect(t, srv, c)
	_, err := callPremium(mcpclient.WithMaxPayments(t.Context(), 9), session, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2", "3", "11", "4"}, sent, "each refused Credential is replaced")
}

// A refusal is about the Credential the call sent last, whichever layer sent
// it: one an outer layer sent earlier, and the server did not refuse, goes
// again for its Challenge.
func TestStackedMiddleware_RefusalKeepsEarlierCredential(t *testing.T) {
	first, second := roundChallenge(realm, "10000", "1"), roundChallenge(realm, "10000", "2")
	b := mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1"})
	ask := func(challenge *mpp.Challenge) error { return paymentRequiredError(t, "", challenge) }
	refusal := func(challenge *mpp.Challenge) error {
		return paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), challenge)
	}
	// Only the outer layer can pay b. It does, then the inner one pays second,
	// which the server refuses with an offer of b.
	answers := []error{ask(first), ask(b), ask(second), refusal(b), nil}
	server := &roundServer{}
	inner, outer := &roundPayer{}, &trackingMethod{token: "outer"}
	c := newClient()
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(inner)))
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(outer)))
	session := connect(t, server.serve(func(n int, _ string) error { return answers[n] }), c)
	_, err := callPremium(mcpclient.WithMaxPayments(t.Context(), 3), session, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{first.ID, second.ID}, inner.paidIDs())
	assert.EqualValues(t, 1, outer.calls.Load(), "b's Credential is sent again")
	calls := server.received()
	require.Len(t, calls, 5)
	assert.Equal(t, b.ID, calls[4].challengeID)
}

// The caller's Credential stays the caller's in every payment layer: sent
// again after another layer paid, its unknown outcome ends the call.
func TestStackedMiddleware_CallerCredentialStaysTheCallers(t *testing.T) {
	a := roundChallenge(realm, "10000", "a")
	// Only the outer layer can pay b.
	b := mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1"})
	answers := []error{
		paymentRequiredError(t, "", b),
		paymentRequiredError(t, "", a),
		paymentRequiredError(t, string(mpp.ErrorTypePaymentOutcomeUnknown)),
	}
	server := &roundServer{}
	inner, outer := &roundPayer{}, &trackingMethod{token: "outer"}
	c := newClient()
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(inner)))
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(outer)))
	session := connect(t, server.serve(func(n int, _ string) error {
		if n < len(answers) {
			return answers[n]
		}
		return nil
	}), c)
	credential := a.NewCredential(map[string]any{"type": "transaction", "signature": "caller"})
	_, err := callPremium(mcpclient.WithMaxPayments(t.Context(), 1), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})
	require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
	var reconciliation *mcpclient.ReconciliationError
	require.ErrorAs(t, err, &reconciliation)
	assert.Equal(t, "caller", reconciliation.Credential.Payload["signature"])
	assert.Empty(t, inner.paidIDs())
	assert.EqualValues(t, 1, outer.calls.Load())
	var ids []string
	for _, call := range server.received() {
		ids = append(ids, call.challengeID)
	}
	assert.Equal(t, []string{a.ID, b.ID, a.ID}, ids, "not sent again after the unknown outcome")
}

// Tool calls a hook makes with the context it gets count afresh, in every
// payment layer.
func TestStackedMiddleware_HookToolCallsCountAfresh(t *testing.T) {
	a, b := roundChallenge(realm, "10000", "a"), roundChallenge(realm, "10000", "b")
	srv := newServer(func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		challenge := a
		if req.Params.Meta["nested"] != nil {
			challenge = b
		}
		if req.Params.Meta[mpp.MCPCredentialMetaKey] == nil {
			return nil, paymentRequiredError(t, "", challenge)
		}
		return &mcp.CallToolResult{}, nil
	})
	inner := &roundPayer{}
	config := roundConfig(inner)
	var session *mcp.ClientSession
	config.OnChallenge = func(ctx context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
		if challenge.ID == a.ID {
			_, err := callPremium(ctx, session, mcp.Meta{"nested": true})
			return nil, err
		}
		return nil, nil
	}
	c := newClient()
	c.AddSendingMiddleware(mcpclient.Middleware(config))
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(&roundPayer{})))
	session = connect(t, srv, c)
	_, err := callPremium(mcpclient.WithMaxPayments(t.Context(), 1), session, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{b.ID, a.ID}, inner.paidIDs())
}

// The answer a limit error carries starts no payment in an outer layer.
func TestStackedMiddleware_InnerLimitBlocksOuterPayment(t *testing.T) {
	charge := roundChallenge(realm, "10000", "1")
	server := &roundServer{}
	inner, outer := &roundPayer{}, &roundPayer{}
	c := newClient()
	innerConfig := roundConfig(inner)
	innerConfig.MaxPayments = new(0)
	c.AddSendingMiddleware(mcpclient.Middleware(innerConfig))
	c.AddSendingMiddleware(mcpclient.Middleware(roundConfig(outer)))
	session := connect(t, server.serve(func(int, string) error {
		return paymentRequiredError(t, "", charge)
	}), c)
	_, err := callPremium(t.Context(), session, nil)
	requireLimit(t, err, "maxPayments")
	assert.Empty(t, inner.paidIDs())
	assert.Empty(t, outer.paidIDs())
	assert.Len(t, server.received(), 1)
}

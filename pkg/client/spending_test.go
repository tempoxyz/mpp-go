package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestTransportSpendingOptions(t *testing.T) {
	challengeFor := func(intent, amount, currency, recipient string) string {
		c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", intent,
			map[string]any{"amount": amount, "currency": currency, "recipient": recipient})
		c.Description = "Costs 1 cent"
		header, err := mpp.FormatChallenge(c)
		require.NoError(t, err)
		return header
	}
	limits := WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1000)})
	onlyMerchant := WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
		if r.Recipient != "merchant" {
			return errors.New("recipient not allowed")
		}
		return nil
	})
	tests := []struct {
		name      string
		challenge string
		opts      []Option
		reason    string
		refused   bool
	}{
		{name: "within", challenge: challengeFor("charge", "1000", "USD", "merchant"), opts: []Option{limits, onlyMerchant}},
		{name: "over amount, understated description", challenge: challengeFor("charge", "5000", "USD", "merchant"), opts: []Option{limits}, refused: true, reason: "amount"},
		{name: "other asset", challenge: challengeFor("charge", "1000", "EUR", "merchant"), opts: []Option{limits}, refused: true, reason: "asset"},
		{name: "not a charge", challenge: challengeFor("session", "1", "USD", "merchant"), opts: []Option{limits}, refused: true, reason: "intent"},
		{name: "authorize refuses", challenge: challengeFor("charge", "1000", "USD", "stranger"), opts: []Option{limits, onlyMerchant}, refused: true},
		{name: "no options", challenge: challengeFor("charge", "5000", "EUR", "stranger")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credentials := 0
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				status := http.StatusPaymentRequired
				if r.Header.Get("Authorization") != "" {
					credentials++
					status = http.StatusOK
				} else {
					header.Set(mpp.HeaderWWWAuthenticate, tt.challenge)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			methods := []Method{&spendingTestMethod{intent: "charge"}, &spendingTestMethod{intent: "session"}}
			transport, err := NewHTTPTransport(methods, inner, tt.opts...)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			if !tt.refused {
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, 1, credentials)
				return
			}
			require.Error(t, err)
			assert.Zero(t, credentials)
			for _, m := range methods {
				assert.Zero(t, m.(*spendingTestMethod).calls, "no Credential is created")
			}
			if tt.reason != "" {
				var limitErr *PaymentLimitExceededError
				require.ErrorAs(t, err, &limitErr)
				assert.Equal(t, tt.reason, limitErr.Reason)
				assert.ErrorIs(t, err, ErrPaymentLimitExceeded)
			}
		})
	}
}

func TestWithMaxPaymentRejectsInvalidLimit(t *testing.T) {
	_, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}}, nil, WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD"}))
	assert.Error(t, err)
}

func TestRequirementFor(t *testing.T) {
	c := &mpp.Challenge{Method: "tempo", Intent: "charge", Request: map[string]any{
		"amount": "1000", "currency": "0x20C0000000000000000000000000000000000000", "recipient": "0xabc",
		"methodDetails": map[string]any{"chainId": float64(42431)},
	}}
	r, err := RequirementFor(c)
	require.NoError(t, err)
	assert.Equal(t, "eip155:42431", r.Network)
	assert.Equal(t, "0xabc", r.Recipient)
	assert.Equal(t, assetKey("eip155:42431", "0x20c0000000000000000000000000000000000000"), assetKey(r.Network, r.Asset))
	c.Request["amount"] = "1.5"
	_, err = RequirementFor(c)
	assert.Error(t, err)
}

type spendingTestMethod struct {
	intent string
	calls  int
}

func (*spendingTestMethod) Name() string     { return "tempo" }
func (m *spendingTestMethod) Intent() string { return m.intent }
func (m *spendingTestMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls++
	return challenge.NewCredential(map[string]any{}), nil
}

// The spending limits decide whether the selected offer is paid, not which
// offer is selected: when they refuse the first offer, the request fails
// without paying a later one that is within them, as in mppx (mpp-go#426).
func TestTransportSpendingRefusesFirstOfferOverLimit(t *testing.T) {
	offer := func(amount, currency string) string {
		c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
			map[string]any{"amount": amount, "currency": currency, "recipient": "merchant"})
		header, err := mpp.FormatChallenge(c)
		require.NoError(t, err)
		return header
	}
	for _, tc := range []struct {
		name   string
		offers []string
		reason string
	}{
		{name: "amount", offers: []string{offer("2", "USD"), offer("1", "USD")}, reason: "amount"},
		{name: "asset", offers: []string{offer("1", "EUR"), offer("1", "USD")}, reason: "asset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paid := 0
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				if r.Header.Get("Authorization") != "" {
					paid++
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
				}
				for _, o := range tc.offers {
					header.Add(mpp.HeaderWWWAuthenticate, o)
				}
				return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
			})
			method := &spendingTestMethod{intent: "charge"}
			transport, err := NewHTTPTransport([]Method{method}, inner,
				WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1)}))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			assert.Nil(t, resp)
			require.ErrorIs(t, err, ErrPaymentLimitExceeded)
			var limitErr *PaymentLimitExceededError
			require.ErrorAs(t, err, &limitErr)
			assert.Equal(t, "maxPayment", limitErr.Limit)
			assert.Equal(t, tc.reason, limitErr.Reason)
			var rejected *ChallengesRejectedError
			require.ErrorAs(t, err, &rejected)
			require.Len(t, rejected.Rejections, 1, "only the selected offer is checked")
			assert.Zero(t, method.calls, "no Credential is created")
			assert.Zero(t, paid, "no later offer is paid")
		})
	}
}

func TestTransportSpendingDefersAuthorizeToMethod(t *testing.T) {
	c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"})
	challenge, err := mpp.FormatChallenge(c)
	require.NoError(t, err)
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := http.Header{}
		if r.Header.Get("Authorization") != "" {
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
		}
		header.Set(mpp.HeaderWWWAuthenticate, challenge)
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
	})
	authorized := 0
	for _, resume := range []bool{false, true} {
		method := &authorizingTestMethod{resume: resume}
		transport, err := NewHTTPTransport([]Method{method}, inner, WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
			authorized++
			return nil
		}))
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
		require.NoError(t, err)
		_, err = transport.RoundTrip(req)
		require.NoError(t, err)
	}
	// Only the new payment is approved: a resumed one is not approved again.
	assert.Equal(t, 1, authorized)
}

func TestRequirementForReadsEveryPayee(t *testing.T) {
	c := &mpp.Challenge{Method: "tempo", Intent: "charge", Request: map[string]any{
		"amount": "100", "currency": "USD", "recipient": "merchant",
		"methodDetails": map[string]any{"chainId": json.Number("4.2431e4"), "splits": []any{
			map[string]any{"recipient": "other", "amount": "99"},
		}},
	}}
	r, err := RequirementFor(c)
	require.NoError(t, err)
	assert.Equal(t, "eip155:42431", r.Network)
	assert.Equal(t, []Split{{Recipient: "other", Amount: big.NewInt(99)}}, r.Splits)

	c.Request["methodDetails"] = map[string]any{"splits": []any{map[string]any{"recipient": 7, "amount": "99"}}}
	_, err = RequirementFor(c)
	assert.Error(t, err)

	c.Request["methodDetails"] = map[string]any{"chainId": "42431"}
	c.Request["recipient"] = json.Number("1234567890123456789012345678901234567890")
	_, err = RequirementFor(c)
	assert.Error(t, err, "a recipient that is not a string is refused, not read as none")

	c.Request["recipient"] = "merchant"
	r, err = RequirementFor(c)
	require.NoError(t, err)
	assert.Equal(t, "eip155:42431", r.Network)

	c.Request["methodDetails"] = map[string]any{}
	c.Request["chainId"] = float64(42431)
	r, err = RequirementFor(c)
	require.NoError(t, err)
	assert.Equal(t, "tempo", r.Network, "a top-level chainId never selects a limit")
}

// authorizingTestMethod runs the client's spending approval itself, only
// for a new payment.
type authorizingTestMethod struct{ resume bool }

func (*authorizingTestMethod) Name() string   { return "tempo" }
func (*authorizingTestMethod) Intent() string { return "charge" }
func (m *authorizingTestMethod) ResumesPayment(paymentctx.Marker, *mpp.Challenge) bool {
	return m.resume
}
func (m *authorizingTestMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if !m.resume {
		if err := paymentctx.Authorize(ctx, nil); err != nil {
			return nil, err
		}
	}
	return challenge.NewCredential(map[string]any{}), nil
}

func TestTransportSpendingAppliesEveryMatchingLimit(t *testing.T) {
	s := spending{maxPaymentSet: true, maxPayment: []AssetLimit{
		{Network: "tempo", Asset: "USD", Amount: big.NewInt(1000)},
		{Network: "tempo", Asset: "USD", Amount: big.NewInt(10)},
		{Network: "tempo", Asset: "USD", Amount: big.NewInt(100)},
	}}
	c := &mpp.Challenge{Method: "tempo", Intent: "charge", Request: map[string]any{"amount": "50", "currency": "USD"}}
	_, err := s.approve(context.Background(), &spendingTestMethod{intent: "charge"}, c)
	var limitErr *PaymentLimitExceededError
	require.ErrorAs(t, err, &limitErr)
	assert.Equal(t, "amount", limitErr.Reason)
	c.Request["amount"] = "100"
	s.maxPayment = s.maxPayment[:1:1]
	s.maxPayment = append(s.maxPayment, AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(100)})
	_, err = s.approve(context.Background(), &spendingTestMethod{intent: "charge"}, c)
	require.NoError(t, err)
}

// An OnChallenge hook's own Credential for a payment the method would resume
// did not come from the method, so it is approved before it is sent.
func TestTransportSpendingAuthorizesBeforeOnChallenge(t *testing.T) {
	c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"})
	challenge, err := mpp.FormatChallenge(c)
	require.NoError(t, err)
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := http.Header{}
		if r.Header.Get("Authorization") != "" {
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
		}
		header.Set(mpp.HeaderWWWAuthenticate, challenge)
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
	})
	refused := errors.New("refused")
	transport, err := NewHTTPTransport([]Method{&authorizingTestMethod{resume: true}}, inner,
		WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error { return refused }),
		WithOnChallenge(func(_ context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return challenge.NewCredential(map[string]any{}), nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	_, err = transport.RoundTrip(req)
	assert.ErrorIs(t, err, refused)
}

// A refusal for a Challenge an Authorizer method would pay anew fails the
// request without paying a later offer the hook would allow, as in mppx.
func TestTransportSpendingRefusesOfferRefusedForAuthorizer(t *testing.T) {
	offer := func(recipient string) string {
		c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
			map[string]any{"amount": "1000", "currency": "USD", "recipient": recipient})
		header, err := mpp.FormatChallenge(c)
		require.NoError(t, err)
		return header
	}
	var paid string
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := http.Header{}
		if auth := r.Header.Get("Authorization"); auth != "" {
			cred, err := mpp.ParseCredential(auth)
			require.NoError(t, err)
			request, err := mpp.B64Decode(cred.Challenge.Request)
			require.NoError(t, err)
			paid, _ = request["recipient"].(string)
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
		}
		header.Add(mpp.HeaderWWWAuthenticate, offer("stranger"))
		header.Add(mpp.HeaderWWWAuthenticate, offer("merchant"))
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
	})
	notAllowed := errors.New("recipient not allowed")
	transport, err := NewHTTPTransport([]Method{&authorizingTestMethod{}}, inner,
		WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
			if r.Recipient != "merchant" {
				return notAllowed
			}
			return nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	assert.Nil(t, resp)
	require.ErrorIs(t, err, notAllowed)
	assert.Empty(t, paid)
}

// paidChallengeServer answers an unpaid request with challenge and a paid one
// with 200.
func paidChallengeServer(challenge string) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		header := http.Header{}
		if r.Header.Get("Authorization") != "" {
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
		}
		header.Set(mpp.HeaderWWWAuthenticate, challenge)
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
	}
}

func spendingChallenge(t *testing.T) string {
	c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"})
	challenge, err := mpp.FormatChallenge(c)
	require.NoError(t, err)
	return challenge
}

// An OnChallenge hook that lets the method create the Credential does not
// make a resumed payment need a second approval.
func TestTransportSpendingDefersResumeUnderOnChallenge(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	for _, resume := range []bool{false, true} {
		authorized := 0
		transport, err := NewHTTPTransport([]Method{&authorizingTestMethod{resume: resume}}, inner,
			WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
				authorized++
				return errors.New("refused")
			}),
			WithOnChallenge(func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
				return create(ctx)
			}))
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		if resume {
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 0, authorized, "a resumed payment is not approved again")
		} else {
			require.Error(t, err)
			assert.Equal(t, 1, authorized)
		}
	}
}

// renewingTestMethod reports that it resumes a payment, then pays anew (the
// payment it would resume finished meanwhile), so it runs the approval.
type renewingTestMethod struct{}

func (renewingTestMethod) Name() string   { return "tempo" }
func (renewingTestMethod) Intent() string { return "charge" }
func (renewingTestMethod) ResumesPayment(paymentctx.Marker, *mpp.Challenge) bool {
	return true
}
func (renewingTestMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if err := paymentctx.Authorize(ctx, nil); err != nil {
		return nil, err
	}
	return challenge.NewCredential(map[string]any{}), nil
}

// A payment the approval hook makes through a Transport without WithAuthorize
// never runs the outer payment's approval.
func TestTransportSpendingApprovalNotInheritedByNestedPayment(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	nested, err := NewHTTPTransport([]Method{&authorizingTestMethod{}}, inner)
	require.NoError(t, err)
	outer := 0
	transport, err := NewHTTPTransport([]Method{renewingTestMethod{}}, inner,
		WithAuthorize(func(ctx context.Context, _ Requirement, _ *mpp.Challenge) error {
			outer++
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/nested", nil)
			if err != nil {
				return err
			}
			resp, err := nested.RoundTrip(req)
			if err != nil {
				return err
			}
			return resp.Body.Close()
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, outer)
}

// A request whose body cannot be sent again fails before any approval.
func TestTransportSpendingSkipsApprovalForUnreplayableBody(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	authorized := 0
	transport, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}}, inner,
		WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
			authorized++
			return nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "https://example.test/paid", io.NopCloser(strings.NewReader("body")))
	require.NoError(t, err)
	req.GetBody = nil
	_, err = transport.RoundTrip(req)
	require.ErrorIs(t, err, errBodyNotReplayable)
	assert.Equal(t, 0, authorized)
}

func TestAssetKeyFoldsAddressPrefix(t *testing.T) {
	assert.Equal(t,
		assetKey("eip155:42431", "0x20c0000000000000000000000000000000000000"),
		assetKey("eip155:42431", "0X20C0000000000000000000000000000000000000"))
}

// An OnChallenge hook that returns a changed copy of the method's Credential
// for a resumed payment does not make that payment need a second approval.
func TestTransportSpendingSkipsApprovalForCopyOfCreatedCredential(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	authorized := 0
	transport, err := NewHTTPTransport([]Method{&authorizingTestMethod{resume: true}}, inner,
		WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
			authorized++
			return errors.New("refused")
		}),
		WithOnChallenge(func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			cred, err := create(ctx)
			if err != nil {
				return nil, err
			}
			copied := *cred
			return &copied, nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 0, authorized, "a resumed payment is not approved again")
}

// The approval hook gets its own copy of the Challenge's request: changing it
// does not change the amount the method pays.
func TestTransportSpendingAuthorizeCannotChangePaidRequest(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	var paid any
	method := &recordingTestMethod{paid: &paid}
	transport, err := NewHTTPTransport([]Method{method}, inner,
		WithAuthorize(func(_ context.Context, _ Requirement, c *mpp.Challenge) error {
			c.Request["amount"] = "999999"
			c.Request["methodDetails"] = map[string]any{"changed": true}
			return nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	_, err = transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, "1000", paid)
}

// recordingTestMethod records the amount of the Challenge it pays.
type recordingTestMethod struct{ paid *any }

func (*recordingTestMethod) Name() string   { return "tempo" }
func (*recordingTestMethod) Intent() string { return "charge" }
func (m *recordingTestMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	*m.paid = challenge.Request["amount"]
	return challenge.NewCredential(map[string]any{}), nil
}

func TestCloneJSONValueCopiesNestedValues(t *testing.T) {
	in := map[string]any{"a": []any{map[string]any{"b": "c"}}, "n": json.Number("1")}
	out := cloneJSONValue(in).(map[string]any)
	out["a"].([]any)[0].(map[string]any)["b"] = "changed"
	assert.Equal(t, "c", in["a"].([]any)[0].(map[string]any)["b"])
	assert.Nil(t, cloneJSONValue(map[string]any(nil)).(map[string]any))
}

// A Credential the hook returns in place of the method's, after the method
// resumed a payment, is approved before it is sent: only the method's own
// Credential, or a copy of it, is exempt.
func TestTransportSpendingAuthorizesCredentialReplacingCreatedOne(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	refused := errors.New("refused")
	for name, change := range map[string]func(*mpp.Credential){
		"new payload":      func(c *mpp.Credential) { c.Payload = map[string]any{"hash": "0x01"} },
		"changed in place": func(c *mpp.Credential) { c.Payload["hash"] = "0x01" },
		"other challenge":  func(c *mpp.Credential) { c.Challenge.ID = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			authorized := 0
			transport, err := NewHTTPTransport([]Method{&authorizingTestMethod{resume: true}}, inner,
				WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
					authorized++
					return refused
				}),
				WithOnChallenge(func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					cred, err := create(ctx)
					if err != nil {
						return nil, err
					}
					change(cred)
					return cred, nil
				}))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			_, err = transport.RoundTrip(req)
			require.ErrorIs(t, err, refused)
			assert.Equal(t, 1, authorized)
		})
	}
}

// zoneTestMethod resumes a payment whose payload holds an int64, as a resumed
// Zone withdrawal's zoneId does.
type zoneTestMethod struct{}

func (zoneTestMethod) Name() string   { return "tempo" }
func (zoneTestMethod) Intent() string { return "charge" }
func (zoneTestMethod) ResumesPayment(paymentctx.Marker, *mpp.Challenge) bool {
	return true
}
func (zoneTestMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	return challenge.NewCredential(map[string]any{"type": "hash", "zoneId": int64(7)}), nil
}

// An OnChallenge hook that sends the method's Credential through its header
// form and back does not make a resumed payment need a second approval.
func TestTransportSpendingSkipsApprovalForParsedCopyOfCreatedCredential(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	authorized := 0
	transport, err := NewHTTPTransport([]Method{zoneTestMethod{}}, inner,
		WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
			authorized++
			return errors.New("refused")
		}),
		WithOnChallenge(func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			cred, err := create(ctx)
			if err != nil {
				return nil, err
			}
			header, err := mpp.FormatCredential(cred)
			if err != nil {
				return nil, err
			}
			return mpp.ParseCredential(header)
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 0, authorized, "a resumed payment is not approved again")
}

func TestSameJSONComparesWireForm(t *testing.T) {
	assert.True(t, sameJSON(map[string]any{"zoneId": int64(7)}, map[string]any{"zoneId": json.Number("7")}))
	assert.False(t, sameJSON(map[string]any{"zoneId": int64(7)}, map[string]any{"zoneId": json.Number("8")}))
	assert.False(t, sameJSON(map[string]any{"zoneId": "7"}, map[string]any{"zoneId": json.Number("7")}))
	assert.False(t, sameJSON(map[string]any{"bad": func() {}}, map[string]any{}))
}

// feeAddingTestMethod debits fee on top of a Challenge's amount for a new
// payment, as the Tempo client's Zone withdrawals do: it runs the client's
// spending approval itself, with the fee, just before it pays.
type feeAddingTestMethod struct {
	fee    *big.Int
	resume bool
	calls  int
	paid   int
}

func (*feeAddingTestMethod) Name() string   { return "tempo" }
func (*feeAddingTestMethod) Intent() string { return "charge" }
func (m *feeAddingTestMethod) ResumesPayment(paymentctx.Marker, *mpp.Challenge) bool {
	return m.resume
}
func (m *feeAddingTestMethod) AddsFee(paymentctx.Marker, *mpp.Challenge) bool { return true }
func (m *feeAddingTestMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls++
	if !m.resume {
		if err := paymentctx.Authorize(ctx, m.fee); err != nil {
			return nil, err
		}
	}
	m.paid++
	return challenge.NewCredential(map[string]any{}), nil
}

// A method's fee on top of the amount counts toward WithMaxPayment and the
// WithAuthorize hook sees the total, checked when the method pays.
func TestTransportSpendingCountsPaymentFee(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	tests := []struct {
		name    string
		limit   int64
		fee     *big.Int
		refused bool
	}{
		{name: "amount plus fee over limit", limit: 1049, fee: big.NewInt(50), refused: true},
		{name: "amount plus fee at limit", limit: 1050, fee: big.NewInt(50)},
		{name: "zero fee", limit: 1000, fee: big.NewInt(0)},
		{name: "no fee", limit: 1000},
		{name: "negative fee", limit: 1000, fee: big.NewInt(-1), refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := &feeAddingTestMethod{fee: tt.fee}
			var authorized *big.Int
			transport, err := NewHTTPTransport([]Method{method}, inner,
				WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(tt.limit)}),
				WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
					authorized = r.Amount
					return nil
				}))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			if tt.refused {
				require.Error(t, err)
				assert.Zero(t, method.paid, "nothing is paid")
				assert.Nil(t, authorized)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 1, method.paid)
			want := big.NewInt(1000)
			if tt.fee != nil {
				want.Add(want, tt.fee)
			}
			require.NotNil(t, authorized)
			assert.Equal(t, 0, authorized.Cmp(want))
		})
	}
	method := &feeAddingTestMethod{fee: big.NewInt(50)}
	transport, err := NewHTTPTransport([]Method{method}, inner,
		WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1049)}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	_, err = transport.RoundTrip(req)
	require.ErrorIs(t, err, ErrPaymentLimitExceeded)
}

// An offer whose amount alone is over the limit is refused while offers are
// selected, before the method is asked to pay or read any fee.
func TestTransportSpendingRefusesAmountBeforeFee(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	method := &feeAddingTestMethod{fee: big.NewInt(50)}
	transport, err := NewHTTPTransport([]Method{method}, inner,
		WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(999)}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	_, err = transport.RoundTrip(req)
	require.ErrorIs(t, err, ErrPaymentLimitExceeded)
	assert.Zero(t, method.calls)
}

// An OnChallenge hook's own Credential pays no fee the method would add, so
// only its amount is approved; a resumed payment is not approved again.
func TestTransportSpendingPaymentFeeHookAndResume(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	limits := WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1000)})
	var authorized *big.Int
	hook := WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
		authorized = r.Amount
		return nil
	})

	method := &feeAddingTestMethod{fee: big.NewInt(50)}
	transport, err := NewHTTPTransport([]Method{method}, inner, limits, hook,
		WithOnChallenge(func(_ context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return challenge.NewCredential(map[string]any{}), nil
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Zero(t, method.calls)
	require.NotNil(t, authorized)
	assert.Equal(t, int64(1000), authorized.Int64())

	authorized = nil
	resumed := &feeAddingTestMethod{fee: big.NewInt(50), resume: true}
	transport, err = NewHTTPTransport([]Method{resumed}, inner, limits, hook)
	require.NoError(t, err)
	req, err = http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err = transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, resumed.paid)
	assert.Nil(t, authorized)
}

// retryingFeeTestMethod approves a payment with each fee in fees in turn and
// fails every attempt but the last as still settling, so the transport asks
// it again for the same Challenge: a retry that pays anew at a new fee.
type retryingFeeTestMethod struct {
	feeAddingTestMethod
	fees []*big.Int
}

func (m *retryingFeeTestMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	fee := m.fees[m.calls]
	m.calls++
	if err := paymentctx.Authorize(ctx, fee); err != nil {
		return nil, err
	}
	if m.calls < len(m.fees) {
		return nil, fmt.Errorf("not sent: %w", paymentctx.ErrSettlementPending)
	}
	m.paid++
	return challenge.NewCredential(map[string]any{}), nil
}

// A retry that pays anew with a higher fee than the approved one is checked
// again, so WithMaxPayment and the WithAuthorize hook see the new total.
func TestTransportSpendingRechecksHigherFeeOnRetry(t *testing.T) {
	inner := paidChallengeServer(spendingChallenge(t))
	tests := []struct {
		name       string
		limit      int64
		fees       []int64
		refused    bool
		authorized []int64
	}{
		{name: "higher fee over limit", limit: 1050, fees: []int64{50, 60}, refused: true, authorized: []int64{1050}},
		{name: "higher fee within limit", limit: 1060, fees: []int64{50, 60}, authorized: []int64{1050, 1060}},
		{name: "same fee", limit: 1050, fees: []int64{50, 50}, authorized: []int64{1050}},
		{name: "lower fee", limit: 1050, fees: []int64{50, 40}, authorized: []int64{1050}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := &retryingFeeTestMethod{}
			for _, fee := range tt.fees {
				method.fees = append(method.fees, big.NewInt(fee))
			}
			var authorized []int64
			transport, err := NewHTTPTransport([]Method{method}, inner,
				WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(tt.limit)}),
				WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
					authorized = append(authorized, r.Amount.Int64())
					return nil
				}))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			assert.Equal(t, tt.authorized, authorized)
			if tt.refused {
				require.ErrorIs(t, err, ErrPaymentLimitExceeded)
				assert.Zero(t, method.paid, "nothing is paid")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 1, method.paid)
		})
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// identityTestMethod counts the Credentials its charge intent verifies.
type identityTestMethod struct {
	name     string
	verified *atomic.Int32
}

func (m identityTestMethod) Name() string { return m.name }

func (m identityTestMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": identityTestIntent(m)}
}

type identityTestIntent identityTestMethod

func (i identityTestIntent) Name() string { return "charge" }

func (i identityTestIntent) Verify(_ context.Context, _ *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	i.verified.Add(1)
	return mpp.Success(i.name, "0xreceipt-"+i.name), nil
}

// bearerIdentity accepts "Bearer good", forbids "Bearer denied" and rejects
// any other Bearer token, as the conformance adapters' bearer verifier.
func bearerIdentity(calls *atomic.Int32) *IdentityVerifier {
	return &IdentityVerifier{
		ReadsAuthorization: true,
		Verify: func(r *http.Request) IdentityVerification {
			if calls != nil {
				calls.Add(1)
			}
			switch r.Header.Get(mpp.HeaderAuthorization) {
			case "":
				return IdentityVerification{Status: IdentityMissing, Header: http.Header{"Www-Authenticate": {"Bearer"}}}
			case "Bearer good":
				return IdentityVerification{Status: IdentityValid, Value: "user-1"}
			case "Bearer denied":
				return IdentityVerification{Status: IdentityForbidden, Reason: "token not allowed"}
			default:
				return IdentityVerification{
					Status: IdentityInvalid,
					Reason: "invalid token",
					Header: http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}},
				}
			}
		},
	}
}

func identityRequest(authorization, payment string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/premium", nil)
	if authorization != "" {
		r.Header.Set(mpp.HeaderAuthorization, authorization)
	}
	if payment != "" {
		r.Header.Set(mpp.HeaderPaymentAuthorization, payment)
	}
	return r
}

func newIdentityHandler(t *testing.T, verifier *IdentityVerifier, verified *atomic.Int32) (http.Handler, *atomic.Value) {
	t.Helper()
	payment, err := New(identityTestMethod{name: "alpha", verified: verified}, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	seen := &atomic.Value{}
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{verifier}})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			value, _ := IdentityValueFromContext(r.Context(), verifier)
			seen.Store(value)
			_, _ = w.Write([]byte("ok"))
		}))
	return handler, seen
}

func TestIdentityRejectsBeforeChallenge(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		authorization string
		code          int
		contentType   string
		body          string
		authenticate  []string
	}{
		{"missing", "", http.StatusUnauthorized, "text/plain; charset=utf-8", "Identity verification is required.", []string{"Bearer"}},
		{"invalid", "Bearer wrong", http.StatusUnauthorized, "text/plain; charset=utf-8", "invalid token", []string{`Bearer error="invalid_token"`}},
		{"forbidden", "Bearer denied", http.StatusForbidden, "application/problem+json", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var verified atomic.Int32
			handler, _ := newIdentityHandler(t, bearerIdentity(nil), &verified)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, identityRequest(tc.authorization, ""))

			assert.Equal(t, tc.code, rec.Code)
			assert.Equal(t, tc.contentType, rec.Header().Get("Content-Type"))
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Equal(t, tc.authenticate, rec.Header().Values(mpp.HeaderWWWAuthenticate))
			if tc.body != "" {
				assert.Equal(t, tc.body, rec.Body.String())
				return
			}
			var problem map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			assert.Equal(t, map[string]any{
				"type":   ProblemTypeAccessDenied,
				"title":  "Access Denied",
				"status": float64(http.StatusForbidden),
				"detail": "token not allowed. No payment was settled.",
			}, problem)
		})
	}
}

func TestIdentityValidThenPays(t *testing.T) {
	t.Parallel()

	var verified atomic.Int32
	verifier := bearerIdentity(nil)
	handler, seen := newIdentityHandler(t, verifier, &verified)

	unpaid := httptest.NewRecorder()
	handler.ServeHTTP(unpaid, identityRequest("Bearer good", ""))
	challenge := alphaChallenge(t, unpaid)

	paid := httptest.NewRecorder()
	handler.ServeHTTP(paid, identityRequest("Bearer good", paymentFor(challenge)))
	assert.Equal(t, http.StatusOK, paid.Code, paid.Body.String())
	assert.Equal(t, "ok", paid.Body.String())
	assert.NotEmpty(t, paid.Header().Get(mpp.HeaderPaymentReceipt))
	assert.Equal(t, int32(1), verified.Load())
	assert.Equal(t, "user-1", seen.Load())
}

func TestIdentityRejectionSettlesNoCredential(t *testing.T) {
	t.Parallel()

	var verified atomic.Int32
	handler, _ := newIdentityHandler(t, bearerIdentity(nil), &verified)
	unpaid := httptest.NewRecorder()
	handler.ServeHTTP(unpaid, identityRequest("Bearer good", ""))
	credential := paymentFor(alphaChallenge(t, unpaid))

	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, identityRequest("Bearer wrong", credential))
	assert.Equal(t, http.StatusUnauthorized, invalid.Code)
	assert.Empty(t, invalid.Header().Get(mpp.HeaderPaymentReceipt))

	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, identityRequest("Bearer denied", credential))
	assert.Equal(t, http.StatusForbidden, denied.Code)
	// The request carried a Credential, which was not settled either way.
	assert.NotContains(t, denied.Body.String(), "No payment was settled.")
	assert.Equal(t, int32(0), verified.Load())
}

func TestIdentityReadingAuthorizationRequiresAuth(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	result, err := payment.ChargeRequest(identityRequest("Bearer good", ""), ChargeParams{
		Amount:   "1.00",
		Identity: []*IdentityVerifier{bearerIdentity(nil)},
	})
	require.ErrorIs(t, err, errIdentityAuthorization)
	rec := httptest.NewRecorder()
	result.ServeHTTP(rec, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestIdentityOutsideHTTPFails(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	params := ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{bearerIdentity(nil)}}
	_, err := payment.Charge(context.Background(), params)
	require.ErrorIs(t, err, errIdentityTransport)
	_, err = Compose(context.Background(), "", Offer{Mpp: payment, Params: params})
	require.ErrorIs(t, err, errIdentityTransport)
}

func TestIdentityVerifiersRunOncePerRequest(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	verifier := bearerIdentity(&calls)
	alpha, err := New(composeTestMethod{name: "alpha"}, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	beta, err := New(composeTestMethod{name: "beta"}, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	offers := []Offer{
		{Mpp: alpha, Params: ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{verifier}}},
		{Mpp: beta, Params: ChargeParams{Amount: "2.00", Identity: []*IdentityVerifier{verifier, verifier}}},
	}
	result, err := ComposeRequest(identityRequest("Bearer good", ""), offers...)
	require.NoError(t, err)
	assert.Len(t, result.Challenges, 2)
	assert.Equal(t, int32(1), calls.Load())
	value, ok := result.IdentityValue(verifier)
	assert.True(t, ok)
	assert.Equal(t, "user-1", value)
}

func TestIdentityMixedOffers(t *testing.T) {
	t.Parallel()

	verifier := bearerIdentity(nil)
	alpha, err := New(composeTestMethod{name: "alpha"}, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	beta, err := New(composeTestMethod{name: "beta"}, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	offers := []Offer{
		{Mpp: alpha, Params: ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{verifier}}},
		{Mpp: beta, Params: ChargeParams{Amount: "2.00"}},
	}

	// Only the offer the identity does not gate is offered.
	result, err := ComposeRequest(identityRequest("", ""), offers...)
	require.NoError(t, err)
	require.Len(t, result.Challenges, 1)
	assert.Equal(t, "beta", result.Challenges[0].Method)

	// A Credential for the gated offer gets its rejection.
	verified, err := ComposeRequest(identityRequest("Bearer good", ""), offers...)
	require.NoError(t, err)
	var alphaOffer *mpp.Challenge
	for _, challenge := range verified.Challenges {
		if challenge.Method == "alpha" {
			alphaOffer = challenge
		}
	}
	require.NotNil(t, alphaOffer)
	_, err = ComposeRequest(identityRequest("Bearer wrong", paymentFor(alphaOffer)), offers...)
	var rejection *IdentityError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityInvalid, rejection.Status)
}

func TestAnyOf(t *testing.T) {
	t.Parallel()

	header := func(name, value string) *IdentityVerifier {
		return &IdentityVerifier{Verify: func(r *http.Request) IdentityVerification {
			switch got := r.Header.Get(name); got {
			case "":
				return IdentityVerification{Status: IdentityMissing}
			case value:
				return IdentityVerification{Status: IdentityValid, Value: name}
			default:
				return IdentityVerification{Status: IdentityInvalid, Reason: name + " is wrong"}
			}
		}}
	}
	key := header("X-Api-Key", "k")
	session := header("X-Session", "s")
	either := AnyOf(key, session)
	payment := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	charge := func(headers map[string]string) (*ChargeResult, error) {
		r := httptest.NewRequest(http.MethodGet, "/premium", nil)
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		return payment.ChargeRequest(r, ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{either}})
	}

	_, err := charge(nil)
	var rejection *IdentityError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityMissing, rejection.Status)
	assert.Equal(t, "None of the accepted identity proofs was presented.", rejection.Reason)

	_, err = charge(map[string]string{"X-Session": "bad"})
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityInvalid, rejection.Status)
	assert.Equal(t, "X-Session is wrong", rejection.Reason)

	result, err := charge(map[string]string{"X-Api-Key": "bad", "X-Session": "s"})
	require.NoError(t, err)
	assert.True(t, result.IsChallenge())
	value, ok := result.IdentityValue(either)
	require.True(t, ok)
	assert.Equal(t, AnyOfValue{Index: 1, Value: "X-Session"}, value)
	value, ok = result.IdentityValue(session)
	require.True(t, ok)
	assert.Equal(t, "X-Session", value)
	_, ok = result.IdentityValue(key)
	assert.False(t, ok)
}

func TestIdentityVerifierPanicIsUnavailable(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	broken := &IdentityVerifier{Verify: func(*http.Request) IdentityVerification { panic("down") }}
	result, err := payment.ChargeRequest(httptest.NewRequest(http.MethodGet, "/premium", nil),
		ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{broken}})
	var rejection *IdentityError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityUnavailable, rejection.Status)
	rec := httptest.NewRecorder()
	result.ServeHTTP(rec, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.True(t, strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain"))
}

func TestIdentityMixedOffersReturnsEchoedOffersRejection(t *testing.T) {
	t.Parallel()

	// tier forbids every request without X-Tier: gold.
	tier := &IdentityVerifier{Verify: func(r *http.Request) IdentityVerification {
		if r.Header.Get("X-Tier") == "gold" {
			return IdentityVerification{Status: IdentityValid}
		}
		return IdentityVerification{Status: IdentityForbidden, Reason: "gold tier required"}
	}}
	newMpp := func(name string) *Mpp {
		payment, err := New(composeTestMethod{name: name}, composeRealm, composeSecret, WithRequiresAuth(true))
		require.NoError(t, err)
		return payment
	}
	offers := []Offer{
		{Mpp: newMpp("alpha"), Params: ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{bearerIdentity(nil)}}},
		{Mpp: newMpp("gamma"), Params: ChargeParams{Amount: "3.00", Identity: []*IdentityVerifier{tier}}},
		{Mpp: newMpp("beta"), Params: ChargeParams{Amount: "2.00"}},
	}

	r := identityRequest("Bearer good", "")
	r.Header.Set("X-Tier", "gold")
	issued, err := ComposeRequest(r, offers...)
	require.NoError(t, err)
	var gammaOffer *mpp.Challenge
	for _, challenge := range issued.Challenges {
		if challenge.Method == "gamma" {
			gammaOffer = challenge
		}
	}
	require.NotNil(t, gammaOffer)

	// Both gated offers reject this request; the Credential echoes the
	// second, so the response is its rejection, not the first offer's.
	_, err = ComposeRequest(identityRequest("Bearer wrong", paymentFor(gammaOffer)), offers...)
	var rejection *IdentityError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityForbidden, rejection.Status)
	assert.Equal(t, http.StatusForbidden, rejection.StatusCode())
}

func TestIdentityAllRejectedReturnsEchoedOffersRejection(t *testing.T) {
	t.Parallel()

	// tier forbids every request without X-Tier: gold.
	tier := &IdentityVerifier{Verify: func(r *http.Request) IdentityVerification {
		if r.Header.Get("X-Tier") == "gold" {
			return IdentityVerification{Status: IdentityValid}
		}
		return IdentityVerification{Status: IdentityForbidden, Reason: "gold tier required"}
	}}
	newMpp := func(name string) *Mpp {
		payment, err := New(composeTestMethod{name: name}, composeRealm, composeSecret, WithRequiresAuth(true))
		require.NoError(t, err)
		return payment
	}
	offers := []Offer{
		{Mpp: newMpp("alpha"), Params: ChargeParams{Amount: "1.00", Identity: []*IdentityVerifier{bearerIdentity(nil)}}},
		{Mpp: newMpp("gamma"), Params: ChargeParams{Amount: "3.00", Identity: []*IdentityVerifier{tier}}},
	}

	r := identityRequest("Bearer good", "")
	r.Header.Set("X-Tier", "gold")
	issued, err := ComposeRequest(r, offers...)
	require.NoError(t, err)
	var gammaOffer *mpp.Challenge
	for _, challenge := range issued.Challenges {
		if challenge.Method == "gamma" {
			gammaOffer = challenge
		}
	}
	require.NotNil(t, gammaOffer)

	// Every offer rejects this request; the Credential echoes the second, so
	// the response is its rejection, as mppx calls the matched handler.
	_, err = ComposeRequest(identityRequest("Bearer wrong", paymentFor(gammaOffer)), offers...)
	var rejection *IdentityError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, IdentityForbidden, rejection.Status)
	assert.Equal(t, "gold tier required", rejection.Reason)

	// Without a Credential, the first offer's rejection decides.
	_, err = ComposeRequest(identityRequest("Bearer wrong", ""), offers...)
	require.ErrorAs(t, err, &rejection)
	assert.NotEqual(t, IdentityForbidden, rejection.Status)
}

func TestIdentityAnyOfMemberFlagSetLaterRequiresAuth(t *testing.T) {
	t.Parallel()

	member := &IdentityVerifier{Verify: func(*http.Request) IdentityVerification {
		return IdentityVerification{Status: IdentityValid, Value: "user-1"}
	}}
	other := &IdentityVerifier{Verify: func(*http.Request) IdentityVerification {
		return IdentityVerification{Status: IdentityMissing}
	}}
	either := AnyOf(member, other)
	// The first member starts reading Authorization after AnyOf was built.
	member.ReadsAuthorization = true

	payment := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	_, err := payment.ChargeRequest(identityRequest("", ""), ChargeParams{
		Amount:   "1.00",
		Identity: []*IdentityVerifier{either},
	})
	require.ErrorIs(t, err, errIdentityAuthorization)
}

func TestDecideIdentitySkipsDuplicateHeaderValues(t *testing.T) {
	t.Parallel()

	missing := IdentityVerification{Status: IdentityMissing, Header: http.Header{"Www-Authenticate": {"Bearer"}}}
	rejection := decideIdentity([]IdentityVerification{missing, missing})
	require.NotNil(t, rejection)
	assert.Equal(t, []string{"Bearer"}, rejection.Header.Values("Www-Authenticate"))
}

func TestHasPaymentCredential(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		header http.Header
		want   bool
	}{
		{"none", http.Header{}, false},
		{"bearer only", http.Header{"Authorization": {"Bearer " + strings.Repeat("a", 20000)}}, false},
		{"malformed payment", http.Header{"Authorization": {"Payment not-base64!!"}}, true},
		{"payment after bearer", http.Header{"Authorization": {"Bearer good, Payment abc"}}, true},
		{"payment authorization header", http.Header{"Payment-Authorization": {"Payment abc"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, hasPaymentCredential(tc.header))
		})
	}
}

// replayProbeIntent records whether the generic verifier marked the payment
// it settles as recoverable for a replay of its Credential.
type replayProbeIntent struct{ recoverable *atomic.Bool }

func (replayProbeIntent) Name() string { return "charge" }

func (i replayProbeIntent) Verify(ctx context.Context, _ *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	_, ok := paymentreplay.Recoverable(ctx)
	i.recoverable.Store(ok)
	return mpp.Success("alpha", "0xreceipt-alpha"), nil
}

// TakeSettledPayment makes the intent a Recoverer; it keeps no Receipts.
func (replayProbeIntent) TakeSettledPayment(context.Context, *mpp.Credential, paymentreplay.Request) *mpp.Receipt {
	return nil
}

type replayProbeMethod struct{ recoverable *atomic.Bool }

func (replayProbeMethod) Name() string { return "alpha" }

func (m replayProbeMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": replayProbeIntent(m)}
}

func TestIdentityPaymentIsNotRecoverable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		identity    []*IdentityVerifier
		recoverable bool
	}{
		{name: "without identity", recoverable: true},
		{name: "with a verified identity", identity: []*IdentityVerifier{bearerIdentity(nil)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recoverable := &atomic.Bool{}
			payment, err := New(replayProbeMethod{recoverable: recoverable}, composeRealm, composeSecret, WithRequiresAuth(true))
			require.NoError(t, err)
			handler := ChargeMiddleware(payment, ChargeParams{Amount: "1.00", Identity: tc.identity})(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))

			unpaid := httptest.NewRecorder()
			handler.ServeHTTP(unpaid, identityRequest("Bearer good", ""))
			challenge := alphaChallenge(t, unpaid)

			paid := httptest.NewRecorder()
			handler.ServeHTTP(paid, identityRequest("Bearer good", paymentFor(challenge)))
			require.Equal(t, http.StatusOK, paid.Code, paid.Body.String())
			assert.Equal(t, tc.recoverable, recoverable.Load())
		})
	}
}

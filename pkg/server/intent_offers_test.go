package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// intentTestMethod offers a charge and a session intent, whose receipts name
// the intent that verified them.
type intentTestMethod struct {
	name string
}

func (m intentTestMethod) Name() string { return m.name }

func (m intentTestMethod) Intents() map[string]Intent {
	return map[string]Intent{
		mpp.IntentCharge:  namedTestIntent{method: m.name, name: mpp.IntentCharge},
		mpp.IntentSession: namedTestIntent{method: m.name, name: mpp.IntentSession},
	}
}

type namedTestIntent struct {
	method string
	name   string
}

func (i namedTestIntent) Name() string { return i.name }

func (i namedTestIntent) Verify(_ context.Context, _ *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	return mpp.Success(i.method, "0xreceipt-"+i.name), nil
}

func TestMppChargeServesNamedIntent(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, intentTestMethod{name: "tempo"}, composeRealm, composeSecret)
	params := ChargeParams{Intent: mpp.IntentSession, Amount: "1000", Currency: "USD", Recipient: "merchant"}
	result, err := payment.Charge(context.Background(), params)
	require.NoError(t, err)
	require.True(t, result.IsChallenge())
	assert.Equal(t, mpp.IntentSession, result.Challenge.Intent)
	assert.Equal(t, map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"}, result.Challenge.Request)

	params.Authorization = mustFormatCredential(t, result.Challenge.NewCredential(map[string]any{"type": "hash", "hash": "0xabc"}))
	paid, err := payment.Charge(context.Background(), params)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge())
	assert.Equal(t, "0xreceipt-session", paid.Receipt.Reference)
}

func TestMppChargeRejectsUnsupportedIntent(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, composeTestMethod{name: "tempo"}, composeRealm, composeSecret)
	_, err := payment.Charge(context.Background(), ChargeParams{Intent: mpp.IntentSession, Amount: "1000"})
	assert.EqualError(t, err, `method "tempo" does not support session intent`)
}

func TestComposeMiddlewareServesOffersOfEveryIntent(t *testing.T) {
	t.Parallel()

	newServer := func(name string) *Mpp {
		return newTestServer(t, intentTestMethod{name: name}, composeRealm, composeSecret)
	}
	stripe, solana, tempo := newServer("stripe"), newServer("solana"), newServer("tempo")
	request := ChargeParams{Amount: "1000", Currency: "USD", Recipient: "merchant"}
	session := request
	session.Intent = mpp.IntentSession
	handler := ComposeMiddleware(
		Offer{Mpp: stripe, Params: request},
		Offer{Mpp: solana, Params: request},
		Offer{Mpp: tempo, Params: session},
		Offer{Mpp: tempo, Params: request},
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receipt := ReceiptFromContext(r.Context())
		_, _ = io.WriteString(w, receipt.Reference)
	}))

	offers := func(accept string) []*mpp.Challenge {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/offers", nil)
		if accept != "" {
			r.Header.Set(mpp.HeaderAcceptPayment, accept)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, http.StatusPaymentRequired, w.Code)
		var challenges []*mpp.Challenge
		for _, value := range w.Header().Values(mpp.HeaderWWWAuthenticate) {
			challenge, err := mpp.ParseChallenge(value)
			require.NoError(t, err)
			challenges = append(challenges, challenge)
		}
		return challenges
	}
	names := func(challenges []*mpp.Challenge) []string {
		got := make([]string, len(challenges))
		for i, challenge := range challenges {
			got[i] = challenge.Method + "/" + challenge.Intent
		}
		return got
	}

	// The core specification's Accept-Payment examples.
	tests := []struct {
		name   string
		accept string
		want   []string
	}{
		{"all offers", "", []string{"stripe/charge", "solana/charge", "tempo/session", "tempo/charge"}},
		{"ranked", "tempo/charge, tempo/session, stripe/charge;q=0.5, solana/charge;q=0.3", []string{"tempo/session", "tempo/charge", "stripe/charge", "solana/charge"}},
		{"wildcards", "tempo/*, solana/*;q=0.6, stripe/charge;q=0.2", []string{"tempo/session", "tempo/charge", "solana/charge", "stripe/charge"}},
		{"session excluded", "tempo/charge, tempo/session;q=0, solana/charge;q=0.8, stripe/charge;q=0.4", []string{"tempo/charge", "solana/charge", "stripe/charge"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, names(offers(tt.accept)))
		})
	}

	// A Credential for each of tempo's offers is verified by the intent it echoes.
	for _, challenge := range offers("") {
		if challenge.Method != "tempo" {
			continue
		}
		r := httptest.NewRequest(http.MethodGet, "/offers", nil)
		r.Header.Set(mpp.HeaderAuthorization, mustFormatCredential(t, challenge.NewCredential(map[string]any{"type": "hash", "hash": "0xabc"})))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "0xreceipt-"+challenge.Intent, w.Body.String())
	}
}

func TestComposeRejectsCredentialForAnotherIntentOfTheMethod(t *testing.T) {
	t.Parallel()

	tempo := newTestServer(t, intentTestMethod{name: "tempo"}, composeRealm, composeSecret)
	charge := Offer{Mpp: tempo, Params: ChargeParams{Amount: "1000"}}
	session := Offer{Mpp: tempo, Params: ChargeParams{Intent: mpp.IntentSession, Amount: "1000"}}

	// A session Challenge from another route is not accepted by a route
	// offering only the method's charge.
	issued, err := Compose(context.Background(), "", session)
	require.NoError(t, err)
	credential := mustFormatCredential(t, issued.Challenges[0].NewCredential(map[string]any{"type": "hash", "hash": "0xabc"}))
	result, err := Compose(context.Background(), credential, charge)
	require.Error(t, err)
	require.True(t, result.IsChallenge())
	assert.Equal(t, mpp.IntentCharge, result.Challenge.Intent)
}

// mismatchedIntentMethod registers its session intent under the key "stream",
// so a Challenge signed for "session" would be verified under another key.
type mismatchedIntentMethod struct{}

func (mismatchedIntentMethod) Name() string { return "tempo" }

func (mismatchedIntentMethod) Intents() map[string]Intent {
	return map[string]Intent{
		mpp.IntentCharge:  namedTestIntent{method: "tempo", name: mpp.IntentCharge},
		"stream":          namedTestIntent{method: "tempo", name: mpp.IntentSession},
		mpp.IntentSession: namedTestIntent{method: "tempo", name: mpp.IntentCharge},
	}
}

func TestMppChargeRejectsIntentKeyDifferentFromName(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, mismatchedIntentMethod{}, composeRealm, composeSecret)
	_, err := payment.Charge(context.Background(), ChargeParams{Intent: "stream", Amount: "1000"})
	assert.EqualError(t, err, `method "tempo" registers intent "session" under key "stream": keys must equal the intent's Name`)
	_, err = payment.Charge(context.Background(), ChargeParams{Intent: mpp.IntentSession, Amount: "1000"})
	assert.EqualError(t, err, `method "tempo" registers intent "charge" under key "session": keys must equal the intent's Name`)

	// The charge key still matches its Name and keeps working.
	result, err := payment.Charge(context.Background(), ChargeParams{Amount: "1000"})
	require.NoError(t, err)
	assert.Equal(t, mpp.IntentCharge, result.Challenge.Intent)
}

func TestComposeRejectsOfferWhoseIntentKeyDiffersFromName(t *testing.T) {
	t.Parallel()

	payment := newTestServer(t, mismatchedIntentMethod{}, composeRealm, composeSecret)
	_, err := Compose(context.Background(), "", Offer{Mpp: payment, Params: ChargeParams{Intent: "stream", Amount: "1000"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `keys must equal the intent's Name`)
}

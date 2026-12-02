package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestComposeMiddlewareOrdersOffersByAcceptPayment(t *testing.T) {
	var mu sync.Mutex
	var created []string
	events := WithEvents(Events{ChallengeCreated: func(_ context.Context, challenge *mpp.Challenge) {
		mu.Lock()
		defer mu.Unlock()
		created = append(created, challenge.Method)
	}})
	newServer := func(name string) *Mpp {
		m, err := New(composeTestMethod{name: name}, composeRealm, composeSecret, events)
		require.NoError(t, err)
		return m
	}
	alpha, beta, gamma := newServer("alpha"), newServer("beta"), newServer("gamma")
	handler := ComposeMiddleware(
		ComposeConfig{Mpp: alpha, Params: ChargeParams{Amount: "1.00"}},
		ComposeConfig{Mpp: beta, Params: ChargeParams{Amount: "2.00"}},
		ComposeConfig{Mpp: gamma, Params: ChargeParams{Amount: "3.00"}},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))

	methods := func(header string) []string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/resource", nil)
		if header != "" {
			r.Header.Set(mpp.HeaderAcceptPayment, header)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, http.StatusPaymentRequired, w.Code)
		var got []string
		for _, value := range w.Header().Values(mpp.HeaderWWWAuthenticate) {
			challenge, err := mpp.ParseChallenge(value)
			require.NoError(t, err)
			got = append(got, challenge.Method)
		}
		return got
	}

	tests := []struct {
		name, header string
		want         []string
	}{
		{"absent", "", []string{"alpha", "beta", "gamma"}},
		{"ordered by q", "alpha/charge;q=0.5, beta/charge, gamma/charge;q=0.7", []string{"beta", "gamma", "alpha"}},
		{"q=0 dropped", "beta/charge, alpha/charge;q=0, */*;q=0.1", []string{"beta", "gamma"}},
		{"q=0 wildcard", "*/*;q=0, alpha/*", []string{"alpha"}},
		{"unmatched dropped", "gamma/charge", []string{"gamma"}},
		{"none acceptable", "stripe/charge", []string{"alpha", "beta", "gamma"}},
		{"malformed", "not a payment range", []string{"alpha", "beta", "gamma"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			created = nil
			mu.Unlock()
			assert.Equal(t, tt.want, methods(tt.header))
			// Only the offers the response returns are reported as created.
			mu.Lock()
			defer mu.Unlock()
			assert.ElementsMatch(t, tt.want, created)
		})
	}
}

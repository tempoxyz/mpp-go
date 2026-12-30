package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// TestComposeRejectsWithOfferOfCredentialTerms rejects a Credential issued for
// another route with a Challenge for the offer the client is paying, not the
// first offer of the same method and intent.
func TestComposeRejectsWithOfferOfCredentialTerms(t *testing.T) {
	payment := newTestServer(t, composeTestMethod{name: "tempo"}, composeRealm, composeSecret)
	handler := ComposeMiddleware(
		ComposeConfig{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: "A"}},
		ComposeConfig{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: "B"}},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(method, authorization string) (int, []*mpp.Challenge) {
		req := httptest.NewRequest(method, "/resource", nil)
		if authorization != "" {
			req.Header.Set(mpp.HeaderAuthorization, authorization)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var challenges []*mpp.Challenge
		for _, value := range rec.Header().Values(mpp.HeaderWWWAuthenticate) {
			challenge, err := mpp.ParseChallenge(value)
			require.NoError(t, err)
			challenges = append(challenges, challenge)
		}
		return rec.Code, challenges
	}

	_, issued := serve(http.MethodGet, "")
	require.Len(t, issued, 2)
	for _, challenge := range issued {
		authorization := mustFormatCredential(t, challenge.NewCredential(map[string]any{}))

		// The Challenge is scoped to GET, so no POST offer accepts it.
		status, retry := serve(http.MethodPost, authorization)
		require.Equal(t, http.StatusPaymentRequired, status)
		require.Len(t, retry, 1)
		assert.Equal(t, challenge.Request["currency"], retry[0].Request["currency"])

		status, _ = serve(http.MethodPost, mustFormatCredential(t, retry[0].NewCredential(map[string]any{})))
		assert.Equal(t, http.StatusOK, status)
	}
}

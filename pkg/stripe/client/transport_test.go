package chargeclient_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	stripecharge "github.com/tempoxyz/mpp-go/pkg/stripe/client"
)

// A client offered Stripe Challenges for both modes pays the one in its own
// mode, even when the other mode's comes first.
func TestTransportSkipsOtherModeChallenge(t *testing.T) {
	t.Parallel()
	var challenges []*mpp.Challenge
	var paid string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			for _, challenge := range challenges {
				w.Header().Add("WWW-Authenticate", mpptest.FormatChallenge(challenge))
			}
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		credential, err := mpp.ParseCredential(r.Header.Get("Authorization"))
		if err == nil {
			paid = credential.Challenge.ID
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	parsed, err := url.Parse(srv.URL)
	require.NoError(t, err)
	testMode := mpptest.NewChallenge("secret", parsed.Host, "stripe", "charge", request(map[string]any{"livemode": false, "networkId": "profile_123"}))
	liveMode := mpptest.NewChallenge("secret", parsed.Host, "stripe", "charge", request(map[string]any{"livemode": true, "networkId": "profile_123"}))
	challenges = []*mpp.Challenge{testMode, liveMode}

	live := true
	method, err := stripecharge.New(stripecharge.Config{Livemode: &live, SPT: "spt_123"})
	require.NoError(t, err)
	transport, err := client.NewHTTPTransport([]client.Method{method}, http.DefaultTransport)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, liveMode.ID, paid)
}

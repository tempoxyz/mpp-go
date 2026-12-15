package client

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	mpp "github.com/tempoxyz/mpp-go/pkg/mpp"
)

// A Transport stacked inside another sends its Credential, and the server
// answers payment-expired with a fresh Challenge: the outer Transport never
// saw that Credential, but must not pay the fresh Challenge either.
func TestTransport_NestedExpiredCredentialDoesNotAuthorizeReplacement(t *testing.T) {
	original := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh.ID = "fresh"
	rounds := 0
	server := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rounds++
		h := http.Header{}
		switch rounds {
		case 1:
			h.Set(mpp.HeaderWWWAuthenticate, mpptest.FormatChallenge(original))
			return &http.Response{StatusCode: http.StatusPaymentRequired, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		case 2:
			assert.NotEmpty(t, req.Header.Get(mpp.HeaderAuthorization))
			h.Set(mpp.HeaderWWWAuthenticate, mpptest.FormatChallenge(fresh))
			h.Set("Content-Type", "application/problem+json")
			return &http.Response{StatusCode: http.StatusPaymentRequired, Header: h, Body: io.NopCloser(strings.NewReader(`{"type":"https://paymentauth.org/problems/payment-expired","status":402}`)), Request: req}, nil
		default:
			t.Error("paid a new Challenge after payment-expired answered a sent Credential")
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
		}
	})
	innerMethod := &mockMethod{name: "tempo", cred: newTestCredential("tempo")}
	outerMethod := &mockMethod{name: "tempo", cred: newTestCredential("tempo")}
	outer := newTestTransport([]Method{outerMethod}, newTestTransport([]Method{innerMethod}, server))
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
	require.NoError(t, err)
	resp, err := outer.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusPaymentRequired, resp.StatusCode)
	assert.Equal(t, 1, innerMethod.calls)
	assert.Zero(t, outerMethod.calls)
	assert.Equal(t, 2, rounds)
}

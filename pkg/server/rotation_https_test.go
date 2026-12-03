package server

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

const rotatedSecret = "rotated-secret-key-minimum-32-bytes-long"

func TestPreviousSecretKeysVerifyChallengesIssuedBeforeRotation(t *testing.T) {
	before := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	params := ChargeParams{Amount: "1.00"}
	unpaid := httptest.NewRecorder()
	ChargeMiddleware(before, params)(http.NotFoundHandler()).ServeHTTP(unpaid, httptest.NewRequest(http.MethodGet, "/paid", nil))
	require.Equal(t, http.StatusPaymentRequired, unpaid.Code)
	challenge, err := mpp.ParseChallenge(unpaid.Header().Get(mpp.HeaderWWWAuthenticate))
	require.NoError(t, err)
	credential := mpptest.FormatCredential(&mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "hash", "hash": "0xabc"}})

	pay := func(m *Mpp) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/paid", nil)
		r.Header.Set("Authorization", credential)
		w := httptest.NewRecorder()
		ChargeMiddleware(m, params)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(w, r)
		return w
	}

	// Without the previous secret, a rotation rejects the old Challenge.
	rotated := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, rotatedSecret)
	assert.Equal(t, http.StatusPaymentRequired, pay(rotated).Code)

	withPrevious := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, rotatedSecret, WithPreviousSecretKeys(composeSecret))
	assert.Equal(t, http.StatusOK, pay(withPrevious).Code)

	// New Challenges are bound with the current secret.
	fresh := httptest.NewRecorder()
	ChargeMiddleware(withPrevious, params)(http.NotFoundHandler()).ServeHTTP(fresh, httptest.NewRequest(http.MethodGet, "/paid", nil))
	issued, err := mpp.ParseChallenge(fresh.Header().Get(mpp.HeaderWWWAuthenticate))
	require.NoError(t, err)
	assert.True(t, issued.VerifyID(rotatedSecret))
	assert.False(t, issued.VerifyID(composeSecret))

	_, err = New(composeTestMethod{name: "alpha"}, composeRealm, rotatedSecret, WithPreviousSecretKeys("short"))
	assert.Error(t, err)
}

func TestRequireHTTPSRefusesPlainHTTP(t *testing.T) {
	m := newTestServer(t, composeTestMethod{name: "alpha"}, composeRealm, composeSecret, WithRequireHTTPS(true))
	handler := ChargeMiddleware(m, ChargeParams{Amount: "1.00"})(http.NotFoundHandler())

	tests := []struct {
		name      string
		url       string
		forwarded string
		tls       bool
		refused   bool
	}{
		{name: "plain http", url: "http://api.example.com/paid", refused: true},
		{name: "tls", url: "https://api.example.com/paid", tls: true},
		{name: "loopback", url: "http://127.0.0.1:8080/paid"},
		{name: "localhost", url: "http://localhost/paid"},
		{name: "ipv6 loopback", url: "http://[::1]:8080/paid"},
		{name: "forwarded https", url: "http://api.example.com/paid", forwarded: "https"},
		{name: "forwarded http on loopback", url: "http://127.0.0.1/paid", forwarded: "http, https", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tt.url, nil)
			if !tt.tls {
				r.TLS = nil
			} else {
				r.TLS = &tls.ConnectionState{}
			}
			if tt.forwarded != "" {
				r.Header.Set("X-Forwarded-Proto", tt.forwarded)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if !tt.refused {
				assert.Equal(t, http.StatusPaymentRequired, w.Code)
				return
			}
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Empty(t, w.Header().Values(mpp.HeaderWWWAuthenticate))
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, string(mpp.ErrorTypeBadRequest), problem["type"])
		})
	}
}

func TestDetectRequireHTTPS(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "true": true, " TRUE ": true, "0": false, "": false, "yes": false} {
		t.Setenv("MPP_REQUIRE_HTTPS", value)
		assert.Equal(t, want, DetectRequireHTTPS(), "MPP_REQUIRE_HTTPS=%q", value)
	}
	t.Setenv("MPP_REQUIRE_HTTPS", "1")
	m, err := New(composeTestMethod{name: "alpha"}, composeRealm, composeSecret)
	require.NoError(t, err)
	assert.True(t, m.requireHTTPS)
}

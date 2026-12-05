package client

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// TestTransport_RoundTrip_ClearsStalePaymentCredential pays a new Challenge
// that selects Authorization after the caller's credential in
// Payment-Authorization was refused: the retry drops the stale credential
// from Payment-Authorization and keeps the field's other members, as mppx does.
func TestTransport_RoundTrip_ClearsStalePaymentCredential(t *testing.T) {
	challenge := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "1"})
	var retry http.Header
	calls := 0
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			header := http.Header{}
			header.Set("WWW-Authenticate", mpptest.FormatChallenge(challenge))
			return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody}, nil
		}
		retry = req.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	stale, err := mpp.FormatCredential(newTestCredential("tempo"))
	require.NoError(t, err)
	method := &mockMethod{name: "tempo", cred: newTestCredential("tempo")}
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
	require.NoError(t, err)
	req.Header.Set(mpp.HeaderPaymentAuthorization, "Bearer app, "+stale)

	resp, err := newTestTransport([]Method{method}, inner).RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 2, calls)
	assert.True(t, strings.HasPrefix(retry.Get("Authorization"), "Payment "))
	assert.Equal(t, []string{"Bearer app"}, retry.Values(mpp.HeaderPaymentAuthorization))
	assert.Equal(t, "Bearer app, "+stale, req.Header.Get(mpp.HeaderPaymentAuthorization), "the caller's request is not modified")
}

// TestTransport_RoundTrip_KeepsAuthParamNamedPayment pays a Challenge that
// selects Payment-Authorization while Authorization holds another scheme's
// credential with an auth-param named Payment (whitespace before its "="):
// the retry keeps that credential whole.
func TestTransport_RoundTrip_KeepsAuthParamNamedPayment(t *testing.T) {
	challenge := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "1"},
		mpp.WithHeader(mpp.HeaderPaymentAuthorization))
	var retry http.Header
	calls := 0
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			header := http.Header{}
			header.Set("WWW-Authenticate", mpptest.FormatChallenge(challenge))
			return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody}, nil
		}
		retry = req.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	digest := "Digest username=\"alice\", Payment\t=on, realm=\"r\", nonce=\"n\", response=\"x\""
	method := &mockMethod{name: "tempo", cred: newTestCredential("tempo")}
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", digest)

	resp, err := newTestTransport([]Method{method}, inner).RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 2, calls)
	assert.Equal(t, []string{digest}, retry.Values("Authorization"))
	assert.True(t, strings.HasPrefix(retry.Get(mpp.HeaderPaymentAuthorization), "Payment "))
}

// TestTransport_RoundTrip_KeepsBareSchemeAfterStaleCredential pays a Challenge
// that selects Payment-Authorization while Authorization holds a stale
// Payment credential followed by a bare scheme: the retry drops only the
// Payment member and keeps the bare scheme in Authorization.
func TestTransport_RoundTrip_KeepsBareSchemeAfterStaleCredential(t *testing.T) {
	challenge := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "1"},
		mpp.WithHeader(mpp.HeaderPaymentAuthorization))
	var retry http.Header
	calls := 0
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			header := http.Header{}
			header.Set("WWW-Authenticate", mpptest.FormatChallenge(challenge))
			return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody}, nil
		}
		retry = req.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	stale, err := mpp.FormatCredential(newTestCredential("tempo"))
	require.NoError(t, err)
	method := &mockMethod{name: "tempo", cred: newTestCredential("tempo")}
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", stale+", ConnectionAuth")

	resp, err := newTestTransport([]Method{method}, inner).RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 2, calls)
	assert.Equal(t, []string{"ConnectionAuth"}, retry.Values("Authorization"))
	assert.True(t, strings.HasPrefix(retry.Get(mpp.HeaderPaymentAuthorization), "Payment "))
}

func TestSetPaymentCredential(t *testing.T) {
	tests := []struct {
		name                      string
		header                    http.Header
		field                     string
		wantAuth, wantPaymentAuth []string
	}{
		{
			name:            "stale credential in the field the new challenge does not select",
			header:          http.Header{"Payment-Authorization": {"Payment stale"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: nil,
		},
		{
			name:            "only Payment members, in any case",
			header:          http.Header{"Authorization": {"payment stale"}, "Payment-Authorization": {"Bearer app, PAYMENT stale"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: []string{"Bearer app"},
		},
		{
			name:            "non-Payment value in Payment-Authorization",
			header:          http.Header{"Payment-Authorization": {"Bearer app"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: []string{"Bearer app"},
		},
		{
			name:            "stale credential in Authorization for a Payment-Authorization challenge",
			header:          http.Header{"Authorization": {"Bearer app, Payment stale"}},
			field:           "Payment-Authorization",
			wantAuth:        []string{"Bearer app"},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "quoted commas in another credential are kept",
			header:          http.Header{"Authorization": {`Digest username="alice, Payment user", realm="a,b", Payment stale`}},
			field:           "Payment-Authorization",
			wantAuth:        []string{`Digest username="alice, Payment user", realm="a,b"`},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "quoted commas without a Payment member leave the field unchanged",
			header:          http.Header{"Authorization": {`Digest username="alice, Payment user", realm="r"`}},
			field:           "Payment-Authorization",
			wantAuth:        []string{`Digest username="alice, Payment user", realm="r"`},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "auth-params after a Payment token go with it",
			header:          http.Header{"Payment-Authorization": {"Bearer app, Payment stale, realm=x"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: []string{"Bearer app"},
		},
		{
			name:            "the selected field is replaced",
			header:          http.Header{"Authorization": {"Bearer app, Payment stale"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: nil,
		},
		{
			name:            "an auth-param named Payment in another credential is kept",
			header:          http.Header{"Authorization": {"Digest username=\"alice\", Payment\t=on, realm=\"r\", nonce=\"n\", Payment stale"}},
			field:           "Payment-Authorization",
			wantAuth:        []string{"Digest username=\"alice\", Payment\t=on, realm=\"r\", nonce=\"n\""},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "a bare scheme after a Payment member is kept",
			header:          http.Header{"Authorization": {"Payment stale, ConnectionAuth"}},
			field:           "Payment-Authorization",
			wantAuth:        []string{"ConnectionAuth"},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "a bare scheme before a Payment member is kept",
			header:          http.Header{"Authorization": {"ConnectionAuth, Payment stale"}},
			field:           "Payment-Authorization",
			wantAuth:        []string{"ConnectionAuth"},
			wantPaymentAuth: []string{"Payment fresh"},
		},
		{
			name:            "PaymentX is not the Payment scheme",
			header:          http.Header{"Payment-Authorization": {"PaymentX token"}},
			field:           "Authorization",
			wantAuth:        []string{"Payment fresh"},
			wantPaymentAuth: []string{"PaymentX token"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setPaymentCredential(tt.header, tt.field, "Payment fresh")
			assert.Equal(t, tt.wantAuth, tt.header.Values("Authorization"))
			assert.Equal(t, tt.wantPaymentAuth, tt.header.Values(mpp.HeaderPaymentAuthorization))
		})
	}
}

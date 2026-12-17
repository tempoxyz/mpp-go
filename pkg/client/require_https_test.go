package client

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestTransportRequireHTTPS(t *testing.T) {
	const challenge = `Payment id="abc", realm="example.test", method="tempo", intent="payment", request="e30"`
	tests := []struct {
		url     string
		require bool
		paid    bool
	}{
		{"http://api.example.com/paid", true, false},
		{"https://api.example.com/paid", true, true},
		{"http://localhost:8080/paid", true, true},
		{"http://LOCALHOST:8080/paid", true, false},
		{"http://127.0.0.1:8080/paid", true, true},
		{"http://[::1]:8080/paid", true, true},
		{"http://api.example.com/paid", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			credentials := 0
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				status := http.StatusPaymentRequired
				if r.Header.Get("Authorization") != "" {
					credentials++
					status = http.StatusOK
				} else {
					header.Set(mpp.HeaderWWWAuthenticate, challenge)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			method := &recordingMethod{}
			transport, err := NewHTTPTransport([]Method{method}, inner, WithRequireHTTPS(tt.require))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			if tt.paid {
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, 1, credentials)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrHTTPSRequired))
			assert.Zero(t, credentials)
			// Refused before any Credential is created.
			assert.Empty(t, method.ids)
		})
	}
}

func TestTransportRequireHTTPSRefusesBeforeSpendingApproval(t *testing.T) {
	const challenge = `Payment id="abc", realm="example.test", method="tempo", intent="payment", request="e30"`
	authorized := 0
	hook := WithAuthorize(func(context.Context, Requirement, *mpp.Challenge) error {
		authorized++
		return nil
	})
	for name, option := range map[string]Option{"authorize": hook, "maxPayment": WithMaxPayment()} {
		t.Run(name, func(t *testing.T) {
			authorized = 0
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				header.Set(mpp.HeaderWWWAuthenticate, challenge)
				return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			method := &recordingMethod{}
			transport, err := NewHTTPTransport([]Method{method}, inner, WithRequireHTTPS(true), option)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "http://api.example.com/paid", nil)
			require.NoError(t, err)
			_, err = transport.RoundTrip(req)
			assert.ErrorIs(t, err, ErrHTTPSRequired)
			assert.Zero(t, authorized)
			assert.Empty(t, method.ids)
		})
	}
}

func TestTransportRequireHTTPSFromEnvironment(t *testing.T) {
	t.Setenv("MPP_REQUIRE_HTTPS", "true")
	assert.True(t, requireHTTPS(nil))
	off := false
	assert.False(t, requireHTTPS(&off))
	t.Setenv("MPP_REQUIRE_HTTPS", "0")
	assert.False(t, requireHTTPS(nil))
}

type trackedHTTPSBody struct {
	io.Reader
	closed bool
}

func (b *trackedHTTPSBody) Close() error { b.closed = true; return nil }

func TestTransportRequireHTTPSChecksCallerCredentialsBeforeDispatch(t *testing.T) {
	for _, header := range []string{mpp.HeaderAuthorization, mpp.HeaderPaymentAuthorization} {
		t.Run(header, func(t *testing.T) {
			dispatched := false
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				dispatched = true
				_ = r.Body.Close()
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			transport, err := NewHTTPTransport([]Method{&recordingMethod{}}, inner, WithRequireHTTPS(true))
			require.NoError(t, err)
			body := &trackedHTTPSBody{Reader: strings.NewReader("request")}
			req, err := http.NewRequest(http.MethodPost, "http://api.example.com/paid", body)
			require.NoError(t, err)
			req.Header.Set(header, "Payment opaque")
			resp, err := transport.RoundTrip(req)
			assert.ErrorIs(t, err, ErrHTTPSRequired)
			assert.Nil(t, resp)
			assert.False(t, dispatched)
			assert.True(t, body.closed)
		})
	}
}

func TestTransportRequireHTTPSSendsPaymentShapedMetadata(t *testing.T) {
	dispatched := false
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatched = true
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	transport, err := NewHTTPTransport([]Method{&recordingMethod{}}, inner, WithRequireHTTPS(true))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com/free", nil)
	require.NoError(t, err)
	req.Header.Set("X-Status", "Payment pending")
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, dispatched)
}

func TestTransportRequireHTTPSFindsCustomFieldCredential(t *testing.T) {
	credential := (&mpp.Challenge{ID: "abc", Realm: "example.test", Method: "tempo", Intent: "charge", RequestB64: "e30"}).NewCredential(map[string]any{})
	value, err := mpp.FormatCredential(credential)
	require.NoError(t, err)
	for range 20 {
		dispatched := false
		inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			dispatched = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		})
		transport, err := NewHTTPTransport([]Method{&recordingMethod{}}, inner, WithRequireHTTPS(true))
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, "http://api.example.com/paid", nil)
		require.NoError(t, err)
		req.Header.Set("X-Status", "Payment pending")
		req.Header.Set("X-Payment-Credential", value)
		_, err = transport.RoundTrip(req)
		assert.ErrorIs(t, err, ErrHTTPSRequired)
		assert.False(t, dispatched)
	}
}

func TestTransportRequireHTTPSFindsCustomFieldCredentialWithoutRealm(t *testing.T) {
	for name, challenge := range map[string]string{
		"missing": `{"id":"abc","method":"tempo","intent":"charge","request":"e30"}`,
		"null":    `{"id":"abc","realm":null,"method":"tempo","intent":"charge","request":"e30"}`,
	} {
		t.Run(name, func(t *testing.T) {
			value := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(`{"challenge":`+challenge+`,"payload":{}}`))
			_, err := mpp.ParseCredential(value)
			require.Error(t, err)
			dispatched := false
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				dispatched = true
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
			})
			transport, err := NewHTTPTransport([]Method{&recordingMethod{}}, inner, WithRequireHTTPS(true))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "http://api.example.com/paid", nil)
			require.NoError(t, err)
			req.Header.Set("X-Payment-Credential", value)
			_, err = transport.RoundTrip(req)
			assert.ErrorIs(t, err, ErrHTTPSRequired)
			assert.False(t, dispatched)
		})
	}
}

func TestCallerCredentialOverSizeLimitStaysUnreadable(t *testing.T) {
	padding := strings.Repeat(" ", 64*1024)
	raw := `{"challenge":{"id":"abc","method":"tempo","intent":"charge","request":"e30"},"payload":{}` + padding + `}`
	value := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(raw))
	_, _, err := parseCallerCredential(value)
	assert.Error(t, err)
	header := http.Header{}
	header.Set(mpp.HeaderAuthorization, value)
	sent, unreadable, _, cred := callerCredential(header)
	assert.True(t, sent)
	assert.True(t, unreadable)
	assert.Nil(t, cred)
}

func TestCallerCredentialWithoutRealmOtherwiseMalformedIsMetadata(t *testing.T) {
	// A custom-field value refused for its realm that the compatibility read
	// finds malformed for another reason is metadata, not a credential.
	raw := `{"challenge":{"id":"abc","method":"tempo","intent":"charge","request":"e30"},"payload":{},"source":1}`
	value := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(raw))
	_, err := mpp.ParseCredential(value)
	require.ErrorContains(t, err, "missing required field: realm")
	header := http.Header{}
	header.Set("X-Status", value)
	sent, unreadable, _, cred := callerCredential(header)
	assert.True(t, sent)
	assert.False(t, unreadable)
	assert.Nil(t, cred)
}

func TestCallerCredentialWithoutRealmAtSizeLimit(t *testing.T) {
	// A value at the size limit that the realm rewrite pushes over it is
	// still the caller's credential: unreadable, never metadata.
	value := ""
	for n := 40 * 1024; ; n++ {
		raw := `{"challenge":{"id":"abc","method":"tempo","intent":"charge","request":"e30"},"payload":{"pad":"` + strings.Repeat("a", n) + `"}}`
		candidate := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(raw))
		if len(candidate) > 64*1024 {
			break
		}
		value = candidate
	}
	_, err := mpp.ParseCredential(value)
	require.ErrorContains(t, err, "missing required field: realm")
	header := http.Header{}
	header.Set("X-Payment-Credential", value)
	sent, unreadable, _, cred := callerCredential(header)
	assert.True(t, sent)
	assert.True(t, unreadable)
	assert.Nil(t, cred)

	dispatched := false
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatched = true
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	transport, err := NewHTTPTransport([]Method{&recordingMethod{}}, inner, WithRequireHTTPS(true))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com/paid", nil)
	require.NoError(t, err)
	req.Header.Set("X-Payment-Credential", value)
	_, err = transport.RoundTrip(req)
	assert.ErrorIs(t, err, ErrHTTPSRequired)
	assert.False(t, dispatched)
}

func TestInvalidDigestMetadataIsNotUnreadable(t *testing.T) {
	// A Payment-shaped value in another header that is not otherwise a valid
	// credential stays metadata, even when its digest is invalid.
	value := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(`{"challenge":{"digest":"sha-512=:AAAA:"},"payload":{}}`))
	header := http.Header{}
	header.Set("X-Status", value)
	_, unreadable, _, cred := callerCredential(header)
	assert.False(t, unreadable)
	assert.Nil(t, cred)
}

func TestCallerCredentialWithInvalidDigestIsUnreadable(t *testing.T) {
	// A caller's credential refused only for its digest names a payment the
	// caller may have made: it is unreadable, never metadata.
	raw := `{"challenge":{"id":"abc","realm":"api.example.com","method":"tempo","intent":"charge","request":"e30","digest":"sha-512=:AAAA:"},"payload":{}}`
	value := mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString([]byte(raw))
	_, err := mpp.ParseCredential(value)
	require.ErrorContains(t, err, "invalid digest format")
	for _, name := range []string{mpp.HeaderAuthorization, "X-Payment-Credential"} {
		header := http.Header{}
		header.Set(name, value)
		sent, unreadable, _, cred := callerCredential(header)
		assert.True(t, sent, name)
		assert.True(t, unreadable, name)
		assert.Nil(t, cred, name)
	}
}

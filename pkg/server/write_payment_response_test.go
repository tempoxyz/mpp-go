package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
)

func writerTestChallenge(t *testing.T, realm, method string) *mpp.Challenge {
	t.Helper()
	challenge, err := mpp.NewChallengeWithError("secret", realm, method, mpp.IntentCharge, map[string]any{"amount": "1"})
	require.NoError(t, err)
	return challenge
}

func problemType(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var problem map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	return problem["type"].(string)
}

func TestWritePaymentResponseInitialChallenges(t *testing.T) {
	t.Parallel()

	tempo := writerTestChallenge(t, "api.example.com", "tempo")
	stripe := writerTestChallenge(t, "api.example.com", "stripe")
	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, nil, tempo, nil, stripe)

	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	values := rec.Header().Values(mpp.HeaderWWWAuthenticate)
	require.Len(t, values, 2)
	for i, want := range []*mpp.Challenge{tempo, stripe} {
		parsed, err := mpp.ParseChallenge(values[i])
		require.NoError(t, err)
		assert.Equal(t, want.ID, parsed.ID)
		assert.True(t, parsed.VerifyID("secret"), "realm comes from the challenge")
	}
}

func TestWritePaymentResponseNoChallengesIsInternalError(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, string(mpp.ErrorTypeInternalPayment), problemType(t, rec))
}

func TestWritePaymentResponseErrorWithRetryChallenges(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrVerificationFailed("bad signature"), writerTestChallenge(t, "api.example.com", "tempo"))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	assert.Len(t, rec.Header().Values(mpp.HeaderWWWAuthenticate), 1)
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), problemType(t, rec))
}

func TestWritePaymentResponseOutcomeUnknownOmitsChallenges(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrPaymentOutcomeUnknown("abc"), writerTestChallenge(t, "api.example.com", "tempo"))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Empty(t, rec.Header().Values(mpp.HeaderWWWAuthenticate))
	assert.Equal(t, string(mpp.ErrorTypePaymentOutcomeUnknown), problemType(t, rec))
}

func TestWritePaymentResponseHidesUnexpectedErrors(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, errors.New("dial tcp 10.0.0.1: refused"))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "10.0.0.1")
}

func TestWritePaymentResponseSerializationFailure(t *testing.T) {
	t.Parallel()

	broken := *writerTestChallenge(t, "api.example.com", "tempo")
	broken.Method = ""
	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, nil, writerTestChallenge(t, "api.example.com", "tempo"), &broken)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Empty(t, rec.Header().Values(mpp.HeaderWWWAuthenticate), "no partial set of offers")

	scoped, err := mpp.NewChallengeWithError("secret", "api.example.com", "tempo", mpp.IntentCharge, map[string]any{
		"amount": "1",
	}, mpp.WithMeta(map[string]string{"_mppx_scope": "GET /paid/" + strings.Repeat("a", 16<<10)}))
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, nil, scoped)
	assert.Equal(t, http.StatusRequestURITooLong, rec.Code)
}

func TestWritePaymentResponseRetryAfter(t *testing.T) {
	t.Parallel()

	challenge := writerTestChallenge(t, "api.example.com", "tempo")

	// A 402 that sets RetryAfter carries Retry-After beside its challenge.
	verification := mpp.ErrVerificationFailed("settlement pending").WithRetryAfter(5 * time.Second)
	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, verification, challenge)
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Equal(t, "5", rec.Header().Get("Retry-After"))
	assert.NotEmpty(t, rec.Header().Get(mpp.HeaderWWWAuthenticate))
	var problem map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.NotContains(t, problem, "retryAfter")

	// So does a 500.
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrInternalPayment().WithRetryAfter(30*time.Second), challenge)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))

	// Nothing sends it by default.
	for _, err := range []error{nil, mpp.ErrVerificationFailed("amount mismatch"), mpp.ErrInternalPayment()} {
		rec = httptest.NewRecorder()
		server.WritePaymentResponse(rec, err, challenge)
		assert.Empty(t, rec.Header().Values("Retry-After"))
	}
}

func TestWritePaymentResponseWrappedIdentityErrorIsNotARejection(t *testing.T) {
	t.Parallel()

	identity := &server.IdentityError{Status: server.IdentityForbidden, Reason: "internal tier lookup"}

	// An intent's PaymentError keeps its own problem and challenges.
	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrVerificationFailed("bad signature").WithCause(identity),
		writerTestChallenge(t, "api.example.com", "tempo"))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Len(t, rec.Header().Values(mpp.HeaderWWWAuthenticate), 1)
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), problemType(t, rec))
	assert.NotContains(t, rec.Body.String(), "internal tier lookup")

	// Any other wrapper is still a redacted internal error.
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, fmt.Errorf("verify: %w", identity))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, string(mpp.ErrorTypeInternalPayment), problemType(t, rec))
	assert.NotContains(t, rec.Body.String(), "internal tier lookup")

	// The IdentityError itself is the rejection.
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, identity)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, rec.Header().Values(mpp.HeaderWWWAuthenticate))
}

func TestIdentityErrorUnknownStatusIsInternalError(t *testing.T) {
	t.Parallel()

	rejection := &server.IdentityError{Status: server.IdentityValid, Reason: "unexpected"}
	assert.Equal(t, http.StatusInternalServerError, rejection.StatusCode())
	rec := httptest.NewRecorder()
	rejection.ServeHTTP(rec, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

// captureDefaultLog sends slog's default logger to a buffer for the rest of
// the test. Tests that call it must not run in parallel.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// The response hides an internal error's cause, so the server logs it.
func TestWritePaymentResponseLogsInternalErrors(t *testing.T) {
	logs := captureDefaultLog(t)

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, errors.New("tempo server: recipient must be configured"))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "recipient")
	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), `msg="mpp: internal payment error" error="tempo server: recipient must be configured"`)

	logs.Reset()
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrInternalPayment().WithCause(errors.New("rpc unavailable")))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, logs.String(), `error="rpc unavailable"`)

	logs.Reset()
	rec = httptest.NewRecorder()
	server.WritePaymentResponse(rec, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, logs.String(), "no challenges could be generated")
}

// Rejected Credentials and payment-required responses are not server errors.
func TestWritePaymentResponseDoesNotLogClientErrors(t *testing.T) {
	logs := captureDefaultLog(t)

	challenge := writerTestChallenge(t, "api.example.com", "tempo")
	server.WritePaymentResponse(httptest.NewRecorder(), nil, challenge)
	server.WritePaymentResponse(httptest.NewRecorder(), mpp.ErrVerificationFailed("bad signature"), challenge)
	server.WritePaymentResponse(httptest.NewRecorder(), mpp.ErrMalformedCredential("bad base64"))
	assert.Empty(t, logs.String())
}

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

type middlewareTestMethod struct{}

func (middlewareTestMethod) Name() string { return "tempo" }

func (middlewareTestMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": verifyTestIntent{}}
}

type verificationFailedMethod struct{}

func (verificationFailedMethod) Name() string { return "tempo" }

func (verificationFailedMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": verificationFailedIntent{}}
}

type verificationFailedIntent struct{}

func (verificationFailedIntent) Name() string { return "charge" }

func (verificationFailedIntent) Verify(_ context.Context, _ *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	return nil, mpp.ErrVerificationFailed("bad proof")
}

func TestChargeMiddleware_EndToEnd(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, CredentialFromContext(r.Context()).Source+":"+ReceiptFromContext(r.Context()).Reference)
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	challengeResponse, err := http.Get(server.URL)
	if !assert.NoErrorf(t, err,
		"http.Get() error = %v", err) {
		return
	}

	defer challengeResponse.Body.Close()
	if !assert.Equalf(t, http.StatusPaymentRequired, challengeResponse.StatusCode,
		"challenge status = %d, want %d", challengeResponse.StatusCode, http.StatusPaymentRequired) {
		return
	}

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	if !assert.NoErrorf(t, err,
		"ParseChallenge() error = %v", err) {
		return
	}

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Source:    "did:key:z6Mkrdemo",
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}

	retry, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if !assert.NoErrorf(t, err,
		"http.NewRequest() error = %v", err) {
		return
	}

	retry.Header.Set("Authorization", mpptest.FormatCredential(credential))

	paidResponse, err := http.DefaultClient.Do(retry)
	if !assert.NoErrorf(t, err,
		"Do() error = %v", err) {
		return
	}

	defer paidResponse.Body.Close()
	if !assert.Equalf(t, http.StatusOK, paidResponse.StatusCode,
		"paid status = %d, want %d", paidResponse.StatusCode, http.StatusOK) {
		return
	}

	receipt, err := mpp.ParseReceipt(paidResponse.Header.Get("Payment-Receipt"))
	if !assert.NoErrorf(t, err,
		"ParseReceipt() error = %v", err) {
		return
	}
	if !assert.Equalf(t, "0xreceipt", receipt.Reference,
		"receipt reference = %q, want %q", receipt.Reference, "0xreceipt") {
		return
	}
	if got := paidResponse.Header.Get("Cache-Control"); got != "private" {
		t.Fatalf("Cache-Control = %q, want private", got)
	}

	body, err := io.ReadAll(paidResponse.Body)
	if !assert.NoErrorf(t, err,
		"io.ReadAll() error = %v", err) {
		return
	}

	if got := string(body); got != "did:key:z6Mkrdemo:0xreceipt" {
		assert.Failf(t, "", "response body = %q, want %q", got, "did:key:z6Mkrdemo:0xreceipt")
		return
	}
}

func TestChargeMiddlewareAutoScopesRoute(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "paid")
	}))
	mux := http.NewServeMux()
	mux.Handle("GET /paid/{id}", handler)
	mux.Handle("GET /other/{id}", handler)
	server := httptest.NewServer(mux)
	defer server.Close()

	challengeResponse, err := http.Get(server.URL + "/paid/one?view=full")
	require.NoError(t, err)
	defer challengeResponse.Body.Close()
	require.Equal(t, http.StatusPaymentRequired, challengeResponse.StatusCode)

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	require.NoError(t, err)
	// The scope is the method and the ServeMux route pattern, as mppx's
	// adapters bind "GET /route"; the resource and query are not part of it.
	assert.Equal(t, "GET /paid/{id}", challenge.Opaque["_mppx_scope"])
	assert.NotContains(t, challenge.Request, "_mppx_scope")

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Source:    "did:key:z6Mkrdemo",
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}

	pay := func(path string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", mpptest.FormatCredential(credential))
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		t.Cleanup(func() { response.Body.Close() })
		return response
	}

	// Another route rejects the Credential.
	other := pay("/other/one?view=full")
	assert.Equal(t, http.StatusPaymentRequired, other.StatusCode)
	assert.Empty(t, other.Header.Get("Payment-Receipt"))

	// The same route accepts it for another resource, as in mppx.
	same := pay("/paid/two?view=other")
	assert.Equal(t, http.StatusOK, same.StatusCode)
	assert.NotEmpty(t, same.Header.Get("Payment-Receipt"))
}

func TestChargeMiddlewareRejectsTamperedRequestBodyDigest(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "paid")
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	const originalBody = `{"query":"paid"}`
	challengeRequest, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(originalBody))
	require.NoError(t, err)

	challengeResponse, err := http.DefaultClient.Do(challengeRequest)
	require.NoError(t, err)
	defer challengeResponse.Body.Close()
	require.Equal(t, http.StatusPaymentRequired, challengeResponse.StatusCode)

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	require.NoError(t, err)
	assert.Equal(t, mpp.ComputeBodyDigest([]byte(originalBody)), challenge.Digest)

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Source:    "did:key:z6Mkrdemo",
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}
	retry, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(`{"query":"tampered"}`))
	require.NoError(t, err)
	retry.Header.Set("Authorization", mpptest.FormatCredential(credential))

	paidResponse, err := http.DefaultClient.Do(retry)
	require.NoError(t, err)
	defer paidResponse.Body.Close()
	assert.Equal(t, http.StatusPaymentRequired, paidResponse.StatusCode)
}

func TestChargeMiddlewarePreservesVerifiedRequestBody(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, string(body))
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	const originalBody = `{"query":"paid"}`
	challengeRequest, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(originalBody))
	require.NoError(t, err)

	challengeResponse, err := http.DefaultClient.Do(challengeRequest)
	require.NoError(t, err)
	defer challengeResponse.Body.Close()
	require.Equal(t, http.StatusPaymentRequired, challengeResponse.StatusCode)

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	require.NoError(t, err)
	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Source:    "did:key:z6Mkrdemo",
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}
	retry, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(originalBody))
	require.NoError(t, err)
	retry.Header.Set("Authorization", mpptest.FormatCredential(credential))

	paidResponse, err := http.DefaultClient.Do(retry)
	require.NoError(t, err)
	defer paidResponse.Body.Close()
	require.Equal(t, http.StatusOK, paidResponse.StatusCode)
	body, err := io.ReadAll(paidResponse.Body)
	require.NoError(t, err)
	assert.Equal(t, originalBody, string(body))
}

func TestChargeMiddlewareReturnsFreshChallengeOnVerificationFailure(t *testing.T) {
	payment := newTestServer(t, verificationFailedMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "handler should not be called")
	}))

	challengeReq := httptest.NewRequest(http.MethodGet, "/paid", nil)
	challengeResp := httptest.NewRecorder()
	handler.ServeHTTP(challengeResp, challengeReq)
	require.Equal(t, http.StatusPaymentRequired, challengeResp.Code)

	challenge, err := mpp.ParseChallenge(challengeResp.Header().Get("WWW-Authenticate"))
	require.NoError(t, err)

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}

	req := httptest.NewRequest(http.MethodGet, "/paid", nil)
	req.Header.Set("Authorization", mpptest.FormatCredential(credential))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusPaymentRequired, resp.Code)
	require.NotEmpty(t, resp.Header().Get("WWW-Authenticate"))
	_, err = mpp.ParseChallenge(resp.Header().Get("WWW-Authenticate"))
	require.NoError(t, err)
	assert.Equal(t, "application/problem+json", resp.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", resp.Header().Get("Cache-Control"))

	var problem struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), problem.Type)
}

func TestChargeMiddlewareRejectsMultiplePaymentCredentials(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handlerCalled := false
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	challengeResponse, err := http.Get(server.URL)
	require.NoError(t, err)
	defer challengeResponse.Body.Close()

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	require.NoError(t, err)

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Source:    "did:key:z6Mkrdemo",
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	}

	retry, err := http.NewRequest(http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	retry.Header.Set("Authorization", mpptest.FormatCredential(credential)+", "+mpptest.FormatCredential(credential))

	paidResponse, err := http.DefaultClient.Do(retry)
	require.NoError(t, err)
	defer paidResponse.Body.Close()

	assert.False(t, handlerCalled)
	assert.Equal(t, http.StatusBadRequest, paidResponse.StatusCode)

	var problem struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.NewDecoder(paidResponse.Body).Decode(&problem))
	assert.Equal(t, string(mpp.ErrorTypeBadRequest), problem.Type)
}

func TestChargeMiddlewareRejectsCRLFChallengeDescription(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{
		Amount:      "0.50",
		Description: "Line one\r\nLine two",
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "handler should not be called")
		return
	}))

	req := httptest.NewRequest(http.MethodGet, "/paid", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusInternalServerError, resp.Code)
	assert.Empty(t, resp.Header().Get("WWW-Authenticate"))

	var problem struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(t, string(mpp.ErrorTypeInternalPayment), problem.Type)
}

func TestServeVerified_PreservesResponseWriterOptionalInterfaces(t *testing.T) {
	w := newOptionalResponseWriter()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatalf("ResponseWriter does not expose http.Flusher")
		}
		if _, ok := w.(http.Hijacker); !ok {
			t.Fatalf("ResponseWriter does not expose http.Hijacker")
		}
		flusher.Flush()
	})

	serveVerified(
		handler,
		w,
		httptest.NewRequest(http.MethodGet, "/", nil),
		&mpp.Credential{},
		mpp.Success("tempo", "0xreceipt"),
	)

	if !w.flushed {
		t.Fatalf("Flush was not forwarded to the underlying ResponseWriter")
	}
	if got := w.header.Get("Cache-Control"); got != "private" {
		t.Fatalf("Cache-Control = %q, want private", got)
	}
}

func TestServeVerifiedOmitsReceiptFromFailedResponse(t *testing.T) {
	w := httptest.NewRecorder()
	serveVerified(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "failed", http.StatusInternalServerError)
		}),
		w,
		httptest.NewRequest(http.MethodGet, "/", nil),
		&mpp.Credential{},
		mpp.Success("tempo", "0xreceipt"),
	)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Empty(t, w.Header().Get(mpp.HeaderPaymentReceipt))
}

func TestServeVerifiedOmitsReceiptFromRedirectResponse(t *testing.T) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	serveVerified(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}),
		w,
		req,
		&mpp.Credential{},
		mpp.Success("tempo", "0xreceipt"),
	)

	assert.Equal(t, http.StatusFound, w.Code)
	assert.Equal(t, "/elsewhere", w.Header().Get("Location"))
	assert.Empty(t, w.Header().Get(mpp.HeaderPaymentReceipt))
}

type optionalResponseWriter struct {
	header  http.Header
	body    bytes.Buffer
	status  int
	flushed bool
}

func newOptionalResponseWriter() *optionalResponseWriter {
	return &optionalResponseWriter{header: make(http.Header)}
}

func (w *optionalResponseWriter) Header() http.Header {
	return w.header
}

func (w *optionalResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(body)
}

func (w *optionalResponseWriter) WriteHeader(statusCode int) {
	if w.status == 0 {
		w.status = statusCode
	}
}

func (w *optionalResponseWriter) Flush() {
	w.flushed = true
}

func (w *optionalResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, nil
}

func TestChargeMiddleware_RequiresAuthReadsPaymentAuthorizationAndPreservesBearer(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret", WithRequiresAuth(true))
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "OK")
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	challengeResponse, err := http.Get(server.URL)
	require.NoError(t, err)
	defer challengeResponse.Body.Close()
	require.Equal(t, http.StatusPaymentRequired, challengeResponse.StatusCode)

	challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
	require.NoError(t, err)
	assert.Equal(t, mpp.HeaderPaymentAuthorization, challenge.Header)
	assert.Contains(t, challengeResponse.Header.Get("WWW-Authenticate"), `header="`+mpp.HeaderPaymentAuthorization+`"`)

	credential := challenge.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"})
	retry, err := http.NewRequest(http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	retry.Header.Set("Authorization", "Bearer app-token")
	retry.Header.Set(mpp.HeaderPaymentAuthorization, mpptest.FormatCredential(credential))

	paidResponse, err := http.DefaultClient.Do(retry)
	require.NoError(t, err)
	defer paidResponse.Body.Close()
	require.Equal(t, http.StatusOK, paidResponse.StatusCode)
	assert.NotEmpty(t, paidResponse.Header.Get("Payment-Receipt"))
}

func TestChargeMiddlewareCRLFChallengeDescriptionWithMalformedCredential(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{
		Amount:      "0.50",
		Description: "Line one\r\nLine two",
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "handler should not be called")
	}))

	req := httptest.NewRequest(http.MethodGet, "/paid", nil)
	req.Header.Set(mpp.HeaderAuthorization, "Payment garbage")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	// The same misconfiguration answers 500 with or without a credential.
	require.Equal(t, http.StatusInternalServerError, resp.Code)
	assert.Empty(t, resp.Header().Get(mpp.HeaderWWWAuthenticate))
	assert.NotContains(t, resp.Body.String(), "CR or LF")

	var problem struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(t, string(mpp.ErrorTypeInternalPayment), problem.Type)
}

func TestChargeMiddlewareRejectsOversizedRequestURI(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	handler := ChargeMiddleware(payment, ChargeParams{Amount: "0.50"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "handler should not be called")
	}))

	for _, credential := range []string{"", "Payment garbage"} {
		req := httptest.NewRequest(http.MethodGet, "/paid/"+strings.Repeat("a", 13*1024), nil)
		if credential != "" {
			req.Header.Set(mpp.HeaderAuthorization, credential)
		}
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)

		// The request-derived scope made the challenge too large: a client
		// error, not a 500.
		assert.Equal(t, http.StatusRequestURITooLong, resp.Code, "credential %q", credential)
		assert.Empty(t, resp.Header().Get(mpp.HeaderWWWAuthenticate))
	}
}

func TestWritePaymentResponseOmitsRetryChallengesForOutcomeUnknown(t *testing.T) {
	challenge := mpptest.NewChallenge("test-secret-key-minimum-32-byte-secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "1"})

	resp := httptest.NewRecorder()
	WritePaymentResponse(resp, mpp.ErrPaymentOutcomeUnknown(challenge.ID), challenge)

	assert.Equal(t, http.StatusPaymentRequired, resp.Code)
	assert.Empty(t, resp.Header().Values(mpp.HeaderWWWAuthenticate),
		"an outcome-unknown problem must not offer a challenge to pay again")
	var problem struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(t, string(mpp.ErrorTypePaymentOutcomeUnknown), problem.Type)

	// Other errors still carry their retry challenge.
	resp = httptest.NewRecorder()
	WritePaymentResponse(resp, mpp.ErrVerificationFailed("bad proof"), challenge)
	assert.Len(t, resp.Header().Values(mpp.HeaderWWWAuthenticate), 1)
}

func TestChargeFunc(t *testing.T) {
	payment := newTestServer(t, middlewareTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	require.Panics(t, func() { payment.ChargeFunc("0.50", nil) })
	calls := 0
	handler := payment.ChargeFunc("0.50", func(w http.ResponseWriter, r *http.Request) {
		calls++
		cred, receipt, ok := PaymentFromRequest(r)
		require.True(t, ok)
		require.Equal(t, "did:key:z6Mkrdemo", cred.Source)
		require.Same(t, ReceiptFromContext(r.Context()), receipt)
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/weather", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Zero(t, calls)
	require.Equal(t, http.StatusPaymentRequired, w.Code)
	ch, err := mpp.ParseChallenge(w.Header().Get("WWW-Authenticate"))
	require.NoError(t, err)
	require.Equal(t, "0.50", ch.Request["amount"])
	req.Header.Set("Authorization", mpptest.FormatCredential(&mpp.Credential{
		Challenge: ch.ToEcho(), Source: "did:key:z6Mkrdemo", Payload: map[string]any{"type": "hash", "hash": "0xabc123"},
	}))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusOK, w.Code)
	require.NotEmpty(t, w.Header().Get("Payment-Receipt"))
}

func TestPaymentFromRequestMissing(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, req := range []*http.Request{nil, r, r.WithContext(ContextWithPayment(r.Context(), nil, &mpp.Receipt{}))} {
		cred, receipt, ok := PaymentFromRequest(req)
		require.False(t, ok)
		require.Nil(t, cred)
		require.Nil(t, receipt)
	}
}

func TestPaymentFromRequestWithoutReceipt(t *testing.T) {
	want := &mpp.Credential{Source: "did:key:z6Mkrdemo"}
	ctx := ContextWithPayment(t.Context(), want, nil)
	cred, receipt, ok := PaymentFromRequest(httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
	require.True(t, ok)
	require.Same(t, want, cred)
	require.Nil(t, receipt)
}

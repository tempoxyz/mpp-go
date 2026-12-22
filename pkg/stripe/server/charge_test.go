package chargeserver_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/stripe"
	stripeclient "github.com/tempoxyz/mpp-go/pkg/stripe/client"
	stripecharge "github.com/tempoxyz/mpp-go/pkg/stripe/server"
)

const (
	hmacSecret = "test-secret-key-minimum-32-byte-secret"
	realm      = "api.example.com"
	stripeKey  = "sk_test_123"
)

// fakeStripe records PaymentIntent requests and answers with status, replaying
// a repeated idempotency key as Stripe does.
type fakeStripe struct {
	mu       sync.Mutex
	status   string
	failWith string
	requests []recordedRequest
	seen     map[string]bool
	server   *httptest.Server
}

type recordedRequest struct {
	form    url.Values
	headers http.Header
}

func newFakeStripe(t *testing.T, status string) *fakeStripe {
	t.Helper()
	fake := &fakeStripe{status: status, seen: map[string]bool{}}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/payment_intents" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.requests = append(fake.requests, recordedRequest{form: r.PostForm, headers: r.Header.Clone()})
		if fake.failWith != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"` + fake.failWith + `"}}`))
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if fake.seen[key] {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		fake.seen[key] = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"pi_123","status":"` + fake.status + `"}`))
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeStripe) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func newMethod(t *testing.T, fake *fakeStripe, mutate func(*stripecharge.Config)) *stripecharge.Method {
	t.Helper()
	config := stripecharge.Config{
		APIBase:   fake.server.URL,
		Currency:  "usd",
		Decimals:  2,
		NetworkID: "profile_123",
		SecretKey: stripeKey,
	}
	if mutate != nil {
		mutate(&config)
	}
	method, err := stripecharge.New(config)
	require.NoError(t, err)
	return method
}

// pay issues a Challenge, pays it with spt and submits the Credential.
func pay(t *testing.T, payments *server.Mpp, params server.ChargeParams, spt string) (*server.ChargeResult, string, error) {
	t.Helper()
	ctx := context.Background()
	issued, err := payments.Charge(ctx, params)
	require.NoError(t, err)
	require.NotNil(t, issued.Challenge)
	payer, err := stripeclient.New(stripeclient.Config{SPT: spt})
	require.NoError(t, err)
	credential, err := payer.CreateCredential(ctx, issued.Challenge)
	require.NoError(t, err)
	header, err := mpp.FormatCredential(credential)
	require.NoError(t, err)
	params.Authorization = header
	result, err := payments.Charge(ctx, params)
	return result, header, err
}

func TestChargeCreatesPaymentIntent(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	method := newMethod(t, fake, func(c *stripecharge.Config) { c.Metadata = map[string]string{"plan": "pro"} })
	payments := newServer(t, method, realm, hmacSecret)

	result, _, err := pay(t, payments, server.ChargeParams{Amount: "25.00", ExternalID: "order_1"}, "spt_123")
	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	assert.Equal(t, "stripe", result.Receipt.Method)
	assert.Equal(t, "pi_123", result.Receipt.Reference)
	assert.Equal(t, "order_1", result.Receipt.ExternalID)

	requests := fake.recorded()
	require.Len(t, requests, 1)
	form, headers := requests[0].form, requests[0].headers
	assert.Equal(t, "2500", form.Get("amount"))
	assert.Equal(t, "usd", form.Get("currency"))
	assert.Equal(t, "true", form.Get("confirm"))
	assert.Equal(t, "never", form.Get("automatic_payment_methods[allow_redirects]"))
	assert.Equal(t, "true", form.Get("automatic_payment_methods[enabled]"))
	assert.Equal(t, "spt_123", form.Get("shared_payment_granted_token"))
	assert.Equal(t, "true", form.Get("metadata[machine_payment]"))
	assert.Equal(t, "charge", form.Get("metadata[mpp_intent]"))
	assert.NotEmpty(t, form.Get("metadata[mpp_challenge_id]"))
	assert.True(t, strings.HasPrefix(form.Get("metadata[mpp_sdk]"), "mpp-go"))
	assert.Equal(t, "pro", form.Get("metadata[plan]"))
	assert.Empty(t, form.Get("application_fee_amount"))
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte(stripeKey+":")), headers.Get("Authorization"))
	assert.Equal(t, "mpp_"+form.Get("metadata[mpp_challenge_id]")+"_spt_123", headers.Get("Idempotency-Key"))
	assert.Equal(t, stripe.PreviewVersion, headers.Get("Stripe-Version"))
	assert.Empty(t, headers.Get("Stripe-Account"))
}

func TestChargeRejectsReplayedPaymentIntent(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	payments := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	params := server.ChargeParams{Amount: "1.00"}

	_, header, err := pay(t, payments, params, "spt_123")
	require.NoError(t, err)
	params.Authorization = header
	_, err = payments.Charge(context.Background(), params)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.False(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
	assert.Contains(t, err.Error(), "Payment has already been processed")
}

func TestChargeRejectsUnsettledPaymentIntents(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status string
		want   mpp.ErrorType
	}{
		{status: "requires_action", want: mpp.ErrorTypePaymentActionRequired},
		{status: "requires_payment_method", want: mpp.ErrorTypeVerificationFailed},
		{status: "processing", want: mpp.ErrorTypeVerificationFailed},
		{status: "canceled", want: mpp.ErrorTypeVerificationFailed},
	} {
		t.Run(test.status, func(t *testing.T) {
			t.Parallel()
			fake := newFakeStripe(t, test.status)
			payments := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
			_, _, err := pay(t, payments, server.ChargeParams{Amount: "1.00"}, "spt_123")
			require.Error(t, err)
			assert.True(t, errors.Is(err, test.want), "err = %v", err)
		})
	}
}

func TestChargeReportsStripeErrorMessage(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	fake.failWith = "Your card was declined."
	payments := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	_, _, err := pay(t, payments, server.ChargeParams{Amount: "1.00"}, "spt_123")
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
	assert.Contains(t, err.Error(), "Stripe PaymentIntent failed: Your card was declined.")
}

func TestChargeRejectsStripeIdempotencyConflict(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "in flight", status: http.StatusConflict, body: `{"error":{"code":"idempotency_key_in_use"}}`, want: "Payment is already being processed"},
		{name: "idempotency error type", status: http.StatusBadRequest, body: `{"error":{"type":"idempotency_error"}}`, want: "Payment is already being processed"},
		{name: "idempotency key in use", status: http.StatusBadRequest, body: `{"error":{"code":"idempotency_key_in_use"}}`, want: "Payment is already being processed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(stripeServer.Close)
			method, err := stripecharge.New(stripecharge.Config{
				APIBase:   stripeServer.URL,
				Currency:  "usd",
				Decimals:  2,
				NetworkID: "profile_123",
				SecretKey: stripeKey,
			})
			require.NoError(t, err)
			payments := newServer(t, method, realm, hmacSecret)
			_, _, err = pay(t, payments, server.ChargeParams{Amount: "1.00"}, "spt_123")
			require.Error(t, err)
			assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
			assert.Contains(t, err.Error(), test.want)
		})
	}
}

func TestChargeReportsReplayedRefusal(t *testing.T) {
	t.Parallel()
	// Stripe replays the first request's stored refusal for a resent
	// Credential: the payer still sees why it was refused, and nothing reads
	// as a settled payment.
	stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Idempotent-Replayed", "true")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":{"type":"card_error","code":"card_declined","message":"Your card was declined."}}`))
	}))
	t.Cleanup(stripeServer.Close)
	method, err := stripecharge.New(stripecharge.Config{
		APIBase:   stripeServer.URL,
		Currency:  "usd",
		Decimals:  2,
		NetworkID: "profile_123",
		SecretKey: stripeKey,
	})
	require.NoError(t, err)
	payments := newServer(t, method, realm, hmacSecret)
	_, _, err = pay(t, payments, server.ChargeParams{Amount: "1.00"}, "spt_123")
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
	assert.False(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.NotContains(t, err.Error(), "already been processed")
}

func TestChargeBindsCredentialExternalID(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	method := newMethod(t, fake, nil)
	ctx := context.Background()
	challenge, err := mpp.NewChallengeWithError(hmacSecret, realm, "stripe", "charge", map[string]any{
		"amount":        "100",
		"currency":      "usd",
		"externalId":    "order_1",
		"methodDetails": map[string]any{"networkId": "profile_123", "paymentMethodTypes": []any{"card"}},
	})
	require.NoError(t, err)
	credential := challenge.NewCredential(map[string]any{"spt": "spt_123", "externalId": "order_2"})
	_, err = method.Intents()["charge"].Verify(ctx, credential, challenge.Request)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)

	credential = challenge.NewCredential(map[string]any{"spt": ""})
	_, err = method.Intents()["charge"].Verify(ctx, credential, challenge.Request)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidPayload), "err = %v", err)
	assert.Empty(t, fake.recorded())
}

func newServer(t *testing.T, method *stripecharge.Method, realm, secret string) *server.Mpp {
	t.Helper()
	payments, err := server.New(method, realm, secret)
	require.NoError(t, err)
	return payments
}

func int64Pointer(value int64) *int64 { return &value }

func TestChargeAppliesConnectSettlement(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	method := newMethod(t, fake, func(c *stripecharge.Config) {
		c.Connect = &stripecharge.ConnectSettlement{
			ApplicationFeeAmount: int64Pointer(250),
			OnBehalfOf:           "acct_seller",
			StripeAccount:        "acct_platform",
			TransferData:         &stripecharge.TransferData{Amount: int64Pointer(2000), Destination: "acct_seller"},
			TransferGroup:        "order_1",
		}
	})
	payments := newServer(t, method, realm, hmacSecret)
	issued, err := payments.Charge(context.Background(), server.ChargeParams{Amount: "25.00"})
	require.NoError(t, err)
	assert.NotContains(t, issued.Challenge.Request["methodDetails"], "transferData")

	_, _, err = pay(t, payments, server.ChargeParams{Amount: "25.00"}, "spt_123")
	require.NoError(t, err)
	requests := fake.recorded()
	require.Len(t, requests, 1)
	form := requests[0].form
	assert.Equal(t, "250", form.Get("application_fee_amount"))
	assert.Equal(t, "acct_seller", form.Get("on_behalf_of"))
	assert.Equal(t, "acct_seller", form.Get("transfer_data[destination]"))
	assert.Equal(t, "2000", form.Get("transfer_data[amount]"))
	assert.Equal(t, "order_1", form.Get("transfer_group"))
	assert.Equal(t, "acct_platform", requests[0].headers.Get("Stripe-Account"))
}

func TestNewCopiesConnectSettlement(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	connect := &stripecharge.ConnectSettlement{
		ApplicationFeeAmount: int64Pointer(250),
		TransferData:         &stripecharge.TransferData{Amount: int64Pointer(2000), Destination: "acct_seller"},
	}
	method := newMethod(t, fake, func(c *stripecharge.Config) { c.Connect = connect })
	*connect.ApplicationFeeAmount = 999
	connect.TransferData.Destination = "acct_other"
	connect.TransferData = nil
	_, _, err := pay(t, newServer(t, method, realm, hmacSecret), server.ChargeParams{Amount: "25.00"}, "spt_123")
	require.NoError(t, err)
	requests := fake.recorded()
	require.Len(t, requests, 1)
	assert.Equal(t, "250", requests[0].form.Get("application_fee_amount"))
	assert.Equal(t, "acct_seller", requests[0].form.Get("transfer_data[destination]"))
}

func TestChargeRefusesCredentialSource(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	method := newMethod(t, fake, nil)
	challenge, err := mpp.NewChallengeWithError(hmacSecret, realm, "stripe", "charge", map[string]any{
		"amount":        "100",
		"currency":      "usd",
		"methodDetails": map[string]any{"networkId": "profile_123", "paymentMethodTypes": []any{"card"}},
	})
	require.NoError(t, err)
	credential := challenge.NewCredential(map[string]any{"spt": "spt_123"})
	credential.Source = "did:pkh:eip155:4217:0x0000000000000000000000000000000000000001"
	_, err = method.Intents()["charge"].Verify(context.Background(), credential, challenge.Request)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidPayload), "err = %v", err)
	assert.Empty(t, fake.recorded())
}

func TestChargeValidatesConnectSettlement(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		settlement stripecharge.ConnectSettlement
		reason     string
	}{
		"fee above amount": {
			settlement: stripecharge.ConnectSettlement{ApplicationFeeAmount: int64Pointer(2501)},
			reason:     "Stripe Connect applicationFeeAmount must be less than or equal to the PaymentIntent amount.",
		},
		"negative fee": {
			settlement: stripecharge.ConnectSettlement{ApplicationFeeAmount: int64Pointer(-1)},
			reason:     "Stripe Connect applicationFeeAmount must be a non-negative integer.",
		},
		"transfer without destination": {
			settlement: stripecharge.ConnectSettlement{TransferData: &stripecharge.TransferData{Amount: int64Pointer(100)}},
			reason:     "Stripe Connect transferData.destination must be non-empty.",
		},
		"transfer above amount": {
			settlement: stripecharge.ConnectSettlement{TransferData: &stripecharge.TransferData{Amount: int64Pointer(2501), Destination: "acct_seller"}},
			reason:     "Stripe Connect transferData.amount must be less than or equal to the PaymentIntent amount.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeStripe(t, "succeeded")
			settlement := test.settlement
			method := newMethod(t, fake, func(c *stripecharge.Config) {
				c.ResolveConnect = func(context.Context, *mpp.Credential, stripe.ChargeRequest) (*stripecharge.ConnectSettlement, error) {
					return &settlement, nil
				}
			})
			payments := newServer(t, method, realm, hmacSecret)
			_, _, err := pay(t, payments, server.ChargeParams{Amount: "25.00"}, "spt_123")
			require.Error(t, err)
			assert.True(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
			assert.Contains(t, err.Error(), test.reason)
			assert.Empty(t, fake.recorded())
		})
	}
}

func TestBuildChargeRequest(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	live := true
	method := newMethod(t, fake, func(c *stripecharge.Config) {
		c.Livemode = &live
		c.Metadata = map[string]string{"plan": "pro"}
		c.PaymentMethodTypes = []string{"card", "link"}
	})
	request, err := method.BuildChargeRequest(server.ChargeParams{Amount: "1.50", Currency: "eur", Description: "Report", ExternalID: "order_1"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"amount":      "150",
		"currency":    "eur",
		"description": "Report",
		"externalId":  "order_1",
		"methodDetails": map[string]any{
			"livemode":           true,
			"metadata":           map[string]any{"plan": "pro"},
			"networkId":          "profile_123",
			"paymentMethodTypes": []any{"card", "link"},
		},
	}, request)

	_, err = method.BuildChargeRequest(server.ChargeParams{Amount: "0.49"})
	assert.ErrorContains(t, err, "below Stripe's minimum charge of 50 for usd")
	_, err = method.BuildChargeRequest(server.ChargeParams{Amount: "0.50"})
	assert.NoError(t, err)
}

func TestNewRequiresSecretKeyAndNetworkID(t *testing.T) {
	t.Parallel()
	_, err := stripecharge.New(stripecharge.Config{NetworkID: "profile_123"})
	assert.ErrorContains(t, err, "SecretKey is required")
	_, err = stripecharge.New(stripecharge.Config{SecretKey: stripeKey})
	assert.ErrorContains(t, err, "NetworkID is required")
}

func TestChargeReportsOutcomeUnknownWhenResponseIsLost(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "connection dropped", handler: func(w http.ResponseWriter, r *http.Request) {
			hijacker, ok := w.(http.Hijacker)
			require.True(t, ok)
			conn, _, err := hijacker.Hijack()
			require.NoError(t, err)
			_ = conn.Close()
		}},
		{name: "server error", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"An unknown error occurred"}}`))
		}},
		{name: "replayed server error", handler: func(w http.ResponseWriter, r *http.Request) {
			// Stripe stored a 5xx for this idempotency key: the first
			// request's outcome stays unknown.
			w.Header().Set("Idempotent-Replayed", "true")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{}`))
		}},
		{name: "server error with idempotency error", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Idempotent-Replayed", "true")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"type":"idempotency_error"}}`))
		}},
		{name: "server error with idempotency key in use", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"idempotency_key_in_use"}}`))
		}},
		{name: "malformed body", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{not json"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stripeServer := httptest.NewServer(test.handler)
			t.Cleanup(stripeServer.Close)
			method, err := stripecharge.New(stripecharge.Config{
				APIBase:   stripeServer.URL,
				Currency:  "usd",
				Decimals:  2,
				NetworkID: "profile_123",
				SecretKey: stripeKey,
			})
			require.NoError(t, err)
			payments := newServer(t, method, realm, hmacSecret)
			_, _, err = pay(t, payments, server.ChargeParams{Amount: "1.00"}, "spt_123")
			require.Error(t, err)
			assert.True(t, errors.Is(err, mpp.ErrorTypePaymentOutcomeUnknown), "err = %v", err)
		})
	}
}

func TestNewRejectsReservedExternalIDMetadata(t *testing.T) {
	t.Parallel()
	_, err := stripecharge.New(stripecharge.Config{
		Metadata:  map[string]string{"externalId": "order_1"},
		NetworkID: "profile_123",
		SecretKey: stripeKey,
	})
	assert.ErrorContains(t, err, "Metadata externalId is reserved")
}

func TestComposeLeavesOutStripeOfferBelowMinimum(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	method := newMethod(t, fake, nil)
	_, err := method.BuildChargeRequest(server.ChargeParams{Amount: "0.10"})
	assert.True(t, errors.Is(err, server.ErrOfferUnavailable), "err = %v", err)

	below := newServer(t, method, realm, hmacSecret)
	above := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	handler := server.ComposeMiddleware(
		server.ComposeConfig{Mpp: below, Params: server.ChargeParams{Amount: "0.10"}},
		server.ComposeConfig{Mpp: above, Params: server.ChargeParams{Amount: "1.00"}},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://api.example.com/resource", nil))
	require.Equal(t, http.StatusPaymentRequired, recorder.Code)
	headers := recorder.Header().Values("WWW-Authenticate")
	require.Len(t, headers, 1)
	challenge, err := mpp.ParseChallenge(headers[0])
	require.NoError(t, err)
	assert.Equal(t, "100", challenge.Request["amount"])
}

func TestComposeFallbackSkipsStripeOfferBelowMinimum(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	below := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	above := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	handler := server.ComposeMiddleware(
		server.ComposeConfig{Mpp: below, Params: server.ChargeParams{Amount: "0.10"}},
		server.ComposeConfig{Mpp: above, Params: server.ChargeParams{Amount: "1.00"}},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))

	// A Credential for an amount the route no longer offers matches no offer
	// exactly, so the route falls back to an offer that can issue retry
	// Challenges, never the one below the minimum.
	other := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	issued, err := other.Charge(context.Background(), server.ChargeParams{Amount: "5.00"})
	require.NoError(t, err)
	payer, err := stripeclient.New(stripeclient.Config{SPT: "spt_test"})
	require.NoError(t, err)
	credential, err := payer.CreateCredential(context.Background(), issued.Challenge)
	require.NoError(t, err)
	header, err := mpp.FormatCredential(credential)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "https://api.example.com/resource", nil)
	request.Header.Set("Authorization", header)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusPaymentRequired, recorder.Code, recorder.Body.String())
	headers := recorder.Header().Values("WWW-Authenticate")
	require.Len(t, headers, 1)
	challenge, err := mpp.ParseChallenge(headers[0])
	require.NoError(t, err)
	assert.Equal(t, "100", challenge.Request["amount"])
	assert.Empty(t, fake.recorded())
}

func TestComposeRefusesCredentialForUnavailableStripeOffer(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	below := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	elsewhere, err := server.New(newMethod(t, fake, nil), realm, hmacSecret, server.WithRequiresAuth(true))
	require.NoError(t, err)
	handler := server.ComposeMiddleware(
		server.ComposeConfig{Mpp: below, Params: server.ChargeParams{Amount: "0.10"}},
		server.ComposeConfig{Mpp: elsewhere, Params: server.ChargeParams{Amount: "1.00"}},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))

	// The only Authorization offer for stripe is below the minimum, so a
	// stripe Credential sent there is refused rather than answered with an
	// ordinary 402 as if absent.
	other := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	issued, err := other.Charge(context.Background(), server.ChargeParams{Amount: "5.00"})
	require.NoError(t, err)
	payer, err := stripeclient.New(stripeclient.Config{SPT: "spt_test"})
	require.NoError(t, err)
	credential, err := payer.CreateCredential(context.Background(), issued.Challenge)
	require.NoError(t, err)
	header, err := mpp.FormatCredential(credential)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "https://api.example.com/resource", nil)
	request.Header.Set("Authorization", header)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusPaymentRequired, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), "invalid-challenge")
	headers := recorder.Header().Values("WWW-Authenticate")
	require.Len(t, headers, 1)
	challenge, err := mpp.ParseChallenge(headers[0])
	require.NoError(t, err)
	assert.Equal(t, "100", challenge.Request["amount"])
	assert.Empty(t, fake.recorded())
}

// A HEAD response has no body, so a replayed Credential's invalid-challenge
// 402 reaches the client as a bare 402 with a fresh Challenge. The client
// must not pay that Challenge with a new SPT.
func TestTransportDoesNotPayAgainAfterReplayedHeadRetry(t *testing.T) {
	t.Parallel()
	fake := newFakeStripe(t, "succeeded")
	payments := newServer(t, newMethod(t, fake, nil), realm, hmacSecret)
	paid := server.ChargeMiddleware(payments, server.ChargeParams{Amount: "1.00"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			// The paid request settles, but its response is lost and the
			// request arrives again: the second answer is a replay.
			paid.ServeHTTP(httptest.NewRecorder(), r.Clone(r.Context()))
		}
		paid.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var tokens int
	payer, err := stripeclient.New(stripeclient.Config{CreateToken: func(context.Context, stripeclient.Terms) (string, error) {
		tokens++
		return fmt.Sprintf("spt_%d", tokens), nil
	}})
	require.NoError(t, err)
	transport, err := client.NewHTTPTransport([]client.Method{payer}, http.DefaultTransport)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodHead, srv.URL, nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusPaymentRequired, resp.StatusCode)
	assert.Equal(t, 1, tokens, "CreateToken calls: no second SPT")
	keys := map[string]bool{}
	for _, request := range fake.recorded() {
		keys[request.headers.Get("Idempotency-Key")] = true
	}
	assert.Len(t, keys, 1, "Stripe idempotency keys: no second PaymentIntent")
}

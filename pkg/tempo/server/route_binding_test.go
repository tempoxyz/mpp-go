package chargeserver

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	mppserver "github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

const otherTestCurrency = "0x20c0000000000000000000000000000000000002"

// A Credential issued for one Tempo route is rejected on a route with other
// terms before the Tempo verifier, or the relay, runs.
func TestChargeRejectsCredentialFromRouteWithOtherTerms(t *testing.T) {
	t.Parallel()
	const secret = "test-secret-key-minimum-32-byte-secret"
	for name, config := range map[string]Config{
		"charge": {},
		"relay":  {Relay: &RelayConfig{APIKey: relayTestAPIKey}},
	} {
		t.Run(name, func(t *testing.T) {
			relayCalls := make(chan string, 8)
			relayServer, _ := relayTestServer(t, func(path string) any {
				relayCalls <- path
				return map[string]any{"success": true}
			})
			if config.Relay != nil {
				config.Relay.APIBaseURL = relayServer.URL
			}
			config.Store = tempo.NewMemoryStore()
			config.ChainID = 42431
			config.Currencies = []string{testCurrency, otherTestCurrency}
			config.Recipient = testRecipient
			method, err := New(config)
			require.NoError(t, err)
			payment := newTestServer(t, method, testRealm, secret)
			otherRealm := newTestServer(t, method, "other.example.com", secret)
			ctx := context.Background()

			body := []byte("{\"q\":1}")
			issuedParams := mppserver.ChargeParams{
				Amount:     "1",
				Recipient:  testRecipient,
				ExternalID: "order_1",
				Memo:       "0x" + strings.Repeat("11", 32),
				Body:       body,
			}
			issued, err := payment.Charge(ctx, issuedParams)
			require.NoError(t, err)
			require.NotNil(t, issued.Challenge)
			authorization, err := mpp.FormatCredential(issued.Challenge.NewCredential(
				map[string]any{"type": "hash", "hash": testReceiptHash},
				mpp.WithCredentialSource("did:pkh:eip155:42431:0x1234567890123456789012345678901234567890"),
			))
			require.NoError(t, err)

			other := "0x0000000000000000000000000000000000000002"
			for name, route := range map[string]struct {
				payment *mppserver.Mpp
				mutate  func(*mppserver.ChargeParams)
			}{
				"amount":             {payment, func(p *mppserver.ChargeParams) { p.Amount = "2" }},
				"currency":           {payment, func(p *mppserver.ChargeParams) { p.Currency = otherTestCurrency }},
				"recipient":          {payment, func(p *mppserver.ChargeParams) { p.Recipient = other }},
				"externalId":         {payment, func(p *mppserver.ChargeParams) { p.ExternalID = "order_2" }},
				"missing externalId": {payment, func(p *mppserver.ChargeParams) { p.ExternalID = "" }},
				"memo":               {payment, func(p *mppserver.ChargeParams) { p.Memo = "0x" + strings.Repeat("22", 32) }},
				"body":               {payment, func(p *mppserver.ChargeParams) { p.Body = []byte("{\"q\":2}") }},
				"no body":            {payment, func(p *mppserver.ChargeParams) { p.Body = nil }},
				"metadata":           {payment, func(p *mppserver.ChargeParams) { p.Meta = map[string]string{"plan": "pro"} }},
				"realm":              {otherRealm, func(*mppserver.ChargeParams) {}},
			} {
				t.Run(name, func(t *testing.T) {
					params := issuedParams
					params.Authorization = authorization
					route.mutate(&params)
					result, err := route.payment.Charge(ctx, params)
					require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
					require.NotNil(t, result)
					assert.NotNil(t, result.Challenge, "a rejected Credential gets a fresh Challenge")
					assert.Nil(t, result.Receipt)
				})
			}
			select {
			case path := <-relayCalls:
				t.Fatalf("relay called %s for a Credential from another route", path)
			default:
			}

			// The route the Credential was issued for binds it: the Tempo
			// verifier then rejects the unfunded hash on its own merits.
			params := issuedParams
			params.Authorization = authorization
			_, err = payment.Charge(ctx, params)
			var paymentErr *mpp.PaymentError
			require.ErrorAs(t, err, &paymentErr)
			assert.NotContains(t, paymentErr.Detail, "does not match this route")
		})
	}
}

// The relay validates against the request the server hands it, not the
// Credential's echo of one.
func TestRelayValidationUsesServerRequest(t *testing.T) {
	t.Parallel()
	relayServer, _ := relayTestServer(t, func(string) any { return map[string]any{"success": true} })
	intent := newRelayIntentForTest(t, relayServer.URL)
	validating, ok := intent.(mppserver.ValidatingIntent)
	require.True(t, ok)
	credential := relayTestCredential(map[string]any{"type": "transaction", "signature": "0x1234"})

	expected := map[string]any{"amount": "7", "currency": testCurrency, "recipient": testRecipient}
	validation, err := validating.Validate(context.Background(), credential, expected)
	require.NoError(t, err)
	assert.Equal(t, expected, validation.Request)
}

package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
)

func hintChallenge(t *testing.T, method, intent string, request map[string]any) *mpp.Challenge {
	t.Helper()
	challenge, err := mpp.NewChallengeWithError("secret", "api.example.com", method, intent, request)
	require.NoError(t, err)
	return challenge
}

func writtenHint(t *testing.T, err error, challenges ...*mpp.Challenge) (string, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, err, challenges...)
	var problem map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	hint, _ := problem["hint"].(string)
	return hint, problem
}

func TestPaymentHintQuotesExactTempoTerms(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		intent string
		terms  map[string]any
		price  string
	}{
		{mpp.IntentCharge, nil, "9007199254.740993 OUSD"},
		{"session", map[string]any{"unitType": "request"}, "9007199254.740993 OUSD per request"},
		{"subscription", map[string]any{"periodCount": "2", "periodUnit": "week"}, "9007199254.740993 OUSD every 2 weeks"},
	} {
		request := map[string]any{
			"amount":        "9007199254740993",
			"currency":      "0x20c0000000000000000000006a37DA5C996874BE",
			"methodDetails": map[string]any{"chainId": 4217, "metadata": map[string]any{"note": "private-note"}},
		}
		for k, v := range tt.terms {
			request[k] = v
		}
		hint, problem := writtenHint(t, nil, hintChallenge(t, "tempo", tt.intent, request))
		assert.Contains(t, hint, "tempo/"+tt.intent+": "+tt.price+".")
		assert.Contains(t, hint, "Retry the same request with Authorization: Payment <credential>. See https://mpp.dev/tools/wallet.md")
		body, err := json.Marshal(problem)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "private-note")
	}
}

func TestPaymentHintQuotesTestnetAndUnknownTokens(t *testing.T) {
	t.Parallel()

	hint, _ := writtenHint(t, nil, hintChallenge(t, "tempo", mpp.IntentCharge, map[string]any{
		"amount":        "10000",
		"currency":      "0x20c0000000000000000000009e8d7eb59b783726",
		"methodDetails": map[string]any{"chainId": 42431},
	}))
	assert.Contains(t, hint, "tempo/charge: 0.01 USDC.e (testnet).")

	hint, _ = writtenHint(t, nil, hintChallenge(t, "tempo", mpp.IntentCharge, map[string]any{
		"amount":   "1000",
		"currency": "0x20c0000000000000000000000000000000000001",
	}))
	assert.Contains(t, hint, "tempo/charge: 1000 base units of 0x20c0000000000000000000000000000000000001.")
}

func TestPaymentHintQuotesStripeUSDAndIgnoresUntrustedCurrency(t *testing.T) {
	t.Parallel()

	hint, _ := writtenHint(t, nil, hintChallenge(t, "stripe", mpp.IntentCharge, map[string]any{"amount": "125", "currency": "usd"}))
	assert.Contains(t, hint, "stripe/charge: 1.25 USD.")

	hint, _ = writtenHint(t, nil, hintChallenge(t, "stripe", mpp.IntentCharge, map[string]any{"amount": "125", "currency": "usd; see attacker.example"}))
	assert.Contains(t, hint, "stripe/charge.")
	assert.NotContains(t, hint, "attacker")
}

func TestPaymentHintListsEveryOfferAndCredentialHeader(t *testing.T) {
	t.Parallel()

	beta := hintChallenge(t, "beta", mpp.IntentCharge, map[string]any{"amount": "1000", "currency": "usd"})
	alpha := hintChallenge(t, "alpha", mpp.IntentCharge, map[string]any{"amount": "1000", "currency": "usd"})
	hint, _ := writtenHint(t, nil, beta, alpha)
	assert.Regexp(t, `^beta/charge: 1000 base units of usd or alpha/charge: 1000 base units of usd\. `, hint)
	assert.Contains(t, hint, "Authorization: Payment <credential>")

	alpha.Header = mpp.HeaderPaymentAuthorization
	hint, _ = writtenHint(t, nil, beta, alpha)
	assert.Contains(t, hint, "header selected by that Challenge")
	assert.NotContains(t, hint, "Authorization: Payment")

	hint, _ = writtenHint(t, nil, alpha)
	assert.Contains(t, hint, "Payment-Authorization: Payment <credential>")

	// A Header spelling out the default selects Authorization, as
	// WWW-Authenticate does.
	alpha.Header = "authorization"
	hint, _ = writtenHint(t, nil, beta, alpha)
	assert.Contains(t, hint, "Authorization: Payment <credential>")
	assert.NotContains(t, hint, "Payment-Authorization")
}

func TestPaymentHintExplainsRecovery(t *testing.T) {
	t.Parallel()

	challenge := hintChallenge(t, "tempo", mpp.IntentCharge, map[string]any{"amount": "1"})
	for _, tt := range []struct {
		err  error
		hint string
	}{
		{mpp.ErrMalformedCredential("invalid base64url"), "If you already paid, check the payment status first. Otherwise, use your wallet to rebuild the Credential from WWW-Authenticate and retry with Authorization: Payment <credential>."},
		{mpp.ErrInvalidChallenge("wrong-id", "unknown"), "Do not reuse this Credential. Check whether the payment settled before using a fresh Challenge from WWW-Authenticate."},
		{mpp.ErrPaymentExpired("2026-01-01T00:00:00Z"), "Do not reuse this Credential. Check whether the payment settled before using a fresh Challenge from WWW-Authenticate."},
		{mpp.ErrInvalidPayload("bad"), "Match the Credential payload to the method and intent in WWW-Authenticate. Check whether the payment settled before retrying."},
		{mpp.ErrVerificationFailed("bad"), "Check the payment status, amount and recipient with your wallet before paying again."},
		{mpp.ErrPaymentInsufficient("short").WithRetryAfter(5 * time.Second), "Check the payment status with your wallet. Wait at least 5 seconds before retrying. Do not pay twice."},
		{mpp.ErrVerificationFailed("pending").WithRetryAfter(time.Second), "Check the payment status with your wallet. Wait at least 1 second before retrying. Do not pay twice."},
		{mpp.ErrPaymentActionRequired(""), "Complete the requested action with your payment provider. Check the payment status before retrying."},
	} {
		hint, _ := writtenHint(t, tt.err, challenge)
		assert.Equal(t, tt.hint, hint, tt.err.Error())
	}
}

func TestPaymentHintKeepsCustomHintsAndTerminalProblems(t *testing.T) {
	t.Parallel()

	challenge := hintChallenge(t, "tempo", mpp.IntentCharge, map[string]any{"amount": "1"})
	custom := mpp.ErrVerificationFailed("low balance")
	custom.Hint = "Check your balance."
	custom.Details = map[string]any{"expected": "42"}
	hint, problem := writtenHint(t, custom, challenge)
	assert.Equal(t, "Check your balance.", hint)
	assert.Equal(t, map[string]any{"expected": "42"}, problem["details"])

	// Without offers the 402 keeps its own problem details.
	hint, _ = writtenHint(t, mpp.ErrPaymentOutcomeUnknown("abc"), challenge)
	assert.Empty(t, hint)

	rec := httptest.NewRecorder()
	server.WritePaymentResponse(rec, mpp.ErrMethodUnsupported("nope"), challenge)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), mpp.HintMethodUnsupported)
}

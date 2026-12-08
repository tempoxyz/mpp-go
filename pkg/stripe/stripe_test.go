package stripe_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/stripe"
)

func TestMinimumChargeAmount(t *testing.T) {
	t.Parallel()
	minimum, ok := stripe.MinimumChargeAmount("USD")
	require.True(t, ok)
	assert.Equal(t, int64(50), minimum)
	_, ok = stripe.MinimumChargeAmount("xyz")
	assert.False(t, ok)
	assert.Len(t, stripe.MinimumChargeCurrencies(), 32)
}

func TestParseChargeRequest(t *testing.T) {
	t.Parallel()
	request, err := stripe.NormalizeChargeRequest(stripe.ChargeRequestParams{
		Amount:             "25",
		Currency:           "usd",
		ExternalID:         "order_1",
		NetworkID:          "profile_123",
		PaymentMethodTypes: []string{"card"},
	})
	require.NoError(t, err)
	parsed, err := stripe.ParseChargeRequest(request)
	require.NoError(t, err)
	externalID := "order_1"
	assert.Equal(t, stripe.ChargeRequest{
		Amount:     "25",
		Currency:   "usd",
		ExternalID: &externalID,
		MethodDetails: stripe.MethodDetails{
			NetworkID:          "profile_123",
			PaymentMethodTypes: []string{"card"},
		},
	}, parsed)

	_, err = stripe.ParseChargeRequest(map[string]any{"amount": "25", "currency": "usd", "methodDetails": map[string]any{}})
	assert.EqualError(t, err, "stripe: methodDetails.networkId is required")
	_, err = stripe.ParseChargeRequest(map[string]any{"amount": 25, "currency": "usd"})
	assert.EqualError(t, err, "stripe: amount must be a string")
	for _, amount := range []string{"1.50", "abc", "-1"} {
		_, err = stripe.ParseChargeRequest(map[string]any{"amount": amount, "currency": "usd", "methodDetails": map[string]any{"networkId": "profile_123"}})
		assert.EqualError(t, err, "stripe: amount must be a non-negative integer", amount)
	}
	for _, field := range []string{"chainId", "splits"} {
		_, err = stripe.ParseChargeRequest(map[string]any{
			"amount":        "25",
			"currency":      "usd",
			"methodDetails": map[string]any{"networkId": "profile_123", field: 4217},
		})
		assert.EqualError(t, err, "stripe: methodDetails."+field+" is not a Stripe field")
	}
}

func TestNormalizeChargeRequestRejectsReservedMetadata(t *testing.T) {
	t.Parallel()
	_, err := stripe.NormalizeChargeRequest(stripe.ChargeRequestParams{
		Amount:             "25",
		Currency:           "usd",
		Metadata:           map[string]string{"externalId": "order_1"},
		NetworkID:          "profile_123",
		PaymentMethodTypes: []string{"card"},
	})
	assert.EqualError(t, err, "stripe: metadata externalId is reserved; set ExternalID instead")
}

func TestParseCredentialPayload(t *testing.T) {
	t.Parallel()
	payload, err := stripe.ParseCredentialPayload(map[string]any{"externalId": "order_1", "spt": "spt_123"})
	require.NoError(t, err)
	externalID := "order_1"
	assert.Equal(t, stripe.CredentialPayload{ExternalID: &externalID, SPT: "spt_123"}, payload)
	assert.Equal(t, map[string]any{"externalId": "order_1", "spt": "spt_123"}, payload.Map())
	payload, err = stripe.ParseCredentialPayload(map[string]any{"externalId": "", "spt": "spt_123"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"externalId": "", "spt": "spt_123"}, payload.Map())
	_, err = stripe.ParseCredentialPayload(map[string]any{})
	assert.Error(t, err)
	_, err = stripe.ParseCredentialPayload(map[string]any{"externalId": 1, "spt": "spt_123"})
	assert.Error(t, err)
}

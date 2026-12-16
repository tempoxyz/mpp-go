package chargeclient

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

func TestNewHTTPClient(t *testing.T) {
	cfg := Config{RPC: &mockRPC{chainID: 42431}, ChainID: 42431, PaymentPolicy: MaxAmountAnyCurrency("0.50", 6)}
	_, err := NewHTTPClient(cfg)
	require.Error(t, err)
	cfg.PrivateKey = testPrivateKey
	_, err = NewHTTPClient(cfg, mppclient.WithPaymentPreferences(mppclient.PaymentPreferences{"unknown": 1}))
	require.Error(t, err)
	base := &http.Client{Timeout: 30 * time.Second}
	c, err := NewHTTPClient(cfg, mppclient.WithHTTPClient(base))
	require.NoError(t, err)
	require.Equal(t, base.Timeout, c.Timeout)
	require.Nil(t, base.Transport)
	require.IsType(t, &mppclient.Transport{}, c.Transport)
	require.NotNil(t, c.CheckRedirect)
}

func TestMaxAmountAnyCurrency(t *testing.T) {
	policy := MaxAmountAnyCurrency("0.50", 6)
	for _, currency := range []string{testCurrency, testRecipient} {
		req := tempo.ChargeRequest{Currency: currency, Amount: "500000"}
		require.NoError(t, policy(t.Context(), req))
		require.ErrorIs(t, MaxAmountAnyCurrency("invalid", 6)(t.Context(), req), ErrPaymentPolicy)
		req.Amount = "500001"
		require.ErrorIs(t, policy(t.Context(), req), ErrPaymentPolicy)
	}
}

package client

import (
	"context"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestTransportSpendingOptions(t *testing.T) {
	challengeFor := func(intent, amount, currency, recipient string) string {
		c := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", intent,
			map[string]any{"amount": amount, "currency": currency, "recipient": recipient})
		c.Description = "Costs 1 cent"
		header, err := mpp.FormatChallenge(c)
		require.NoError(t, err)
		return header
	}
	limits := WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1000)})
	onlyMerchant := WithAuthorize(func(_ context.Context, r Requirement, _ *mpp.Challenge) error {
		if r.Recipient != "merchant" {
			return errors.New("recipient not allowed")
		}
		return nil
	})
	tests := []struct {
		name      string
		challenge string
		opts      []Option
		reason    string
		refused   bool
	}{
		{name: "within", challenge: challengeFor("charge", "1000", "USD", "merchant"), opts: []Option{limits, onlyMerchant}},
		{name: "over amount, understated description", challenge: challengeFor("charge", "5000", "USD", "merchant"), opts: []Option{limits}, refused: true, reason: "amount"},
		{name: "other asset", challenge: challengeFor("charge", "1000", "EUR", "merchant"), opts: []Option{limits}, refused: true, reason: "asset"},
		{name: "not a charge", challenge: challengeFor("session", "1", "USD", "merchant"), opts: []Option{limits}, refused: true, reason: "intent"},
		{name: "authorize refuses", challenge: challengeFor("charge", "1000", "USD", "stranger"), opts: []Option{limits, onlyMerchant}, refused: true},
		{name: "no options", challenge: challengeFor("charge", "5000", "EUR", "stranger")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credentials := 0
			inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				status := http.StatusPaymentRequired
				if r.Header.Get("Authorization") != "" {
					credentials++
					status = http.StatusOK
				} else {
					header.Set(mpp.HeaderWWWAuthenticate, tt.challenge)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			methods := []Method{&spendingTestMethod{intent: "charge"}, &spendingTestMethod{intent: "session"}}
			transport, err := NewHTTPTransport(methods, inner, tt.opts...)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			if !tt.refused {
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, 1, credentials)
				return
			}
			require.Error(t, err)
			assert.Zero(t, credentials)
			for _, m := range methods {
				assert.Zero(t, m.(*spendingTestMethod).calls, "no Credential is created")
			}
			if tt.reason != "" {
				var limitErr *PaymentLimitExceededError
				require.ErrorAs(t, err, &limitErr)
				assert.Equal(t, tt.reason, limitErr.Reason)
				assert.ErrorIs(t, err, ErrPaymentLimitExceeded)
			}
		})
	}
}

func TestWithMaxPaymentRejectsInvalidLimit(t *testing.T) {
	_, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}}, nil, WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD"}))
	assert.Error(t, err)
}

func TestRequirementFor(t *testing.T) {
	c := &mpp.Challenge{Method: "tempo", Intent: "charge", Request: map[string]any{
		"amount": "1000", "currency": "0x20C0000000000000000000000000000000000000", "recipient": "0xabc",
		"methodDetails": map[string]any{"chainId": float64(42431)},
	}}
	r, err := RequirementFor(c)
	require.NoError(t, err)
	assert.Equal(t, "eip155:42431", r.Network)
	assert.Equal(t, "0xabc", r.Recipient)
	assert.Equal(t, assetKey("eip155:42431", "0x20c0000000000000000000000000000000000000"), assetKey(r.Network, r.Asset))
	c.Request["amount"] = "1.5"
	_, err = RequirementFor(c)
	assert.Error(t, err)
}

type spendingTestMethod struct {
	intent string
	calls  int
}

func (*spendingTestMethod) Name() string     { return "tempo" }
func (m *spendingTestMethod) Intent() string { return m.intent }
func (m *spendingTestMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls++
	return challenge.NewCredential(map[string]any{}), nil
}

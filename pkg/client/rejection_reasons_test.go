package client

import (
	"context"
	"fmt"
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

const (
	rejectionOUSD    = "0x20c0000000000000000000006a37DA5C996874BE"
	rejectionPathUSD = "0x20C0000000000000000000000000000000000000"
)

// rejectionResponse requests https://example.test/paid through a Transport
// with opts whose server offers the given Challenges, and returns the error.
func rejectionResponse(t *testing.T, challenges []map[string]any, opts ...Option) error {
	t.Helper()
	inner := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := http.Header{}
		for _, request := range challenges {
			c := mpptest.NewChallenge("rejection-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge", request)
			value, err := mpp.FormatChallenge(c)
			require.NoError(t, err)
			header.Add(mpp.HeaderWWWAuthenticate, value)
		}
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	method := &spendingTestMethod{intent: "charge"}
	transport, err := NewHTTPTransport([]Method{method}, inner, opts...)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.Nil(t, resp)
	require.Zero(t, method.calls, "no Credential is created")
	return err
}

func chargeRequest(amount, currency string, chainID int64) map[string]any {
	return map[string]any{
		"amount": amount, "currency": currency, "recipient": "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266",
		"methodDetails": map[string]any{"chainId": chainID},
	}
}

// When the spending limits refuse every offer, the error names each refused
// Challenge and why, as pympp's NoMethodFoundError does.
func TestTransportNamesEveryRejectedChallenge(t *testing.T) {
	err := rejectionResponse(t,
		[]map[string]any{
			chargeRequest("10000", rejectionPathUSD, 42431),
			chargeRequest("10000", rejectionOUSD, 4217),
			chargeRequest("2000000", rejectionOUSD, 42431),
		},
		WithMaxPayment(AssetLimit{Network: "eip155:42431", Asset: rejectionOUSD, Amount: big.NewInt(1000000)}),
	)
	require.Error(t, err)
	assert.Equal(t, "mpp: no offered challenge could be paid. Rejected: "+
		"tempo.charge: currency "+rejectionPathUSD+" on eip155:42431 is not one of the client's currencies: "+rejectionOUSD+" on eip155:42431; "+
		"tempo.charge: currency "+rejectionOUSD+" on eip155:4217 is not one of the client's currencies: "+rejectionOUSD+" on eip155:42431; "+
		"tempo.charge: amount 2000000 base units of "+rejectionOUSD+" on eip155:42431 exceeds the client's limit of 1000000 base units",
		err.Error())
	assert.ErrorIs(t, err, ErrPaymentLimitExceeded)
	var limitErr *PaymentLimitExceededError
	require.ErrorAs(t, err, &limitErr)
	assert.Equal(t, "asset", limitErr.Reason)
	var rejected *ChallengesRejectedError
	require.ErrorAs(t, err, &rejected)
	require.Len(t, rejected.Rejections, 3)
	assert.Equal(t, rejectionPathUSD, rejected.Rejections[0].Challenge.Request["currency"])
}

// With many limits and many refused offers, each refusal lists only the
// first few accepted assets, so the message stays bounded.
func TestTransportRejectionCapsAcceptedAssets(t *testing.T) {
	limits := make([]AssetLimit, 0, 1000)
	for i := range 1000 {
		limits = append(limits, AssetLimit{Network: "eip155:42431", Asset: fmt.Sprintf("0x%040x", i), Amount: big.NewInt(1)})
	}
	limits = append(limits, limits[0]) // a duplicate is listed once
	offers := make([]map[string]any, 50)
	for i := range offers {
		offers[i] = chargeRequest("1", rejectionPathUSD, 4217)
	}
	err := rejectionResponse(t, offers, WithMaxPayment(limits...))
	require.Error(t, err)
	var rejected *ChallengesRejectedError
	require.ErrorAs(t, err, &rejected)
	require.Len(t, rejected.Rejections, 50)
	want := "currency " + rejectionPathUSD + " on eip155:4217 is not one of the client's currencies: " +
		"0x0000000000000000000000000000000000000000 on eip155:42431, 0x0000000000000000000000000000000000000001 on eip155:42431, " +
		"0x0000000000000000000000000000000000000002 on eip155:42431 and 997 more"
	for _, r := range rejected.Rejections {
		assert.Equal(t, want, rejectionReason(r.Err))
	}
	assert.Less(t, len(err.Error()), 50*400)
}

// A fee the payment adds is named apart from the Challenge's amount.
func TestMaxPaymentRefusalNamesFee(t *testing.T) {
	s := spending{maxPaymentSet: true, maxPayment: []AssetLimit{{Network: "tempo", Asset: "USD", Amount: big.NewInt(100)}}}
	c := &mpp.Challenge{Method: "tempo", Intent: "charge", Request: map[string]any{"amount": "80", "currency": "USD"}}
	deferred, err := s.approve(context.Background(), &feeAddingTestMethod{}, c)
	require.NoError(t, err)
	err = deferred(context.Background(), big.NewInt(30))
	require.ErrorIs(t, err, ErrPaymentLimitExceeded)
	assert.EqualError(t, err, "mpp: payment refused by maxPayment (amount): amount 80 plus fee 30 base units of USD on tempo exceeds the client's limit of 100 base units")
}

// A currency the server chose is cut short and stripped of control
// characters before it reaches the error message.
func TestTransportRejectionSanitizesServerText(t *testing.T) {
	currency := "USD\n\x1b[31mfake\t" + strings.Repeat("x", 200)
	err := rejectionResponse(t,
		[]map[string]any{{"amount": "1", "currency": currency, "recipient": "merchant"}},
		WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1000)}),
	)
	require.Error(t, err)
	message := err.Error()
	assert.NotContains(t, message, "\n")
	assert.NotContains(t, message, "\x1b")
	assert.NotContains(t, message, "\t")
	assert.Contains(t, message, "tempo.charge: currency USD??[31mfake?"+strings.Repeat("x", maxServerText-14)+"… on tempo is not one of the client's currencies: USD on tempo")
}

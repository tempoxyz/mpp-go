package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

const checksummedAddress = "0x742d35Cc6634C0532925a3b844Bc9e7595f8fE00"

func addressRequest(address string) map[string]any {
	return map[string]any{"amount": "1", "currency": address, "recipient": address}
}

func TestRequestBindingEqualComparesHexAddressesCaseInsensitively(t *testing.T) {
	lower := strings.ToLower(checksummedAddress)
	for _, tc := range []struct {
		name          string
		echoed, route map[string]any
		want          bool
	}{
		{"checksummed Challenge, lowercase route", addressRequest(checksummedAddress), addressRequest(lower), true},
		{"lowercase Challenge, checksummed route", addressRequest(lower), addressRequest(checksummedAddress), true},
		{"another address", addressRequest(checksummedAddress), addressRequest("0x0000000000000000000000000000000000000002"), false},
		{"other 0x-prefixed identifiers compare as given", addressRequest("0xAbC"), addressRequest("0xabc"), false},
		{"non-hex values compare as given", addressRequest("USD"), addressRequest("usd"), false},
		{
			"methodDetails addresses",
			map[string]any{"amount": "1", "methodDetails": map[string]any{"currency": checksummedAddress, "recipient": checksummedAddress}},
			map[string]any{"amount": "1", "methodDetails": map[string]any{"currency": lower, "recipient": lower}},
			true,
		},
		{
			"other fields compare exactly",
			map[string]any{"amount": "1", "currency": checksummedAddress, "externalId": checksummedAddress},
			map[string]any{"amount": "1", "currency": lower, "externalId": lower},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, requestBindingEqual(tc.echoed, tc.route))
		})
	}

	echoed := map[string]any{"currency": checksummedAddress, "methodDetails": map[string]any{"recipient": checksummedAddress}}
	requestBindingEqual(echoed, addressRequest(lower))
	assert.Equal(t, checksummedAddress, echoed["currency"], "inputs are left unchanged")
	assert.Equal(t, checksummedAddress, echoed["methodDetails"].(map[string]any)["recipient"])
}

func TestVerifyOrChallengeBindsHexAddressesCaseInsensitively(t *testing.T) {
	const secret = "verify-test-secret-key-of-at-least-32-bytes"
	challenge := mpptest.NewChallenge(secret, "api.example.com", "tempo", "charge",
		addressRequest(checksummedAddress), mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	authorization := mpptest.FormatCredential(&mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	})
	verify := func(route map[string]any) (*VerifyResult, error) {
		return VerifyOrChallenge(context.Background(), VerifyParams{
			Authorization: authorization,
			Intent:        verifyTestIntent{},
			Request:       route,
			Realm:         "api.example.com",
			SecretKey:     secret,
			Method:        "tempo",
			Expires:       challenge.Expires,
		})
	}

	result, err := verify(addressRequest(strings.ToLower(checksummedAddress)))
	require.NoError(t, err)
	require.NotNil(t, result.Receipt, "a checksummed Challenge verifies for a lowercase route")

	_, err = verify(addressRequest("0x0000000000000000000000000000000000000002"))
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge, "another address is still rejected")
}

func TestComposeMatchesOfferWithHexAddressInAnotherCase(t *testing.T) {
	payment, err := New(composeTestMethod{name: "tempo"}, composeRealm, composeSecret)
	require.NoError(t, err)
	issued, err := Compose(context.Background(), "", Offer{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: checksummedAddress, Recipient: checksummedAddress}})
	require.NoError(t, err)
	require.Len(t, issued.Challenges, 1)
	authorization := mpptest.FormatCredential(issued.Challenges[0].NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))

	lower := strings.ToLower(checksummedAddress)
	other := "0x0000000000000000000000000000000000000002"
	result, err := Compose(context.Background(), authorization,
		Offer{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: other, Recipient: other}},
		Offer{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: lower, Recipient: lower}},
	)
	require.NoError(t, err)
	require.NotNil(t, result.Receipt, "the Credential settles the offer whose addresses differ only in case")
}

func TestSelectChargeOfferMatchesHexAddressInAnotherCase(t *testing.T) {
	challenge := mpptest.NewChallenge(composeSecret, composeRealm, "tempo", "charge",
		addressRequest(checksummedAddress), mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	authorization := mpptest.FormatCredential(challenge.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))
	requests := []map[string]any{
		addressRequest("0x0000000000000000000000000000000000000002"),
		addressRequest(strings.ToLower(checksummedAddress)),
	}
	assert.Equal(t, 1, selectChargeOffer(authorization, requests))
}

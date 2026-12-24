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

// hexAddress is a named string type a custom method's route request may hold.
type hexAddress string

// A route request may hold its addresses in Go types, such as a named string
// type or a map[string]string methodDetails, while the echo is decoded JSON:
// both sides compare in the same shape, so an unchanged echo still matches and
// an echo in another case matches too.
func TestRequestBindingEqualNormalizesTypedRouteValues(t *testing.T) {
	lower := strings.ToLower(checksummedAddress)
	other := "0x0000000000000000000000000000000000000002"
	typedRoute := func(address string) map[string]any {
		return map[string]any{
			"amount":        "1",
			"currency":      hexAddress(address),
			"methodDetails": map[string]string{"recipient": address, "chainId": "4217"},
		}
	}
	echo := func(address string) map[string]any {
		return map[string]any{
			"amount":        "1",
			"currency":      address,
			"methodDetails": map[string]any{"recipient": address, "chainId": "4217"},
		}
	}
	for _, tc := range []struct {
		name          string
		echoed, route map[string]any
		want          bool
	}{
		{"unchanged echo of a checksummed typed route", echo(checksummedAddress), typedRoute(checksummedAddress), true},
		{"checksummed echo, lowercase typed route", echo(checksummedAddress), typedRoute(lower), true},
		{"lowercase echo, checksummed typed route", echo(lower), typedRoute(checksummedAddress), true},
		{"another address", echo(checksummedAddress), typedRoute(other), false},
		{
			"named-string currency only",
			addressRequest(lower),
			map[string]any{"amount": "1", "currency": hexAddress(checksummedAddress), "recipient": checksummedAddress},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, requestBindingEqual(tc.echoed, tc.route))
		})
	}
}

func TestVerifyOrChallengeBindsTypedRouteAddresses(t *testing.T) {
	const secret = "verify-test-secret-key-of-at-least-32-bytes"
	issued := map[string]any{"amount": "1", "currency": checksummedAddress, "methodDetails": map[string]any{"recipient": checksummedAddress}}
	challenge := mpptest.NewChallenge(secret, "api.example.com", "tempo", "charge",
		issued, mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	authorization := mpptest.FormatCredential(&mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": "0xabc123"},
	})
	lower := strings.ToLower(checksummedAddress)
	for name, route := range map[string]map[string]any{
		"lowercase typed route":   {"amount": "1", "currency": hexAddress(lower), "methodDetails": map[string]string{"recipient": lower}},
		"checksummed typed route": {"amount": "1", "currency": hexAddress(checksummedAddress), "methodDetails": map[string]string{"recipient": checksummedAddress}},
	} {
		result, err := VerifyOrChallenge(context.Background(), VerifyParams{
			Authorization: authorization,
			Intent:        verifyTestIntent{},
			Request:       route,
			Realm:         "api.example.com",
			SecretKey:     secret,
			Method:        "tempo",
			Expires:       challenge.Expires,
		})
		require.NoError(t, err, name)
		require.NotNil(t, result.Receipt, name)
	}
}

func TestSelectChargeOfferMatchesTypedRouteAddresses(t *testing.T) {
	challenge := mpptest.NewChallenge(composeSecret, composeRealm, "tempo", "charge",
		addressRequest(checksummedAddress), mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	authorization := mpptest.FormatCredential(challenge.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))
	requests := []map[string]any{
		addressRequest("0x0000000000000000000000000000000000000002"),
		{"amount": "1", "currency": hexAddress(checksummedAddress), "recipient": hexAddress(checksummedAddress)},
	}
	assert.Equal(t, 1, selectChargeOffer(authorization, requests))
}

// typedRequestMethod builds charge requests holding Go-typed values.
type typedRequestMethod struct{ composeTestMethod }

func (typedRequestMethod) BuildChargeRequest(params ChargeParams) (map[string]any, error) {
	return map[string]any{
		"amount":        params.Amount,
		"currency":      hexAddress(params.Currency),
		"methodDetails": map[string]string{"recipient": params.Recipient},
	}, nil
}

func TestComposeMatchesOfferWithTypedRouteAddresses(t *testing.T) {
	payment, err := New(typedRequestMethod{composeTestMethod{name: "tempo"}}, composeRealm, composeSecret)
	require.NoError(t, err)
	offer := func(address string) Offer {
		return Offer{Mpp: payment, Params: ChargeParams{Amount: "1", Currency: address, Recipient: address}}
	}
	issued, err := Compose(context.Background(), "", offer(checksummedAddress))
	require.NoError(t, err)
	require.Len(t, issued.Challenges, 1)
	authorization := mpptest.FormatCredential(issued.Challenges[0].NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))

	other := "0x0000000000000000000000000000000000000002"
	for _, address := range []string{checksummedAddress, strings.ToLower(checksummedAddress)} {
		result, err := Compose(context.Background(), authorization, offer(other), offer(address))
		require.NoError(t, err, address)
		require.NotNil(t, result.Receipt, address)
	}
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

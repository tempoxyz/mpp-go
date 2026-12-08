package chargeclient_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	stripecharge "github.com/tempoxyz/mpp-go/pkg/stripe/client"
)

const hmacSecret = "test-secret-key-minimum-32-byte-secret"

func challengeFor(t *testing.T, request map[string]any, opts ...mpp.ChallengeOption) *mpp.Challenge {
	t.Helper()
	challenge, err := mpp.NewChallengeWithError(hmacSecret, "api.example.com", "stripe", "charge", request, opts...)
	require.NoError(t, err)
	return challenge
}

func request(details map[string]any) map[string]any {
	return map[string]any{"amount": "2500", "currency": "usd", "externalId": "order_1", "methodDetails": details}
}

func TestCreateCredentialPassesTerms(t *testing.T) {
	t.Parallel()
	var got stripecharge.Terms
	method, err := stripecharge.New(stripecharge.Config{
		CreateToken: func(_ context.Context, terms stripecharge.Terms) (string, error) {
			got = terms
			return "spt_123", nil
		},
		ExternalID: "fallback",
	})
	require.NoError(t, err)
	challenge := challengeFor(t, request(map[string]any{
		"livemode":  false,
		"metadata":  map[string]any{"plan": "pro"},
		"networkId": "profile_123",
	}), mpp.WithExpires("2099-01-29T12:05:30Z"))

	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"externalId": "order_1", "spt": "spt_123"}, credential.Payload)
	assert.Equal(t, challenge.ID, credential.Challenge.ID)
	assert.Equal(t, "2500", got.Amount)
	assert.Equal(t, "usd", got.Currency)
	assert.Equal(t, "profile_123", got.NetworkID)
	assert.Equal(t, map[string]string{"plan": "pro"}, got.Metadata)
	assert.Equal(t, time.Date(2099, 1, 29, 12, 5, 30, 0, time.UTC).Unix(), got.ExpiresAt)
	require.NotNil(t, got.Livemode)
	assert.False(t, *got.Livemode)
}

func TestCreateCredentialUsesFallbackExternalID(t *testing.T) {
	t.Parallel()
	method, err := stripecharge.New(stripecharge.Config{ExternalID: "fallback", SPT: "spt_123"})
	require.NoError(t, err)
	challenge := challengeFor(t, map[string]any{"amount": "2500", "currency": "usd", "methodDetails": map[string]any{"networkId": "profile_123"}})
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"externalId": "fallback", "spt": "spt_123"}, credential.Payload)
}

func TestCreateCredentialRefusals(t *testing.T) {
	t.Parallel()
	live := true
	method, err := stripecharge.New(stripecharge.Config{Livemode: &live, SPT: "spt_123"})
	require.NoError(t, err)
	for name, test := range map[string]struct {
		details map[string]any
		want    string
	}{
		"missing networkId": {details: map[string]any{}, want: "networkId is required"},
		"other mode":        {details: map[string]any{"livemode": false, "networkId": "profile_123"}, want: "this client pays in live mode, but the challenge is for test mode"},
		"reserved metadata": {details: map[string]any{"metadata": map[string]any{"externalId": "x"}, "networkId": "profile_123"}, want: "methodDetails.metadata.externalId is reserved"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := method.CreateCredential(context.Background(), challengeFor(t, request(test.details)))
			assert.ErrorContains(t, err, test.want)
		})
	}
}

func TestCanHandleChallengeMatchesMode(t *testing.T) {
	t.Parallel()
	live := true
	method, err := stripecharge.New(stripecharge.Config{Livemode: &live, SPT: "spt_123"})
	require.NoError(t, err)
	assert.True(t, method.CanHandleChallenge(challengeFor(t, request(map[string]any{"livemode": true, "networkId": "profile_123"}))))
	assert.True(t, method.CanHandleChallenge(challengeFor(t, request(map[string]any{"networkId": "profile_123"}))))
	assert.False(t, method.CanHandleChallenge(challengeFor(t, request(map[string]any{"livemode": false, "networkId": "profile_123"}))))

	unset, err := stripecharge.New(stripecharge.Config{SPT: "spt_123"})
	require.NoError(t, err)
	assert.True(t, unset.CanHandleChallenge(challengeFor(t, request(map[string]any{"livemode": false, "networkId": "profile_123"}))))
	assert.False(t, unset.CanHandleChallenge(challengeFor(t, request(map[string]any{}))), "missing networkId")
	assert.False(t, unset.CanHandleChallenge(challengeFor(t, map[string]any{"amount": "1.50", "currency": "usd", "methodDetails": map[string]any{"networkId": "profile_123"}})), "fractional amount")
}

func TestCreateCredentialEchoesEmptyExternalID(t *testing.T) {
	t.Parallel()
	method, err := stripecharge.New(stripecharge.Config{ExternalID: "fallback", SPT: "spt_123"})
	require.NoError(t, err)
	challenge := challengeFor(t, map[string]any{"amount": "2500", "currency": "usd", "externalId": "", "methodDetails": map[string]any{"networkId": "profile_123"}})
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"externalId": "", "spt": "spt_123"}, credential.Payload)
}

func TestCreateCredentialRefusesOtherMethodsAndIntents(t *testing.T) {
	t.Parallel()
	calls := 0
	method, err := stripecharge.New(stripecharge.Config{CreateToken: func(context.Context, stripecharge.Terms) (string, error) {
		calls++
		return "spt_123", nil
	}})
	require.NoError(t, err)
	for _, test := range []struct{ method, intent, want string }{
		{"tempo", "charge", "unsupported challenge method \"tempo\""},
		{"stripe", "session", "unsupported challenge intent \"session\""},
	} {
		challenge, err := mpp.NewChallengeWithError(hmacSecret, "api.example.com", test.method, test.intent, request(map[string]any{"networkId": "profile_123"}))
		require.NoError(t, err)
		_, err = method.CreateCredential(context.Background(), challenge)
		assert.ErrorContains(t, err, test.want)
	}
	assert.Zero(t, calls)
}

func TestCreateCredentialRefusesLegacyUnicodeEscapedChallenge(t *testing.T) {
	t.Parallel()
	calls := 0
	method, err := stripecharge.New(stripecharge.Config{CreateToken: func(context.Context, stripecharge.Terms) (string, error) {
		calls++
		return "spt_123", nil
	}})
	require.NoError(t, err)
	header := mpptest.FormatChallenge(challengeFor(t, request(map[string]any{"networkId": "profile_123"})))
	legacy := strings.Replace(header, `realm="api.example.com"`, `realm="caf\u00e9.example.com"`, 1)
	require.NotEqual(t, header, legacy)
	challenge, err := mpp.ParseChallenge(legacy)
	require.NoError(t, err)
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorIs(t, err, mpp.ErrLegacyUnicodeEscapedChallenge)
	assert.Nil(t, credential)
	assert.Zero(t, calls)
}

func TestNewRequiresOneTokenSource(t *testing.T) {
	t.Parallel()
	_, err := stripecharge.New(stripecharge.Config{})
	assert.ErrorContains(t, err, "exactly one of CreateToken and SPT")
	_, err = stripecharge.New(stripecharge.Config{
		CreateToken: func(context.Context, stripecharge.Terms) (string, error) { return "", nil },
		SPT:         "spt_123",
	})
	assert.ErrorContains(t, err, "exactly one of CreateToken and SPT")

	method, err := stripecharge.New(stripecharge.Config{
		CreateToken: func(context.Context, stripecharge.Terms) (string, error) { return "", nil },
	})
	require.NoError(t, err)
	_, err = method.CreateCredential(context.Background(), challengeFor(t, request(map[string]any{"networkId": "profile_123"})))
	assert.ErrorContains(t, err, "an SPT is required to pay")
}

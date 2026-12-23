package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// retryTestMethod is a charge method whose request hook (BuildChargeRequest)
// and intent are supplied by each test.
type retryTestMethod struct {
	build  func(ChargeParams) (map[string]any, error)
	verify func(*mpp.Credential) error
}

func (m retryTestMethod) Name() string { return "deposit" }

func (m retryTestMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": retryTestIntent{verify: m.verify}}
}

func (m retryTestMethod) BuildChargeRequest(params ChargeParams) (map[string]any, error) {
	return m.build(params)
}

type retryTestIntent struct {
	verify func(*mpp.Credential) error
}

func (retryTestIntent) Name() string { return "charge" }

func (i retryTestIntent) Verify(_ context.Context, credential *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	if err := i.verify(credential); err != nil {
		return nil, err
	}
	return mpp.Success("deposit", "0xreceipt"), nil
}

func payChallenge(t *testing.T, challenge *mpp.Challenge) string {
	t.Helper()
	return mustFormatCredential(t, challenge.NewCredential(map[string]any{"hash": "0xtx"}))
}

func TestRetryChallengeIsTheOriginal(t *testing.T) {
	calls := 0
	m, err := New(retryTestMethod{
		build: func(params ChargeParams) (map[string]any, error) {
			calls++
			return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
		},
		verify: func(*mpp.Credential) error { return mpp.ErrVerificationFailed("rejected") },
	}, composeRealm, composeSecret)
	require.NoError(t, err)
	ctx := context.Background()

	first, err := m.Charge(ctx, ChargeParams{Amount: "1"})
	require.NoError(t, err)
	calls = 0

	retry, err := m.Charge(ctx, ChargeParams{Amount: "1", Authorization: payChallenge(t, first.Challenge)})
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	// Only the Credential's own request build runs; the retry is not rebuilt.
	assert.Equal(t, 1, calls)
	assert.Equal(t, first.Challenge.ID, retry.Challenge.ID)
}

package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// stagedFailureMethod rejects every Credential with err.
type stagedFailureMethod struct{ err error }

func (stagedFailureMethod) Name() string { return "staged" }

func (m stagedFailureMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": stagedFailureIntent(m)}
}

type stagedFailureIntent struct{ err error }

func (stagedFailureIntent) Name() string { return "charge" }

func (i stagedFailureIntent) Verify(context.Context, *mpp.Credential, map[string]any) (*mpp.Receipt, error) {
	return nil, i.err
}

func TestPaymentFailedKeepsTheStageOfAWrappedPaymentError(t *testing.T) {
	t.Parallel()
	wrapped := mpp.WithPaymentStage(fmt.Errorf("rpc: %w", mpp.ErrVerificationFailed("failed")), "verify")
	var stages []string
	m, err := New(stagedFailureMethod{err: wrapped}, composeRealm, composeSecret, WithEvents(Events{
		PaymentFailed: func(_ context.Context, _ *mpp.Credential, err error) {
			stages = append(stages, mpp.PaymentStage(err))
		},
	}))
	require.NoError(t, err)
	ctx := context.Background()

	issued, err := m.Charge(ctx, ChargeParams{Amount: "1"})
	require.NoError(t, err)
	credential, err := mpp.FormatCredential(issued.Challenge.NewCredential(map[string]any{"hash": "0xtx"}))
	require.NoError(t, err)

	_, err = m.Charge(ctx, ChargeParams{Amount: "1", Authorization: credential})
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.Equal(t, "verify", mpp.PaymentStage(err))
	assert.Equal(t, []string{"verify"}, stages)
}

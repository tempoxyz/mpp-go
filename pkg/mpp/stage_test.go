package mpp

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPaymentStageRecordsTheStepOfAFailure(t *testing.T) {
	t.Parallel()
	cause := errors.New("execution reverted")
	staged := WithPaymentStage(cause, "sendRawTransaction")
	assert.Equal(t, "sendRawTransaction", PaymentStage(staged))
	assert.Equal(t, cause.Error(), staged.Error())
	assert.ErrorIs(t, staged, cause)
}

func TestPaymentStageKeepsAPaymentErrorsType(t *testing.T) {
	t.Parallel()
	original := ErrVerificationFailed("transaction submission failed")
	staged := WithPaymentStage(original, "sendRawTransaction")
	paymentErr, ok := staged.(*PaymentError) //nolint:errorlint // checks the returned type itself
	assert.True(t, ok)
	assert.Equal(t, original.Detail, paymentErr.Detail)
	assert.ErrorIs(t, staged, ErrVerification)
	assert.Equal(t, "sendRawTransaction", PaymentStage(staged))
	assert.Empty(t, PaymentStage(original), "the original error is unchanged")
}

func TestPaymentStageKeepsTheInnermostStepAndFindsItThroughWrapping(t *testing.T) {
	t.Parallel()
	inner := WithPaymentStage(errors.New("reverted"), "fillHostedFeePayerTransaction")
	outer := WithPaymentStage(inner, "preflightSponsorship")
	assert.Equal(t, "fillHostedFeePayerTransaction", PaymentStage(outer))
	assert.Equal(t, "fillHostedFeePayerTransaction", PaymentStage(ErrInternalPayment().WithCause(inner)))
	assert.Equal(t, "fillHostedFeePayerTransaction", PaymentStage(fmt.Errorf("wrapped: %w", inner)))
}

func TestPaymentStageReturnsNothingForUnrecordedErrors(t *testing.T) {
	t.Parallel()
	assert.NoError(t, WithPaymentStage(nil, "tryClaim"))
	assert.Empty(t, PaymentStage(errors.New("other")))
	assert.Empty(t, PaymentStage(ErrVerificationFailed("other")))
	assert.Empty(t, PaymentStage(nil))
}

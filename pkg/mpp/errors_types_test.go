package mpp

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestPaymentActionRequiredAndOutcomeUnknownErrors(t *testing.T) {
	action := ErrPaymentActionRequired("requires_action")
	assert.Equal(t, ErrorType("https://paymentauth.org/problems/payment-action-required"), action.Type)
	assert.Equal(t, "Payment Action Required", action.Title)
	assert.Equal(t, http.StatusPaymentRequired, action.Status)
	assert.Equal(t, "Payment requires action: requires_action.", action.Detail)
	assert.Equal(t, "Payment requires action.", ErrPaymentActionRequired("").Detail)

	unknown := ErrPaymentOutcomeUnknown("ch_1")
	assert.Equal(t, ErrorType("https://paymentauth.org/problems/payment-outcome-unknown"), unknown.Type)
	assert.Equal(t, "Payment Outcome Unknown", unknown.Title)
	assert.Equal(t, http.StatusPaymentRequired, unknown.Status)
	assert.Equal(t, "Payment outcome is unknown after sending a credential for challenge \"ch_1\". Do not blindly retry.", unknown.Detail)
}

func TestPaymentErrorRetryAfter(t *testing.T) {
	t.Parallel()

	_, ok := ErrVerificationFailed("x").RetryAfter()
	assert.False(t, ok)
	for _, tc := range []struct {
		in   time.Duration
		want int64
	}{
		{5 * time.Second, 5},
		// Retry-After carries whole, non-negative seconds.
		{1200 * time.Millisecond, 2},
		{-3 * time.Second, 0},
		{0, 0},
	} {
		seconds, ok := ErrVerificationFailed("x").WithRetryAfter(tc.in).RetryAfter()
		assert.True(t, ok)
		assert.Equal(t, tc.want, seconds, tc.in)
	}
	internal := ErrInternalPayment().WithRetryAfter(30 * time.Second)
	seconds, _ := internal.RetryAfter()
	assert.Equal(t, int64(30), seconds)
	// WithRetryAfter returns a copy, and Retry-After is never a problem details member.
	base := ErrVerificationFailed("x")
	withRetry := base.WithRetryAfter(5 * time.Second)
	_, ok = base.RetryAfter()
	assert.False(t, ok)
	assert.Equal(t, base.ProblemDetails("id"), withRetry.ProblemDetails("id"))
	assert.ErrorIs(t, withRetry, ErrorTypeVerificationFailed)
}

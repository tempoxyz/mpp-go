package mpp

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestPaymentErrorCodes(t *testing.T) {
	tests := []struct {
		err  *PaymentError
		want string
	}{
		{ErrMalformedCredential("bad"), "malformed_credential"},
		{ErrInvalidChallenge("id", "bad"), "invalid_challenge"},
		{ErrVerificationFailed("bad"), "verification_failed"},
		{ErrCredentialReplayed(""), "credential_replayed"},
		{ErrInternalPayment(), "internal_payment_error"},
		{ErrPaymentActionRequired(""), "payment_action_required"},
		{ErrPaymentExpired("2025-01-01T00:00:00Z"), "payment_expired"},
		{ErrPaymentOutcomeUnknown("id"), "payment_outcome_unknown"},
		{ErrPaymentRequired("realm", ""), "payment_required"},
		{ErrInvalidPayload("bad"), "invalid_payload"},
		{ErrBadRequest("bad"), "bad_request"},
		{ErrPaymentInsufficient("bad"), "payment_insufficient"},
		{ErrMethodUnsupported("other"), "method_unsupported"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if tt.err.Code != tt.want {
				t.Fatalf("Code = %q, want %q", tt.err.Code, tt.want)
			}
			if got := ErrorCode(tt.err); got != tt.want {
				t.Fatalf("ErrorCode = %q, want %q", got, tt.want)
			}
			if got := tt.err.ProblemDetails("")["code"]; got != tt.want {
				t.Fatalf("ProblemDetails code = %v, want %q", got, tt.want)
			}
		})
	}
}

func TestCredentialReplayedProblemDetailsDifferOnlyInCode(t *testing.T) {
	reason := "credential has already been used"
	replayed := ErrCredentialReplayed(reason).ProblemDetails("challenge-id")
	invalid := newPaymentError(ErrorTypeInvalidChallenge, reason).ProblemDetails("challenge-id")
	if replayed["code"] != "credential_replayed" || invalid["code"] != "invalid_challenge" {
		t.Fatalf("codes = %v, %v", replayed["code"], invalid["code"])
	}
	delete(replayed, "code")
	delete(invalid, "code")
	if fmt.Sprint(replayed) != fmt.Sprint(invalid) {
		t.Fatalf("problem details differ beyond code: %v vs %v", replayed, invalid)
	}
}

func TestErrorTypeCode(t *testing.T) {
	tests := map[ErrorType]string{
		ErrorTypeVerificationFailed:                                     "verification_failed",
		"https://paymentauth.org/problems/session/channel-not-found":    "session.channel_not_found",
		"https://paymentauth.org/problems/session/insufficient-balance": "session.insufficient_balance",
		"https://example.com/problems/quota-exceeded":                   "quota_exceeded",
		"about:blank": "",
		"":            "",
	}
	for kind, want := range tests {
		if got := kind.Code(); got != want {
			t.Errorf("%q.Code() = %q, want %q", kind, got, want)
		}
	}
}

func TestPaymentErrorCodeFallsBackToType(t *testing.T) {
	custom := &PaymentError{Type: "https://example.com/problems/quota-exceeded", Status: 402}
	if got := ErrorCode(custom); got != "quota_exceeded" {
		t.Fatalf("ErrorCode = %q", got)
	}
	if got := custom.ProblemDetails("")["code"]; got != "quota_exceeded" {
		t.Fatalf("ProblemDetails code = %v", got)
	}

	blank := &PaymentError{Type: "about:blank", Status: 413}
	if _, ok := blank.ProblemDetails("")["code"]; ok {
		t.Fatal("about:blank problem details carry a code")
	}

	own := ErrVerificationFailed("bad")
	own.Code = "custom_code"
	if got := own.ProblemDetails("")["code"]; got != "custom_code" {
		t.Fatalf("ProblemDetails code = %v", got)
	}
}

func TestErrorCodeThroughChain(t *testing.T) {
	replayed := ErrCredentialReplayed("")
	wrapped := fmt.Errorf("request failed: %w", fmt.Errorf("verify: %w", replayed))
	if got := ErrorCode(wrapped); got != "credential_replayed" {
		t.Fatalf("ErrorCode = %q", got)
	}

	// The first PaymentError in the chain wins.
	internal := ErrInternalPayment().WithCause(replayed)
	if got := ErrorCode(internal); got != "internal_payment_error" {
		t.Fatalf("ErrorCode = %q", got)
	}

	if got := ErrorCode(errors.New("ECONNRESET")); got != "" {
		t.Fatalf("ErrorCode = %q, want empty", got)
	}
	if got := ErrorCode(nil); got != "" {
		t.Fatalf("ErrorCode(nil) = %q, want empty", got)
	}
}

func TestPaymentErrorDecodesCode(t *testing.T) {
	var withCode PaymentError
	if err := json.Unmarshal([]byte(`{"type":"https://paymentauth.org/problems/invalid-challenge","title":"Invalid Challenge","status":402,"detail":"used","code":"credential_replayed"}`), &withCode); err != nil {
		t.Fatal(err)
	}
	if got := ErrorCode(&withCode); got != "credential_replayed" {
		t.Fatalf("ErrorCode = %q", got)
	}

	// Older servers send no code: it comes from the problem type.
	var withoutCode PaymentError
	if err := json.Unmarshal([]byte(`{"type":"https://paymentauth.org/problems/payment-expired","title":"Payment Expired","status":402,"detail":"expired"}`), &withoutCode); err != nil {
		t.Fatal(err)
	}
	if got := ErrorCode(&withoutCode); got != "payment_expired" {
		t.Fatalf("ErrorCode = %q", got)
	}
}

func TestPaymentErrorDecodeIgnoresNonStringCode(t *testing.T) {
	var pe PaymentError
	body := `{"type":"https://paymentauth.org/problems/payment-outcome-unknown","title":"t","status":402,"detail":"d","code":1007,"details":{"k":"v"}}`
	if err := json.Unmarshal([]byte(body), &pe); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if pe.Type != ErrorTypePaymentOutcomeUnknown || pe.Status != 402 || pe.Detail != "d" || pe.Details["k"] != "v" {
		t.Errorf("decoded %+v, want every member but code", pe)
	}
	if pe.Code != "" {
		t.Errorf("Code = %q, want a code that is not a string ignored", pe.Code)
	}
	body = `{"type":"https://paymentauth.org/problems/invalid-challenge","code":"credential_replayed"}`
	if err := json.Unmarshal([]byte(body), &pe); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if pe.Code != "credential_replayed" || pe.Type != ErrorTypeInvalidChallenge {
		t.Errorf("decoded %+v, want the string code kept", pe)
	}
}

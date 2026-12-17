package mpp

import "errors"

// maxPaymentStageDepth bounds how deep an error chain is searched for a
// payment stage, as in mppx.
const maxPaymentStageDepth = 8

// stagedError carries the payment stage of an error that is not a
// PaymentError, keeping its message and what it wraps.
type stagedError struct {
	stage string
	err   error
}

func (e *stagedError) Error() string { return e.err.Error() }

func (e *stagedError) Unwrap() error { return e.err }

// WithPaymentStage records stage as the payment verification step that
// raised err, such as Tempo charge's "sendRawTransaction", for the server's
// PaymentFailed hook to read with PaymentStage, like the stage mppx reports
// on payment.failed. The innermost step wins: an err that already has a step
// is returned unchanged, as is a nil err. A *PaymentError keeps its type: a
// copy carrying the step is returned. Any other error is wrapped, keeping its
// message and what errors.Is and errors.As find.
func WithPaymentStage(err error, stage string) error {
	if err == nil || stage == "" || PaymentStage(err) != "" {
		return err
	}
	if paymentErr, ok := err.(*PaymentError); ok { //nolint:errorlint // only a direct PaymentError keeps its type
		staged := *paymentErr
		staged.stage = stage
		return &staged
	}
	return &stagedError{stage: stage, err: err}
}

// PaymentStage returns the verification step recorded with WithPaymentStage
// for err or the nearest error it wraps, or "" when the method named none.
// Read the original failure from err and the errors it wraps.
func PaymentStage(err error) string {
	for depth := 0; err != nil && depth < maxPaymentStageDepth; depth++ {
		switch e := err.(type) { //nolint:errorlint // walks the chain one error at a time
		case *PaymentError:
			if e.stage != "" {
				return e.stage
			}
		case *stagedError:
			return e.stage
		}
		err = errors.Unwrap(err)
	}
	return ""
}

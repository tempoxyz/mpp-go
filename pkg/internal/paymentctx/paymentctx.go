// Package paymentctx carries what a client transport knows about the
// Challenge it asks a payment method to pay, and the error by which a method
// asks the transport to create the Credential again for the same Challenge.
package paymentctx

import (
	"context"
	"errors"
	"math/big"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// ErrSettlementPending is matched, with errors.Is, by an error a method
// returns while a payment it already made for the Challenge is still
// settling, such as the Tempo client's ZoneSettlementPendingError. The HTTP
// Transport and the MCP client then create the Credential again for the same
// Challenge, which resumes waiting for that payment, rather than requesting a
// new Challenge, which would not settle it sooner.
var ErrSettlementPending = errors.New("mpp: payment settlement pending")

// ErrFundsMoved is matched, with errors.Is, by an error a method returns when
// it created no Credential although funds may have moved, such as the Tempo
// client's ZoneWithdrawalUnknownError. The MCP client then counts the payment
// against its limits.
var ErrFundsMoved = errors.New("mpp: funds may have moved")

// FundsMoved returns err, with the same message, also matching ErrFundsMoved.
func FundsMoved(err error) error { return fundsMovedError{err} }

type fundsMovedError struct{ error }

func (e fundsMovedError) Is(target error) bool { return target == ErrFundsMoved }
func (e fundsMovedError) Unwrap() error        { return e.error }

type originKey struct{}

// WithOrigin returns ctx carrying origin, the lowercase scheme://host[:port]
// of the server that issued the Challenge being paid. An empty origin leaves
// ctx unchanged.
func WithOrigin(ctx context.Context, origin string) context.Context {
	if origin == "" {
		return ctx
	}
	return context.WithValue(ctx, originKey{}, origin)
}

// Origin returns the origin WithOrigin set on ctx, or "" when the issuing
// server is unknown, as over MCP or for a method called directly.
func Origin(ctx context.Context) string {
	origin, _ := ctx.Value(originKey{}).(string)
	return origin
}

// RetryPending calls create, and calls it again while it fails with
// ErrSettlementPending, up to attempts calls in all (at least one). It returns
// any other error at once. Once ctx is done it calls create no more, not even
// the first time, and returns the context's cause, so a call canceled while a
// payment awaited approval creates no Credential. When an earlier attempt
// reported a pending settlement, the cause is joined after that error, so callers
// can match either with errors.Is and errors.As finds this call's pending payment
// before any typed error the cause carries.
func RetryPending[T any](ctx context.Context, attempts int, create func() (T, error)) (T, error) {
	var pending error
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			var zero T
			return zero, errors.Join(pending, context.Cause(ctx))
		}
		value, err := create()
		if err == nil || !errors.Is(err, ErrSettlementPending) {
			return value, err
		}
		if attempt >= attempts {
			if ctx.Err() != nil {
				return value, errors.Join(err, context.Cause(ctx))
			}
			return value, err
		}
		pending = err
	}
}

type authorizeKey struct{}

// WithAuthorize returns ctx carrying fn, the client's spending approval for
// the Challenge being paid, which a method that implements Authorizer calls
// itself just before it makes a new payment, with any fee that payment adds
// to the amount. A nil fn hides any approval ctx already carries, so a
// payment made with a context derived from another payment's never runs that
// payment's approval.
func WithAuthorize(ctx context.Context, fn func(context.Context, *big.Int) error) context.Context {
	if fn == nil && ctx.Value(authorizeKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, authorizeKey{}, fn)
}

// Authorize runs the approval WithAuthorize set on ctx for a payment that
// debits fee on top of the Challenge's amount (nil when it adds none), and
// returns nil when there is none. The approval gets ctx without itself, so a
// payment it makes in turn is not approved by it.
func Authorize(ctx context.Context, fee *big.Int) error {
	if fn, ok := ctx.Value(authorizeKey{}).(func(context.Context, *big.Int) error); ok && fn != nil {
		return fn(WithAuthorize(ctx, nil), fee)
	}
	return nil
}

// Authorizer is implemented by a payment method that can resume a payment it
// already made (such as a Zone withdrawal still settling), and that calls
// Authorize before every new payment, never for a resumed one. For a
// Challenge ResumesPayment reports it would resume, the client leaves the
// approval to the method rather than running it before the Credential is
// created; for any other Challenge it runs the approval itself first.
type Authorizer interface {
	ResumesPayment(Marker, *mpp.Challenge) bool
}

// FeeAdder is implemented by a payment method that debits more than a
// Challenge's amount, in the Challenge's currency, for some payments: the
// Tempo client's Zone withdrawals add the Zone's withdrawal fee. For a new
// payment AddsFee reports may add a fee, the client checks only the amount
// while it selects an offer, and leaves its spending approval, with the fee
// read just before paying, to the method (Authorize), as mppx checks a Zone
// withdrawal's fee only when it is about to be sent.
type FeeAdder interface {
	// AddsFee reports, without network calls, whether a new payment of
	// challenge may debit a fee on top of its amount.
	AddsFee(Marker, *mpp.Challenge) bool
}

// Marker keeps Authorizer to methods in this module.
type Marker struct{}

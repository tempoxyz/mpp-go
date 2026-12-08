// Package paymentreplay lets a server answer a paid Credential sent again for
// the same request, such as after its response was lost, with the original
// Receipt once instead of settling again, as mppx's PaymentReplay.
//
// The HTTP flow captures the request (WithRequest); the generic verifier
// decides whether its payment may be recovered (Applies) and marks the
// context it settles with (WithRecoverable); a payment method that keeps
// settled Receipts reads that mark when it settles and implements Recoverer.
package paymentreplay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Request is the HTTP request a payment pays for.
type Request struct {
	// Method is the HTTP method, such as GET.
	Method string
	// URL identifies the resource: the request's host and request target
	// (path and query).
	URL string
}

// Digest returns the hex SHA-256 digest of the request's method and URL, the
// request a settled payment is recovered for.
func (r Request) Digest() string {
	sum := sha256.Sum256([]byte(strings.ToUpper(r.Method) + " " + r.URL))
	return "0x" + hex.EncodeToString(sum[:])
}

type requestKey struct{}

type recoverableKey struct{}

// WithRequest returns ctx carrying the HTTP request being paid for.
func WithRequest(ctx context.Context, request Request) context.Context {
	return context.WithValue(ctx, requestKey{}, request)
}

// Applies returns the request ctx carries and whether a payment answering
// challenge may be recovered by sending its Credential again: only for an
// HTTP GET or HEAD, or a request whose Challenge binds its body digest, so
// the Credential sent again can only repeat the request it paid for. The
// Challenge must also carry a per-issuance nonce: without one, every
// requester of the route gets the same Challenge, and a copy of the
// Credential could be presented by someone other than the payer. Requests
// other transports carry, such as MCP calls, never apply.
func Applies(ctx context.Context, challenge *mpp.ChallengeEcho) (Request, bool) {
	request, ok := ctx.Value(requestKey{}).(Request)
	if !ok || challenge == nil || !hasNonce(challenge.Opaque) {
		return Request{}, false
	}
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		return request, true
	}
	return request, challenge.Digest != ""
}

func hasNonce(opaque map[string]string) bool {
	_, current := opaque[challengemeta.NonceKey]
	_, legacy := opaque[challengemeta.LegacyNonceKey]
	return current || legacy
}

// WithRecoverable returns ctx marking that the payment settled with it may be
// recovered for request: the method keeps its Receipt for Recoverer.
func WithRecoverable(ctx context.Context, request Request) context.Context {
	return context.WithValue(ctx, recoverableKey{}, request)
}

// Recoverable returns the request WithRecoverable marked ctx with.
func Recoverable(ctx context.Context) (Request, bool) {
	request, ok := ctx.Value(recoverableKey{}).(Request)
	return request, ok
}

// Recoverer is implemented by an intent that keeps the Receipts of payments
// settled with a context marked WithRecoverable.
type Recoverer interface {
	// TakeSettledPayment returns the Receipt of the payment credential
	// settled for request, or nil, and uses the one replay it allows. Store
	// errors recover nothing.
	TakeSettledPayment(ctx context.Context, credential *mpp.Credential, request Request) *mpp.Receipt
}

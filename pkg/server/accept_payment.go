package server

import (
	"net/http"

	"github.com/tempoxyz/mpp-go/pkg/internal/acceptpayment"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// NegotiateAcceptPayment negotiates the Challenges a server built itself
// against the Accept-Payment header of a request, by the rules
// ComposeMiddleware uses for its offers, as mppx's AcceptPayment.negotiate.
//
// It returns the Challenges the client accepts, highest q-value first,
// keeping the given order between equal ones. A Challenge the header does not
// match, or gives q=0, is left out. It returns every Challenge in the given
// order when the header is absent, malformed, too long or accepts none of
// them. The result is always a new slice, without nil Challenges.
//
// Write the result with WritePaymentResponse:
//
//	server.WritePaymentResponse(w, nil, server.NegotiateAcceptPayment(challenges, r.Header)...)
func NegotiateAcceptPayment(challenges []*mpp.Challenge, header http.Header) []*mpp.Challenge {
	challenges = nonNilChallenges(challenges)
	order := negotiateOrder(challenges, header.Values(mpp.HeaderAcceptPayment))
	negotiated := make([]*mpp.Challenge, len(order))
	for i, index := range order {
		negotiated[i] = challenges[index]
	}
	return negotiated
}

// negotiateOrder returns the indexes of the challenges to send, in order, for
// a request with the given Accept-Payment field values. NegotiateAcceptPayment
// and the payment flow both order by it.
func negotiateOrder(challenges []*mpp.Challenge, acceptPayment []string) []int {
	return acceptpayment.Negotiate(len(challenges), func(i int) (string, string) {
		return challenges[i].Method, challenges[i].Intent
	}, acceptPayment)
}

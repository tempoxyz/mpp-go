package client

import (
	"errors"
	"net/http"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// ChallengeCandidate pairs an offered Challenge with a configured Method that
// can pay it.
type ChallengeCandidate struct {
	Challenge *mpp.Challenge
	Method    Method
	// Quality is the payment preference q-value that ranked the Challenge.
	Quality float64
}

// SelectChallengeCandidates returns the offered Challenges that methods can
// pay, ranked like the HTTP Transport ranks them: by payment preference, then
// in offer order. Expired Challenges, Challenges no method handles and
// Challenges with q=0 are left out, and so are Challenges parsed with a legacy
// \uXXXX escape in an ID-bound auth-param (mpp.Challenge.LegacyUnicodeEscape):
// when only such Challenges were payable, it returns
// mpp.ErrLegacyUnicodeEscapedChallenge. Transports other than HTTP, such as MCP,
// use it to pick the Challenge to pay. Unknown preference keys and invalid
// q-values return an error.
func SelectChallengeCandidates(
	challenges []mpp.Challenge,
	methods []Method,
	preferences PaymentPreferences,
) ([]ChallengeCandidate, error) {
	// The Transport only ranks offers and sends nothing: an inner that never
	// sends keeps an http.DefaultTransport that is itself a payment Transport
	// from being refused as nested.
	t := newTransport(methods, noRoundTrip{}, &transportConfig{paymentPreferences: clonePaymentPreferences(preferences)})
	if t.configErr != nil {
		return nil, t.configErr
	}
	ranked, excluded := t.challengeCandidates(challenges, t.paymentPreferences, time.Now().UTC())
	if errors.Is(excluded, mpp.ErrLegacyUnicodeEscapedChallenge) {
		return nil, mpp.ErrLegacyUnicodeEscapedChallenge
	}
	candidates := make([]ChallengeCandidate, len(ranked))
	for i, candidate := range ranked {
		candidates[i] = ChallengeCandidate{
			Challenge: candidate.challenge,
			Method:    candidate.method,
			Quality:   candidate.quality,
		}
	}
	return candidates, nil
}

// noRoundTrip is the inner RoundTripper of a Transport that sends nothing.
type noRoundTrip struct{}

func (noRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	closeRequestBody(req)
	return nil, errors.New("mpp: this Transport does not send requests")
}

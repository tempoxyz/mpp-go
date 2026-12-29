package client

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// The payment lifecycle decides each round, so these paths pay at most once
// per round whatever the answers say.
func TestTransport_LifecycleStopsAfterAnInvalidChallengeAnswer(t *testing.T) {
	charge := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "2"})
	problem := func(kind mpp.ErrorType, offers ...*mpp.Challenge) answer {
		return answer{status: http.StatusPaymentRequired, problem: `{"type":"` + string(kind) + `","status":402}`, offers: offers}
	}
	orderError := errors.New("ordering failed")

	for _, tc := range []struct {
		name    string
		answers []answer
		order   OrderChallenges
		// err is the error the request fails with; the 402 is returned when empty.
		err error
	}{
		{name: "the 402 is returned", answers: []answer{{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}}, problem(mpp.ErrorTypeInvalidChallenge, fresh)}},
		{
			name:    "an ordering hook's error is still reported",
			answers: []answer{{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}}, problem(mpp.ErrorTypeInvalidChallenge, fresh)},
			order: func(_ context.Context, candidates []ChallengeCandidate) ([]ChallengeCandidate, error) {
				if candidates[0].Challenge.ID == fresh.ID {
					return nil, orderError
				}
				return candidates, nil
			},
			err: orderError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &scriptedServer{answers: tc.answers}
			method := &mockMethod{name: "tempo", cred: charge.NewCredential(map[string]any{"type": "transaction"})}
			opts := []Option{}
			if tc.order != nil {
				opts = append(opts, WithOrderChallenges(tc.order))
			}
			req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
			require.NoError(t, err)

			resp, err := newTestTransport([]Method{method}, server, opts...).RoundTrip(req)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, http.StatusPaymentRequired, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			}
			assert.Equal(t, 1, method.calls, "one payment")
			assert.Len(t, server.credentials, 2, "no Credential goes out for the invalid-challenge answer")
		})
	}
}

// A paid HEAD request carries no body to say why it was answered with a 402,
// so only the Credential sent last may go again, and only for its Challenge.
func TestTransport_LifecycleResendsOnlyTheSentCredentialForAPaidHead(t *testing.T) {
	charge := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "2"})

	for _, tc := range []struct {
		name     string
		again    *mpp.Challenge
		payments int
		sent     int
	}{
		{name: "its own Challenge offered again", again: charge, payments: 1, sent: 3},
		{name: "another Challenge", again: fresh, payments: 1, sent: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &scriptedServer{answers: []answer{
				{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}},
				{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{tc.again}},
				{status: http.StatusOK},
			}}
			method := &mockMethod{name: "tempo", cred: charge.NewCredential(map[string]any{"type": "transaction"})}
			req, err := http.NewRequest(http.MethodHead, "http://api.example.com", nil)
			require.NoError(t, err)

			resp, err := newTestTransport([]Method{method}, server).RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, tc.payments, method.calls)
			assert.Len(t, server.credentials, tc.sent)
			if tc.again == charge {
				assert.Equal(t, server.credentials[1], server.credentials[2], "the same Credential")
			}
		})
	}
}

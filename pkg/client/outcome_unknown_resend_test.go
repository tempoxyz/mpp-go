package client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

const outcomeUnknownProblem = `{"type":"https://paymentauth.org/problems/payment-outcome-unknown","status":402}`

// answer is one scripted response.
type answer struct {
	status  int
	receipt bool
	problem string
	offers  []*mpp.Challenge
}

// scriptedServer answers each request in turn, repeating the last answer, and
// records the Credential and body each one carried.
type scriptedServer struct {
	answers     []answer
	credentials []string
	bodies      []string
}

func (s *scriptedServer) RoundTrip(req *http.Request) (*http.Response, error) {
	next := s.answers[min(len(s.credentials), len(s.answers)-1)]
	s.credentials = append(s.credentials, req.Header.Get(mpp.HeaderAuthorization))
	body := ""
	if req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = string(raw)
	}
	s.bodies = append(s.bodies, body)
	header := http.Header{}
	for _, offer := range next.offers {
		header.Add(mpp.HeaderWWWAuthenticate, mpptest.FormatChallenge(offer))
	}
	if next.receipt {
		value, err := mpp.FormatReceiptWithError(mpp.Success("tempo", "0xsettled"))
		if err != nil {
			return nil, err
		}
		header.Set(mpp.HeaderPaymentReceipt, value)
	}
	if next.problem != "" {
		header.Set("Content-Type", "application/problem+json")
	}
	return &http.Response{StatusCode: next.status, Header: header, Body: io.NopCloser(strings.NewReader(next.problem)), Request: req}, nil
}

// payment-outcome-unknown answering a Credential the Transport sent gets that
// same Credential again, as in mppx: nothing else is paid for the request,
// and when it ends without a settled payment the Credential is reported.
func TestTransport_OutcomeUnknownSendsTheSameCredentialAgain(t *testing.T) {
	charge := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh := challengeForURL(t, "http://api.example.com", "tempo", nil)
	fresh.ID = "fresh"
	offer := answer{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}}
	unknown := answer{status: http.StatusPaymentRequired, problem: outcomeUnknownProblem}
	paid := answer{status: http.StatusOK}
	problem := func(kind mpp.ErrorType, offers ...*mpp.Challenge) answer {
		return answer{status: http.StatusPaymentRequired, problem: `{"type":"` + string(kind) + `","status":402}`, offers: offers}
	}

	for _, tc := range []struct {
		name    string
		answers []answer
		opts    []Option
		sent    int // paid requests
		settles bool
	}{
		{name: "settles when sent again", answers: []answer{offer, unknown, paid}, sent: 2, settles: true},
		{name: "settles on the last round", answers: []answer{offer, unknown, unknown, paid}, sent: 3, settles: true},
		{name: "a fresh Challenge next to the problem is not paid", answers: []answer{offer, problem(mpp.ErrorTypePaymentOutcomeUnknown, fresh), paid}, sent: 2, settles: true},
		{name: "stops at the retry limit", answers: []answer{offer, unknown}, sent: 3},
		{name: "a retry limit of one never sends it again", answers: []answer{offer, unknown}, opts: []Option{WithMaxRetries(1)}, sent: 1},
		{name: "the same Challenge offered later gets the same Credential", answers: []answer{offer, unknown, problem(mpp.ErrorTypeVerificationFailed, fresh, charge), paid}, sent: 3, settles: true},
		{name: "a fresh Challenge offered later is not paid", answers: []answer{offer, unknown, problem(mpp.ErrorTypeVerificationFailed, fresh)}, sent: 2},
		{name: "invalid-challenge later is final", answers: []answer{offer, unknown, problem(mpp.ErrorTypeInvalidChallenge, charge)}, sent: 2},
		{name: "a server error later is final", answers: []answer{offer, unknown, {status: http.StatusBadGateway}}, sent: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &scriptedServer{answers: tc.answers}
			cred := charge.NewCredential(map[string]any{"type": "transaction"})
			method := &mockMethod{name: "tempo", cred: cred}
			asked := 0
			opts := append([]Option{WithOnChallenge(func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
				asked++
				return nil, nil
			})}, tc.opts...)
			req, err := http.NewRequest(http.MethodPost, "http://api.example.com", strings.NewReader("body"))
			require.NoError(t, err)

			resp, err := newTestTransport([]Method{method}, server, opts...).RoundTrip(req)
			if tc.settles {
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			} else {
				assert.Nil(t, resp)
				var outcome *PaymentOutcomeUnknownError
				require.ErrorAs(t, err, &outcome)
				assert.Same(t, cred, outcome.Credential)
				assert.Equal(t, charge.ID, outcome.Challenge.ID)
				var kind *mpp.PaymentError
				require.ErrorAs(t, err, &kind)
				assert.Equal(t, mpp.ErrorTypePaymentOutcomeUnknown, kind.Type)
			}
			assert.Equal(t, 1, method.calls, "one payment")
			assert.Equal(t, 1, asked, "hooks are not asked again")
			require.Len(t, server.credentials, tc.sent+1)
			assert.Empty(t, server.credentials[0])
			for i, credential := range server.credentials[1:] {
				assert.NotEmpty(t, credential)
				assert.Equal(t, server.credentials[1], credential, "the same Credential")
				assert.Equal(t, "body", server.bodies[i+1], "the same body")
			}
		})
	}
}

// A hook can return a Credential for another offer than the selected one:
// after payment-outcome-unknown, only the Challenge it answers gets it again.
func TestTransport_OutcomeUnknownMatchesTheChallengeTheCredentialAnswers(t *testing.T) {
	selected := challengeForURL(t, "http://api.example.com", "tempo", nil)
	other := challengeForURL(t, "http://api.example.com", "tempo", map[string]any{"amount": "2"})
	for _, tc := range []struct {
		name    string
		offered *mpp.Challenge
		sent    int
	}{
		{name: "its own Challenge", offered: other, sent: 3},
		{name: "the selected Challenge", offered: selected, sent: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &scriptedServer{answers: []answer{
				{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{selected, other}},
				{status: http.StatusPaymentRequired, problem: outcomeUnknownProblem},
				{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{tc.offered}},
				{status: http.StatusOK},
			}}
			hook := WithOnChallenge(func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
				return other.NewCredential(map[string]any{"type": "transaction"}), nil
			})
			req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
			require.NoError(t, err)
			resp, err := newTestTransport([]Method{&mockMethod{name: "tempo"}}, server, hook).RoundTrip(req)
			if tc.sent == 3 {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			} else {
				var outcome *PaymentOutcomeUnknownError
				require.ErrorAs(t, err, &outcome)
				assert.Equal(t, other.ID, outcome.Credential.Challenge.ID)
			}
			assert.Len(t, server.credentials, tc.sent+1)
		})
	}
}

// An error with a Receipt settled the payment, so it is returned; any other
// later answer is reported next to the unknown outcome.
func TestTransport_OutcomeUnknownReportsTheLaterAnswer(t *testing.T) {
	charge := challengeForURL(t, "http://api.example.com", "tempo", nil)
	send := func(t *testing.T, later answer) (*http.Response, error) {
		t.Helper()
		server := &scriptedServer{answers: []answer{
			{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}},
			{status: http.StatusPaymentRequired, problem: outcomeUnknownProblem},
			later,
		}}
		req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
		require.NoError(t, err)
		return newTestTransport([]Method{&mockMethod{name: "tempo", cred: newTestCredential("tempo")}}, server).RoundTrip(req)
	}

	resp, err := send(t, answer{status: http.StatusInternalServerError, receipt: true})
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	_, err = send(t, answer{status: http.StatusBadGateway})
	require.ErrorContains(t, err, "HTTP status 502")
	_, err = send(t, answer{status: http.StatusTemporaryRedirect})
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.ErrorContains(t, err, "HTTP status 307")

	_, err = send(t, answer{status: http.StatusPaymentRequired, problem: `{"type":"https://paymentauth.org/problems/invalid-challenge","detail":"already used"}`})
	require.ErrorContains(t, err, "already used")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
}

// A push Credential's payment is already on chain, so it is not sent again:
// its transaction hash is reported, as in mppx.
func TestTransport_OutcomeUnknownPushCredentialIsNotSentAgain(t *testing.T) {
	charge := challengeForURL(t, "http://api.example.com", "tempo", nil)
	server := &scriptedServer{answers: []answer{
		{status: http.StatusPaymentRequired, offers: []*mpp.Challenge{charge}},
		{status: http.StatusPaymentRequired, problem: outcomeUnknownProblem},
	}}
	cred := newTestCredential("tempo")
	cred.Payload = map[string]any{"type": "hash", "hash": "0xpushed"}
	req, err := http.NewRequest(http.MethodGet, "http://api.example.com", nil)
	require.NoError(t, err)

	_, err = newTestTransport([]Method{&mockMethod{name: "tempo", cred: cred}}, server).RoundTrip(req)
	var outcome *PaymentOutcomeUnknownError
	require.ErrorAs(t, err, &outcome)
	assert.Equal(t, "0xpushed", outcome.TransactionHash)
	assert.Len(t, server.credentials, 2)
}

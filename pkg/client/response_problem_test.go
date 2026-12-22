package client

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func problemResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusPaymentRequired,
		Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestResponseProblemKeepsStringCode(t *testing.T) {
	problem := responseProblem(problemResponse(`{"type":"https://paymentauth.org/problems/invalid-challenge","title":"Invalid Challenge","status":402,"detail":"used","code":"credential_replayed"}`))
	require.NotNil(t, problem)
	assert.Equal(t, mpp.ErrorTypeInvalidChallenge, problem.Type)
	assert.Equal(t, "used", problem.Detail)
	assert.Equal(t, "credential_replayed", problem.Code)
	assert.Equal(t, "credential_replayed", mpp.ErrorCode(problem))
}

func TestResponseProblemIgnoresNonStringCode(t *testing.T) {
	body := `{"type":"https://paymentauth.org/problems/payment-outcome-unknown","title":"t","status":402,"detail":"d","code":1007,"details":{"k":"v"}}`
	resp := problemResponse(body)
	problem := responseProblem(resp)
	require.NotNil(t, problem)
	assert.Equal(t, mpp.ErrorTypePaymentOutcomeUnknown, problem.Type)
	assert.Equal(t, http.StatusPaymentRequired, problem.Status)
	assert.Equal(t, "d", problem.Detail)
	assert.Equal(t, "v", problem.Details["k"])
	assert.Empty(t, problem.Code, "a code that is not a string is ignored")
	assert.Equal(t, "payment_outcome_unknown", mpp.ErrorCode(problem))

	restored, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(restored))
}

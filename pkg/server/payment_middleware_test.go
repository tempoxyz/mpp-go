package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestWritePaymentError_FormatsProblemResponses(t *testing.T) {
	t.Parallel()

	paymentErrorResponse := httptest.NewRecorder()
	WritePaymentResponse(paymentErrorResponse, mpp.ErrBadRequest("bad request"))
	if !assert.Equalf(t, http.StatusBadRequest, paymentErrorResponse.Code,
		"paymentErrorResponse.Code = %d, want %d", paymentErrorResponse.Code, http.StatusBadRequest) {
		return
	}

	if got := paymentErrorResponse.Header().Get("Content-Type"); got != "application/problem+json" {
		assert.Failf(t, "", "Content-Type = %q, want %q", got, "application/problem+json")
		return
	}

	genericErrorResponse := httptest.NewRecorder()
	WritePaymentResponse(genericErrorResponse, errors.New("dial https://rpc.example/secret-key: connection refused"))
	if !assert.Equalf(t, http.StatusInternalServerError, genericErrorResponse.Code,
		"genericErrorResponse.Code = %d, want %d", genericErrorResponse.Code, http.StatusInternalServerError) {
		return
	}
	assert.Contains(t, genericErrorResponse.Body.String(), string(mpp.ErrorTypeInternalPayment))
	assert.NotContains(t, genericErrorResponse.Body.String(), "secret-key")

}

func TestWriteChallenge_FormatsPaymentRequiredProblem(t *testing.T) {
	t.Parallel()

	challenge := mpptest.NewChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "100"})
	response := httptest.NewRecorder()
	WritePaymentResponse(response, nil, challenge)

	assert.Equal(t, http.StatusPaymentRequired, response.Code)
	assert.NotEmpty(t, response.Header().Get("WWW-Authenticate"))
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	// The unpaid 402 carries a payment-required problem, as mppx sends it.
	assert.Equal(t, "application/problem+json", response.Header().Get("Content-Type"))
	var problem map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &problem))
	assert.Equal(t, string(mpp.ErrorTypePaymentRequired), problem["type"])
	assert.Equal(t, float64(http.StatusPaymentRequired), problem["status"])
}

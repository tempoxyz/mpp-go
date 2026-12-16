package chargeserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
)

// failedStages pays a route whose RPC fails as configure sets it up and
// returns the stage each PaymentFailed call reported.
func failedStages(t *testing.T, configure func(*mockRPC)) []string {
	t.Helper()
	var stages []string
	s := newRecoverySetup(t, server.WithEvents(server.Events{
		PaymentFailed: func(_ context.Context, _ *mpp.Credential, err error) {
			stages = append(stages, mpp.PaymentStage(err))
		},
	}))
	credential := s.credential(t, http.MethodGet, "/paid", "", "")
	configure(s.rpc)
	s.rejected(t, http.MethodGet, "/paid", "", credential)
	return stages
}

func TestPaymentFailedReportsTheSimulationStage(t *testing.T) {
	stages := failedStages(t, func(rpc *mockRPC) {
		rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
			return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted", nil), nil
		}
	})
	assert.Equal(t, []string{"simulateTempoTransaction"}, stages)
}

func TestPaymentFailedReportsTheBroadcastStage(t *testing.T) {
	stages := failedStages(t, func(rpc *mockRPC) {
		rpc.onSend = func(string) (string, map[string]any, error) {
			return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "nonce too low"})
		}
	})
	assert.Equal(t, []string{"sendRawTransaction"}, stages)
}

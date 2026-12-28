package mcp_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpclient "github.com/tempoxyz/mpp-go/pkg/mcp/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// payment-outcome-unknown answering a Credential the middleware sent gets
// that same Credential again, as in mppx: nothing else is paid for the call,
// and when it ends without a settled payment the Credential is reported.
func TestMCPOutcomeUnknownSendsTheSameCredentialAgain(t *testing.T) {
	charge, fresh := roundChallenge(realm, "10000", "1"), roundChallenge(realm, "10000", "2")
	unknown := func(t *testing.T) error {
		return paymentError(t, mpp.MCPPaymentRequiredCode, 402, string(mpp.ErrorTypePaymentOutcomeUnknown))
	}
	for _, tc := range []struct {
		name    string
		later   func(t *testing.T) error // the answer after payment-outcome-unknown
		sent    int
		settles bool
	}{
		{name: "settles when sent again", later: func(*testing.T) error { return nil }, sent: 2, settles: true},
		{name: "the same Challenge offered later gets the same Credential", later: func(t *testing.T) error {
			return paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), charge)
		}, sent: 3, settles: true},
		{name: "the same Challenge offered after a fresh one gets the same Credential", later: func(t *testing.T) error {
			return paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), fresh, charge)
		}, sent: 3, settles: true},
		{name: "a fresh Challenge offered later is not paid", later: func(t *testing.T) error {
			return paymentRequiredError(t, string(mpp.ErrorTypeVerificationFailed), fresh)
		}, sent: 2},
		{name: "invalid-payload later is final", later: func(t *testing.T) error {
			return paymentError(t, mpp.MCPInvalidParamsCode, 402, string(mpp.ErrorTypeInvalidPayload), charge)
		}, sent: 2},
		{name: "another error later is final", later: func(*testing.T) error { return errors.New("backend down") }, sent: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &roundServer{}
			payer := &roundPayer{}
			srv := server.serve(func(n int, _ string) error {
				switch n {
				case 0:
					return paymentRequiredError(t, "", charge)
				case 1:
					return unknown(t)
				case 2:
					return tc.later(t)
				}
				return nil
			})
			session := connect(t, srv, mcpclient.Wrap(newClient(), roundConfig(payer)))

			result, err := callPremium(context.Background(), session, nil)
			if tc.settles {
				require.NoError(t, err)
				require.False(t, result.IsError)
			} else {
				require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
				var reconciliation *mcpclient.ReconciliationError
				require.ErrorAs(t, err, &reconciliation)
				assert.Equal(t, charge.ID, reconciliation.Credential.Challenge.ID)
			}
			assert.Equal(t, []string{charge.ID}, payer.paidIDs(), "one payment")
			calls := server.received()
			require.Len(t, calls, tc.sent+1)
			for _, call := range calls[1:] {
				assert.Equal(t, charge.ID, call.challengeID)
			}
		})
	}
}

// A Credential the caller attached is the caller's to reconcile, and a result
// that carries a Receipt settled its payment.
func TestMCPOutcomeUnknownIsFinalForCallerCredentialAndReceipt(t *testing.T) {
	charge := roundChallenge(realm, "10000", "1")

	t.Run("caller credential", func(t *testing.T) {
		server := &roundServer{}
		srv := server.serve(func(int, string) error {
			return paymentError(t, mpp.MCPPaymentRequiredCode, 402, string(mpp.ErrorTypePaymentOutcomeUnknown))
		})
		payer := &roundPayer{}
		session := connect(t, srv, mcpclient.Wrap(newClient(), roundConfig(payer)))
		credential := charge.NewCredential(map[string]any{"type": "transaction", "signature": "0x1"})
		_, err := callPremium(context.Background(), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})
		require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
		assert.Len(t, server.received(), 1)
		assert.Empty(t, payer.paidIDs())
	})

	t.Run("payment-required result without a Challenge", func(t *testing.T) {
		calls := 0
		srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls++
			switch calls {
			case 1:
				return nil, paymentRequiredError(t, "", charge)
			case 2:
				return nil, paymentError(t, mpp.MCPPaymentRequiredCode, 402, string(mpp.ErrorTypePaymentOutcomeUnknown))
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "rejected"}},
				Meta: mcp.Meta{mpp.MCPPaymentRequiredMetaKey: map[string]any{
					"httpStatus": 402,
					"challenges": []any{},
					"problem":    map[string]any{"type": string(mpp.ErrorTypeVerificationFailed)},
				}},
			}, nil
		})
		session := connect(t, srv, mcpclient.Wrap(newClient(), roundConfig(&roundPayer{})))
		_, err := callPremium(context.Background(), session, nil)
		var reconciliation *mcpclient.ReconciliationError
		require.ErrorAs(t, err, &reconciliation)
		assert.Equal(t, charge.ID, reconciliation.Credential.Challenge.ID)
		assert.Equal(t, 3, calls)
	})

	t.Run("receipt", func(t *testing.T) {
		calls := 0
		srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls++
			if calls == 1 {
				return nil, paymentRequiredError(t, "", charge)
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "paid"}},
				Meta: mcp.Meta{
					mpp.MCPReceiptMetaKey: map[string]any{"status": "success"},
					mpp.MCPPaymentRequiredMetaKey: map[string]any{
						"httpStatus": 402,
						"challenges": []any{},
						"problem":    map[string]any{"type": string(mpp.ErrorTypePaymentOutcomeUnknown)},
					},
				},
			}, nil
		})
		session := connect(t, srv, mcpclient.Wrap(newClient(), roundConfig(&roundPayer{})))
		result, err := callPremium(context.Background(), session, nil)
		require.NoError(t, err)
		require.False(t, result.IsError)
		assert.Equal(t, 2, calls)
	})
}

// A payment layer's refusal after payment-outcome-unknown ends the call, even
// when it carries an answer that offers the same Challenge again, and the
// Credential is reported.
func TestMCPOutcomeUnknownThenRefusalKeepsCredential(t *testing.T) {
	charge := roundChallenge(realm, "10000", "1")
	payer := &roundPayer{}
	answers := []error{
		paymentRequiredError(t, "", charge),
		paymentError(t, mpp.MCPPaymentRequiredCode, 402, string(mpp.ErrorTypePaymentOutcomeUnknown)),
		fmt.Errorf("%w: %w", mcpclient.ErrPaymentDeclined, paymentRequiredError(t, "", charge)),
	}
	calls := 0
	handler := mcpclient.Middleware(roundConfig(payer))(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		calls++
		if calls > len(answers) {
			return &mcp.CallToolResult{}, nil
		}
		return nil, answers[calls-1]
	})

	_, err := handler(context.Background(), "tools/call", &mcp.ClientRequest[mcp.Params]{Session: new(mcp.ClientSession), Params: &mcp.CallToolParams{Name: "premium"}})
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	var reconciliation *mcpclient.ReconciliationError
	require.ErrorAs(t, err, &reconciliation)
	assert.Equal(t, charge.ID, reconciliation.Credential.Challenge.ID)
	assert.Equal(t, 3, calls)
	assert.Equal(t, []string{charge.ID}, payer.paidIDs(), "one payment")
}

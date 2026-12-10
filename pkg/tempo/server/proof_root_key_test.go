package chargeserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// As mppx: a proof signed by the source account's own key counts only while
// the account has no TIP-1107 config commitment, since registering a config
// retires the root key.
func TestRootKeyProofNeedsNoConfigCommitment(t *testing.T) {
	rootSigner, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	// TIP-1107: getConfigCommitment(address) on the configurable account
	// precompile, written out rather than read from the code under test.
	wantTo := common.HexToAddress("0xAACC000000000000000000000000000000000000")
	wantData := "0x5bd93359" + strings.Repeat("0", 24) + strings.ToLower(strings.TrimPrefix(rootSigner.Address().Hex(), "0x"))

	for _, tc := range []struct {
		name   string
		answer func() (*temporpc.JSONRPCResponse, error)
		valid  bool
		// wantErr is the rejection when not valid.
		wantErr string
	}{
		{
			name:   "zero commitment",
			answer: commitmentResult("0x" + strings.Repeat("00", 32)),
			valid:  true,
		},
		{
			// A chain without the configurable account precompile.
			name:   "no data",
			answer: commitmentResult("0x"),
			valid:  true,
		},
		{
			name:    "nonzero commitment",
			answer:  commitmentResult("0x" + strings.Repeat("00", 31) + "01"),
			wantErr: "proof signature does not match source",
		},
		{
			name:    "malformed result",
			answer:  commitmentResult("0x1234"),
			wantErr: "failed to fetch config commitment",
		},
		{
			name: "rpc error",
			answer: func() (*temporpc.JSONRPCResponse, error) {
				return &temporpc.JSONRPCResponse{Error: &temporpc.JSONRPCError{Code: -32000, Message: "unavailable"}}, nil
			},
			wantErr: "failed to fetch config commitment",
		},
		{
			name: "transport error",
			answer: func() (*temporpc.JSONRPCResponse, error) {
				return nil, errors.New("connection refused")
			},
			wantErr: "failed to fetch config commitment",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
				Amount:    "0",
				Currency:  testCurrency,
				Recipient: testRecipient,
				Decimals:  6,
				ChainID:   42431,
			})
			require.NoError(t, err)
			rpc := newMockRPC(request)
			rpc.onCall = func(params ...interface{}) (*temporpc.JSONRPCResponse, error) {
				call := params[0].(map[string]any)
				assert.Equal(t, wantTo, common.HexToAddress(call["to"].(string)))
				assert.Equal(t, wantData, call["data"])
				return tc.answer()
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeProof).
				CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())

			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Len(t, rpc.callRequests, 1)
		})
	}
}

func commitmentResult(value string) func() (*temporpc.JSONRPCResponse, error) {
	return func() (*temporpc.JSONRPCResponse, error) {
		return &temporpc.JSONRPCResponse{Result: value}, nil
	}
}

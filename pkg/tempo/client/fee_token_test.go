package chargeclient

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

func TestFeeTokenPaysUnsponsoredFees(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		credentialType tempo.CredentialType
		feePayer       bool
		feeToken       string
		want           common.Address
	}{
		{name: "pull pays the fee in FeeToken", credentialType: tempo.CredentialTypeTransaction, feeToken: tempo.OUSDAddress, want: common.HexToAddress(tempo.OUSDAddress)},
		{name: "push pays the fee in FeeToken", credentialType: tempo.CredentialTypeHash, feeToken: tempo.OUSDAddress, want: common.HexToAddress(tempo.OUSDAddress)},
		{name: "without FeeToken the fee is paid in the currency", credentialType: tempo.CredentialTypeTransaction, want: common.HexToAddress(testCurrency)},
		{name: "a sponsored pull ignores FeeToken", credentialType: tempo.CredentialTypeTransaction, feePayer: true, feeToken: tempo.OUSDAddress},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"}
			method, err := New(Config{
				PaymentPolicy:  func(context.Context, tempo.ChargeRequest) error { return nil },
				ChainID:        42431,
				CredentialType: tt.credentialType,
				FeeToken:       tt.feeToken,
				PrivateKey:     testPrivateKey,
				RPC:            rpc,
			})
			require.NoError(t, err)
			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: tt.feePayer,
			})
			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)

			raw, _ := credential.Payload["signature"].(string)
			if tt.credentialType == tempo.CredentialTypeHash {
				require.Len(t, rpc.sentRawTxs, 1)
				raw = rpc.sentRawTxs[0]
			}
			tx, err := deserializeTestTx(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, tx.FeeToken)
		})
	}
}

// balanceRPC answers TIP-20 balanceOf eth_calls from balances (zero when
// absent) and records the tokens read. It answers the fee manager's
// userTokens call with preference (none when zero).
type balanceRPC struct {
	*mockRPC
	balances   map[string]int64
	preference common.Address
	reads      []common.Address
}

func (r *balanceRPC) SendRequest(ctx context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	if method == "eth_call" && len(params) > 0 {
		if call, ok := params[0].(map[string]any); ok {
			if data, _ := call["data"].(string); strings.HasPrefix(data, "0xed498fa8") {
				return &temporpc.JSONRPCResponse{Result: "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(r.preference.Hex()), "0x")}, nil
			}
			if data, _ := call["data"].(string); strings.HasPrefix(data, "0x70a08231") {
				token := common.HexToAddress(call["to"].(string))
				r.reads = append(r.reads, token)
				return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", r.balances[token.Hex()])}, nil
			}
		}
	}
	return r.mockRPC.SendRequest(ctx, method, params...)
}

func TestUnsponsoredFeeTokenCoversAmountPlusGas(t *testing.T) {
	t.Parallel()

	ousd := common.HexToAddress(tempo.OUSDAddress)
	pathUSD := common.HexToAddress(tempo.PathUSDAddress)
	key, err := temposigner.NewSigner("0x5de4111afa1a4b94908f83103eb1f1706367c2e68ca870fc3fb9a804cdab365a")
	require.NoError(t, err)
	root, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	for _, tt := range []struct {
		name       string
		balances   map[string]int64
		preference common.Address
		feeToken   string
		accessKey  bool
		want       common.Address
		reads      []common.Address
	}{
		{name: "pays gas in the payer's fee-token preference without balance reads", balances: map[string]int64{ousd.Hex(): 550_000}, preference: pathUSD, want: pathUSD},
		{name: "pays gas in the payment currency when it covers the amount and gas", balances: map[string]int64{ousd.Hex(): 550_000}, want: ousd, reads: []common.Address{ousd}},
		{name: "pays gas in the first supported fee token that covers it otherwise", balances: map[string]int64{ousd.Hex(): 500_000, pathUSD.Hex(): 50_000}, want: pathUSD, reads: []common.Address{ousd, pathUSD}},
		{name: "keeps the payment currency when no other token covers gas", balances: map[string]int64{ousd.Hex(): 500_000, pathUSD.Hex(): 49_999}, want: ousd, reads: []common.Address{ousd, pathUSD}},
		{name: "FeeToken wins without balance reads", balances: map[string]int64{ousd.Hex(): 500_000, pathUSD.Hex(): 50_000}, feeToken: tempo.OUSDAddress, want: ousd},
		{name: "an access key keeps the payment currency", balances: map[string]int64{ousd.Hex(): 500_000, pathUSD.Hex(): 50_000}, accessKey: true, want: ousd},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &balanceRPC{mockRPC: &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"}, balances: tt.balances, preference: tt.preference}
			config := Config{
				PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
				ChainID:       42431,
				FeeToken:      tt.feeToken,
				RPC:           rpc,
			}
			if tt.accessKey {
				config.AccessKey = &AccessKey{Signer: key, Account: root.Address()}
			} else {
				config.PrivateKey = testPrivateKey
			}
			method, err := New(config)
			require.NoError(t, err)
			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: tempo.OUSDAddress, Recipient: testRecipient, Decimals: 6, ChainID: 42431,
			})
			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			raw, _ := credential.Payload["signature"].(string)
			tx, err := deserializeTestTx(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, tx.FeeToken)
			assert.Equal(t, tt.reads, rpc.reads)
		})
	}
}

func TestNewRejectsInvalidFeeToken(t *testing.T) {
	t.Parallel()

	_, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, RPC: &mockRPC{chainID: 42431}, FeeToken: "OUSD"})
	require.ErrorContains(t, err, "invalid FeeToken")
}

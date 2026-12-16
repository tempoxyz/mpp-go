package feetoken

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

var (
	ousd    = common.HexToAddress(tempo.OUSDAddress)
	usdce   = common.HexToAddress(tempo.USDCEAddress)
	pathUSD = common.HexToAddress(tempo.PathUSDAddress)
	payer   = common.HexToAddress("0x0000000000000000000000000000000000000abc")
	// unread marks a token whose balanceOf read fails.
	unread = big.NewInt(-1)
)

// balancesRPC answers balanceOf eth_calls from balances (zero when absent,
// an error for unread or when failAll is set) and records the tokens read.
// It answers the fee manager's userTokens call with preference (none when
// zero), or an error when preferenceFails is set.
type balancesRPC struct {
	tempo.RPCClient
	balances        map[common.Address]*big.Int
	preference      common.Address
	preferenceFails bool
	failAll         bool
	reads           []common.Address
}

func (r *balancesRPC) SendRequest(_ context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	if method != "eth_call" {
		return nil, fmt.Errorf("unexpected %s", method)
	}
	call := params[0].(map[string]any)
	if strings.HasPrefix(call["data"].(string), "0x"+userTokensSelector) {
		if common.HexToAddress(call["to"].(string)) != FeeManagerAddress {
			return nil, errors.New("unexpected fee manager")
		}
		if r.preferenceFails || r.failAll {
			return nil, errors.New("preference unavailable")
		}
		return &temporpc.JSONRPCResponse{Result: "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(r.preference.Hex()), "0x")}, nil
	}
	if !strings.HasPrefix(call["data"].(string), "0x"+balanceOfSelector) {
		return nil, errors.New("unexpected call")
	}
	token := common.HexToAddress(call["to"].(string))
	r.reads = append(r.reads, token)
	balance := r.balances[token]
	if r.failAll || balance == unread {
		return nil, errors.New("balance unavailable")
	}
	if balance == nil {
		balance = new(big.Int)
	}
	return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", balance)}, nil
}

func TestDefaultTokens(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []common.Address{ousd, usdce, pathUSD}, DefaultTokens(tempotx.ChainIdMainnet))
	assert.Equal(t, []common.Address{ousd, pathUSD}, DefaultTokens(tempotx.ChainIdModerato))
	assert.Equal(t, []common.Address{ousd, pathUSD}, DefaultTokens(1337))
}

func TestFallback(t *testing.T) {
	t.Parallel()

	assert.Equal(t, pathUSD, Fallback([]common.Address{ousd, usdce, pathUSD}))
	assert.Equal(t, ousd, Fallback([]common.Address{ousd, usdce}))
	assert.Equal(t, usdce, Fallback([]common.Address{usdce, pathUSD}))
	assert.Equal(t, common.Address{}, Fallback(nil))
}

func TestResolve(t *testing.T) {
	t.Parallel()

	mainnet := DefaultTokens(tempotx.ChainIdMainnet)
	tests := []struct {
		name     string
		tokens   []common.Address
		balances map[common.Address]*big.Int
		failAll  bool
		want     common.Address
		reads    []common.Address
	}{
		{name: "skips a dust OUSD balance for a token that covers the gas budget", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(1), pathUSD: big.NewInt(1_000_000)}, want: pathUSD, reads: mainnet},
		{name: "picks OUSD first when it covers the gas budget", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(2_000), pathUSD: big.NewInt(1_000_000)}, want: ousd, reads: []common.Address{ousd}},
		{name: "falls back to the first funded token when none covers the gas budget", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(1), pathUSD: big.NewInt(5)}, want: ousd, reads: mainnet},
		{name: "falls back to pathUSD rather than OUSD when balances cannot be read", tokens: mainnet, failAll: true, want: pathUSD, reads: mainnet},
		{name: "prefers an unread pathUSD fallback over OUSD dust below the gas budget", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(1), pathUSD: unread}, want: pathUSD, reads: mainnet},
		{name: "prefers an unread OUSD over a short pathUSD fallback", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: unread, pathUSD: big.NewInt(1)}, want: ousd, reads: mainnet},
		{name: "prefers an unread token over a short OUSD when the pathUSD fallback reads zero", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(1), usdce: unread, pathUSD: big.NewInt(0)}, want: usdce, reads: mainnet},
		{name: "prefers an unread token over short OUSD and pathUSD balances", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: big.NewInt(1), usdce: unread, pathUSD: big.NewInt(1)}, want: usdce, reads: mainnet},
		{name: "falls back to an unread OUSD rather than a pathUSD read as zero", tokens: mainnet, balances: map[common.Address]*big.Int{ousd: unread, pathUSD: big.NewInt(0)}, want: ousd, reads: mainnet},
		{name: "falls back to the first unread token when the pathUSD fallback reads zero", tokens: mainnet, balances: map[common.Address]*big.Int{usdce: unread}, want: usdce, reads: mainnet},
		{name: "falls back to pathUSD rather than OUSD when no token is funded", tokens: mainnet, want: pathUSD, reads: mainnet},
		{name: "falls back to the first token when OUSD does not lead", tokens: []common.Address{usdce, pathUSD}, want: usdce, reads: []common.Address{usdce, pathUSD}},
		{name: "balance equal to the gas budget covers it", tokens: mainnet, balances: map[common.Address]*big.Int{usdce: big.NewInt(2_000)}, want: usdce, reads: []common.Address{ousd, usdce}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &balancesRPC{balances: tt.balances, failAll: tt.failAll}
			got := Resolve(context.Background(), rpc, payer, tt.tokens, func(common.Address) *big.Int { return big.NewInt(2_000) })
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.reads, rpc.reads)
		})
	}
}

func TestPayer(t *testing.T) {
	t.Parallel()

	amount := big.NewInt(1_000_000)
	plusBudget := new(big.Int).Add(amount, big.NewInt(DefaultBudget))
	tests := []struct {
		name            string
		chainID         int64
		currency        common.Address
		balances        map[common.Address]*big.Int
		preference      common.Address
		preferenceFails bool
		want            common.Address
	}{
		{name: "pays gas in the payer's fee-token preference", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: plusBudget}, preference: usdce, want: usdce},
		{name: "the preference wins for a currency that is not a default fee token", chainID: tempotx.ChainIdModerato, currency: usdce, preference: pathUSD, want: pathUSD},
		{name: "keeps the payment currency when the preference cannot be read", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: amount, pathUSD: big.NewInt(DefaultBudget)}, preferenceFails: true, want: ousd},
		{name: "pays gas in the payment currency when it covers the amount and gas", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: plusBudget}, want: ousd},
		{name: "pays gas in the first supported fee token that covers it otherwise", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: amount, usdce: big.NewInt(1), pathUSD: big.NewInt(DefaultBudget)}, want: pathUSD},
		{name: "keeps the payment currency when no other token covers gas", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: amount}, want: ousd},
		{name: "keeps the payment currency when its balance cannot be read", chainID: tempotx.ChainIdMainnet, currency: ousd, balances: map[common.Address]*big.Int{ousd: unread, pathUSD: big.NewInt(DefaultBudget)}, want: ousd},
		{name: "switches from a short USDC.e to OUSD first", chainID: tempotx.ChainIdMainnet, currency: usdce, balances: map[common.Address]*big.Int{usdce: amount, ousd: big.NewInt(DefaultBudget), pathUSD: big.NewInt(DefaultBudget)}, want: ousd},
		{name: "keeps a currency that is not a default fee token", chainID: tempotx.ChainIdModerato, currency: usdce, balances: map[common.Address]*big.Int{ousd: big.NewInt(DefaultBudget)}, want: usdce},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &balancesRPC{balances: tt.balances, preference: tt.preference, preferenceFails: tt.preferenceFails}
			assert.Equal(t, tt.want, Payer(context.Background(), rpc, payer, tt.chainID, tt.currency, amount))
		})
	}
}

func TestBalance(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		result string
		want   *big.Int
	}{
		{result: "0xnothex"},
		{result: "", want: new(big.Int)},
		{result: "0x" + "00000000000000000000000000000000000000000000000000000000000f4240", want: big.NewInt(1_000_000)},
	} {
		balance, ok := Balance(context.Background(), staticRPC(tt.result), pathUSD, usdce)
		if tt.want == nil {
			assert.False(t, ok, tt.result)
			continue
		}
		assert.True(t, ok, tt.result)
		assert.Zero(t, balance.Cmp(tt.want), tt.result)
	}
}

type staticRPC string

func (staticRPC) GetChainID(context.Context) (uint64, error)                  { return 0, nil }
func (staticRPC) GetTransactionCount(context.Context, string) (uint64, error) { return 0, nil }
func (staticRPC) SendRawTransaction(context.Context, string) (string, error)  { return "", nil }
func (r staticRPC) SendRequest(context.Context, string, ...interface{}) (*temporpc.JSONRPCResponse, error) {
	return &temporpc.JSONRPCResponse{Result: string(r)}, nil
}

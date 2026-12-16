// Package feetoken picks the TIP-20 token a Tempo transaction pays gas in,
// as mppx's tempo/internal/fee-token module does.
package feetoken

import (
	"context"
	"math/big"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// balanceOfSelector is the TIP-20 balanceOf(address) selector.
const balanceOfSelector = "70a08231"

// userTokensSelector is the fee manager's userTokens(address) selector.
const userTokensSelector = "ed498fa8"

// FeeManagerAddress is the Tempo fee manager precompile, which stores each
// account's fee-token preference.
var FeeManagerAddress = common.HexToAddress("0xfeec000000000000000000000000000000000000")

// DefaultBudget is the gas budget, in base units of a 6-decimal stablecoin,
// assumed for a transaction that is not prepared yet: the default fee payer
// policy's maxTotalFee (0.05 USD), as mppx's defaultFeeBudget.
const DefaultBudget = 50_000

// DefaultTokens returns the stablecoins supported for Tempo transaction fees,
// in priority order: OUSD, the chain's default currency (USDC.e on mainnet),
// then pathUSD, as mppx's defaultFeeTokens.
func DefaultTokens(chainID int64) []common.Address {
	tokens := make([]common.Address, 0, 3)
	for _, token := range []string{tempo.OUSDAddress, tempo.DefaultCurrencyForChain(chainID), tempo.PathUSDAddress} {
		address := common.HexToAddress(token)
		if !slices.Contains(tokens, address) {
			tokens = append(tokens, address)
		}
	}
	return tokens
}

// Fallback returns the fee token used when no candidate's balance can be
// confirmed: the first token, except that pathUSD (when listed) replaces a
// leading OUSD, so a fee payer holding only pathUSD keeps paying in it when
// balance reads fail. It returns the zero address for an empty list.
func Fallback(tokens []common.Address) common.Address {
	if len(tokens) == 0 {
		return common.Address{}
	}
	if tokens[0] == common.HexToAddress(tempo.OUSDAddress) {
		if pathUSD := common.HexToAddress(tempo.PathUSDAddress); slices.Contains(tokens, pathUSD) {
			return pathUSD
		}
	}
	return tokens[0]
}

// Resolve returns the first of tokens whose balance held by account covers
// minBalance(token), else the first with any balance, else Fallback(tokens),
// as mppx's resolveFeeToken. A balance known to be below its budget fails
// the transaction, so when another balance could not be read, an unread
// token beats it: the fallback when its own balance could not be read, else
// the first unread token. When nothing is funded and the fallback was read
// as zero, the first unread token beats it. It returns the zero address for
// an empty list.
func Resolve(ctx context.Context, rpc tempo.RPCClient, account common.Address, tokens []common.Address, minBalance func(common.Address) *big.Int) common.Address {
	var funded, unread *common.Address
	empty := map[common.Address]bool{}
	unreadSet := map[common.Address]bool{}
	for _, token := range tokens {
		balance, ok := Balance(ctx, rpc, token, account)
		if !ok {
			unreadSet[token] = true
			if unread == nil {
				unread = &token
			}
			continue
		}
		if balance.Sign() <= 0 {
			empty[token] = true
			continue
		}
		if balance.Cmp(minBalance(token)) >= 0 {
			return token
		}
		if funded == nil {
			funded = &token
		}
	}
	fallback := Fallback(tokens)
	if funded == nil {
		if empty[fallback] && unread != nil {
			return *unread
		}
		return fallback
	}
	if unread != nil {
		if unreadSet[fallback] {
			return fallback
		}
		return *unread
	}
	return *funded
}

// Payer returns the fee token for a payer paying its own fees in currency,
// the payment currency, as mppx's payerFeeToken: the token the chain would
// charge without one. That is the payer's fee-token preference when set,
// else currency. When currency is one of DefaultTokens and the payer's
// balance of it does not cover amount plus DefaultBudget, it is the first
// other default fee token whose balance covers DefaultBudget. A preference or
// balance that cannot be read keeps currency (mppx leaves the choice to the
// chain when the preference cannot be read).
func Payer(ctx context.Context, rpc tempo.RPCClient, account common.Address, chainID int64, currency common.Address, amount *big.Int) common.Address {
	preferred, ok := UserToken(ctx, rpc, account)
	if !ok {
		return currency
	}
	if preferred != (common.Address{}) {
		return preferred
	}
	tokens := DefaultTokens(chainID)
	if !slices.Contains(tokens, currency) || amount == nil {
		return currency
	}
	budget := big.NewInt(DefaultBudget)
	balance, ok := Balance(ctx, rpc, currency, account)
	if !ok || balance.Cmp(new(big.Int).Add(amount, budget)) >= 0 {
		return currency
	}
	for _, token := range tokens {
		if token == currency {
			continue
		}
		if balance, ok := Balance(ctx, rpc, token, account); ok && balance.Cmp(budget) >= 0 {
			return token
		}
	}
	return currency
}

// UserToken returns account's fee-token preference from the fee manager
// (the zero address when it has none), and false when the lookup fails.
func UserToken(ctx context.Context, rpc tempo.RPCClient, account common.Address) (common.Address, bool) {
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   FeeManagerAddress.Hex(),
		"data": "0x" + userTokensSelector + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(account.Hex()), "0x"),
	}, "latest")
	if err != nil || response == nil || response.CheckError() != nil {
		return common.Address{}, false
	}
	result, ok := response.Result.(string)
	if !ok {
		return common.Address{}, false
	}
	word, err := hexutil.Decode(result)
	if err != nil || len(word) != 32 {
		return common.Address{}, false
	}
	return common.BytesToAddress(word[12:]), true
}

// Balance returns account's TIP-20 balance of token, and false when the
// lookup fails.
func Balance(ctx context.Context, rpc tempo.RPCClient, token, account common.Address) (*big.Int, bool) {
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   token.Hex(),
		"data": "0x" + balanceOfSelector + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(account.Hex()), "0x"),
	}, "latest")
	if err != nil || response == nil || response.CheckError() != nil {
		return nil, false
	}
	result, ok := response.Result.(string)
	if !ok {
		return nil, false
	}
	trimmed := strings.TrimLeft(strings.TrimPrefix(strings.TrimPrefix(result, "0x"), "0X"), "0")
	if trimmed == "" {
		trimmed = "0"
	}
	balance, err := hexutil.DecodeBig("0x" + trimmed)
	if err != nil {
		return nil, false
	}
	return balance, true
}

package chargeserver

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"
)

func TestFeePayerPolicyKeyAuthorization(t *testing.T) {
	t.Parallel()

	tx := &tempotx.Tx{
		Gas:              100_000,
		MaxFeePerGas:     big.NewInt(1),
		KeyAuthorization: []interface{}{[]byte{1}, []byte{2}, []byte{3}},
	}

	require.NoError(t, validateFeePayerTransaction(tx, "", defaultFeePayerPolicy()), "allowed by default")

	// Resolve the policy the way the sponsored Verify paths do, so the flag
	// must survive IntentConfig normalization and per-currency lookup.
	intent, err := NewIntent(IntentConfig{
		Store:            tempo.NewMemoryStore(),
		AllowedFeeTokens: []string{tempotx.AlphaUSDAddress.Hex()},
		FeePayerPolicy:   &FeePayerPolicy{RejectKeyAuthorization: true},
	})
	require.NoError(t, err)
	rejecting, err := intent.feePayerPolicyFor(tempotx.AlphaUSDAddress.Hex())
	require.NoError(t, err)
	require.True(t, rejecting.RejectKeyAuthorization)
	require.ErrorContains(t, validateFeePayerTransaction(tx, "", rejecting), "keyAuthorization is not allowed")

	tx.KeyAuthorization = nil
	require.NoError(t, validateFeePayerTransaction(tx, "", rejecting), "transactions without a key authorization are unaffected")
}

func TestFeePayerPolicyKeyAuthorizationGas(t *testing.T) {
	t.Parallel()

	keyAuthorization := []interface{}{[]byte{1}, []byte{2}, []byte{3}}
	tx := &tempotx.Tx{
		Gas:              4_922_387,
		MaxFeePerGas:     big.NewInt(1),
		KeyAuthorization: keyAuthorization,
	}
	policy := defaultFeePayerPolicy()

	require.NoError(t, validateFeePayerTransaction(tx, "", policy), "inline key authorization allows more gas")
	require.Equal(t, uint64(4_922_387+sponsoredSimulationGasBuffer), sponsoredSimulationGas(tx, policy))

	tx.Gas = feePayerKeyAuthorizationMaxGas
	require.NoError(t, validateFeePayerTransaction(tx, "", policy))
	require.Equal(t, feePayerKeyAuthorizationMaxGas, sponsoredSimulationGas(tx, policy), "clamped to the key authorization cap")

	tx.Gas = feePayerKeyAuthorizationMaxGas + 1
	require.ErrorContains(t, validateFeePayerTransaction(tx, "", policy), "gas exceeds sponsor policy")

	tx.Gas = 4_922_387
	tx.KeyAuthorization = nil
	require.ErrorContains(t, validateFeePayerTransaction(tx, "", policy), "gas exceeds sponsor policy", "other transactions keep the default cap")
	require.Equal(t, uint64(4_922_387), sponsoredSimulationGas(tx, policy), "never below the declared gas")
}

func TestFeePayerPolicyKeyAuthorizationFeeBudget(t *testing.T) {
	t.Parallel()

	tx := func(gas uint64, maxFeePerGas int64) *tempotx.Tx {
		return &tempotx.Tx{
			Gas:              gas,
			MaxFeePerGas:     big.NewInt(maxFeePerGas),
			KeyAuthorization: []interface{}{[]byte{1}, []byte{2}, []byte{3}},
		}
	}
	policy := defaultFeePayerPolicy()

	require.Equal(t, uint64(15_000_000), feePayerKeyAuthorizationMaxGas)
	require.Equal(t, "375000000000000000", feePayerKeyAuthorizationMaxTotalFee.String(), "the same budget per unit of gas as the default")

	// Mainnet Tempo ID key install: 9,735,096 estimated, 9,742,696 signed by the client.
	require.NoError(t, validateFeePayerTransaction(tx(9_742_696, 1), "", policy))
	require.NoError(t, validateFeePayerTransaction(tx(9_742_696, 24_000_000_000), "", policy))
	require.Equal(t, uint64(9_742_696+sponsoredSimulationGasBuffer), sponsoredSimulationGas(tx(9_742_696, 24_000_000_000), policy))
	// 15M gas at 25 gwei is the scaled budget.
	require.NoError(t, validateFeePayerTransaction(tx(15_000_000, 25_000_000_000), "", policy))
	require.ErrorContains(t, validateFeePayerTransaction(tx(15_000_000, 25_000_000_001), "", policy), "total fee budget exceeds sponsor policy")
	require.ErrorContains(t, validateFeePayerTransaction(tx(15_000_001, 1), "", policy), "gas exceeds sponsor policy")

	// Without a keyAuthorization the default budget is unchanged.
	plain := tx(2_000_000, 25_000_000_001)
	plain.KeyAuthorization = nil
	require.ErrorContains(t, validateFeePayerTransaction(plain, "", policy), "total fee budget exceeds sponsor policy")

	// Resolve policies as the sponsored Verify paths do: another override
	// keeps the scaled default, and an explicit MaxTotalFee replaces it.
	resolve := func(config *FeePayerPolicy) FeePayerPolicy {
		intent, err := NewIntent(IntentConfig{
			Store:            tempo.NewMemoryStore(),
			AllowedFeeTokens: []string{tempotx.AlphaUSDAddress.Hex()},
			FeePayerPolicy:   config,
		})
		require.NoError(t, err)
		resolved, err := intent.feePayerPolicyFor(tempotx.AlphaUSDAddress.Hex())
		require.NoError(t, err)
		return resolved
	}
	scaled := resolve(&FeePayerPolicy{MaxFeePerGas: big.NewInt(50_000_000_000)})
	require.NoError(t, validateFeePayerTransaction(tx(9_742_696, 24_000_000_000), "", scaled))
	explicit := resolve(&FeePayerPolicy{MaxTotalFee: new(big.Int).Set(feePayerMaxTotalFee)})
	require.ErrorContains(t, validateFeePayerTransaction(tx(9_742_696, 24_000_000_000), "", explicit), "total fee budget exceeds sponsor policy")
	require.Equal(t, uint64(9_742_696), sponsoredSimulationGas(tx(9_742_696, 24_000_000_000), explicit), "never below the declared gas")
}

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

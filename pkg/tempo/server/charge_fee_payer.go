package chargeserver

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/feetoken"
)

// Sponsor policy caps for fee-payer transactions. Tempo fee tokens are TIP-20
// assets, so the fee budget uses the chain's shared 18-decimal fee accounting.
var feePayerMaxGas = uint64(2_000_000)

// feePayerKeyAuthorizationMaxGas is the sponsor gas cap for a transaction
// that carries an inline keyAuthorization, as in mppx: installing a scoped
// access key writes its limits and permissions on first use, at about 250,000
// gas per storage slot. A Tempo ID key (2 limits, 4 targets, 8 selectors, 1
// recipient) estimates at 9,735,096 gas on mainnet.
var feePayerKeyAuthorizationMaxGas = uint64(15_000_000)

// feePayerMaxGasFor returns the sponsor gas cap for tx:
// feePayerKeyAuthorizationMaxGas when it carries a keyAuthorization, else
// feePayerMaxGas.
func feePayerMaxGasFor(tx *tempotx.Tx) uint64 {
	if tx.KeyAuthorization != nil {
		return feePayerKeyAuthorizationMaxGas
	}
	return feePayerMaxGas
}

var feePayerMaxFeePerGas = big.NewInt(100_000_000_000)

var feePayerMaxPriorityFeePerGas = big.NewInt(100_000_000_000)

var feePayerMaxTotalFee = big.NewInt(50_000_000_000_000_000)

// feePayerKeyAuthorizationMaxTotalFee is the default total fee budget for a
// transaction that carries a keyAuthorization: feePayerMaxTotalFee scaled
// from feePayerMaxGas to feePayerKeyAuthorizationMaxGas, so its larger gas
// cap keeps the same budget per unit of gas, as in mppx.
var feePayerKeyAuthorizationMaxTotalFee = new(big.Int).Quo(
	new(big.Int).Mul(feePayerMaxTotalFee, new(big.Int).SetUint64(feePayerKeyAuthorizationMaxGas)),
	new(big.Int).SetUint64(feePayerMaxGas),
)

// feePayerMaxTotalFeeFor returns the total fee budget policy allows tx:
// feePayerKeyAuthorizationMaxTotalFee when tx carries a keyAuthorization and
// the policy keeps the default MaxTotalFee, else policy.MaxTotalFee. An
// explicit MaxTotalFee replaces both defaults.
func feePayerMaxTotalFeeFor(tx *tempotx.Tx, policy FeePayerPolicy) *big.Int {
	if tx.KeyAuthorization != nil && policy.defaultMaxTotalFee {
		return feePayerKeyAuthorizationMaxTotalFee
	}
	return policy.MaxTotalFee
}

var feeControllerAddress = common.HexToAddress("0xfeec000000000000000000000000000000000000")

// balanceOfSelector is the TIP-20 balanceOf(address) selector.
const balanceOfSelector = "70a08231"

const feePayerMaxValidityWindow = 15 * time.Minute
const feePayerMinValidityWindow = tempo.FeePayerMinRemainingValidity

func validateFeePayerDeadline(validBefore uint64, now time.Time) error {
	minimum := uint64(now.Add(feePayerMinValidityWindow).Unix()) //nolint:gosec // G115: a Unix time after 1970
	if now.Nanosecond() != 0 {
		minimum++
	}
	if validBefore < minimum {
		return mpp.ErrVerificationFailed("fee payer transaction needs at least 15 seconds of remaining validity")
	}
	return nil
}

// FeePayerPolicy configures sponsored transaction limits for one TIP-20 fee token.
type FeePayerPolicy struct {
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
	MaxTotalFee          *big.Int
	// RejectKeyAuthorization rejects sponsored transactions that install a new
	// access key (carry a keyAuthorization). The default allows them.
	RejectKeyAuthorization bool

	// defaultMaxTotalFee is set when MaxTotalFee is the default, which a
	// transaction carrying a keyAuthorization scales with its gas cap
	// (feePayerMaxTotalFeeFor).
	defaultMaxTotalFee bool
}

// resolveFeePayerPolicies returns the per-token sponsorship policies and the
// ordered fee tokens a local fee payer may pay gas in (nil for the per-chain
// defaults) from AllowedFeeTokens and FeePayerPolicy.
func resolveFeePayerPolicies(config IntentConfig) (map[string]FeePayerPolicy, []common.Address, error) {
	policy := resolveSponsorPolicy(config)
	if config.AllowedFeeTokens == nil {
		configured := defaultFeePayerPolicies()
		for token := range configured {
			configured[token] = policy
		}
		policies, err := normalizeFeePayerPolicies(configured)
		return policies, nil, err
	}
	configured := make(map[string]FeePayerPolicy, len(config.AllowedFeeTokens))
	feeTokens := make([]common.Address, 0, len(config.AllowedFeeTokens))
	for _, token := range config.AllowedFeeTokens {
		if !common.IsHexAddress(token) {
			return nil, nil, fmt.Errorf("tempo server: invalid allowed fee token %q", token)
		}
		address := common.HexToAddress(token)
		if slices.Contains(feeTokens, address) {
			continue
		}
		feeTokens = append(feeTokens, address)
		configured[address.Hex()] = policy
	}
	if len(feeTokens) == 0 {
		return nil, nil, fmt.Errorf("tempo server: AllowedFeeTokens must contain at least one fee token")
	}
	policies, err := normalizeFeePayerPolicies(configured)
	if err != nil {
		return nil, nil, err
	}
	return policies, feeTokens, nil
}

// resolveSponsorPolicy returns the sponsorship policy FeePayerPolicy sets
// over the defaults; every fee token shares it.
func resolveSponsorPolicy(config IntentConfig) FeePayerPolicy {
	policy := defaultFeePayerPolicy()
	if config.FeePayerPolicy != nil {
		if config.FeePayerPolicy.MaxFeePerGas != nil {
			policy.MaxFeePerGas = new(big.Int).Set(config.FeePayerPolicy.MaxFeePerGas)
		}
		if config.FeePayerPolicy.MaxPriorityFeePerGas != nil {
			policy.MaxPriorityFeePerGas = new(big.Int).Set(config.FeePayerPolicy.MaxPriorityFeePerGas)
		} else if config.FeePayerPolicy.MaxFeePerGas != nil && policy.MaxPriorityFeePerGas.Cmp(config.FeePayerPolicy.MaxFeePerGas) > 0 {
			// A priority fee can never exceed the max fee, so lower the
			// default to a MaxFeePerGas set below it.
			policy.MaxPriorityFeePerGas = new(big.Int).Set(config.FeePayerPolicy.MaxFeePerGas)
		}
		if config.FeePayerPolicy.MaxTotalFee != nil {
			policy.MaxTotalFee = new(big.Int).Set(config.FeePayerPolicy.MaxTotalFee)
			policy.defaultMaxTotalFee = false
		}
		policy.RejectKeyAuthorization = config.FeePayerPolicy.RejectKeyAuthorization
	}
	return policy
}

// usesHostedFeePayer reports whether a hosted fee payer, not a local signer,
// sponsors this verifier's charges.
func (i *Intent) usesHostedFeePayer() bool {
	return i.feePayerSigner == nil && i.hostedFeePayer != nil
}

// sponsorPolicyFor returns the sponsorship policy for a fee token. A hosted
// fee payer without an AllowedFeeTokens list may pick any fee token, which
// then gets the shared policy, as does a transaction it has not filled yet.
func (i *Intent) sponsorPolicyFor(feeToken common.Address) (FeePayerPolicy, error) {
	// Before the hosted fee payer fills the fee token, every allowed token
	// shares this policy; the filled token is checked after co-signing.
	if i.usesHostedFeePayer() && (i.feeTokens == nil || feeToken == (common.Address{})) {
		policy := i.sponsorPolicy
		return FeePayerPolicy{
			MaxFeePerGas:           new(big.Int).Set(policy.MaxFeePerGas),
			MaxPriorityFeePerGas:   new(big.Int).Set(policy.MaxPriorityFeePerGas),
			MaxTotalFee:            new(big.Int).Set(policy.MaxTotalFee),
			RejectKeyAuthorization: policy.RejectKeyAuthorization,
			defaultMaxTotalFee:     policy.defaultMaxTotalFee,
		}, nil
	}
	return i.feePayerPolicyFor(feeToken.Hex())
}

// sponsors reports whether the verifier has a fee payer, local or hosted.
func (i *Intent) sponsors() bool {
	return i != nil && (i.feePayerSigner != nil || i.hostedFeePayer != nil)
}

func normalizeFeePayerPolicies(configured map[string]FeePayerPolicy) (map[string]FeePayerPolicy, error) {
	policies := make(map[string]FeePayerPolicy, len(configured))
	for currency, policy := range configured {
		if !common.IsHexAddress(currency) {
			return nil, fmt.Errorf("tempo server: invalid fee payer policy currency %q", currency)
		}
		if policy.MaxFeePerGas == nil || policy.MaxFeePerGas.Sign() <= 0 {
			return nil, fmt.Errorf("tempo server: invalid max fee per gas for %s", currency)
		}
		if policy.MaxPriorityFeePerGas == nil || policy.MaxPriorityFeePerGas.Sign() <= 0 {
			return nil, fmt.Errorf("tempo server: invalid max priority fee per gas for %s", currency)
		}
		if policy.MaxPriorityFeePerGas.Cmp(policy.MaxFeePerGas) > 0 {
			return nil, fmt.Errorf("tempo server: max priority fee per gas exceeds max fee per gas for %s", currency)
		}
		if policy.MaxTotalFee == nil || policy.MaxTotalFee.Sign() <= 0 {
			return nil, fmt.Errorf("tempo server: invalid max total fee for %s", currency)
		}
		policies[common.HexToAddress(currency).Hex()] = FeePayerPolicy{
			MaxFeePerGas:           new(big.Int).Set(policy.MaxFeePerGas),
			MaxPriorityFeePerGas:   new(big.Int).Set(policy.MaxPriorityFeePerGas),
			MaxTotalFee:            new(big.Int).Set(policy.MaxTotalFee),
			RejectKeyAuthorization: policy.RejectKeyAuthorization,
			defaultMaxTotalFee:     policy.defaultMaxTotalFee,
		}
	}
	return policies, nil
}

func defaultFeePayerPolicies() map[string]FeePayerPolicy {
	policy := defaultFeePayerPolicy()
	return map[string]FeePayerPolicy{
		"0x20c0000000000000000000000000000000000000": policy,
		tempotx.AlphaUSDAddress.Hex():                policy,
		tempo.USDCEAddress:                           policy,
		tempo.OUSDAddress:                            policy,
	}
}

func defaultFeePayerPolicy() FeePayerPolicy {
	return FeePayerPolicy{
		MaxFeePerGas:         new(big.Int).Set(feePayerMaxFeePerGas),
		MaxPriorityFeePerGas: new(big.Int).Set(feePayerMaxPriorityFeePerGas),
		MaxTotalFee:          new(big.Int).Set(feePayerMaxTotalFee),
		defaultMaxTotalFee:   true,
	}
}

// allowedFeeTokens returns the ordered fee tokens a local fee payer may pay
// gas in: the configured AllowedFeeTokens, or mppx's defaults of OUSD, the
// chain's default currency (USDC.e on mainnet), then pathUSD, limited to
// tokens with a fee-payer policy.
func (i *Intent) allowedFeeTokens(ctx context.Context, rpc tempo.RPCClient, request tempo.ChargeRequest) ([]common.Address, error) {
	if i.feeTokens != nil {
		return i.feeTokens, nil
	}
	chainID, err := chargeChainID(ctx, rpc, request)
	if err != nil {
		return nil, err
	}
	candidates := feetoken.DefaultTokens(chainID)
	allowed := make([]common.Address, 0, len(candidates))
	for _, token := range candidates {
		if _, ok := i.feePayerPolicy[token.Hex()]; ok {
			allowed = append(allowed, token)
		}
	}
	if len(allowed) == 0 {
		return nil, mpp.ErrInvalidPayload("fee payer transaction fee token is not supported")
	}
	return allowed, nil
}

// attodollarsPerFeeTokenUnit converts a gas cost in attodollars (gas times
// maxFeePerGas) to the 6-decimal units of a USD TIP-20 fee token.
var attodollarsPerFeeTokenUnit = big.NewInt(1_000_000_000_000)

// feePayerGasBudget returns the most tx can charge its fee payer for gas in
// a fee token with sponsor policy, in fee token units: the sponsored
// preflight's gas (sponsoredSimulationGas, which covers the broadcast too)
// times maxFeePerGas, rounded up. It is at least 1.
func feePayerGasBudget(tx *tempotx.Tx, policy FeePayerPolicy) *big.Int {
	budget := big.NewInt(1)
	if tx == nil || tx.MaxFeePerGas == nil || tx.MaxFeePerGas.Sign() <= 0 {
		return budget
	}
	gas := new(big.Int).SetUint64(sponsoredSimulationGas(tx, policy))
	cost := new(big.Int).Mul(gas, tx.MaxFeePerGas)
	cost.Add(cost, new(big.Int).Sub(attodollarsPerFeeTokenUnit, big.NewInt(1)))
	cost.Quo(cost, attodollarsPerFeeTokenUnit)
	if cost.Cmp(budget) > 0 {
		return cost
	}
	return budget
}

// resolveFeeToken picks the local fee payer's fee token: the configured
// FeeToken, else the first allowed token whose balance covers its gas budget
// (gasBudget(token)), else the first allowed token the fee payer holds any
// balance of, else the first allowed token (pathUSD in place of a leading
// OUSD), as mppx's resolveFeeToken. When another balance could not be read,
// that fallback beats a held token that does not cover its budget. The
// result must be allowed.
func (i *Intent) resolveFeeToken(ctx context.Context, rpc tempo.RPCClient, allowed []common.Address, gasBudget func(common.Address) *big.Int) (common.Address, error) {
	if i.feeToken != (common.Address{}) {
		if !slices.Contains(allowed, i.feeToken) {
			return common.Address{}, mpp.ErrInvalidPayload("fee payer transaction fee token is not supported")
		}
		return i.feeToken, nil
	}
	return feetoken.Resolve(ctx, rpc, i.feePayerSigner.Address(), allowed, gasBudget), nil
}

// coSignWithFeeToken co-signs a copy of the sender-signed transaction with
// the local fee payer, paying gas in feeToken, and returns it with its
// canonical broadcast encoding and hash.
func (i *Intent) coSignWithFeeToken(senderSigned tempotx.Tx, feeToken common.Address) (*tempotx.Tx, string, string, error) {
	tx := &senderSigned
	tx.FeeToken = feeToken
	tx.AwaitingFeePayer = false
	tx.FeePayerSignature = nil
	if err := tempotx.AddFeePayerSignature(tx, i.feePayerSigner); err != nil {
		return nil, "", "", err
	}
	serialized, err := tempotx.Serialize(tx, nil)
	if err != nil {
		return nil, "", "", err
	}
	serialized, err = canonicalBroadcastTransaction(serialized)
	if err != nil {
		return nil, "", "", err
	}
	hash, err := tempotx.ComputeHash(serialized)
	if err != nil {
		return nil, "", "", err
	}
	return tx, serialized, hash.Hex(), nil
}

func (i *Intent) feePayerPolicyFor(currency string) (FeePayerPolicy, error) {
	policy, ok := i.feePayerPolicy[common.HexToAddress(currency).Hex()]
	if !ok {
		return FeePayerPolicy{}, mpp.ErrInvalidPayload("fee payer transaction fee token is not supported")
	}
	return FeePayerPolicy{
		MaxFeePerGas:           new(big.Int).Set(policy.MaxFeePerGas),
		MaxPriorityFeePerGas:   new(big.Int).Set(policy.MaxPriorityFeePerGas),
		MaxTotalFee:            new(big.Int).Set(policy.MaxTotalFee),
		RejectKeyAuthorization: policy.RejectKeyAuthorization,
		defaultMaxTotalFee:     policy.defaultMaxTotalFee,
	}, nil
}

func validateFeePayerTransaction(tx *tempotx.Tx, challengeExpires string, policy FeePayerPolicy) error {
	if tx.KeyAuthorization != nil && policy.RejectKeyAuthorization {
		return mpp.ErrInvalidPayload("fee payer transaction keyAuthorization is not allowed")
	}
	if tx.Gas == 0 {
		return mpp.ErrInvalidPayload("fee payer transaction must declare gas")
	}
	if tx.Gas > feePayerMaxGasFor(tx) {
		return mpp.ErrInvalidPayload("fee payer transaction gas exceeds sponsor policy")
	}
	if tx.MaxFeePerGas == nil || tx.MaxFeePerGas.Sign() <= 0 {
		return mpp.ErrInvalidPayload("fee payer transaction must declare max fee per gas")
	}
	if tx.MaxFeePerGas.Cmp(policy.MaxFeePerGas) > 0 {
		return mpp.ErrInvalidPayload("fee payer transaction max fee per gas exceeds sponsor policy")
	}
	if tx.MaxPriorityFeePerGas != nil {
		if tx.MaxPriorityFeePerGas.Cmp(tx.MaxFeePerGas) > 0 {
			return mpp.ErrInvalidPayload("fee payer transaction max priority fee exceeds max fee")
		}
		if tx.MaxPriorityFeePerGas.Cmp(policy.MaxPriorityFeePerGas) > 0 {
			return mpp.ErrInvalidPayload("fee payer transaction max priority fee exceeds sponsor policy")
		}
	}
	maxTotalFee := new(big.Int).Mul(new(big.Int).SetUint64(tx.Gas), tx.MaxFeePerGas)
	if maxTotalFee.Cmp(feePayerMaxTotalFeeFor(tx, policy)) > 0 {
		return mpp.ErrInvalidPayload("fee payer transaction total fee budget exceeds sponsor policy")
	}
	if tx.ValidBefore != 0 {
		maxValidBefore := time.Now().Add(feePayerMaxValidityWindow).Unix()
		if challengeExpires != "" {
			if expiry, err := parseExpires(challengeExpires); err == nil {
				challengeMax := expiry.Add(time.Minute).Unix()
				if challengeMax < maxValidBefore {
					maxValidBefore = challengeMax
				}
			}
		}
		if tx.ValidBefore > uint64(maxValidBefore) { //nolint:gosec // G115: a Unix time after 1970
			return mpp.ErrInvalidPayload("fee payer transaction validity window exceeds sponsor policy")
		}
	}
	return nil
}

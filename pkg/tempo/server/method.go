// Package chargeserver verifies Tempo charge Credentials and builds Tempo
// charge Challenges for MPP HTTP servers.
package chargeserver

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	mppserver "github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"
)

// methodConfig holds the request defaults New gives a Method; see Config for
// each field.
type methodConfig struct {
	Intent         *Intent
	Currencies     []string
	Recipient      string
	Decimals       int
	ChainID        int64
	FeePayer       bool
	SupportedModes []tempo.ChargeMode
	Zones          *tempo.Zones
}

// Method adapts Tempo charge configuration to the generic server interfaces.
type Method struct {
	intent     mppserver.Intent
	currencies []string
	recipient  string
	decimals   int
	chainID    int64
	// feePayer advertises sponsorship on every route (Config.FeePayer).
	feePayer bool
	// sponsors is set when the intent has a fee payer, local or hosted: then
	// every route is sponsored unless ChargeParams.DisableFeePayer, as in
	// mppx.
	sponsors bool
	// relay is set when a relay verifies credentials and sponsors them.
	relay          bool
	supportedModes []tempo.ChargeMode
	// zones lists the Zones every challenge accepts withdrawals from, unless
	// ChargeParams.Zones overrides it.
	zones                *tempo.Zones
	supportsUnknownChain bool
}

var _ mppserver.Method = (*Method)(nil)
var _ mppserver.ChargeRequestBuilder = (*Method)(nil)
var _ mppserver.ChargeOffersBuilder = (*Method)(nil)

func newMethod(config methodConfig) *Method {
	decimals := config.Decimals
	if decimals == 0 {
		decimals = tempo.DefaultDecimals
	}
	intent := config.Intent
	if intent == nil {
		panic("tempo server: Intent must be configured with a replay Store")
	}
	chainID := config.ChainID
	if chainID == 0 {
		chainID = tempo.InferChainIDFromRPCURL(intent.rpcURL)
		if intent.rpc == nil && intent.rpcURL == "" {
			chainID = tempotx.ChainIdMainnet
		}
	}
	currencies, err := resolveCurrencies(config.Currencies, chainID)
	if err != nil {
		panic(err.Error())
	}
	return &Method{
		intent:               intent,
		currencies:           currencies,
		recipient:            config.Recipient,
		decimals:             decimals,
		chainID:              chainID,
		feePayer:             config.FeePayer,
		sponsors:             intent.sponsors(),
		supportedModes:       append([]tempo.ChargeMode(nil), config.SupportedModes...),
		zones:                config.Zones,
		supportsUnknownChain: intent.rpc != nil || intent.rpcURL != "",
	}
}

// Name returns the method token used in Challenges and Credentials.
func (m *Method) Name() string {
	return tempo.MethodName
}

// Intents exposes the Tempo intents handled by this method.
func (m *Method) Intents() map[string]mppserver.Intent {
	return map[string]mppserver.Intent{tempo.IntentCharge: m.intent}
}

// BuildChargeRequests returns one normalized Tempo charge request per accepted
// currency, in presentation order. A per-request ChargeParams.Currency
// overrides the configured currencies and yields a single request.
func (m *Method) BuildChargeRequests(params mppserver.ChargeParams) ([]map[string]any, error) {
	if params.Currency != "" || len(m.currencies) == 0 {
		request, err := m.BuildChargeRequest(params)
		if err != nil {
			return nil, err
		}
		return []map[string]any{request}, nil
	}
	requests := make([]map[string]any, 0, len(m.currencies))
	for _, currency := range m.currencies {
		offer := params
		offer.Currency = currency
		request, err := m.BuildChargeRequest(offer)
		if err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, nil
}

// BuildChargeRequest normalizes server charge parameters into Tempo request
// data for a single currency: ChargeParams.Currency when set, otherwise the
// first accepted currency.
func (m *Method) BuildChargeRequest(params mppserver.ChargeParams) (map[string]any, error) {
	currency := params.Currency
	if currency == "" && len(m.currencies) > 0 {
		currency = m.currencies[0]
	}
	if currency == "" {
		return nil, fmt.Errorf("tempo server: currency must be configured on the method or the request")
	}
	recipient := params.Recipient
	if recipient == "" {
		recipient = m.recipient
	}
	if recipient == "" {
		return nil, fmt.Errorf("tempo server: recipient must be configured on the method or the request")
	}
	chainID := int64(params.ChainID)
	if chainID == 0 {
		chainID = m.chainID
	}
	if chainID != 0 && !tempo.IsKnownChainID(chainID) && !m.supportsUnknownChain {
		return nil, fmt.Errorf("tempo server: unknown chain id %d; configure Intent.RPC or Intent.RPCURL explicitly", chainID)
	}
	if params.FeePayerURL != "" { //nolint:staticcheck // Reject the deprecated field rather than ignore it.
		return nil, fmt.Errorf("tempo server: ChargeParams.FeePayerURL is no longer supported; configure the fee payer on the server with Config.FeePayerURL or Config.HostedFeePayer")
	}
	feePayer, err := m.resolveFeePayer(params)
	if err != nil {
		return nil, err
	}
	modes := resolvedModes(params.SupportedModes, m.supportedModes)
	if params.Memo != "" {
		modes, err = modesWithoutPush(modes)
		if err != nil {
			return nil, err
		}
	}
	// Only a pull (transaction) credential is sponsored, and servers refuse
	// hash credentials for a sponsored charge (req-tempo-charge-031), so a
	// push-only route never advertises sponsorship: its clients broadcast and
	// pay fees themselves.
	if feePayer && isPushOnly(modes) {
		feePayer = false
	}
	zones := params.Zones
	if zones == nil {
		zones = m.zones
	}
	// A sponsored route that takes both never advertises push either: a
	// client that pushed would broadcast before the server refuses its hash
	// credential. Push stays when Zones are accepted, since a zone credential
	// is a push payment and uses no fee payer.
	if feePayer && (zones == nil || (!zones.Any && len(zones.IDs) == 0)) {
		modes, err = modesWithoutPush(modes)
		if err != nil {
			return nil, err
		}
	}
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         params.Amount,
		Currency:       currency,
		Recipient:      recipient,
		Decimals:       m.decimals,
		Description:    params.Description,
		ExternalID:     params.ExternalID,
		ChainID:        chainID,
		FeePayer:       feePayer,
		Memo:           params.Memo,
		Splits:         append([]tempo.SplitParams(nil), params.Splits...),
		SupportedModes: modes,
		Zones:          zones,
	})
	if err != nil {
		return nil, err
	}
	// The floor applies only when issuing a challenge that needs a sponsored
	// transaction, as in mppx: zero-amount charges are paid with a proof,
	// push-only charges are broadcast by the client, and a request carrying a
	// credential is verified against its echoed expiry instead.
	if feePayer && request.Amount != "0" && request.Allows(tempo.CredentialTypeTransaction) && !carriesPaymentCredential(params) {
		if err := validateSponsoredChallengeExpiry(params.Expires, time.Now()); err != nil {
			return nil, err
		}
	}
	return request.Map(), nil
}

// resolveFeePayer reports whether a route's challenge advertises
// sponsorship, as mppx's charge request() resolves feePayer: a route is
// sponsored whenever the method has a fee payer, unless it sets
// DisableFeePayer, and never without one. With a relay, which sponsors
// itself, Config.FeePayer or ChargeParams.FeePayer requests it.
func (m *Method) resolveFeePayer(params mppserver.ChargeParams) (bool, error) {
	if params.DisableFeePayer {
		return false, nil
	}
	if m.sponsors {
		return true, nil
	}
	if params.FeePayer || m.feePayer {
		if !m.relay {
			return false, fmt.Errorf("tempo server: a sponsored charge requires a fee payer; configure FeePayerSigner, FeePayerPrivateKey, FeePayerURL or HostedFeePayer")
		}
		return true, nil
	}
	return false, nil
}

func carriesPaymentCredential(params mppserver.ChargeParams) bool {
	return mpp.FindPaymentAuthorization(params.Authorization) != "" ||
		mpp.FindPaymentAuthorization(params.PaymentAuthorization) != ""
}

// validateSponsoredChallengeExpiry rejects a sponsored charge whose challenge
// would expire less than tempo.FeePayerMinRemainingValidity after issuance.
// Clients refuse such challenges and the server would reject their sponsored
// transactions for too little remaining validity, so issuing one is a
// configuration error. An empty expires uses the 5 minute default.
func validateSponsoredChallengeExpiry(expires string, now time.Time) error {
	if expires == "" {
		return nil
	}
	expiry, err := parseExpires(expires)
	if err != nil {
		return fmt.Errorf("tempo server: invalid Expires %q: %w", expires, err)
	}
	if expiry.Sub(now) < tempo.FeePayerMinRemainingValidity {
		return fmt.Errorf("tempo server: sponsored charge challenges must expire at least %s after issuance, got Expires %q", tempo.FeePayerMinRemainingValidity, expires)
	}
	return nil
}

// modesWithoutPush removes push mode from a route that sets
// ChargeParams.Memo. A configured memo is shared by every payer on the
// route, so it cannot tie an unsigned hash credential to one Challenge;
// such a route accepts only pull (transaction) credentials. Empty modes,
// which allow both, become pull only, and a push-only route is a
// configuration error.
func modesWithoutPush(modes []tempo.ChargeMode) ([]tempo.ChargeMode, error) {
	if len(modes) == 0 {
		return []tempo.ChargeMode{tempo.ChargeModePull}, nil
	}
	pull := make([]tempo.ChargeMode, 0, len(modes))
	for _, mode := range modes {
		if mode != tempo.ChargeModePush {
			pull = append(pull, mode)
		}
	}
	if len(pull) == 0 {
		return nil, fmt.Errorf("tempo server: ChargeParams.Memo cannot be combined with push-only SupportedModes; push (hash) credentials need the Challenge's attribution memo, so allow pull mode or leave Memo empty")
	}
	return pull, nil
}

// isPushOnly reports whether modes allow push (hash) credentials and not
// pull (transaction) credentials. Empty modes allow both.
func isPushOnly(modes []tempo.ChargeMode) bool {
	return len(modes) > 0 && !slices.Contains(modes, tempo.ChargeModePull)
}

func resolvedModes(requestModes, defaultModes []tempo.ChargeMode) []tempo.ChargeMode {
	if len(requestModes) > 0 {
		return append([]tempo.ChargeMode(nil), requestModes...)
	}
	return append([]tempo.ChargeMode(nil), defaultModes...)
}

// resolveCurrencies returns the ordered accepted currencies for a method. An
// explicit Currencies list is validated and deduplicated case-insensitively;
// otherwise chain defaults apply.
func resolveCurrencies(currencies []string, chainID int64) ([]string, error) {
	if currencies == nil {
		return tempo.DefaultCurrenciesForChain(chainID), nil
	}
	seen := make(map[string]struct{}, len(currencies))
	resolved := make([]string, 0, len(currencies))
	for _, candidate := range currencies {
		if !isHexAddress(candidate) {
			return nil, fmt.Errorf("tempo server: invalid currency address %q", candidate)
		}
		key := strings.ToLower(candidate)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		resolved = append(resolved, candidate)
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("tempo server: Currencies must contain at least one currency")
	}
	return resolved, nil
}

func isHexAddress(value string) bool {
	return (strings.HasPrefix(value, "0x") || strings.HasPrefix(value, "0X")) && common.IsHexAddress(value)
}

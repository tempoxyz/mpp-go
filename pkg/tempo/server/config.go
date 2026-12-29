package chargeserver

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
)

// Config combines the method defaults and intent verification settings used by
// New, the Tempo server constructor.
type Config struct {
	// Intent verifies Tempo charge credentials for this method. When nil, New
	// builds one from the verification fields below. It cannot be combined
	// with Relay.
	Intent *Intent
	// Currencies lists the accepted token contract addresses in presentation
	// order. The server issues one charge Challenge per currency, and a
	// Credential for any of them verifies. An explicit list replaces the chain
	// defaults from tempo.DefaultCurrenciesForChain; it must contain at least
	// one valid 0x-prefixed address, and case-insensitive duplicates are
	// dropped.
	Currencies []string
	// Recipient is the default payee address for issued challenges. Without
	// it, every route must set ChargeParams.Recipient, or its requests fail
	// with a 500 internal payment error; New logs a warning when it is empty.
	Recipient string
	// Decimals controls how human-readable amounts are normalized.
	Decimals int
	// ChainID binds issued challenges to a specific Tempo chain when set, such
	// as tempo.ChainIDMainnet or tempo.ChainIDModerato.
	ChainID int64
	// FeePayer requests sponsorship on every route. A method with a fee payer
	// (Sponsorship.Payer, or the deprecated FeePayerSigner, FeePayerPrivateKey,
	// FeePayerURL or HostedFeePayer) sponsors every route anyway, unless a route sets
	// ChargeParams.DisableFeePayer, as in mppx; New rejects FeePayer without
	// a fee payer, except with a Relay, which sponsors charges itself.
	FeePayer bool
	// Sponsorship configures the fee payer, allowed fee tokens and sponsorship
	// limits as one typed value; see Sponsorship. It replaces FeePayerSigner,
	// FeePayerPrivateKey, FeePayerURL, HostedFeePayer, AllowedFeeTokens,
	// FeePayerPolicy and FeeToken; setting any of those with it is an error.
	// With Intent, configure Sponsorship on its IntentConfig instead.
	Sponsorship *Sponsorship
	// FeePayerURL sponsors charges through a hosted fee-payer service at this
	// JSON-RPC URL (shorthand for HostedFeePayer{URL: FeePayerURL}). The
	// server asks it to co-sign with eth_fillTransaction, then simulates and
	// broadcasts the transaction itself; challenges no longer carry it.
	//
	// Deprecated: use Sponsorship with a URLFeePayer.
	FeePayerURL string
	// HostedFeePayer sponsors charges through a hosted fee-payer service with
	// request headers; see HostedFeePayer.
	//
	// Deprecated: use Sponsorship with a *HostedFeePayer as its Payer.
	HostedFeePayer *HostedFeePayer
	// SupportedModes limits the credential submission modes advertised to clients.
	SupportedModes []tempo.ChargeMode
	// Zones lists the Zones whose withdrawals pay this method's charges, as
	// mppx's zones option: tempo.Zones{IDs: []uint32{3, 7}} accepts those
	// Zones, tempo.Zones{Any: true} any Zone on the challenge's chain. A
	// client then pays from its Zone balance with a zone credential, which the
	// server verifies against the Zone portal's settlement on Tempo.
	// ChargeParams.Zones overrides it per route. Nil accepts no Zone.
	Zones *tempo.Zones
	// RPC overrides the Tempo JSON-RPC client used for verification.
	RPC tempo.RPCClient
	// RPCURL is used to build an RPC client when RPC is nil.
	RPCURL string
	// FeePayerSigner co-signs sponsored transactions locally when provided.
	//
	// Deprecated: use Sponsorship with a SignerFeePayer.
	FeePayerSigner *temposigner.Signer
	// FeePayerPrivateKey constructs FeePayerSigner when FeePayerSigner is nil.
	//
	// Deprecated: use Sponsorship with a LocalKeyFeePayer.
	FeePayerPrivateKey string
	// AllowedFeeTokens lists the fee tokens this verifier will sponsor; see
	// IntentConfig.AllowedFeeTokens.
	//
	// Deprecated: use Sponsorship.AllowedFeeTokens.
	AllowedFeeTokens []string
	// FeePayerPolicy sets the sponsorship limits for every allowed fee token;
	// see IntentConfig.FeePayerPolicy.
	//
	// Deprecated: use Sponsorship.Policy.
	FeePayerPolicy *FeePayerPolicy
	// FeeToken fixes the fee token a local fee payer pays gas in; see IntentConfig.FeeToken.
	//
	// Deprecated: use the FeeToken of a LocalKeyFeePayer or SignerFeePayer.
	FeeToken string
	// Store is required to verify payments. Use a persistent store shared by all
	// replicas, implementing tempo.AtomicStore, with no eviction of replay
	// keys; see IntentConfig.Store. An explicit tempo.NewMemoryStore() is only
	// suitable for single-process development.
	Store tempo.Store
	// ExpireReplayKeys lets replay keys expire after their challenge; see
	// IntentConfig.ExpireReplayKeys for when that is safe.
	ExpireReplayKeys bool
	// CredentialGrace keeps accepting hash and zone credentials for a while
	// after their challenge expires, for payments that settled before it; see
	// IntentConfig.CredentialGrace. It is zero by default.
	CredentialGrace time.Duration
	// PrepareBroadcast receives a transaction credential's exact final bytes
	// before broadcast; see IntentConfig.PrepareBroadcast. It can't be
	// combined with Relay.
	PrepareBroadcast func(ctx context.Context, serializedTransaction string) error
	// SimulateBeforeBroadcast set to false skips the pre-broadcast
	// simulations of payer-funded transactions; see
	// IntentConfig.SimulateBeforeBroadcast. It can't be combined with Relay.
	SimulateBeforeBroadcast *bool
	// Relay delegates credential validation and finalization to Tempo API or
	// a compatible MPP relay. It cannot be combined with Intent.
	Relay *RelayConfig
}

// legacySponsorship returns the deprecated flat fee-payer fields.
func (c Config) legacySponsorship() legacySponsorship {
	return legacySponsorship{
		signer:           c.FeePayerSigner,
		privateKey:       c.FeePayerPrivateKey,
		url:              c.FeePayerURL,
		hosted:           c.HostedFeePayer,
		allowedFeeTokens: c.AllowedFeeTokens,
		policy:           c.FeePayerPolicy,
		feeToken:         c.FeeToken,
	}
}

// Validate checks the whole configuration without building anything: the
// combinations of Intent, Relay and the broadcast options, Currencies, the
// replay Store, and the fee sponsorship (Sponsorship, or the deprecated flat
// fields mapped onto one, never both). New runs it first and returns its
// error, so call it only to check a configuration early. It reports the first
// problem it finds.
func (c Config) Validate() error {
	if c.Intent != nil && c.Relay != nil {
		return fmt.Errorf("tempo server: Config.Intent cannot be combined with Relay; the relay verifies credentials")
	}
	// A relay verifies credentials itself, without the check that a late
	// hash or zone credential settled before its challenge expired.
	if c.Relay != nil && c.CredentialGrace != 0 {
		return fmt.Errorf("tempo server: CredentialGrace is not supported with Relay")
	}
	// A relay broadcasts credentials itself, so the local broadcast that
	// runs these never does.
	if c.Relay != nil && (c.PrepareBroadcast != nil || (c.SimulateBeforeBroadcast != nil && !*c.SimulateBeforeBroadcast)) {
		return fmt.Errorf("tempo server: PrepareBroadcast and SimulateBeforeBroadcast false are not supported with Relay")
	}
	if _, err := resolveCurrencies(c.Currencies, c.ChainID); err != nil {
		return err
	}
	if c.Intent != nil {
		if c.Sponsorship != nil || c.FeePayerURL != "" || c.HostedFeePayer != nil {
			return fmt.Errorf("tempo server: configure Sponsorship, FeePayerURL or HostedFeePayer on the IntentConfig of Config.Intent")
		}
		if c.PrepareBroadcast != nil || c.SimulateBeforeBroadcast != nil {
			return fmt.Errorf("tempo server: configure PrepareBroadcast and SimulateBeforeBroadcast on the IntentConfig of Config.Intent")
		}
		return nil
	}
	if c.Relay == nil && !hasReplayStore(c.Store) {
		return fmt.Errorf("tempo server: a shared persistent replay Store is required; use MemoryStore only for single-process development")
	}
	if _, err := resolveSponsorship(c.legacySponsorship(), c.Sponsorship); err != nil {
		return err
	}
	// A relay sponsors charges itself, so FeePayer alone requests it there.
	if c.FeePayer && c.Relay == nil && !c.sponsorshipHasPayer() {
		return fmt.Errorf("tempo server: FeePayer requires a fee payer; configure Sponsorship.Payer, FeePayerSigner, FeePayerPrivateKey, FeePayerURL or HostedFeePayer")
	}
	return nil
}

// sponsorshipHasPayer reports whether Config names a fee payer, typed or
// through the deprecated fields. It assumes the sponsorship is valid.
func (c Config) sponsorshipHasPayer() bool {
	if c.Sponsorship != nil {
		return c.Sponsorship.Payer != nil
	}
	return c.FeePayerSigner != nil || c.FeePayerPrivateKey != "" || c.FeePayerURL != "" || c.HostedFeePayer != nil
}

// New constructs a Tempo charge method from one config struct. It returns an
// error when Validate rejects the configuration: a missing replay Store
// (without Relay), an invalid currency or fee-payer configuration, Intent
// combined with Relay, or local broadcast options (PrepareBroadcast,
// SimulateBeforeBroadcast) combined with Relay or Intent. Without Recipient
// it logs a warning, since only routes that set ChargeParams.Recipient can
// then be paid.
//
// Without Currencies, the method accepts
// tempo.DefaultCurrenciesForChain for the configured chain, or for the chain
// inferred from RPCURL when ChainID is zero. With no custom RPC, it defaults
// to mainnet.
func New(config Config) (*Method, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	methodConfig := methodConfig{
		Intent:         config.Intent,
		Currencies:     config.Currencies,
		Recipient:      config.Recipient,
		Decimals:       config.Decimals,
		ChainID:        config.ChainID,
		FeePayer:       config.FeePayer,
		SupportedModes: append([]tempo.ChargeMode(nil), config.SupportedModes...),
		Zones:          config.Zones,
	}
	if methodConfig.Intent == nil {
		buildIntent := NewIntent
		if config.Relay != nil {
			buildIntent = newIntent
		}
		intent, err := buildIntent(IntentConfig{
			RPC:                config.RPC,
			RPCURL:             config.RPCURL,
			Sponsorship:        config.Sponsorship,
			FeePayerSigner:     config.FeePayerSigner,
			FeePayerPrivateKey: config.FeePayerPrivateKey,
			AllowedFeeTokens:   config.AllowedFeeTokens,
			FeePayerPolicy:     config.FeePayerPolicy,
			FeeToken:           config.FeeToken,
			FeePayerURL:        config.FeePayerURL,
			HostedFeePayer:     config.HostedFeePayer,
			Store:              config.Store,
			ExpireReplayKeys:   config.ExpireReplayKeys,
			CredentialGrace:    config.CredentialGrace,

			PrepareBroadcast:        config.PrepareBroadcast,
			SimulateBeforeBroadcast: config.SimulateBeforeBroadcast,
		})
		if err != nil {
			return nil, err
		}
		methodConfig.Intent = intent
	}
	if config.Relay != nil {
		relay, err := newRelayClient(config.Relay)
		if err != nil {
			return nil, err
		}
		method := newMethod(methodConfig)
		intent, err := relay.intent(method.intent.Name())
		if err != nil {
			return nil, err
		}
		method.intent = intent
		method.supportsUnknownChain = true
		method.relay = true
		warnMissingRecipient(config.Recipient)
		return method, nil
	}
	if config.FeePayer && !methodConfig.Intent.sponsors() {
		return nil, fmt.Errorf("tempo server: FeePayer requires a fee payer; configure Sponsorship.Payer, FeePayerSigner, FeePayerPrivateKey, FeePayerURL or HostedFeePayer")
	}
	if !hasReplayStore(methodConfig.Intent.store) {
		return nil, fmt.Errorf("tempo server: a replay Store is required")
	}
	warnMissingRecipient(config.Recipient)
	return newMethod(methodConfig), nil
}

// warnMissingRecipient logs a warning through slog's default logger when the
// method has no default recipient. A route may still set
// ChargeParams.Recipient, so New allows it, but a route that does not fails
// every request with a 500 that hides the cause from the client.
func warnMissingRecipient(recipient string) {
	if recipient == "" {
		slog.Warn("mpp: tempo server: Config.Recipient is empty; routes without ChargeParams.Recipient fail with a 500 internal payment error")
	}
}

package chargeserver

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

const sponsorURL = "https://sponsor.example.test"

// Every variant is a FeePayer; the interface is sealed.
var (
	_ FeePayer = LocalKeyFeePayer{}
	_ FeePayer = SignerFeePayer{}
	_ FeePayer = URLFeePayer{}
	_ FeePayer = (*HostedFeePayer)(nil)
)

func mustSigner(t *testing.T) *temposigner.Signer {
	t.Helper()
	signer, err := temposigner.NewSigner(feePayerKey)
	require.NoError(t, err)
	return signer
}

func TestSponsorshipValidate(t *testing.T) {
	t.Parallel()
	signer := mustSigner(t)
	for _, tt := range []struct {
		name    string
		s       *Sponsorship
		wantErr string
	}{
		{name: "nil sponsorship", s: nil},
		{name: "no payer", s: &Sponsorship{}},
		{name: "local key", s: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey}}},
		{name: "local key with fee token", s: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: usdceAddress}}},
		{name: "signer", s: &Sponsorship{Payer: SignerFeePayer{Signer: signer}}},
		{name: "signer with fee token", s: &Sponsorship{Payer: SignerFeePayer{Signer: signer, FeeToken: pathUSDAddress}}},
		{name: "url", s: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}},
		{name: "hosted", s: &Sponsorship{Payer: &HostedFeePayer{URL: sponsorURL, Headers: map[string]string{"X-Key": "k"}}}},

		{name: "local key without key", s: &Sponsorship{Payer: LocalKeyFeePayer{}}, wantErr: "LocalKeyFeePayer requires a PrivateKey"},
		{name: "local key invalid key", s: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: "not-a-key"}}, wantErr: "invalid"},
		{name: "signer nil", s: &Sponsorship{Payer: SignerFeePayer{}}, wantErr: "SignerFeePayer requires a Signer"},
		{name: "url empty", s: &Sponsorship{Payer: URLFeePayer{}}, wantErr: "HostedFeePayer requires a URL"},
		{name: "url bad scheme", s: &Sponsorship{Payer: URLFeePayer{URL: "ftp://sponsor.example"}}, wantErr: "invalid hosted fee payer URL"},
		{name: "hosted no host", s: &Sponsorship{Payer: &HostedFeePayer{URL: "https://"}}, wantErr: "invalid hosted fee payer URL"},
		{name: "hosted nil pointer", s: &Sponsorship{Payer: (*HostedFeePayer)(nil)}, wantErr: "nil HostedFeePayer"},

		{name: "fee token invalid", s: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: "0x12"}}, wantErr: "invalid fee token"},
		{name: "fee token in allowlist", s: &Sponsorship{
			Payer:            LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: usdceAddress},
			AllowedFeeTokens: []string{pathUSDAddress, usdceAddress},
		}},
		{name: "fee token not in allowlist", s: &Sponsorship{
			Payer:            SignerFeePayer{Signer: signer, FeeToken: usdceAddress},
			AllowedFeeTokens: []string{pathUSDAddress},
		}, wantErr: "is not in AllowedFeeTokens"},
		{name: "allowlist without payer", s: &Sponsorship{AllowedFeeTokens: []string{pathUSDAddress}}},
		{name: "allowlist empty", s: &Sponsorship{AllowedFeeTokens: []string{}}, wantErr: "at least one fee token"},
		{name: "allowlist invalid address", s: &Sponsorship{AllowedFeeTokens: []string{"0x1234"}}, wantErr: "invalid allowed fee token"},
		{name: "policy invalid", s: &Sponsorship{Policy: &FeePayerPolicy{MaxTotalFee: big.NewInt(0)}}, wantErr: "invalid max total fee"},
		{name: "policy valid with hosted", s: &Sponsorship{
			Payer:  URLFeePayer{URL: sponsorURL},
			Policy: &FeePayerPolicy{MaxFeePerGas: big.NewInt(1_000_000_000)},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.s.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSponsorshipResolveShapesTheIntent(t *testing.T) {
	t.Parallel()
	signer := mustSigner(t)
	hosted := &HostedFeePayer{URL: sponsorURL, Headers: map[string]string{"X-Key": "k"}}

	local, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{
		Payer:            LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: usdceAddress},
		AllowedFeeTokens: []string{usdceAddress},
	}})
	require.NoError(t, err)
	require.Equal(t, signer.Address(), local.feePayerSigner.Address())
	require.Equal(t, common.HexToAddress(usdceAddress), local.feeToken)
	require.Equal(t, []common.Address{common.HexToAddress(usdceAddress)}, local.feeTokens)
	require.Nil(t, local.hostedFeePayer)
	require.True(t, local.sponsors())

	viaSigner, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{Payer: SignerFeePayer{Signer: signer}}})
	require.NoError(t, err)
	require.Same(t, signer, viaSigner.feePayerSigner)
	require.True(t, viaSigner.sponsors())

	remote, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{Payer: hosted}})
	require.NoError(t, err)
	require.Nil(t, remote.feePayerSigner)
	require.Equal(t, hosted.URL, remote.hostedFeePayer.URL)
	require.True(t, remote.usesHostedFeePayer())
	// The intent holds a copy: later edits to the caller's value do not leak in.
	hosted.Headers["X-Key"] = "changed"
	require.Equal(t, "k", remote.hostedFeePayer.Headers["X-Key"])

	byURL, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}})
	require.NoError(t, err)
	require.Equal(t, sponsorURL, byURL.hostedFeePayer.URL)

	none, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{}})
	require.NoError(t, err)
	require.False(t, none.sponsors())
}

func TestDeprecatedFieldsMapOntoSponsorship(t *testing.T) {
	t.Parallel()
	signer := mustSigner(t)
	policy := &FeePayerPolicy{MaxFeePerGas: big.NewInt(2_000_000_000)}
	allowed := []string{pathUSDAddress, usdceAddress}

	for _, tt := range []struct {
		name   string
		legacy IntentConfig
		typed  *Sponsorship
	}{
		{"private key", IntentConfig{FeePayerPrivateKey: feePayerKey}, &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey}}},
		{"signer", IntentConfig{FeePayerSigner: signer}, &Sponsorship{Payer: SignerFeePayer{Signer: signer}}},
		{"signer and key", IntentConfig{FeePayerSigner: signer, FeePayerPrivateKey: feePayerKey}, &Sponsorship{Payer: SignerFeePayer{Signer: signer}}},
		{"key with fee token, allowlist and policy",
			IntentConfig{FeePayerPrivateKey: feePayerKey, FeeToken: usdceAddress, AllowedFeeTokens: allowed, FeePayerPolicy: policy},
			&Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: usdceAddress}, AllowedFeeTokens: allowed, Policy: policy}},
		{"url", IntentConfig{FeePayerURL: sponsorURL}, &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}},
		{"hosted", IntentConfig{HostedFeePayer: &HostedFeePayer{URL: sponsorURL}}, &Sponsorship{Payer: &HostedFeePayer{URL: sponsorURL}}},
		{"allowlist and policy only", IntentConfig{AllowedFeeTokens: allowed, FeePayerPolicy: policy}, &Sponsorship{AllowedFeeTokens: allowed, Policy: policy}},
		{"nothing", IntentConfig{}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			legacyConfig := tt.legacy
			legacyConfig.Store = tempo.NewMemoryStore()
			old, err := NewIntent(legacyConfig)
			require.NoError(t, err)
			typedIntent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), Sponsorship: tt.typed})
			require.NoError(t, err)

			require.Equal(t, old.sponsors(), typedIntent.sponsors())
			require.Equal(t, old.usesHostedFeePayer(), typedIntent.usesHostedFeePayer())
			require.Equal(t, old.feeToken, typedIntent.feeToken)
			require.Equal(t, old.feeTokens, typedIntent.feeTokens)
			require.Equal(t, old.feePayerPolicy, typedIntent.feePayerPolicy)
			require.Equal(t, old.sponsorPolicy, typedIntent.sponsorPolicy)
			require.Equal(t, old.hostedFeePayer, typedIntent.hostedFeePayer)
			if old.feePayerSigner != nil {
				require.Equal(t, old.feePayerSigner.Address(), typedIntent.feePayerSigner.Address())
			} else {
				require.Nil(t, typedIntent.feePayerSigner)
			}
		})
	}
}

// legacyCombos lists combinations of the deprecated flat fields.
var legacyCombos = []struct {
	name    string
	set     func(t *testing.T, c *Config)
	wantErr string
}{
	{"signer", func(t *testing.T, c *Config) { c.FeePayerSigner = mustSigner(t) }, ""},
	{"private key", func(t *testing.T, c *Config) { c.FeePayerPrivateKey = feePayerKey }, ""},
	{"url", func(t *testing.T, c *Config) { c.FeePayerURL = sponsorURL }, ""},
	{"hosted", func(t *testing.T, c *Config) { c.HostedFeePayer = &HostedFeePayer{URL: sponsorURL} }, ""},
	{"signer and private key", func(t *testing.T, c *Config) {
		c.FeePayerSigner = mustSigner(t)
		c.FeePayerPrivateKey = feePayerKey
	}, ""},
	{"url and hosted", func(t *testing.T, c *Config) {
		c.FeePayerURL = sponsorURL
		c.HostedFeePayer = &HostedFeePayer{URL: sponsorURL}
	}, "either FeePayerURL or HostedFeePayer, not both"},
	{"signer and url", func(t *testing.T, c *Config) {
		c.FeePayerSigner = mustSigner(t)
		c.FeePayerURL = sponsorURL
	}, "local fee payer (FeePayerSigner or FeePayerPrivateKey) or a hosted fee payer"},
	{"private key and hosted", func(t *testing.T, c *Config) {
		c.FeePayerPrivateKey = feePayerKey
		c.HostedFeePayer = &HostedFeePayer{URL: sponsorURL}
	}, "local fee payer (FeePayerSigner or FeePayerPrivateKey) or a hosted fee payer"},
	{"fee token without payer", func(t *testing.T, c *Config) { c.FeeToken = usdceAddress }, "FeeToken requires a local fee payer"},
	{"invalid fee token without payer", func(t *testing.T, c *Config) { c.FeeToken = "0x12" }, "invalid fee token"},
	{"fee token with url", func(t *testing.T, c *Config) {
		c.FeeToken = usdceAddress
		c.FeePayerURL = sponsorURL
	}, "FeeToken requires a local fee payer"},
	{"fee token with hosted", func(t *testing.T, c *Config) {
		c.FeeToken = usdceAddress
		c.HostedFeePayer = &HostedFeePayer{URL: sponsorURL}
	}, "FeeToken requires a local fee payer"},
	{"fee token with private key", func(t *testing.T, c *Config) {
		c.FeeToken = usdceAddress
		c.FeePayerPrivateKey = feePayerKey
	}, ""},
	{"fee token outside allowlist", func(t *testing.T, c *Config) {
		c.FeeToken = usdceAddress
		c.FeePayerPrivateKey = feePayerKey
		c.AllowedFeeTokens = []string{pathUSDAddress}
	}, "is not in AllowedFeeTokens"},
	{"allowlist and policy without payer", func(t *testing.T, c *Config) {
		c.AllowedFeeTokens = []string{pathUSDAddress}
		c.FeePayerPolicy = &FeePayerPolicy{MaxFeePerGas: big.NewInt(1)}
	}, ""},
}

// typedFields sets each field Sponsorship replaces, one at a time.
var typedFields = []struct {
	name string
	set  func(t *testing.T, c *Config)
}{
	{"FeePayerSigner", func(t *testing.T, c *Config) { c.FeePayerSigner = mustSigner(t) }},
	{"FeePayerPrivateKey", func(t *testing.T, c *Config) { c.FeePayerPrivateKey = feePayerKey }},
	{"FeePayerURL", func(t *testing.T, c *Config) { c.FeePayerURL = sponsorURL }},
	{"HostedFeePayer", func(t *testing.T, c *Config) { c.HostedFeePayer = &HostedFeePayer{URL: sponsorURL} }},
	{"AllowedFeeTokens", func(t *testing.T, c *Config) { c.AllowedFeeTokens = []string{pathUSDAddress} }},
	{"FeePayerPolicy", func(t *testing.T, c *Config) { c.FeePayerPolicy = &FeePayerPolicy{} }},
	{"FeeToken", func(t *testing.T, c *Config) { c.FeeToken = usdceAddress }},
}

func TestConfigValidateDeprecatedFieldCombinations(t *testing.T) {
	t.Parallel()
	for _, tt := range legacyCombos {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := Config{Store: tempo.NewMemoryStore()}
			tt.set(t, &config)
			err := config.Validate()
			_, newErr := New(config)
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.NoError(t, newErr)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorContains(t, newErr, tt.wantErr)
		})
	}
}

func TestConfigRejectsSponsorshipWithAnyDeprecatedField(t *testing.T) {
	t.Parallel()
	for _, field := range typedFields {
		t.Run(field.name, func(t *testing.T) {
			t.Parallel()
			config := Config{Store: tempo.NewMemoryStore(), Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}}
			field.set(t, &config)
			require.ErrorContains(t, config.Validate(), "Sponsorship or the deprecated")
			_, err := New(config)
			require.ErrorContains(t, err, "Sponsorship or the deprecated")

			var carrier Config
			field.set(t, &carrier)
			_, err = NewIntent(IntentConfig{
				Store:              tempo.NewMemoryStore(),
				Sponsorship:        &Sponsorship{},
				FeePayerSigner:     carrier.FeePayerSigner,
				FeePayerPrivateKey: carrier.FeePayerPrivateKey,
				FeePayerURL:        carrier.FeePayerURL,
				HostedFeePayer:     carrier.HostedFeePayer,
				AllowedFeeTokens:   carrier.AllowedFeeTokens,
				FeePayerPolicy:     carrier.FeePayerPolicy,
				FeeToken:           carrier.FeeToken,
			})
			require.ErrorContains(t, err, "Sponsorship or the deprecated")
		})
	}
}

func TestConfigValidateSponsorship(t *testing.T) {
	t.Parallel()
	signer := mustSigner(t)
	for _, tt := range []struct {
		name    string
		config  Config
		wantErr string
	}{
		{"local key", Config{Sponsorship: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey}}}, ""},
		{"signer", Config{Sponsorship: &Sponsorship{Payer: SignerFeePayer{Signer: signer}}}, ""},
		{"url", Config{Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}}, ""},
		{"hosted", Config{Sponsorship: &Sponsorship{Payer: &HostedFeePayer{URL: sponsorURL}}}, ""},
		{"no payer", Config{Sponsorship: &Sponsorship{}}, ""},
		{"invalid payer", Config{Sponsorship: &Sponsorship{Payer: URLFeePayer{}}}, "HostedFeePayer requires a URL"},
		{"fee token outside allowlist", Config{Sponsorship: &Sponsorship{
			Payer:            LocalKeyFeePayer{PrivateKey: feePayerKey, FeeToken: usdceAddress},
			AllowedFeeTokens: []string{pathUSDAddress},
		}}, "is not in AllowedFeeTokens"},

		// FeePayer: true needs a payer, typed or deprecated.
		{"FeePayer with local key", Config{FeePayer: true, Sponsorship: &Sponsorship{Payer: LocalKeyFeePayer{PrivateKey: feePayerKey}}}, ""},
		{"FeePayer with url", Config{FeePayer: true, Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}}, ""},
		{"FeePayer with hosted", Config{FeePayer: true, Sponsorship: &Sponsorship{Payer: &HostedFeePayer{URL: sponsorURL}}}, ""},
		{"FeePayer with signer", Config{FeePayer: true, Sponsorship: &Sponsorship{Payer: SignerFeePayer{Signer: signer}}}, ""},
		{"FeePayer with empty sponsorship", Config{FeePayer: true, Sponsorship: &Sponsorship{}}, "FeePayer requires a fee payer"},
		{"FeePayer with only an allowlist", Config{FeePayer: true, Sponsorship: &Sponsorship{AllowedFeeTokens: []string{pathUSDAddress}}}, "FeePayer requires a fee payer"},
		{"FeePayer with nothing", Config{FeePayer: true}, "FeePayer requires a fee payer"},
		{"FeePayer with deprecated key", Config{FeePayer: true, FeePayerPrivateKey: feePayerKey}, ""},
		{"FeePayer with deprecated url", Config{FeePayer: true, FeePayerURL: sponsorURL}, ""},

		// Intent carries its own sponsorship.
		{"intent with sponsorship", Config{Intent: testStoredIntent(), Sponsorship: &Sponsorship{}}, "on the IntentConfig of Config.Intent"},
		{"intent with url", Config{Intent: testStoredIntent(), FeePayerURL: sponsorURL}, "on the IntentConfig of Config.Intent"},
		{"intent with hosted", Config{Intent: testStoredIntent(), HostedFeePayer: &HostedFeePayer{URL: sponsorURL}}, "on the IntentConfig of Config.Intent"},
		{"intent alone", Config{Intent: testStoredIntent()}, ""},

		// A relay sponsors charges itself and needs no replay Store.
		{"relay with FeePayer", Config{Relay: &RelayConfig{APIKey: "k"}, FeePayer: true}, ""},
		{"relay with sponsorship", Config{Relay: &RelayConfig{APIKey: "k"}, FeePayer: true, Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}}, ""},
		{"relay with intent", Config{Relay: &RelayConfig{APIKey: "k"}, Intent: testStoredIntent()}, "cannot be combined with Relay"},

		// Other rules Validate owns.
		{"bad currency", Config{Currencies: []string{"not-an-address"}}, "invalid currency address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := tt.config
			if config.Relay == nil {
				config.Store = tempo.NewMemoryStore()
			}
			err := config.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	// Without a Relay or Intent, a replay Store is required.
	err := Config{Sponsorship: &Sponsorship{Payer: URLFeePayer{URL: sponsorURL}}}.Validate()
	require.ErrorContains(t, err, "replay Store is required")
}

func TestNewBuildsSponsoringMethodFromSponsorship(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		payer FeePayer
	}{
		{"local key", LocalKeyFeePayer{PrivateKey: feePayerKey}},
		{"signer", SignerFeePayer{Signer: mustSigner(t)}},
		{"url", URLFeePayer{URL: sponsorURL}},
		{"hosted", &HostedFeePayer{URL: sponsorURL}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			method, err := New(Config{Store: tempo.NewMemoryStore(), Recipient: testRecipient, FeePayer: true, Sponsorship: &Sponsorship{Payer: tt.payer}})
			require.NoError(t, err)
			require.True(t, method.intent.(*Intent).sponsors())
		})
	}
}

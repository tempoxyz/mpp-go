package chargeserver

import (
	"fmt"
	"maps"
	"net/url"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
)

// FeePayer is who sponsors charge transactions: it co-signs them so the payer
// pays no gas. Set one as Sponsorship.Payer. The implementations are
// LocalKeyFeePayer, SignerFeePayer, URLFeePayer and *HostedFeePayer; the
// interface is sealed, so a configuration names exactly one of them and a
// local signer cannot be combined with a hosted service.
type FeePayer interface {
	// resolve validates the fee payer and returns what the verifier uses.
	resolve() (resolvedFeePayer, error)
}

// resolvedFeePayer is a validated FeePayer: exactly one of signer and hosted
// is set, and feeToken is only ever set with a signer.
type resolvedFeePayer struct {
	signer   *temposigner.Signer
	hosted   *HostedFeePayer
	feeToken string
}

// LocalKeyFeePayer sponsors charges by co-signing locally with a private key.
type LocalKeyFeePayer struct {
	// PrivateKey is the hex-encoded fee payer private key.
	PrivateKey string
	// FeeToken fixes the fee token the fee payer pays gas in; see
	// IntentConfig.FeeToken. It must be one of Sponsorship.AllowedFeeTokens
	// when that list is set.
	FeeToken string
}

func (f LocalKeyFeePayer) resolve() (resolvedFeePayer, error) {
	if f.PrivateKey == "" {
		return resolvedFeePayer{}, fmt.Errorf("tempo server: LocalKeyFeePayer requires a PrivateKey")
	}
	signer, err := temposigner.NewSigner(f.PrivateKey)
	if err != nil {
		return resolvedFeePayer{}, err
	}
	return resolvedFeePayer{signer: signer, feeToken: f.FeeToken}, nil
}

// SignerFeePayer sponsors charges by co-signing locally with a signer.
type SignerFeePayer struct {
	// Signer co-signs sponsored transactions.
	Signer *temposigner.Signer
	// FeeToken fixes the fee token the fee payer pays gas in; see
	// LocalKeyFeePayer.FeeToken.
	FeeToken string
}

func (f SignerFeePayer) resolve() (resolvedFeePayer, error) {
	if f.Signer == nil {
		return resolvedFeePayer{}, fmt.Errorf("tempo server: SignerFeePayer requires a Signer")
	}
	return resolvedFeePayer{signer: f.Signer, feeToken: f.FeeToken}, nil
}

// URLFeePayer sponsors charges through a hosted fee-payer service at a
// JSON-RPC URL; it is shorthand for &HostedFeePayer{URL: URL}, as mppx's
// feePayer: '<url>'.
type URLFeePayer struct {
	URL string
}

func (f URLFeePayer) resolve() (resolvedFeePayer, error) {
	return (&HostedFeePayer{URL: f.URL}).resolve()
}

// resolve implements FeePayer: a hosted fee payer sponsors through a remote
// service, as mppx's feePayer: {url, headers}. It pays gas in a fee token the
// service chooses, so there is no FeeToken.
func (h *HostedFeePayer) resolve() (resolvedFeePayer, error) {
	if h == nil {
		return resolvedFeePayer{}, fmt.Errorf("tempo server: nil HostedFeePayer")
	}
	if h.URL == "" {
		return resolvedFeePayer{}, fmt.Errorf("tempo server: HostedFeePayer requires a URL")
	}
	if parsed, err := url.Parse(h.URL); err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return resolvedFeePayer{}, fmt.Errorf("tempo server: invalid hosted fee payer URL %q", h.URL)
	}
	copied := *h
	copied.Headers = maps.Clone(h.Headers)
	return resolvedFeePayer{hosted: &copied}, nil
}

// Sponsorship configures fee sponsorship: who co-signs and which fee tokens
// and limits apply. Set it as Config.Sponsorship or IntentConfig.Sponsorship;
// the individual FeePayer* fields they also have are deprecated shorthands
// that map onto it, and combining both is an error. A nil Payer sponsors
// nothing: AllowedFeeTokens and Policy then only shape the verifier's
// defaults.
type Sponsorship struct {
	// Payer co-signs sponsored transactions. Nil configures no fee payer.
	Payer FeePayer
	// AllowedFeeTokens lists the fee tokens this verifier will sponsor; see
	// IntentConfig.AllowedFeeTokens.
	AllowedFeeTokens []string
	// Policy sets the sponsorship limits for every allowed fee token; see
	// IntentConfig.FeePayerPolicy.
	Policy *FeePayerPolicy
}

// Validate reports whether the sponsorship is consistent: the fee payer is
// well formed, AllowedFeeTokens and Policy are valid, and a local fee payer's
// FeeToken is a valid address that AllowedFeeTokens names when it is set. New
// and NewIntent run it, so calling it is only needed to check a configuration
// early. A nil Sponsorship is valid.
func (s *Sponsorship) Validate() error {
	_, err := s.resolve()
	return err
}

// resolvedSponsorship is a validated Sponsorship.
type resolvedSponsorship struct {
	signer        *temposigner.Signer
	hosted        *HostedFeePayer
	feeToken      common.Address
	feeTokens     []common.Address
	policies      map[string]FeePayerPolicy
	sponsorPolicy FeePayerPolicy
}

func (s *Sponsorship) resolve() (resolvedSponsorship, error) {
	if s == nil {
		s = &Sponsorship{}
	}
	var payer resolvedFeePayer
	if s.Payer != nil {
		var err error
		if payer, err = s.Payer.resolve(); err != nil {
			return resolvedSponsorship{}, err
		}
	}
	policies, feeTokens, err := resolveFeePayerPolicies(s.AllowedFeeTokens, s.Policy)
	if err != nil {
		return resolvedSponsorship{}, err
	}
	var feeToken common.Address
	if payer.feeToken != "" {
		if !common.IsHexAddress(payer.feeToken) {
			return resolvedSponsorship{}, fmt.Errorf("tempo server: invalid fee token %q", payer.feeToken)
		}
		feeToken = common.HexToAddress(payer.feeToken)
		// Every sponsored request would fail later with a FeeToken the
		// explicit allowlist does not name, so refuse it now.
		if s.AllowedFeeTokens != nil && !slices.Contains(feeTokens, feeToken) {
			return resolvedSponsorship{}, fmt.Errorf("tempo server: FeeToken %s is not in AllowedFeeTokens", feeToken.Hex())
		}
	}
	return resolvedSponsorship{
		signer:        payer.signer,
		hosted:        payer.hosted,
		feeToken:      feeToken,
		feeTokens:     feeTokens,
		policies:      policies,
		sponsorPolicy: resolveSponsorPolicy(s.Policy),
	}, nil
}

// legacySponsorship holds the deprecated flat fee-payer fields of Config and
// IntentConfig.
type legacySponsorship struct {
	signer           *temposigner.Signer
	privateKey       string
	url              string
	hosted           *HostedFeePayer
	allowedFeeTokens []string
	policy           *FeePayerPolicy
	feeToken         string
}

func (l legacySponsorship) isSet() bool {
	return l.signer != nil || l.privateKey != "" || l.url != "" || l.hosted != nil ||
		l.allowedFeeTokens != nil || l.policy != nil || l.feeToken != ""
}

// sponsorship maps the flat fields onto a Sponsorship, rejecting the
// combinations the typed form cannot express.
func (l legacySponsorship) sponsorship() (*Sponsorship, error) {
	s := &Sponsorship{AllowedFeeTokens: l.allowedFeeTokens, Policy: l.policy}
	local := l.signer != nil || l.privateKey != ""
	hosted := l.hosted
	if l.url != "" {
		if hosted != nil {
			return nil, fmt.Errorf("tempo server: configure either FeePayerURL or HostedFeePayer, not both")
		}
		hosted = &HostedFeePayer{URL: l.url}
	}
	switch {
	case local && hosted != nil:
		return nil, fmt.Errorf("tempo server: configure either a local fee payer (FeePayerSigner or FeePayerPrivateKey) or a hosted fee payer (FeePayerURL or HostedFeePayer), not both")
	case l.signer != nil:
		s.Payer = SignerFeePayer{Signer: l.signer, FeeToken: l.feeToken}
	case l.privateKey != "":
		s.Payer = LocalKeyFeePayer{PrivateKey: l.privateKey, FeeToken: l.feeToken}
	case hosted != nil:
		s.Payer = hosted
	}
	if l.feeToken != "" && !local {
		if !common.IsHexAddress(l.feeToken) {
			return nil, fmt.Errorf("tempo server: invalid fee token %q", l.feeToken)
		}
		return nil, fmt.Errorf("tempo server: FeeToken requires a local fee payer signer")
	}
	return s, nil
}

// resolveSponsorship validates the typed sponsorship, or the deprecated flat
// fields mapped onto one; setting both is an error.
func resolveSponsorship(legacy legacySponsorship, sponsorship *Sponsorship) (resolvedSponsorship, error) {
	if sponsorship != nil {
		if legacy.isSet() {
			return resolvedSponsorship{}, fmt.Errorf("tempo server: configure Sponsorship or the deprecated FeePayerSigner, FeePayerPrivateKey, FeePayerURL, HostedFeePayer, AllowedFeeTokens, FeePayerPolicy and FeeToken fields, not both")
		}
		return sponsorship.resolve()
	}
	mapped, err := legacy.sponsorship()
	if err != nil {
		return resolvedSponsorship{}, err
	}
	return mapped.resolve()
}

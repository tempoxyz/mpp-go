package chargeclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/stripe"
)

// defaultTokenLifetime is how long an SPT lasts when the Challenge has no
// expiry, as in mppx.
const defaultTokenLifetime = time.Hour

// Config configures a Stripe charge client Method. Set exactly one of
// CreateToken and SPT.
type Config struct {
	// CreateToken returns a Shared Payment Token for a Challenge's terms.
	CreateToken func(ctx context.Context, terms Terms) (string, error)
	// SPT is a Shared Payment Token the wallet already holds, used for every
	// Challenge, as mppx's string spt option is. It goes to any server that
	// sends a Stripe Challenge, so set it only for a client that talks to
	// one seller; otherwise use CreateToken, which sees each Challenge's
	// terms and can refuse.
	SPT string
	// ExternalID is sent in Credentials for Challenges whose request carries
	// no externalId. A request's externalId always takes precedence.
	ExternalID string
	// Livemode says whether this client pays with live (true) or test
	// (false) SPTs. A Challenge for the other mode is refused before any SPT
	// is created. Nil accepts either.
	Livemode *bool
}

// Terms are a Challenge's payment terms, given to Config.CreateToken.
type Terms struct {
	// Amount is the amount in the currency's smallest unit.
	Amount string
	// Currency is the three-letter ISO currency code.
	Currency string
	// ExpiresAt is when the SPT should expire, in Unix seconds: the
	// Challenge's expiry, or an hour from now when it has none.
	ExpiresAt int64
	// Livemode says whether the seller's Stripe account is in live mode;
	// nil when the Challenge does not say.
	Livemode *bool
	// Metadata is the seller's metadata to attach to the SPT.
	Metadata map[string]string
	// NetworkID is the seller's Stripe Business Network profile ID.
	NetworkID string
	// Challenge is the Challenge being paid.
	Challenge *mpp.Challenge
}

// Method creates Stripe charge Credentials.
type Method struct {
	createToken func(ctx context.Context, terms Terms) (string, error)
	externalID  string
	livemode    *bool
}

var (
	_ client.Method           = (*Method)(nil)
	_ client.ChallengeMatcher = (*Method)(nil)
)

// New returns a Stripe charge client Method. It fails unless exactly one of
// Config.CreateToken and Config.SPT is set.
func New(config Config) (*Method, error) {
	if (config.CreateToken == nil) == (config.SPT == "") {
		return nil, errors.New("stripe charge: set exactly one of CreateToken and SPT")
	}
	createToken := config.CreateToken
	if createToken == nil {
		spt := config.SPT
		createToken = func(context.Context, Terms) (string, error) { return spt, nil }
	}
	return &Method{createToken: createToken, externalID: config.ExternalID, livemode: config.Livemode}, nil
}

// Name returns "stripe".
func (m *Method) Name() string { return stripe.MethodName }

// Intent returns "charge".
func (m *Method) Intent() string { return stripe.IntentCharge }

// CanHandleChallenge reports whether the Method can pay challenge. It refuses
// a Challenge for the other Stripe mode, so a client offered both modes pays
// the one it can rather than failing on the first.
// It also refuses a Challenge whose request it cannot parse, so the client
// tries another offer instead of failing on it.
func (m *Method) CanHandleChallenge(challenge *mpp.Challenge) bool {
	request, err := stripe.ParseChargeRequest(challenge.Request)
	if err != nil {
		return false
	}
	livemode := request.MethodDetails.Livemode
	return m.livemode == nil || livemode == nil || *livemode == *m.livemode
}

// CreateCredential creates a Credential carrying an SPT for challenge's
// terms. It fails, before any SPT is created, when the Challenge is not a
// stripe/charge Challenge, escapes a bound parameter as \uXXXX
// (mpp.ErrLegacyUnicodeEscapedChallenge), has no networkId, is for the other
// Stripe mode, or reserves methodDetails.metadata.externalId.
func (m *Method) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	if challenge.Method != stripe.MethodName {
		return nil, fmt.Errorf("stripe charge: unsupported challenge method %q", challenge.Method)
	}
	if challenge.Intent != stripe.IntentCharge {
		return nil, fmt.Errorf("stripe charge: unsupported challenge intent %q", challenge.Intent)
	}
	if challenge.LegacyUnicodeEscape() {
		return nil, fmt.Errorf("stripe charge: %w", mpp.ErrLegacyUnicodeEscapedChallenge)
	}
	request, err := stripe.ParseChargeRequest(challenge.Request)
	if err != nil {
		return nil, fmt.Errorf("stripe charge: %w", err)
	}
	details := request.MethodDetails
	if m.livemode != nil && details.Livemode != nil && *m.livemode != *details.Livemode {
		return nil, fmt.Errorf("stripe charge: this client pays in %s mode, but the challenge is for %s mode", mode(*m.livemode), mode(*details.Livemode))
	}
	if details.Metadata["externalId"] != "" {
		return nil, errors.New("stripe charge: methodDetails.metadata.externalId is reserved; use credential externalId instead")
	}
	expiresAt := time.Now().Add(defaultTokenLifetime).Unix()
	if challenge.Expires != "" {
		expires, err := time.Parse(time.RFC3339, challenge.Expires)
		if err != nil {
			return nil, fmt.Errorf("stripe charge: invalid challenge expires: %w", err)
		}
		expiresAt = expires.Unix()
	}
	token, err := m.createToken(ctx, Terms{
		Amount:    request.Amount,
		Challenge: challenge,
		Currency:  request.Currency,
		ExpiresAt: expiresAt,
		Livemode:  details.Livemode,
		Metadata:  details.Metadata,
		NetworkID: details.NetworkID,
	})
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("stripe charge: an SPT is required to pay")
	}
	// A request's externalId, even an empty one, takes precedence, as in
	// mppx.
	externalID := request.ExternalID
	if externalID == nil && m.externalID != "" {
		externalID = &m.externalID
	}
	return challenge.NewCredential(stripe.CredentialPayload{ExternalID: externalID, SPT: token}.Map()), nil
}

// mode names a Stripe mode in errors.
func mode(livemode bool) string {
	if livemode {
		return "live"
	}
	return "test"
}

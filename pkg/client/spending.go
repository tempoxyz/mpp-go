package client

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// AssetLimit caps one payment in one asset on one network, mppx's
// Spend.AssetLimit: a Challenge whose Requirement names this Network and
// Asset may ask for at most Amount, in the asset's atomic units.
type AssetLimit struct {
	// Network is the Requirement's network: "eip155:<chainId>" for a
	// Challenge whose methodDetails.chainId is set, else the method name.
	Network string
	// Asset is the Challenge request's currency. EVM addresses and Stripe
	// currencies compare case-insensitively.
	Asset string
	// Amount is the largest atomic amount one payment may ask for.
	Amount *big.Int
}

// Requirement is what a charge Challenge asks the client to pay, read only
// from its request (never from its description), mppx's Spend.Requirement.
type Requirement struct {
	// Method and Intent are the Challenge's.
	Method string
	Intent string
	// Network is "eip155:<chainId>" when methodDetails.chainId is set, else
	// the method name.
	Network string
	// Asset is the request's currency.
	Asset string
	// Amount is the request's atomic amount.
	Amount *big.Int
	// Recipient is the request's recipient (methodDetails.networkId for
	// Stripe), empty when it names none.
	Recipient string
}

// AuthorizeFunc approves one payment after the WithMaxPayment limits pass and
// before a Credential is created, mppx's authorize. Return an error to refuse
// it: the request fails with that error, wrapped, and nothing is paid. It
// sees the Requirement and the selected Challenge, whose Expires it may
// check.
type AuthorizeFunc func(ctx context.Context, requirement Requirement, challenge *mpp.Challenge) error

// ErrPaymentLimitExceeded matches, with errors.Is, the
// *PaymentLimitExceededError a request fails with when the client's spending
// options refuse a payment.
var ErrPaymentLimitExceeded = errors.New("mpp: payment limit exceeded")

// PaymentLimitExceededError reports a payment the client's spending options
// refused before any Credential was created, mppx's
// PaymentLimitExceededError.
type PaymentLimitExceededError struct {
	// Limit is "maxPayment" when WithMaxPayment is set, else "budget".
	Limit string
	// Reason is "amount" (over the limit), "asset" (no limit names the
	// payment's network and asset) or "intent" (not a charge, which a limit
	// cannot bound).
	Reason string
}

func (e *PaymentLimitExceededError) Error() string {
	return fmt.Sprintf("mpp: payment refused by %s (%s)", e.Limit, e.Reason)
}

// Is reports whether target is ErrPaymentLimitExceeded.
func (e *PaymentLimitExceededError) Is(target error) bool { return target == ErrPaymentLimitExceeded }

// WithMaxPayment caps each payment, mppx's maxPayment as a list of asset
// limits: a payment in a network and asset no limit names is refused, and
// one over its limit too. Setting it or WithAuthorize limits payments to
// charge Challenges, since sessions and subscriptions keep paying after one
// check. The check runs after a Challenge is selected and before any
// Credential is created, on the Challenge's request only.
func WithMaxPayment(limits ...AssetLimit) Option {
	return func(c *Client) {
		c.spending.maxPayment = append([]AssetLimit(nil), limits...)
		c.spending.maxPaymentSet = true
	}
}

// WithAuthorize sets a hook that approves each payment, after WithMaxPayment
// and before a Credential is created. See AuthorizeFunc.
func WithAuthorize(fn AuthorizeFunc) Option {
	return func(c *Client) {
		c.spending.authorize = fn
	}
}

// spending holds the client's spending options.
type spending struct {
	maxPayment    []AssetLimit
	maxPaymentSet bool
	authorize     AuthorizeFunc
}

func (s spending) enabled() bool { return s.maxPaymentSet || s.authorize != nil }

func (s spending) limit() string {
	if s.maxPaymentSet {
		return "maxPayment"
	}
	return "budget"
}

// validate reports a configuration error in the limits.
func (s spending) validate() error {
	for _, limit := range s.maxPayment {
		if limit.Network == "" || limit.Asset == "" || limit.Amount == nil || limit.Amount.Sign() < 0 {
			return fmt.Errorf("mpp: invalid max payment limit: network, asset and a non-negative amount are required")
		}
	}
	return nil
}

// check refuses challenge unless the spending options allow paying it.
func (s spending) check(ctx context.Context, challenge *mpp.Challenge) error {
	if !s.enabled() {
		return nil
	}
	if challenge.Intent != mpp.IntentCharge {
		return &PaymentLimitExceededError{Limit: s.limit(), Reason: "intent"}
	}
	requirement, err := RequirementFor(challenge)
	if err != nil {
		return err
	}
	if s.maxPaymentSet {
		key := assetKey(requirement.Network, requirement.Asset)
		var found *AssetLimit
		for i := range s.maxPayment {
			if assetKey(s.maxPayment[i].Network, s.maxPayment[i].Asset) == key {
				found = &s.maxPayment[i]
				break
			}
		}
		if found == nil {
			return &PaymentLimitExceededError{Limit: "maxPayment", Reason: "asset"}
		}
		if requirement.Amount.Cmp(found.Amount) > 0 {
			return &PaymentLimitExceededError{Limit: "maxPayment", Reason: "amount"}
		}
	}
	if s.authorize != nil {
		snapshot := *challenge
		if err := s.authorize(ctx, requirement, &snapshot); err != nil {
			return fmt.Errorf("mpp: authorize refused the payment: %w", err)
		}
	}
	return nil
}

// RequirementFor reads what a charge Challenge asks to pay from its request,
// as mppx's spending checks do: the atomic amount, the currency, the
// recipient and the network (methodDetails.chainId as "eip155:<chainId>",
// else the method). It fails when the request names no currency, an amount
// that is not an atomic integer, or an invalid chain ID.
func RequirementFor(challenge *mpp.Challenge) (Requirement, error) {
	request := challenge.Request
	details, _ := request["methodDetails"].(map[string]any)
	network := challenge.Method
	if raw, ok := details["chainId"]; ok {
		chainID, ok := positiveInteger(raw)
		if !ok {
			return Requirement{}, errors.New("mpp: cannot check spending limits: invalid challenge chain ID")
		}
		network = "eip155:" + chainID
	}
	if raw, ok := request["chainId"]; ok {
		top, ok := positiveInteger(raw)
		if !ok || "eip155:"+top != network {
			return Requirement{}, errors.New("mpp: cannot check spending limits: challenge names a chain outside methodDetails.chainId")
		}
	}
	asset, _ := request["currency"].(string)
	if asset == "" {
		return Requirement{}, errors.New("mpp: cannot check spending limits: challenge names no currency")
	}
	rawAmount, _ := request["amount"].(string)
	amount, ok := new(big.Int).SetString(rawAmount, 10)
	if !ok || rawAmount == "" || strings.TrimLeft(rawAmount, "0123456789") != "" {
		return Requirement{}, errors.New("mpp: cannot check spending limits: challenge amount is not an atomic integer")
	}
	recipient, _ := request["recipient"].(string)
	if challenge.Method == "stripe" {
		recipient, _ = details["networkId"].(string)
		if recipient == "" {
			return Requirement{}, errors.New("mpp: cannot check spending limits: Stripe challenge names no networkId")
		}
	}
	return Requirement{
		Method:    challenge.Method,
		Intent:    challenge.Intent,
		Network:   network,
		Asset:     asset,
		Amount:    amount,
		Recipient: recipient,
	}, nil
}

// positiveInteger returns a JSON number that is a positive integer as
// decimal text.
func positiveInteger(value any) (string, bool) {
	switch v := value.(type) {
	case float64:
		if v <= 0 || v != float64(int64(v)) || v > 1<<53 {
			return "", false
		}
		return fmt.Sprintf("%d", int64(v)), true
	case int:
		return fmt.Sprintf("%d", v), v > 0
	case int64:
		return fmt.Sprintf("%d", v), v > 0
	}
	if n, ok := value.(interface{ String() string }); ok {
		if i, ok := new(big.Int).SetString(n.String(), 10); ok && i.Sign() > 0 {
			return i.String(), true
		}
	}
	return "", false
}

// assetKey identifies a network's asset as mppx does: EVM addresses and
// Stripe currencies compare case-insensitively.
func assetKey(network, asset string) string {
	if network == "stripe" || (len(asset) == 42 && strings.HasPrefix(asset, "0x")) {
		asset = strings.ToLower(asset)
	}
	return network + "\x00" + asset
}

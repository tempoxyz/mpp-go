package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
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
	// Amount is the request's atomic amount. For a new payment that debits a
	// fee on top of it (a Tempo Zone withdrawal's fee), the WithAuthorize
	// hook sees the amount plus that fee.
	Amount *big.Int
	// Recipient is the request's recipient (methodDetails.networkId for
	// Stripe), empty when it names none. When Splits is set, Recipient
	// receives Amount less the splits' amounts.
	Recipient string
	// Splits are the request's methodDetails.splits: other payees that
	// receive part of Amount, each in the same asset.
	Splits []Split
}

// Split is one payee of a split charge and the atomic amount it receives.
type Split struct {
	Recipient string
	Amount    *big.Int
}

// AuthorizeFunc approves one payment after the WithMaxPayment limits pass and
// before a Credential is created, mppx's authorize. Return an error to refuse
// it: the request fails with that error, wrapped, and nothing is paid. It
// sees the Requirement and the selected Challenge, whose Expires it may
// check. A method that resumes payments it already made (the Tempo client's
// Zone withdrawals) calls it itself just before each new payment, and not
// for a resumed one, unless an OnChallenge hook returns a Credential of its
// own for it. An approval is not a payment: an OnChallenge hook can still
// decline it.
type AuthorizeFunc func(ctx context.Context, requirement Requirement, challenge *mpp.Challenge) error

// ErrPaymentLimitExceeded matches, with errors.Is, the
// *PaymentLimitExceededError a request fails with when the client's spending
// options refuse a payment.
var ErrPaymentLimitExceeded = errors.New("mpp: payment limit exceeded")

// PaymentLimitExceededError reports a payment the client's spending options
// refused before any Credential was created, or an MCP tool call that reached
// its MaxPayments or MaxResends, mppx's PaymentLimitExceededError.
type PaymentLimitExceededError struct {
	// Limit is "maxPayment" when WithMaxPayment is set, else "budget"; for an
	// MCP tool call, "maxPayments" or "maxResends".
	Limit string
	// Reason is "amount" (over the limit), "asset" (no limit names the
	// payment's network and asset), "intent" (not a charge, which a limit
	// cannot bound) or "count" (an MCP tool call reached Limit).
	Reason string
	// Credential is the Credential the tool call sent last, or created
	// without sending, to reconcile its payment. It is set when Reason is
	// "count" and the call has one.
	Credential *mpp.Credential
	// Cause is what the tool call ended with when Reason is "count": the
	// server's answer, the MCP client's *ReconciliationError when the payment
	// already sent may still settle, or the error that left a payment pending.
	Cause error

	// detail says which currency, network or amount was refused.
	detail string
}

func (e *PaymentLimitExceededError) Error() string {
	if e.Reason == "count" {
		if e.Limit == "maxResends" {
			return "mpp: tool call reached maxResends, so the credential was not sent again"
		}
		return "mpp: tool call reached maxPayments, so no new credential was sent"
	}
	message := fmt.Sprintf("mpp: payment refused by %s (%s)", e.Limit, e.Reason)
	if e.detail != "" {
		message += ": " + e.detail
	}
	return message
}

// Is reports whether target is ErrPaymentLimitExceeded.
func (e *PaymentLimitExceededError) Is(target error) bool { return target == ErrPaymentLimitExceeded }

// Unwrap returns Cause.
func (e *PaymentLimitExceededError) Unwrap() error { return e.Cause }

// WithMaxPayment caps each payment, mppx's maxPayment as a list of asset
// limits: a payment in a network and asset no limit names is refused, and
// one over its limit too. Setting it or WithAuthorize limits payments to
// charge Challenges, since sessions and subscriptions keep paying after one
// check. The Transport checks the offer it selects, on its request only,
// before any Credential is created: as in mppx, a refused offer fails the
// request with a *ChallengesRejectedError that unwraps to a
// *PaymentLimitExceededError, and no later offer is paid. A fee a payment
// adds on top of the amount (a Tempo Zone withdrawal's fee) is read only just
// before it is paid, so the amount plus that fee is checked then, and a
// refusal fails the request.
func WithMaxPayment(limits ...AssetLimit) Option {
	return func(c *Client) {
		c.spending.maxPayment = append([]AssetLimit(nil), limits...)
		c.spending.maxPaymentSet = true
		c.spending.accepted = acceptedLabel(limits)
	}
}

// WithAuthorize sets a hook that approves each payment, after WithMaxPayment
// and before a Credential is created. See AuthorizeFunc. The Transport runs it
// for the offer it selects, and a refusal fails the request without paying a
// later offer, as mppx's authorize does for the selected offer. For a payment
// that adds a fee (a Tempo Zone withdrawal), the method runs it with the fee
// just before paying.
func WithAuthorize(fn AuthorizeFunc) Option {
	return func(c *Client) {
		c.spending.authorize = fn
	}
}

// spending holds the client's spending options.
type spending struct {
	maxPayment    []AssetLimit
	maxPaymentSet bool
	// accepted names the assets maxPayment allows, for an asset refusal:
	// built once, when WithMaxPayment is set.
	accepted  string
	authorize AuthorizeFunc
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

// approve refuses challenge unless the spending options allow paying it
// with method. When method reports that challenge resumes a payment it
// already made (paymentctx.Authorizer), the WithAuthorize hook is returned,
// to run once per payment, for the method to call only if it pays anew,
// rather than called here. A later call with a higher fee than the one
// approved runs the approval again. So is the approval of a new payment that may add a fee
// to the amount (paymentctx.FeeAdder, such as a Zone withdrawal fee): only
// the amount is checked here, and the method runs the approval with the fee
// it reads just before paying, so the limits and the hook see the full debit.
func (s spending) approve(ctx context.Context, method Method, challenge *mpp.Challenge) (func(context.Context, *big.Int) error, error) {
	if !s.enabled() {
		return nil, nil
	}
	if challenge.Intent != mpp.IntentCharge {
		return nil, &PaymentLimitExceededError{
			Limit: s.limit(), Reason: "intent",
			detail: "intent " + sanitizeServerText(challenge.Intent) + " is not a charge",
		}
	}
	requirement, err := RequirementFor(challenge)
	if err != nil {
		return nil, err
	}
	if err := s.checkMaxPayment(requirement, nil); err != nil {
		return nil, err
	}
	resumer, ok := method.(paymentctx.Authorizer)
	resumes := ok && resumer.ResumesPayment(paymentctx.Marker{}, challenge)
	adder, ok := method.(paymentctx.FeeAdder)
	addsFee := ok && !resumes && adder.AddsFee(paymentctx.Marker{}, challenge)
	run := func(ctx context.Context, fee *big.Int) error {
		charged := requirement
		if fee != nil {
			if fee.Sign() < 0 {
				return errors.New("mpp: cannot check spending limits: payment fee must be non-negative")
			}
			// A new payment debits the amount plus the fee the method adds,
			// so the limits cover the full debit.
			charged.Amount = new(big.Int).Add(requirement.Amount, fee)
			if err := s.checkMaxPayment(requirement, fee); err != nil {
				return err
			}
		}
		if s.authorize == nil {
			return nil
		}
		// The hook gets its own copy of the request and metadata, so a change
		// it makes never reaches the Challenge that is paid.
		snapshot := *challenge
		snapshot.Request, _ = cloneJSONValue(challenge.Request).(map[string]any)
		snapshot.Opaque = maps.Clone(challenge.Opaque)
		// The hook's context carries no approval, so a payment it makes
		// itself is never approved by this one.
		if err := s.authorize(paymentctx.WithAuthorize(ctx, nil), charged, &snapshot); err != nil {
			return fmt.Errorf("mpp: authorize refused the payment: %w", err)
		}
		return nil
	}
	if resumes || addsFee {
		var (
			mu       sync.Mutex
			ran      bool
			approved *big.Int
			err      error
		)
		return func(ctx context.Context, fee *big.Int) error {
			mu.Lock()
			defer mu.Unlock()
			// An approval covers a payment that debits no more than the one
			// it approved. A new payment with a higher fee, such as a fresh
			// Zone withdrawal on a retry, is checked again.
			if ran && (err != nil || !feeAbove(fee, approved)) {
				return err
			}
			ran, err = true, run(ctx, fee)
			if err == nil && fee != nil {
				approved = new(big.Int).Set(fee)
			}
			return err
		}, nil
	}
	return nil, run(ctx, nil)
}

// feeAbove reports whether fee is higher than approved, a fee an earlier
// approval checked (nil for none).
func feeAbove(fee, approved *big.Int) bool {
	if fee == nil {
		return false
	}
	if approved == nil {
		return fee.Sign() > 0
	}
	return fee.Cmp(approved) > 0
}

// checkMaxPayment refuses requirement unless a WithMaxPayment limit names
// its network and asset and every such limit allows its amount plus fee, a
// fee the payment adds on top of it (nil for none).
func (s spending) checkMaxPayment(requirement Requirement, fee *big.Int) error {
	if !s.maxPaymentSet {
		return nil
	}
	total := requirement.Amount
	amount := fmt.Sprintf("amount %s base units", requirement.Amount)
	if fee != nil {
		total = new(big.Int).Add(requirement.Amount, fee)
		amount = fmt.Sprintf("amount %s plus fee %s base units", requirement.Amount, fee)
	}
	key := assetKey(requirement.Network, requirement.Asset)
	// Every limit naming the asset applies, so the tightest one wins.
	found := false
	for i := range s.maxPayment {
		if assetKey(s.maxPayment[i].Network, s.maxPayment[i].Asset) != key {
			continue
		}
		found = true
		if total.Cmp(s.maxPayment[i].Amount) > 0 {
			return &PaymentLimitExceededError{
				Limit: "maxPayment", Reason: "amount",
				detail: fmt.Sprintf("%s of %s exceeds the client's limit of %s base units",
					amount, assetLabel(requirement.Network, requirement.Asset), s.maxPayment[i].Amount),
			}
		}
	}
	if !found {
		accepted := s.accepted
		if accepted == "" {
			accepted = acceptedLabel(s.maxPayment)
		}
		return &PaymentLimitExceededError{
			Limit: "maxPayment", Reason: "asset",
			detail: "currency " + assetLabel(requirement.Network, requirement.Asset) +
				" is not one of the client's currencies: " + accepted,
		}
	}
	return nil
}

// maxAcceptedLabels caps how many assets an asset refusal lists.
const maxAcceptedLabels = 3

// acceptedLabel lists the distinct assets limits allow, the first
// maxAcceptedLabels of them and a count of the rest, or "none".
func acceptedLabel(limits []AssetLimit) string {
	seen := make(map[string]struct{}, len(limits))
	labels := make([]string, 0, min(len(limits), maxAcceptedLabels))
	more := 0
	for _, limit := range limits {
		key := assetKey(limit.Network, limit.Asset)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if len(labels) == maxAcceptedLabels {
			more++
			continue
		}
		labels = append(labels, assetLabel(limit.Network, limit.Asset))
	}
	if len(labels) == 0 {
		return "none"
	}
	label := strings.Join(labels, ", ")
	if more > 0 {
		label += fmt.Sprintf(" and %d more", more)
	}
	return label
}

// assetLabel names an asset on a network in an error message.
func assetLabel(network, asset string) string {
	return sanitizeServerText(asset) + " on " + sanitizeServerText(network)
}

// maxServerText caps a server-provided value quoted in an error message.
const maxServerText = 80

// sanitizeServerText makes a value a server chose safe to put in an error
// message: control and other non-graphic characters become "?", and a long
// value is cut to maxServerText characters.
func sanitizeServerText(value string) string {
	return sanitizeText(value, maxServerText)
}

func sanitizeText(value string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range value {
		if n == limit {
			b.WriteString("…")
			break
		}
		if !unicode.IsGraphic(r) || (unicode.IsSpace(r) && r != ' ') {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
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
	chainID, hasChainID, ok := chainIDOf(details["chainId"])
	if !ok {
		return Requirement{}, errors.New("mpp: cannot check spending limits: invalid challenge chain ID")
	}
	top, hasTop, ok := chainIDOf(request["chainId"])
	if !ok {
		return Requirement{}, errors.New("mpp: cannot check spending limits: invalid challenge chain ID")
	}
	// Only methodDetails.chainId names the network: a payment method such
	// as Tempo pays on its own chain whatever a top-level chainId says, so
	// that field never selects a limit.
	if hasChainID {
		if hasTop && chainID != top {
			return Requirement{}, errors.New("mpp: cannot check spending limits: challenge names a chain outside methodDetails.chainId")
		}
		network = "eip155:" + chainID
	}
	asset, _ := request["currency"].(string)
	if asset == "" {
		return Requirement{}, errors.New("mpp: cannot check spending limits: challenge names no currency")
	}
	rawAmount, _ := request["amount"].(string)
	parsedAmount, err := mpp.ParseAtomic(rawAmount)
	if err != nil {
		return Requirement{}, errors.New("mpp: cannot check spending limits: challenge amount is not an atomic integer")
	}
	amount := parsedAmount.Atomic()
	recipient, ok := optionalString(request["recipient"])
	if !ok {
		return Requirement{}, errors.New("mpp: cannot check spending limits: challenge recipient is not a string")
	}
	splits, err := splitsOf(details["splits"])
	if err != nil {
		return Requirement{}, err
	}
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
		Splits:    splits,
	}, nil
}

// optionalString returns value as a string: "" when it is absent, and false
// when it is present but not a string.
func optionalString(value any) (string, bool) {
	if value == nil {
		return "", true
	}
	s, ok := value.(string)
	return s, ok
}

// splitsOf reads methodDetails.splits: each split's recipient and atomic
// amount. It fails on anything it cannot read, since an unread payee could
// be paid without the hook seeing it.
func splitsOf(value any) ([]Split, error) {
	if value == nil {
		return nil, nil
	}
	invalid := errors.New("mpp: cannot check spending limits: invalid methodDetails.splits")
	list, ok := value.([]any)
	if !ok {
		return nil, invalid
	}
	splits := make([]Split, 0, len(list))
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, invalid
		}
		recipient, ok := entry["recipient"].(string)
		if !ok || recipient == "" {
			return nil, invalid
		}
		rawAmount, _ := entry["amount"].(string)
		amount, err := mpp.ParseAtomic(rawAmount)
		if err != nil {
			return nil, invalid
		}
		splits = append(splits, Split{Recipient: recipient, Amount: amount.Atomic()})
	}
	return splits, nil
}

// chainIDOf reads a chain ID as the Tempo request parser does: a JSON
// number or decimal string naming a positive integer (an integral value
// written as 42431.0 or 4.2431e4 included), absent when nil or "". It
// returns the ID as decimal text, whether one is set, and false when it is
// set but invalid.
func chainIDOf(value any) (string, bool, bool) {
	var id int64
	switch v := value.(type) {
	case nil:
		return "", false, true
	case string:
		if v == "" {
			return "", false, true
		}
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return "", true, false
		}
		id = parsed
	case json.Number:
		if parsed, err := v.Int64(); err == nil {
			id = parsed
			break
		}
		f, err := v.Float64()
		if err != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
			return "", true, false
		}
		id = int64(f)
	case float64:
		if v != math.Trunc(v) || math.Abs(v) > 1<<53 {
			return "", true, false
		}
		id = int64(v)
	case int:
		id = int64(v)
	case int64:
		id = v
	default:
		return "", true, false
	}
	if id <= 0 {
		return "", true, false
	}
	return strconv.FormatInt(id, 10), true, true
}

// assetKey identifies a network's asset as mppx does: EVM addresses and
// Stripe currencies compare case-insensitively.
func assetKey(network, asset string) string {
	if network == "stripe" || (len(asset) == 42 && strings.EqualFold(asset[:2], "0x")) {
		asset = strings.ToLower(asset)
	}
	return network + "\x00" + asset
}

// cloneJSONValue deep-copies a decoded JSON value: maps and slices are copied,
// other values are returned as they are.
func cloneJSONValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if v == nil {
			return v
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneJSONValue(item)
		}
		return out
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneJSONValue(item)
		}
		return out
	default:
		return value
	}
}

package stripe

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// MethodName is the payment method token Stripe Challenges and Credentials
// carry.
const MethodName = "stripe"

// IntentCharge is the one-time charge intent.
const IntentCharge = mpp.IntentCharge

// PreviewVersion is the Stripe API version servers send with PaymentIntent
// requests. Shared Payment Tokens need its .preview suffix while they are in
// private preview. It matches mppx.
const PreviewVersion = "2026-07-29.preview"

// ChargeRequestParams are the inputs NormalizeChargeRequest turns into the
// request a Stripe charge Challenge carries.
type ChargeRequestParams struct {
	// Amount is the decimal amount. With Decimals 2, "1.50" is 150 cents;
	// with Decimals 0 it is already in the currency's smallest unit.
	Amount string
	// Currency is the three-letter ISO currency code, such as "usd".
	Currency string
	// Decimals is the number of decimal places Amount is parsed with.
	Decimals int
	// Description is a human-readable description of the charge.
	Description string
	// ExternalID is the server's reference for the charge, which the
	// Credential must echo and the Receipt carries.
	ExternalID string
	// Recipient optionally names the payee.
	Recipient string
	// NetworkID is the seller's Stripe Business Network profile ID.
	NetworkID string
	// PaymentMethodTypes lists the Stripe payment method types the seller
	// accepts, such as "card". It must not be empty.
	PaymentMethodTypes []string
	// Livemode says whether the seller's Stripe account is in live mode.
	// Nil leaves it out of the Challenge.
	Livemode *bool
	// Metadata is attached to the Shared Payment Token the client creates and
	// to the PaymentIntent the server creates.
	Metadata map[string]string
}

// ChargeRequest is the request a Stripe charge Challenge carries.
type ChargeRequest struct {
	// Amount is the amount in the currency's smallest unit.
	Amount string
	// Currency is the three-letter ISO currency code.
	Currency string
	// Description is a human-readable description of the charge.
	Description string
	// ExternalID is the server's reference for the charge; nil when the
	// request has none. An explicit empty externalId is kept, since the
	// Credential must echo it.
	ExternalID *string
	// Recipient optionally names the payee.
	Recipient string
	// MethodDetails holds the Stripe-specific fields.
	MethodDetails MethodDetails
}

// MethodDetails are the Stripe-specific fields of a charge request.
type MethodDetails struct {
	// NetworkID is the seller's Stripe Business Network profile ID.
	NetworkID string
	// PaymentMethodTypes lists the accepted Stripe payment method types.
	PaymentMethodTypes []string
	// Livemode says whether the seller's Stripe account is in live mode; nil
	// when the Challenge does not say.
	Livemode *bool
	// Metadata is the seller's metadata for the Shared Payment Token.
	Metadata map[string]string
}

// NormalizeChargeRequest converts params into the request map a Stripe charge
// Challenge carries: the amount in the currency's smallest unit and the
// Stripe fields under methodDetails, as mppx's stripe.charge schema does.
func NormalizeChargeRequest(params ChargeRequestParams) (map[string]any, error) {
	if params.Currency == "" {
		return nil, fmt.Errorf("stripe: currency is required")
	}
	if params.NetworkID == "" {
		return nil, fmt.Errorf("stripe: networkId is required")
	}
	if len(params.PaymentMethodTypes) == 0 {
		return nil, fmt.Errorf("stripe: paymentMethodTypes must not be empty")
	}
	amount, err := mpp.ParseAmount(params.Amount, params.Decimals)
	if err != nil {
		return nil, fmt.Errorf("stripe: invalid amount: %w", err)
	}
	types := make([]any, len(params.PaymentMethodTypes))
	for i, paymentMethodType := range params.PaymentMethodTypes {
		types[i] = paymentMethodType
	}
	details := map[string]any{
		"networkId":          params.NetworkID,
		"paymentMethodTypes": types,
	}
	if params.Livemode != nil {
		details["livemode"] = *params.Livemode
	}
	if _, reserved := params.Metadata["externalId"]; reserved {
		return nil, fmt.Errorf("stripe: metadata externalId is reserved; set ExternalID instead")
	}
	if params.Metadata != nil {
		metadata := make(map[string]any, len(params.Metadata))
		for key, value := range params.Metadata {
			metadata[key] = value
		}
		details["metadata"] = metadata
	}
	request := map[string]any{
		"amount":        amount.String(),
		"currency":      params.Currency,
		"methodDetails": details,
	}
	if params.Description != "" {
		request["description"] = params.Description
	}
	if params.ExternalID != "" {
		request["externalId"] = params.ExternalID
	}
	if params.Recipient != "" {
		request["recipient"] = params.Recipient
	}
	return request, nil
}

// ParseChargeRequest reads a Stripe charge request from a Challenge's decoded
// request. It returns an error when a field has the wrong type, amount is
// not a non-negative integer in the currency's smallest unit, or amount,
// currency or methodDetails.networkId is missing.
func ParseChargeRequest(request map[string]any) (ChargeRequest, error) {
	var parsed ChargeRequest
	var err error
	if parsed.Amount, err = requiredString(request, "amount"); err != nil {
		return ChargeRequest{}, err
	}
	if !isAtomicAmount(parsed.Amount) {
		return ChargeRequest{}, &fieldError{field: "amount", reason: "must be a non-negative integer"}
	}
	if parsed.Currency, err = requiredString(request, "currency"); err != nil {
		return ChargeRequest{}, err
	}
	if parsed.Description, err = optionalString(request, "description"); err != nil {
		return ChargeRequest{}, err
	}
	if raw, present := request["externalId"]; present && raw != nil {
		externalID, ok := raw.(string)
		if !ok {
			return ChargeRequest{}, &fieldError{field: "externalId", reason: "must be a string"}
		}
		parsed.ExternalID = &externalID
	}
	if parsed.Recipient, err = optionalString(request, "recipient"); err != nil {
		return ChargeRequest{}, err
	}
	details, ok := request["methodDetails"].(map[string]any)
	if !ok {
		return ChargeRequest{}, fmt.Errorf("stripe: methodDetails must be an object")
	}
	if parsed.MethodDetails.NetworkID, err = requiredString(details, "networkId"); err != nil {
		return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.%w", unprefixed(err))
	}
	// A Stripe charge settles off chain to one seller. Refuse the Tempo
	// fields, which spending limits would otherwise read as a chain or extra
	// payees.
	for _, field := range []string{"chainId", "splits"} {
		if _, present := details[field]; present {
			return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.%s is not a Stripe field", field)
		}
	}
	if raw, present := details["paymentMethodTypes"]; present {
		types, ok := raw.([]any)
		if !ok {
			return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.paymentMethodTypes must be an array of strings")
		}
		for _, value := range types {
			paymentMethodType, ok := value.(string)
			if !ok {
				return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.paymentMethodTypes must be an array of strings")
			}
			parsed.MethodDetails.PaymentMethodTypes = append(parsed.MethodDetails.PaymentMethodTypes, paymentMethodType)
		}
	}
	if raw, present := details["livemode"]; present {
		livemode, ok := raw.(bool)
		if !ok {
			return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.livemode must be a boolean")
		}
		parsed.MethodDetails.Livemode = &livemode
	}
	if raw, present := details["metadata"]; present {
		metadata, ok := raw.(map[string]any)
		if !ok {
			return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.metadata must be an object of strings")
		}
		parsed.MethodDetails.Metadata = make(map[string]string, len(metadata))
		for key, value := range metadata {
			text, ok := value.(string)
			if !ok {
				return ChargeRequest{}, fmt.Errorf("stripe: methodDetails.metadata must be an object of strings")
			}
			parsed.MethodDetails.Metadata[key] = text
		}
	}
	return parsed, nil
}

// minimumChargeAmounts are Stripe's general minimum charge amounts in each
// currency's smallest unit, as mppx lists them.
//
// See https://docs.stripe.com/currencies#minimum-and-maximum-charge-amounts.
var minimumChargeAmounts = map[string]int64{
	"aed": 200, "ars": 50, "aud": 50, "bgn": 100, "brl": 50, "cad": 50,
	"chf": 50, "cop": 50, "czk": 1_500, "dkk": 250, "eur": 50, "gbp": 30,
	"hkd": 400, "huf": 17_500, "idr": 50, "ils": 50, "inr": 50, "jpy": 50,
	"krw": 50, "mxn": 1_000, "myr": 200, "nok": 300, "nzd": 50, "php": 50,
	"pln": 200, "ron": 200, "rub": 50, "sek": 300, "sgd": 50, "thb": 1_000,
	"usd": 50, "zar": 50,
}

// MinimumChargeAmount returns Stripe's general minimum charge for currency in
// its smallest unit, and false when mppx lists none for it. currency is
// matched case-insensitively.
func MinimumChargeAmount(currency string) (int64, bool) {
	minimum, ok := minimumChargeAmounts[strings.ToLower(currency)]
	return minimum, ok
}

// MinimumChargeCurrencies returns the currencies MinimumChargeAmount knows,
// sorted.
func MinimumChargeCurrencies() []string {
	return slices.Sorted(maps.Keys(minimumChargeAmounts))
}

// fieldError reports a missing or mistyped request field.
type fieldError struct {
	field  string
	reason string
}

func (e *fieldError) Error() string { return "stripe: " + e.field + " " + e.reason }

// unprefixed drops the "stripe: " prefix so a nested field can be named with
// its parent's path.
func unprefixed(err error) error {
	var fe *fieldError
	if errors.As(err, &fe) {
		return fmt.Errorf("%s %s", fe.field, fe.reason)
	}
	return err
}

// isAtomicAmount reports whether amount is a base-10 integer of digits
// only, as amounts in a currency's smallest unit are.
func isAtomicAmount(amount string) bool {
	if amount == "" {
		return false
	}
	for _, r := range amount {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func requiredString(values map[string]any, field string) (string, error) {
	value, err := optionalString(values, field)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", &fieldError{field: field, reason: "is required"}
	}
	return value, nil
}

func optionalString(values map[string]any, field string) (string, error) {
	raw, present := values[field]
	if !present || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", &fieldError{field: field, reason: "must be a string"}
	}
	return value, nil
}

package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Payment hints for HTTP 402 problem details, as mppx's HTTP transport sends
// them. A hint quotes only canonical payment terms from the Challenges, never
// other request data, metadata or URLs, and never replaces a custom hint.

var (
	hintMethodPattern   = regexp.MustCompile(`^[a-z]{1,32}$`)
	hintIntentPattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	hintAmountPattern   = regexp.MustCompile(`^\d{1,78}$`)
	hintCurrencyPattern = regexp.MustCompile(`^(?:[a-zA-Z]{3}|0x[\da-fA-F]{40})$`)
	hintUnitPattern     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)
	hintPeriodPattern   = regexp.MustCompile(`^[1-9]\d{0,19}$`)
)

// Tempo chain IDs, as in pkg/tempo, which this package does not import.
const (
	hintChainMainnet  int64 = 4217
	hintChainModerato int64 = 42431
)

// hintToken is a known Tempo stablecoin quoted in its own units.
type hintToken struct {
	symbol   string
	decimals int
	// addresses maps a Tempo chain ID to the token address on that chain.
	addresses map[int64]string
}

var hintTokens = []hintToken{
	{symbol: "OUSD", decimals: 6, addresses: map[int64]string{
		hintChainMainnet:  "0x20c0000000000000000000006a37DA5C996874BE",
		hintChainModerato: "0x20c0000000000000000000006a37DA5C996874BE",
	}},
	{symbol: "pathUSD", decimals: 6, addresses: map[int64]string{
		hintChainMainnet:  "0x20c0000000000000000000000000000000000000",
		hintChainModerato: "0x20c0000000000000000000000000000000000000",
	}},
	{symbol: "USDC.e", decimals: 6, addresses: map[int64]string{
		hintChainMainnet:  "0x20c000000000000000000000b9537d11c60e8b50",
		hintChainModerato: "0x20c0000000000000000000009e8d7eb59b783726",
	}},
}

// problemDetails returns pe's problem details for an HTTP response that
// offers challenges. A 402 payment-required or malformed-credential problem
// with the default hint gets one that quotes the offers and says how to
// retry; another 402 problem without a hint gets recovery guidance for its
// type. Custom hints, other statuses and responses without challenges keep
// pe's own problem details.
func problemDetails(pe *mpp.PaymentError, challenges []*mpp.Challenge) map[string]any {
	problem := pe.ProblemDetails("")
	if pe.Status != 402 || len(challenges) == 0 {
		return problem
	}
	if (pe.Type == mpp.ErrorTypePaymentRequired && pe.Hint == mpp.HintPaymentRequired) ||
		(pe.Type == mpp.ErrorTypeMalformedCredential && pe.Hint == mpp.HintMalformedCredential) {
		problem["hint"] = paymentHint(pe.Type, challenges)
		return problem
	}
	if pe.Hint != "" {
		return problem
	}
	// Method-specific errors can share a problem type without sharing a constructor.
	switch pe.Type {
	case mpp.ErrorTypePaymentExpired, mpp.ErrorTypeInvalidChallenge:
		problem["hint"] = "Do not reuse this Credential. Check whether the payment settled before using a fresh Challenge from WWW-Authenticate."
	case mpp.ErrorTypeInvalidPayload:
		problem["hint"] = "Match the Credential payload to the method and intent in WWW-Authenticate. Check whether the payment settled before retrying."
	case mpp.ErrorTypeVerificationFailed, mpp.ErrorTypePaymentInsufficient:
		if seconds, ok := pe.RetryAfter(); ok {
			unit := "seconds"
			if seconds == 1 {
				unit = "second"
			}
			problem["hint"] = fmt.Sprintf("Check the payment status with your wallet. Wait at least %d %s before retrying. Do not pay twice.", seconds, unit)
		} else {
			problem["hint"] = "Check the payment status, amount and recipient with your wallet before paying again."
		}
	case mpp.ErrorTypePaymentActionRequired:
		problem["hint"] = "Complete the requested action with your payment provider. Check the payment status before retrying."
	}
	return problem
}

// paymentHint quotes every offer in challenges, in order, and names the
// header that carries the Credential.
func paymentHint(kind mpp.ErrorType, challenges []*mpp.Challenge) string {
	headers := map[string]bool{}
	for _, challenge := range challenges {
		if challenge.Header != "" {
			headers[mpp.HeaderPaymentAuthorization] = true
		} else {
			headers[mpp.HeaderAuthorization] = true
		}
	}
	retry := "Payment <credential> in the header selected by that Challenge (default: Authorization)"
	if len(headers) == 1 {
		for header := range headers {
			retry = header + ": Payment <credential>"
		}
	}
	if kind == mpp.ErrorTypeMalformedCredential {
		return "If you already paid, check the payment status first. Otherwise, use your wallet to rebuild the Credential from WWW-Authenticate and retry with " + retry + "."
	}
	offers := make([]string, 0, len(challenges))
	for _, challenge := range challenges {
		offers = append(offers, hintOffer(challenge))
	}
	return strings.Join(offers, " or ") + ". Use your wallet to review one WWW-Authenticate Challenge and create a Credential. Retry the same request with " + retry + ". See https://mpp.dev/tools/wallet.md"
}

// hintOffer describes one offer's price and terms.
func hintOffer(challenge *mpp.Challenge) string {
	method, intent := challenge.Method, challenge.Intent
	if !hintMethodPattern.MatchString(method) || !hintIntentPattern.MatchString(intent) {
		return "Payment"
	}
	name := method + "/" + intent
	request := challenge.Request
	amount, _ := request["amount"].(string)
	currency, _ := request["currency"].(string)
	if !hintAmountPattern.MatchString(amount) || !hintCurrencyPattern.MatchString(currency) {
		return name
	}

	price := amount + " base units of " + currency
	if method == "stripe" && strings.EqualFold(currency, "usd") {
		price = formatHintUnits(amount, 2) + " USD"
	}
	if method == "tempo" {
		details, _ := request["methodDetails"].(map[string]any)
		if chainID, ok := hintChainID(details["chainId"]); ok {
			for _, token := range hintTokens {
				if strings.EqualFold(token.addresses[chainID], currency) {
					price = formatHintUnits(amount, token.decimals) + " " + token.symbol
					if chainID == hintChainModerato {
						price += " (testnet)"
					}
					break
				}
			}
		}
	}

	switch intent {
	case "charge":
		return name + ": " + price
	case "session":
		unit, _ := request["unitType"].(string)
		if !hintUnitPattern.MatchString(unit) {
			unit = "unit"
		}
		return name + ": " + price + " per " + unit
	case "subscription":
		count, _ := request["periodCount"].(string)
		unit, _ := request["periodUnit"].(string)
		if hintPeriodPattern.MatchString(count) && (unit == "day" || unit == "week" || unit == "month") {
			if count == "1" {
				return name + ": " + price + " every " + unit
			}
			return name + ": " + price + " every " + count + " " + unit + "s"
		}
	}
	return name
}

// hintChainID reads a JSON number chain ID that is a Tempo chain.
func hintChainID(value any) (int64, bool) {
	var id int64
	switch v := value.(type) {
	case float64:
		id = int64(v)
		if float64(id) != v {
			return 0, false
		}
	case int:
		id = int64(v)
	case int64:
		id = v
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return 0, false
		}
		id = parsed
	default:
		return 0, false
	}
	if id != hintChainMainnet && id != hintChainModerato {
		return 0, false
	}
	return id, true
}

// formatHintUnits formats an integer amount of base units with decimals,
// exactly and without trailing zeros: "1250000" with 6 decimals is "1.25".
func formatHintUnits(amount string, decimals int) string {
	amount = strings.TrimLeft(amount, "0")
	if len(amount) <= decimals {
		amount = strings.Repeat("0", decimals-len(amount)+1) + amount
	}
	whole := amount[:len(amount)-decimals]
	fraction := strings.TrimRight(amount[len(amount)-decimals:], "0")
	if fraction == "" {
		return whole
	}
	return whole + "." + fraction
}

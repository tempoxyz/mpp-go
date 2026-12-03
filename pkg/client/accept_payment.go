package client

import (
	"fmt"
	"math"
	"mime"
	"strconv"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/internal/acceptpayment"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

type paymentPreference = acceptpayment.Entry

func clonePaymentPreferences(preferences PaymentPreferences) PaymentPreferences {
	if preferences == nil {
		return nil
	}
	clone := make(PaymentPreferences, len(preferences))
	for key, quality := range preferences {
		clone[key] = quality
	}
	return clone
}

func resolvePaymentPreferences(methods []Method, configured PaymentPreferences) ([]paymentPreference, string, error) {
	known := make(map[string]struct{}, len(methods))
	preferences := make([]paymentPreference, 0, len(methods))
	for _, method := range methods {
		key := keyForMethod(method)
		name := paymentPreferenceKey(key.name, key.intent)
		if _, _, err := mime.ParseMediaType(name); err != nil {
			return nil, "", fmt.Errorf("mpp: invalid payment method capability %q", name)
		}
		if _, ok := known[name]; ok {
			continue
		}
		known[name] = struct{}{}
		quality := 1.0
		if configuredQuality, ok := configured[name]; ok {
			quality = configuredQuality
		}
		if err := validateQuality(quality); err != nil {
			return nil, "", fmt.Errorf("mpp: invalid payment preference %q: %w", name, err)
		}
		preferences = append(preferences, paymentPreference{
			Method:      key.name,
			Intent:      key.intent,
			Quality:     quality,
			Index:       len(preferences),
			Specificity: 2,
		})
	}
	for key := range configured {
		if _, ok := known[key]; !ok {
			return nil, "", fmt.Errorf("mpp: unknown payment preference %q", key)
		}
	}
	return preferences, serializeAcceptPayment(preferences), nil
}

func parseAcceptPayment(header string) ([]paymentPreference, error) {
	return acceptpayment.ParseClient(header)
}

func bestPaymentPreference(challenge *mpp.Challenge, preferences []paymentPreference) (paymentPreference, bool) {
	return acceptpayment.Best(challenge.Method, challenge.Intent, preferences)
}

func serializeAcceptPayment(preferences []paymentPreference) string {
	entries := make([]string, 0, len(preferences))
	for _, preference := range preferences {
		entry := paymentPreferenceKey(preference.Method, preference.Intent)
		if preference.Quality != 1 {
			entry += ";q=" + formatQuality(preference.Quality)
		}
		entries = append(entries, entry)
	}
	return strings.Join(entries, ", ")
}

func paymentPreferenceKey(method, intent string) string {
	return method + "/" + intent
}

func validateQuality(quality float64) error {
	if math.IsNaN(quality) || math.IsInf(quality, 0) || quality < 0 || quality > 1 {
		return fmt.Errorf("q-value must be between 0 and 1")
	}
	if math.Abs(quality*1000-math.Round(quality*1000)) > 1e-9 {
		return fmt.Errorf("q-value must have at most three decimal places")
	}
	return nil
}

func formatQuality(quality float64) string {
	return strconv.FormatFloat(quality, 'f', -1, 64)
}

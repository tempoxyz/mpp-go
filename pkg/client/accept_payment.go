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

type paymentPreference struct {
	method      string
	intent      string
	quality     float64
	index       int
	specificity int
}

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
			method:      key.name,
			intent:      key.intent,
			quality:     quality,
			index:       len(preferences),
			specificity: 2,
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
	entries, err := acceptpayment.Parse(header)
	if err != nil {
		return nil, err
	}
	preferences := make([]paymentPreference, len(entries))
	for i, entry := range entries {
		preferences[i] = paymentPreferenceFromEntry(entry)
	}
	return preferences, nil
}

func bestPaymentPreference(challenge *mpp.Challenge, preferences []paymentPreference) (paymentPreference, bool) {
	entries := make([]acceptpayment.Entry, len(preferences))
	for i, preference := range preferences {
		entries[i] = acceptpayment.Entry{
			Method:      preference.method,
			Intent:      preference.intent,
			Quality:     preference.quality,
			Index:       preference.index,
			Specificity: preference.specificity,
		}
	}
	entry, ok := acceptpayment.Best(challenge.Method, challenge.Intent, entries)
	if !ok {
		return paymentPreference{}, false
	}
	return paymentPreferenceFromEntry(entry), true
}

func paymentPreferenceFromEntry(entry acceptpayment.Entry) paymentPreference {
	return paymentPreference{
		method:      entry.Method,
		intent:      entry.Intent,
		quality:     entry.Quality,
		index:       entry.Index,
		specificity: entry.Specificity,
	}
}

func serializeAcceptPayment(preferences []paymentPreference) string {
	entries := make([]string, 0, len(preferences))
	for _, preference := range preferences {
		entry := paymentPreferenceKey(preference.method, preference.intent)
		if preference.quality != 1 {
			entry += ";q=" + formatQuality(preference.quality)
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

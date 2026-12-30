// Package acceptpayment parses the Accept-Payment request header (core
// specification, Accept-Payment) and ranks Challenges by it. The client sends
// it from its configured payment preferences; servers order their offers by
// it.
package acceptpayment

import (
	"errors"
	"fmt"
	"mime"
	"sort"
	"strconv"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/internal/authparam"
)

// Entry is one Accept-Payment payment range: a method and intent, either of
// which may be "*", with its q-value and position in the header.
type Entry struct {
	Method  string
	Intent  string
	Quality float64
	// Index is the entry's position in the header.
	Index int
	// Specificity counts the non-wildcard parts (0 to 2).
	Specificity int
}

const maxEntries = 64

// MaxServerHeaderBytes bounds the field value Negotiate parses, so one long
// entry cannot cost more than a short list does. Clients parse their own
// header without it, so a long one still keeps its q=0 opt-outs.
const MaxServerHeaderBytes = 8192

// Parse parses an Accept-Payment field value a server received. It fails on
// an empty value, more than 64 entries, an entry that is not method/intent, or
// an invalid q-value. Empty list elements are ignored (RFC 9110, section 5.6.1).
func Parse(header string) ([]Entry, error) {
	return parse(header, maxEntries)
}

// ParseClient parses a client's own Accept-Payment field value as Parse does,
// without the entry cap: dropping a long header would drop its q=0 opt-outs.
func ParseClient(header string) ([]Entry, error) {
	return parse(header, 0)
}

// parse parses header, failing past limit entries when limit is positive.
func parse(header string, limit int) ([]Entry, error) {
	parts, err := splitHeaderList(header, limit)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(parts))
	for _, part := range parts {
		entry, err := parseEntry(part, len(entries))
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("mpp: empty Accept-Payment header")
	}
	return entries, nil
}

func parseEntry(value string, index int) (Entry, error) {
	capability, parameters, hasParameters := strings.Cut(value, ";")
	method, intent, ok := strings.Cut(strings.TrimSpace(capability), "/")
	method = strings.TrimSpace(method)
	intent = strings.TrimSpace(intent)
	if !ok {
		return Entry{}, fmt.Errorf("mpp: invalid Accept-Payment entry %q", value)
	}
	normalized := method + "/" + intent
	if hasParameters {
		normalized += ";" + parameters
	}
	_, parsedParameters, err := mime.ParseMediaType(normalized)
	if err != nil {
		return Entry{}, fmt.Errorf("mpp: invalid Accept-Payment entry %q: %w", value, err)
	}

	quality := 1.0
	if parameter, ok := parsedParameters["q"]; ok {
		parsed, err := strconv.ParseFloat(parameter, 64)
		if err != nil || !validHeaderQuality(parameter) {
			return Entry{}, fmt.Errorf("mpp: invalid Accept-Payment q-value %q", parameter)
		}
		quality = parsed
	}

	return Entry{
		Method:      method,
		Intent:      intent,
		Quality:     quality,
		Index:       index,
		Specificity: boolInt(method != "*") + boolInt(intent != "*"),
	}, nil
}

// Best returns the entry that applies to an offer of method and intent: the
// most specific matching entry, then the highest q-value, then the first.
// It reports false when no entry matches.
func Best(method, intent string, entries []Entry) (Entry, bool) {
	var best Entry
	found := false
	for _, entry := range entries {
		if entry.Method != "*" && entry.Method != method {
			continue
		}
		if entry.Intent != "*" && entry.Intent != intent {
			continue
		}
		if !found || entry.Specificity > best.Specificity ||
			(entry.Specificity == best.Specificity && entry.Quality > best.Quality) ||
			(entry.Specificity == best.Specificity && entry.Quality == best.Quality && entry.Index < best.Index) {
			best = entry
			found = true
		}
	}
	return best, found
}

// Rank returns the indexes of the offers, each given by method and intent,
// that entries accept, ordered by q-value and then by offer order, as mppx's
// AcceptPayment.rank: an offer no entry matches, or whose best entry has
// q=0, is dropped.
func Rank(n int, offer func(i int) (method, intent string), entries []Entry) []int {
	type ranked struct {
		index   int
		quality float64
	}
	kept := make([]ranked, 0, n)
	for i := range n {
		method, intent := offer(i)
		entry, ok := Best(method, intent, entries)
		if !ok || entry.Quality <= 0 {
			continue
		}
		kept = append(kept, ranked{index: i, quality: entry.Quality})
	}
	sort.SliceStable(kept, func(a, b int) bool { return kept[a].quality > kept[b].quality })
	indexes := make([]int, len(kept))
	for i, k := range kept {
		indexes[i] = k.index
	}
	return indexes
}

// Negotiate returns the indexes of the offers, each given by method and
// intent, a server sends for a request with the Accept-Payment field values:
// those Rank keeps, in its order, as the core specification's Accept-Payment
// section says servers SHOULD and mppx's AcceptPayment.negotiate does. It
// returns every index in offer order when values are absent, malformed,
// longer than MaxServerHeaderBytes or accept no offer.
func Negotiate(n int, offer func(i int) (method, intent string), values []string) []int {
	if joinedSize(values) <= MaxServerHeaderBytes {
		if entries, err := Parse(strings.Join(values, ", ")); err == nil {
			if order := Rank(n, offer, entries); len(order) > 0 {
				return order
			}
		}
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return order
}

// joinedSize returns the length of values joined with ", ".
func joinedSize(values []string) int {
	size := 0
	for i, value := range values {
		if i > 0 {
			size += len(", ")
		}
		size += len(value)
	}
	return size
}

// splitHeaderList splits the comma-separated field value while preserving
// commas in quoted extension parameters. The standard library handles each
// resulting entry with mime.ParseMediaType but does not expose its list scanner.
func splitHeaderList(value string, limit int) ([]string, error) {
	parts, err := authparam.Split(value, func(comma int) int { return comma + 1 }, limit, true)
	switch {
	case errors.Is(err, authparam.ErrTooMany):
		return nil, fmt.Errorf("mpp: too many Accept-Payment entries (maximum %d)", limit)
	case errors.Is(err, authparam.ErrUnterminated):
		return nil, fmt.Errorf("mpp: malformed quoted Accept-Payment parameter")
	}
	return parts, err
}

func validHeaderQuality(value string) bool {
	if value == "0" || value == "1" {
		return true
	}
	whole, fraction, ok := strings.Cut(value, ".")
	if !ok || len(fraction) > 3 {
		return false
	}
	if whole == "0" {
		return allDigits(fraction)
	}
	return whole == "1" && strings.Trim(fraction, "0") == ""
}

func allDigits(value string) bool {
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

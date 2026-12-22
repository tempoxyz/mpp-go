// Package expiring is mppx's src/internal/expiring.ts and the toStored step
// of src/Store.ts for stores that keep a value's expiry with the value: the
// "mppx:expiring" record redisstore and sqlstore write for a Put with a TTL,
// so mppx and mpp-go servers sharing a Redis or SQL backend read each other's
// expiring values.
//
// Store values are strings holding the JSON text mppx stores, so a record
// embeds the value verbatim as raw JSON:
// {"expires":<Unix ms>,"type":"mppx:expiring","value":<value>}, with the keys
// in the order mppx's JSON.stringify writes them.
package expiring

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Type is the type of an expiring record, mppx's 'mppx:expiring'.
const Type = "mppx:expiring"

// Never is the expires of a record that only escapes a value of a record's
// shape put without an expiry, mppx's never (8.64e15, the largest valid
// JavaScript Date), so the record never expires.
const Never int64 = 8_640_000_000_000_000

// Record returns the record for value expiring at expires (Unix
// milliseconds), mppx's toStored for a put with ttlMs. ok is false, and the
// value should be stored as is, when value is not JSON: a record cannot embed
// it, and mppx cannot read it either way.
func Record(value string, expires int64) (record string, ok bool) {
	if !json.Valid([]byte(value)) {
		return value, false
	}
	// A record embeds its value without the whitespace around it, so a value
	// with surrounding whitespace is stored as is to read back as written,
	// unless it has a record's own shape and must be escaped.
	if strings.TrimSpace(value) != value {
		if _, isRecord := parse(value); !isRecord {
			return value, false
		}
	}
	return format(value, expires), true
}

// ownExpiryKey is the context key of WithOwnExpiry.
type ownExpiryKey struct{}

// WithOwnExpiry returns ctx marking a Store.Put with a TTL as coming from a
// writer whose value records its own expiry, which every reader checks,
// mppx's ownExpiry: redisstore and sqlstore then set only their backend's
// expiry and store the value as written (escaped when it has a record's
// shape), so readers that predate expiring records read it unchanged.
func WithOwnExpiry(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownExpiryKey{}, true)
}

// OwnExpiry reports whether ctx carries WithOwnExpiry.
func OwnExpiry(ctx context.Context) bool {
	own, _ := ctx.Value(ownExpiryKey{}).(bool)
	return own
}

// format writes the record for value, which must be JSON, expiring at expires.
func format(value string, expires int64) string {
	return `{"expires":` + strconv.FormatInt(expires, 10) + `,"type":"` + Type + `","value":` + value + "}"
}

// Escape returns what to store for value written without an expiry, mppx's
// escape: value itself, or, when it has a record's shape, a record around it
// that never expires, so reads return it as written.
func Escape(value string) string {
	if _, ok := parse(value); !ok {
		return value
	}
	return format(value, Never)
}

// Unwrap returns a stored value as callers see it, mppx's unwrap: a record's
// value, with ok false once its expires is not after now (in Unix
// milliseconds, as mppx's Date.now()); any other value, including one written
// before records existed, as is.
func Unwrap(stored string, now time.Time) (value string, ok bool) {
	rec, isRecord := parse(stored)
	if !isRecord {
		return stored, true
	}
	if rec.expires <= float64(now.UnixMilli()) {
		return "", false
	}
	return rec.value, true
}

// Expiry reports a record's expires (Unix milliseconds), with ok false for
// any other value and for a record that never expires (Never), as mppx's SQL
// store derives its expires column.
func Expiry(stored string) (expires float64, ok bool) {
	rec, isRecord := parse(stored)
	if !isRecord || rec.expires == float64(Never) {
		return 0, false
	}
	return rec.expires, true
}

// decoded is a parsed record.
type decoded struct {
	expires float64
	value   string
}

// parse decodes stored as a record as loosely as mppx's isExpiring reads one:
// a JSON object whose type is "mppx:expiring", whose expires is a number and
// that has a value member (any JSON, including null). The last of duplicate
// members wins, as in JSON.parse.
func parse(stored string) (decoded, bool) {
	// Cheap reject: every record is a JSON object.
	if !strings.HasPrefix(strings.TrimLeft(stored, " \t\r\n"), "{") {
		return decoded{}, false
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored), &members); err != nil {
		return decoded{}, false
	}
	var typ string
	if raw, ok := members["type"]; !ok || len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &typ) != nil || typ != Type {
		return decoded{}, false
	}
	raw, ok := members["expires"]
	if !ok || len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return decoded{}, false
	}
	var expires float64
	if json.Unmarshal(raw, &expires) != nil {
		return decoded{}, false
	}
	value, ok := members["value"]
	if !ok {
		return decoded{}, false
	}
	return decoded{expires: expires, value: string(value)}, true
}

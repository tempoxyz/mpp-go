package expiring

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRecord(t *testing.T) {
	t.Parallel()
	record, ok := Record(`{"amount":"1"}`, 1_700_000_000_000)
	assert.True(t, ok)
	// mppx's Json.stringify({ expires, type: 'mppx:expiring', value }).
	assert.Equal(t, `{"expires":1700000000000,"type":"mppx:expiring","value":{"amount":"1"}}`, record)

	record, ok = Record(`"v"`, 1)
	assert.True(t, ok)
	assert.Equal(t, `{"expires":1,"type":"mppx:expiring","value":"v"}`, record)

	record, ok = Record("not json", 1)
	assert.False(t, ok, "a value that is not JSON cannot be embedded")
	assert.Equal(t, "not json", record)

	record, ok = Record("{\"amount\":\"1\"}\n", 1)
	assert.False(t, ok, "a record would drop the whitespace around a value")
	assert.Equal(t, "{\"amount\":\"1\"}\n", record)
}

func TestOwnExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assert.False(t, OwnExpiry(ctx))
	assert.True(t, OwnExpiry(WithOwnExpiry(ctx)))
}

func TestEscape(t *testing.T) {
	t.Parallel()
	shaped := `{"expires":1,"type":"mppx:expiring","value":2}`
	// mppx's escape: { expires: never, type: 'mppx:expiring', value }.
	assert.Equal(t, `{"expires":8640000000000000,"type":"mppx:expiring","value":`+shaped+"}", Escape(shaped))
	assert.Equal(t, strconv.FormatInt(Never, 10), "8640000000000000", "JSON.stringify(8.64e15)")
	for _, value := range []string{
		`{"amount":"1"}`, "plain", `"mppx:expiring"`, `{"expires":9000000000000,"type":"mppx:replay"}`,
		`{"expires":"1","type":"mppx:expiring","value":2}`, // expires is not a number
		`{"expires":1,"type":"mppx:expiring"}`,             // no value member
		`{"expires":1,"type":"other","value":2}`,
	} {
		assert.Equal(t, value, Escape(value), "only a record's shape is escaped: %s", value)
	}
}

func TestUnwrap(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1_700_000_000_000)
	tests := []struct {
		name, stored, value string
		ok                  bool
	}{
		{"live record", `{"expires":1700000000001,"type":"mppx:expiring","value":{"amount":"1"}}`, `{"amount":"1"}`, true},
		{"expired record", `{"expires":1700000000000,"type":"mppx:expiring","value":{"amount":"1"}}`, "", false},
		{"fractional expires", `{"expires":1700000000000.5,"type":"mppx:expiring","value":1}`, "1", true},
		{"null value", `{"expires":1700000000001,"type":"mppx:expiring","value":null}`, "null", true},
		{"member order and spacing", ` { "value" : [1, 2], "type": "mppx:expiring", "expires": 1e13 }`, "[1, 2]", true},
		{"escaped record", Escape(`{"expires":1,"type":"mppx:expiring","value":2}`), `{"expires":1,"type":"mppx:expiring","value":2}`, true},
		{"plain JSON", `{"amount":"1"}`, `{"amount":"1"}`, true},
		{"plain text", "v", "v", true},
		{"replay marker", `{"expires":1,"type":"mppx:replay"}`, `{"expires":1,"type":"mppx:replay"}`, true},
	}
	for _, tt := range tests {
		value, ok := Unwrap(tt.stored, now)
		assert.Equal(t, tt.ok, ok, tt.name)
		assert.Equal(t, tt.value, value, tt.name)
	}
}

func TestExpiry(t *testing.T) {
	t.Parallel()
	expires, ok := Expiry(`{"expires":1700000000000,"type":"mppx:expiring","value":1}`)
	assert.True(t, ok)
	assert.Equal(t, 1.7e12, expires)
	_, ok = Expiry(Escape(`{"expires":1,"type":"mppx:expiring","value":2}`))
	assert.False(t, ok, "a record that never expires has no expiry")
	_, ok = Expiry(`{"amount":"1"}`)
	assert.False(t, ok)
}

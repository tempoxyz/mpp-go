package mpp

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestFormatReceiptTimestamp(t *testing.T) {
	t.Parallel()

	format := func(r *Receipt) string {
		t.Helper()
		header, err := FormatReceiptWithError(r)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseReceipt(header)
		if err != nil {
			t.Fatal(err)
		}
		return receiptTimestamp(parsed)
	}
	whole := &Receipt{Status: "success", Method: "tempo", Reference: "0x1", Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	if got := format(whole); got != "2026-01-01T00:00:00Z" {
		t.Errorf("whole second: got %q", got)
	}
	millis := &Receipt{Status: "success", Method: "tempo", Reference: "0x1", Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 123_000_000, time.UTC)}
	if got := format(millis); got != "2026-01-01T00:00:00.123Z" {
		t.Errorf("milliseconds: got %q", got)
	}
	// A parsed receipt keeps the timestamp text it carried.
	raw := base64.RawURLEncoding.EncodeToString([]byte(`{"method":"tempo","reference":"0x1","status":"success","timestamp":"2026-01-29T12:00:30.000+00:00"}`))
	parsed, err := ParseReceipt(raw)
	if err != nil {
		t.Fatal(err)
	}
	header, err := FormatReceiptWithError(parsed)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _ := base64.RawURLEncoding.DecodeString(header)
	if !strings.Contains(string(decoded), `"timestamp":"2026-01-29T12:00:30.000+00:00"`) {
		t.Errorf("parsed timestamp not kept: %s", decoded)
	}
	// Changing Timestamp drops the kept text.
	parsed.Timestamp = whole.Timestamp
	if got := receiptTimestamp(parsed); got != "2026-01-01T00:00:00Z" {
		t.Errorf("changed timestamp: got %q", got)
	}
}

package challengemeta

import (
	"math"
	"testing"
	"time"
)

func TestExpiryGraceLength(t *testing.T) {
	const longest = math.MaxInt64 / int64(time.Millisecond)
	for value, want := range map[string]time.Duration{
		"ms=60000":                time.Minute,
		"ms=0":                    0,
		"ms=007":                  7 * time.Millisecond,
		"ms=99999999999999999999": time.Duration(longest) * time.Millisecond,
		"ms=9223372036854775807":  time.Duration(longest) * time.Millisecond,
		"ms=":                     0,
		"ms=-1":                   0,
		"ms=+1":                   0,
		"ms=1_0":                  0,
		"ms=1.5":                  0,
		"ms=1\n":                  0,
		" ms=1":                   0,
		ExpiryGraceValue:          0,
		LegacyExpiryGraceValue:    0,
		"":                        0,
	} {
		if got := ExpiryGraceLength(map[string]string{ExpiryGraceKey: value}); got != want {
			t.Errorf("ExpiryGraceLength(%q) = %s, want %s", value, got, want)
		}
	}
	if got := ExpiryGraceLength(nil); got != 0 {
		t.Errorf("ExpiryGraceLength(nil) = %s", got)
	}
	if got := ExpiryGraceLengthValue(time.Minute); got != "ms=60000" {
		t.Errorf("ExpiryGraceLengthValue = %q", got)
	}
}

func TestIsReserved(t *testing.T) {
	for _, key := range ReservedKeys {
		if !IsReserved(key) {
			t.Errorf("IsReserved(%q) = false", key)
		}
	}
	for _, key := range []string{"", "_mppx_scope", "plan"} {
		if IsReserved(key) {
			t.Errorf("IsReserved(%q) = true", key)
		}
	}
}

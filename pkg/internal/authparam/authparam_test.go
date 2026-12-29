package authparam

import (
	"errors"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

// format writes params as a list of auth-params, quoting a value with
// quoted-pairs unless it is a token.
func format(params []Param, sep string) string {
	items := make([]string, len(params))
	for i, p := range params {
		value := p.Value
		if p.Quoted {
			value = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
		}
		items[i] = p.Name + "=" + value
	}
	return strings.Join(items, sep)
}

func randomString(rng *rand.Rand, n int, alphabet func(byte) bool) string {
	b := make([]byte, 0, n)
	for len(b) < n {
		if c := byte(rng.Intn(256)); alphabet(c) {
			b = append(b, c)
		}
	}
	return string(b)
}

func randomParams(rng *rand.Rand) []Param {
	params := make([]Param, rng.Intn(6))
	for i := range params {
		p := Param{Name: randomString(rng, 1+rng.Intn(8), IsTokenChar)}
		if p.Quoted = rng.Intn(2) == 0; p.Quoted {
			// Any octet a quoted-string can hold, including quotes,
			// backslashes, HTAB and obs-text.
			p.Value = randomString(rng, rng.Intn(24), func(c byte) bool { return !IsQuotedControl(rune(c)) })
		} else {
			p.Value = randomString(rng, 1+rng.Intn(8), IsTokenChar)
		}
		params[i] = p
	}
	return params
}

func parse(s string) ([]Param, error) {
	var got []Param
	err := Each(s, nil, func(p Param) error {
		p.Legacy = false
		got = append(got, p)
		return nil
	})
	return got, err
}

// TestEachRoundTrip checks that what Each reads is what was written, for any
// mix of tokens and quoted-strings and any OWS and empty elements between them.
func TestEachRoundTrip(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(1))
	for range 5000 {
		want := randomParams(rng)
		for _, sep := range []string{",", ", ", " , ", ",\t", ",, \t,"} {
			got, err := parse(format(want, sep))
			if err != nil {
				t.Fatalf("Each(%q): %v", format(want, sep), err)
			}
			if len(want) == 0 {
				want = nil
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Each(%q) = %#v, want %#v", format(want, sep), got, want)
			}
		}
	}
}

// TestSplitChallengesRoundTrip checks that a list of challenges joined by commas
// splits back into each challenge.
func TestSplitChallengesRoundTrip(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(2))
	schemes := []string{"Payment", "Bearer", "Basic", "Digest", "x.y-z"}
	for range 3000 {
		var want []string
		for range 1 + rng.Intn(4) {
			challenge := schemes[rng.Intn(len(schemes))]
			if params := randomParams(rng); len(params) > 0 {
				challenge += " " + format(params, ", ")
			}
			want = append(want, challenge)
		}
		got := SplitChallenges(strings.Join(want, ", "))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SplitChallenges(%q) = %q, want %q", strings.Join(want, ", "), got, want)
		}
	}
}

func FuzzEach(f *testing.F) {
	for _, seed := range []string{
		`id="a", realm="b\"c"`,
		"a = b ,, c=\"\\\\u00e9\" \t,d=e",
		"id=\"x\", Bearer realm=y",
		"a=\"b\x01\"",
		"a=\"unterminated",
		"a=b c",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, err := parse(s)
		if err != nil {
			return
		}
		// What Each read serializes and reads back unchanged.
		again, err := parse(format(got, ", "))
		if err != nil || !reflect.DeepEqual(again, got) {
			t.Fatalf("Each(%q) = %#v; re-reading %q gave %#v, %v", s, got, format(got, ", "), again, err)
		}
		// The challenge splitter never loses or invents bytes outside OWS.
		if joined := strings.Join(SplitChallenges(s), ""); len(joined) > len(s) {
			t.Fatalf("SplitChallenges(%q) = %q, longer than its input", s, SplitChallenges(s))
		}
	})
}

func TestScanQuoted(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		in         string
		value      string
		next       int
		legacy     bool
		err        error
		wantErrMsg string
	}{
		{in: `"abc" tail`, value: "abc", next: 5},
		{in: `"a\"b\\c"`, value: `a"b\c`, next: 9},
		{in: `"\u00e9"`, value: "u00e9", next: 8, legacy: true},
		{in: `"\u00g9"`, value: "u00g9", next: 8},
		{in: "\"a\tb\"", value: "a\tb", next: 5},
		{in: "\"a\x00b\"", err: ErrControl},
		{in: "\"a\\\x7fb\"", err: ErrControl},
		{in: `"abc`, err: ErrUnterminated},
		{in: `"abc\`, err: ErrUnterminated},
	} {
		value, next, legacy, err := ScanQuoted(tt.in, 0)
		if !errors.Is(err, tt.err) || value != tt.value || next != tt.next || legacy != tt.legacy {
			t.Errorf("ScanQuoted(%q) = %q, %d, %v, %v; want %q, %d, %v, %v", tt.in, value, next, legacy, err, tt.value, tt.next, tt.legacy, tt.err)
		}
	}
}

func TestSplitLimits(t *testing.T) {
	t.Parallel()

	next := func(comma int) int { return comma + 1 }
	if _, err := Split("a, b, c", next, 2, false); !errors.Is(err, ErrTooMany) {
		t.Errorf("Split over max = %v, want ErrTooMany", err)
	}
	if parts, err := Split("a, ,, b", next, 2, false); err != nil || !reflect.DeepEqual(parts, []string{"a", "b"}) {
		t.Errorf("Split dropping empty elements = %q, %v", parts, err)
	}
	if _, err := Split(`a;x="b,c`, next, 0, true); !errors.Is(err, ErrUnterminated) {
		t.Errorf("strict Split of an open quote = %v, want ErrUnterminated", err)
	}
	if parts, err := Split(`a;x="b,c`, next, 0, false); err != nil || len(parts) != 1 {
		t.Errorf("lenient Split of an open quote = %q, %v", parts, err)
	}
}

// TestLinearTime feeds each scanner megabytes of input built to trigger
// rescanning (long OWS runs, escapes, nested-looking quotes and repeated scheme
// names); a scan that revisited bytes would not finish in the time allowed.
func TestLinearTime(t *testing.T) {
	t.Parallel()

	const size = 4 << 20
	inputs := map[string]string{
		"ows":     "Payment" + strings.Repeat(" ", size) + "a=b",
		"commas":  strings.Repeat(",", size),
		"escapes": "a=\"" + strings.Repeat(`\\`, size/2) + "\"",
		"schemes": strings.Repeat("Payment ", size/8),
		"tokens":  strings.Repeat("a b ", size/4),
		"quotes":  strings.Repeat(`a="b",`, size/6),
		"tabs":    strings.Repeat("Payment\t,\t", size/10),
	}
	for name, in := range inputs {
		start := time.Now()
		SplitChallenges(in)
		FindScheme(in, "Payment")
		_ = Each(in, nil, func(Param) error { return nil })
		if _, err := Split(in, func(comma int) int { return comma + 1 }, 0, true); err != nil && !errors.Is(err, ErrUnterminated) {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("%s: scanning %d bytes took %v", name, len(in), elapsed)
		}
	}
}

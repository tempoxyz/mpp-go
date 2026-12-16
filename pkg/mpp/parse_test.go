package mpp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitAuthenticate(t *testing.T) {
	t.Parallel()

	payment := newChallenge("secret", "realm", "tempo", "charge", map[string]any{"amount": "100"}).toAuthenticate("realm")

	tests := []struct {
		name   string
		header string
		want   []string
	}{
		{
			name:   "empty header",
			header: "",
			want:   nil,
		},
		{
			name:   "single payment challenge",
			header: payment,
			want:   []string{payment},
		},
		{
			name:   "merged schemes",
			header: `Bearer realm="example", ` + payment,
			want:   []string{`Bearer realm="example"`, payment},
		},
		{
			name:   "quoted commas stay inside one scheme",
			header: `Digest realm="alpha,beta", nonce="123", ` + payment,
			want:   []string{`Digest realm="alpha,beta", nonce="123"`, payment},
		},
		{
			name:   "escaped quotes do not break splitting",
			header: `Digest realm="alpha\"beta,beta", nonce="123", ` + payment,
			want:   []string{`Digest realm="alpha\"beta,beta", nonce="123"`, payment},
		},
		{
			name: "multiple payment challenges stay separate",
			header: payment + `, ` + newChallenge(
				"secret",
				"realm",
				"stripe",
				"charge",
				map[string]any{"amount": "200"},
			).toAuthenticate("realm"),
			want: []string{
				payment,
				newChallenge("secret", "realm", "stripe", "charge", map[string]any{"amount": "200"}).toAuthenticate("realm"),
			},
		},
		{
			name:   "auth params that look like schemes do not split",
			header: `Digest Bearer="alpha", realm="example", ` + payment,
			want:   []string{`Digest Bearer="alpha", realm="example"`, payment},
		},
		{
			name:   "payment challenge before quoted comma scheme",
			header: payment + `, Digest realm="alpha,beta", nonce="123"`,
			want:   []string{payment, `Digest realm="alpha,beta", nonce="123"`},
		},
		{
			name:   "whitespace around merged header is ignored",
			header: `  ` + payment + `  ,   Bearer token   `,
			want:   []string{payment, `Bearer token`},
		},
		{
			name:   "auth param assignment does not start a new scheme",
			header: `Digest realm="example", token68=abc123, ` + payment,
			want:   []string{`Digest realm="example", token68=abc123`, payment},
		},
		{
			name:   "bare scheme before a comma starts a new scheme",
			header: "Bearer app, ConnectionAuth, " + payment,
			want:   []string{"Bearer app", "ConnectionAuth", payment},
		},
		{
			name:   "bare scheme at the end starts a new scheme",
			header: payment + ", ConnectionAuth",
			want:   []string{payment, "ConnectionAuth"},
		},
		{
			name:   "auth param with whitespace before = does not start a new scheme",
			header: "Digest username=\"alice\", Payment\t=on, realm =\"r\", " + payment,
			want:   []string{"Digest username=\"alice\", Payment\t=on, realm =\"r\"", payment},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := SplitAuthenticate(tt.header)
			if !assert.Equalf(t, tt.want, got,
				"SplitAuthenticate() = %#v, want %#v", got, tt.want) {
				return
			}

		})
	}
}

func TestFindPaymentAuthorization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header string
		want   string
	}{
		{
			name:   "payment only",
			header: "Payment abc123",
			want:   "Payment abc123",
		},
		{
			name:   "merged schemes",
			header: "Bearer token, Payment abc123, Basic xyz",
			want:   "Payment abc123",
		},
		{
			name:   "case insensitive scheme",
			header: "Bearer token, payment abc123",
			want:   "payment abc123",
		},
		{
			name:   "quoted comma before payment",
			header: `Digest realm="alpha,beta", nonce="123", Payment abc123`,
			want:   "Payment abc123",
		},
		{
			name:   "missing payment scheme",
			header: "Bearer token, Basic xyz",
			want:   "",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := FindPaymentAuthorization(tt.header)
			if !assert.Equalf(t, tt.want, got,
				"FindPaymentAuthorization() = %q, want %q", got, tt.want) {
				return
			}

		})
	}
}

func TestFindPaymentAuthorizationStrictRejectsMultiplePaymentCredentials(t *testing.T) {
	t.Parallel()

	_, err := FindPaymentAuthorizationStrict("Bearer token, Payment abc123, Payment def456")
	if !assert.Error(t, err) {
		return
	}
	assert.Contains(t, err.Error(), "multiple Payment credentials")
}

func TestIsMethodName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "lowercase", value: "tempo", want: true},
		{name: "empty", value: "", want: false},
		{name: "uppercase", value: "Tempo", want: false},
		{name: "digit", value: "tempo2", want: false},
		{name: "hyphen", value: "tempo-pay", want: false},
		{name: "underscore", value: "tempo_pay", want: false},
		{name: "dot", value: "tempo.pay", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			{

				got := isMethodName(tt.value)
				if !assert.Equalf(t, tt.want, got,
					"isMethodName(%q) = %t, want %t", tt.value, got, tt.want) {
					return
				}
			}

		})
	}
}

func TestFormatAuthenticateStrict(t *testing.T) {
	t.Parallel()

	challenge := newChallenge(
		"secret",
		"api.example.com",
		"tempo",
		"charge",
		map[string]any{"amount": "100"},
		WithDescription(`Pay "premium" path C:\tempo\api`),
	)

	got, err := challenge.toAuthenticateStrict("api.example.com")
	require.NoError(t, err)
	assert.Equal(t, challenge.toAuthenticate("api.example.com"), got)
	assert.Contains(t, got, `description="Pay \"premium\" path C:\\tempo\\api"`)
}

func TestFormatAuthenticateEscapesUnicodeAsUTF16(t *testing.T) {
	t.Parallel()

	challenge := newChallenge(
		"secret",
		"api.example.com",
		"tempo",
		"charge",
		map[string]any{"amount": "100"},
		WithDescription("Payment — coffee ☕ 😀"),
	)

	header, err := challenge.toAuthenticateStrict("api.example.com")
	require.NoError(t, err)
	assert.Contains(t, header, `description="Payment \u2014 coffee \u2615 \ud83d\ude00"`)

	// Parsers read quoted-pairs, so the escapes come back as plain text.
	parsed, err := ParseChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, "Payment u2014 coffee u2615 ud83dude00", parsed.Description)
}

func TestFormatChallengeRejectsCharactersAboveLatin1InBoundAuthParams(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Challenge)
		param  string
	}{
		{name: "realm", mutate: func(c *Challenge) { c.Realm = "merchant—api.example.com" }, param: "realm"},
		{name: "id", mutate: func(c *Challenge) { c.ID = "ch_—" }, param: "id"},
		{name: "intent", mutate: func(c *Challenge) { c.Intent = "charge😀" }, param: "intent"},
		{name: "digest", mutate: func(c *Challenge) { c.Digest = "sha-256=☕" }, param: "digest"},
		{name: "expires", mutate: func(c *Challenge) { c.Expires = "2026-01-29T12:00:00Z—" }, param: "expires"},
		{name: "replacement character", mutate: func(c *Challenge) { c.Realm = "api\uFFFD.example.com" }, param: "realm"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			challenge := newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "100"})
			tt.mutate(challenge)

			got, err := FormatChallenge(challenge)
			require.ErrorContains(t, err, "invalid "+tt.param+" auth-param: contains characters above U+00FF")
			assert.Empty(t, got)
		})
	}
}

func TestFormatChallengeRoundTripsLatin1Realm(t *testing.T) {
	t.Parallel()

	realm := "café.example.com"
	challenge := newChallenge("secret", realm, "tempo", "charge", map[string]any{"amount": "100"})

	header, err := FormatChallenge(challenge)
	require.NoError(t, err)
	assert.Contains(t, header, `realm="`+realm+`"`)

	parsed, err := ParseChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, realm, parsed.Realm)
	assert.True(t, parsed.VerifyID("secret"))
}

func TestFormatAuthenticatePreservesRawLatin1Bytes(t *testing.T) {
	t.Parallel()

	description := string([]byte{'c', 'a', 'f', 0xe9})
	challenge := newChallenge(
		"secret",
		"api.example.com",
		"tempo",
		"charge",
		map[string]any{"amount": "100"},
		WithDescription(description),
	)

	header, err := challenge.toAuthenticateStrict("api.example.com")
	require.NoError(t, err)
	assert.Contains(t, header, `description="`+description+`"`)

	parsed, err := ParseChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, description, parsed.Description)
}

func TestFormatAuthenticateRejectsExpandedHeaderAboveLimit(t *testing.T) {
	t.Parallel()

	challenge := newChallenge(
		"secret",
		"api.example.com",
		"tempo",
		"charge",
		map[string]any{"amount": "100"},
		WithDescription(strings.Repeat("😀", 1400)),
	)

	header, err := challenge.toAuthenticateStrict("api.example.com")
	require.ErrorContains(t, err, "exceeds maximum size")
	assert.Empty(t, header)
	assert.Empty(t, challenge.toAuthenticate("api.example.com"))
}

func TestParseChallengeReadsQuotedPairs(t *testing.T) {
	t.Parallel()

	// RFC 9110 quoted-pair: a backslash quotes the next octet and \uXXXX is
	// not an escape.
	tests := []struct {
		name    string
		escaped string
		want    string
	}{
		{name: "bmp", escaped: `em dash \u2014 and coffee \u2615`, want: "em dash u2014 and coffee u2615"},
		{name: "astral", escaped: `grinning \ud83d\ude00 face`, want: "grinning ud83dude00 face"},
		{name: "raw latin-1", escaped: "café naïve", want: "café naïve"},
		{name: "raw utf-8", escaped: "em dash — here", want: "em dash — here"},
		{name: "lone surrogate", escaped: `lone \ud83d here`, want: "lone ud83d here"},
		{name: "doubled backslash", escaped: `not an escape \\u2014`, want: `not an escape \u2014`},
		{name: "truncated escape", escaped: `short \u12 tail`, want: "short u12 tail"},
		{name: "ASCII escape", escaped: `api\u0061`, want: "apiu0061"},
		{name: "escaped quote", escaped: `say \"hi\"`, want: `say "hi"`},
		{name: "escaped letter", escaped: `\a\b\c`, want: "abc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			header := `Payment id="ch_1", realm="api.example.com", method="tempo", intent="charge", ` +
				`request="eyJhbW91bnQiOiIxMDAifQ", description="` + tt.escaped + `"`
			got, err := ParseChallenge(header)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Description)
		})
	}
}

func TestParseChallengeUnicodeEscapeInRealmIsQuotedPair(t *testing.T) {
	t.Parallel()

	header := `Payment id="ch_unicode_realm", realm="merchant\u2014api.example.com", method="tempo", intent="charge", request="e30"`
	got, err := ParseChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, "merchantu2014api.example.com", got.Realm)
}

func TestParseChallengeFlagsLegacyUnicodeEscapeInBoundAuthParams(t *testing.T) {
	t.Parallel()

	// Older servers wrote characters above U+00FF in auth-params as \uXXXX.
	// ParseChallenge reads them as quoted-pairs and flags the challenge when
	// an ID-bound auth-param held one, so clients refuse to pay it.
	tests := []struct {
		name        string
		realm       string
		description string
		extra       string
		want        bool
	}{
		{name: "latin-1 escape in realm", realm: `caf\u00e9.example.com`, want: true},
		{name: "em dash escape in realm", realm: `merchant\u2014api.example.com`, want: true},
		{name: "uppercase hex in realm", realm: `caf\u00E9.example.com`, want: true},
		{name: "escaped quote in realm", realm: `api.\"example.com`, want: false},
		{name: "escaped backslash in realm", realm: `api.\\example.com`, want: false},
		{name: "escaped backslash before u in realm", realm: `api\\u2014.example.com`, want: false},
		{name: "truncated escape in realm", realm: `api\u12.example.com`, want: false},
		{name: "non-hex escape in realm", realm: `api\u12g4.example.com`, want: false},
		{name: "escape in description only", realm: "api.example.com", description: `Payment \u2014 coffee`, want: false},
		{name: "no escape", realm: "api.example.com", want: false},
		{name: "escape in unknown extension only", realm: "api.example.com", extra: `, x-display="\u2014"`, want: false},
		{name: "escape in digest", realm: "api.example.com", extra: `, digest="sha-256=\u00e9"`, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			header := `Payment id="ch_1", realm="` + tt.realm + `", method="tempo", intent="charge", request="e30"`
			if tt.description != "" {
				header += `, description="` + tt.description + `"`
			}
			header += tt.extra
			got, err := ParseChallenge(header)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.LegacyUnicodeEscape())
		})
	}
}

func TestParseChallengeFlagsLegacyUnicodeEscapeInID(t *testing.T) {
	t.Parallel()

	got, err := ParseChallenge(`Payment id="ch\u00e9", realm="api.example.com", method="tempo", intent="charge", request="e30"`)
	require.NoError(t, err)
	assert.True(t, got.LegacyUnicodeEscape())
}

func TestParseChallengeDoesNotFlagQuotedPairInMethodName(t *testing.T) {
	t.Parallel()

	// A method name is lowercase ASCII, which older servers never escaped,
	// so "\uabcd" is a quoted-pair spelling of the method "uabcd".
	got, err := ParseChallenge(`Payment id="ch_1", realm="api.example.com", method="\uabcd", intent="charge", request="e30"`)
	require.NoError(t, err)
	assert.Equal(t, "uabcd", got.Method)
	assert.False(t, got.LegacyUnicodeEscape())
	header, err := FormatChallenge(got)
	require.NoError(t, err)
	assert.Contains(t, header, `method="uabcd"`)
}

func TestLegacyUnicodeEscapeIsNotPartOfTheWireForm(t *testing.T) {
	t.Parallel()

	legacy, err := ParseChallenge(`Payment id="ch_1", realm="caf\u00e9.example.com", method="tempo", intent="charge", request="e30"`)
	require.NoError(t, err)
	plain, err := ParseChallenge(`Payment id="ch_1", realm="cafu00e9.example.com", method="tempo", intent="charge", request="e30"`)
	require.NoError(t, err)
	require.True(t, legacy.LegacyUnicodeEscape())
	require.False(t, plain.LegacyUnicodeEscape())

	legacyJSON, err := json.Marshal(legacy)
	require.NoError(t, err)
	plainJSON, err := json.Marshal(plain)
	require.NoError(t, err)
	assert.JSONEq(t, string(plainJSON), string(legacyJSON))

	// Formatting fails closed: the header it would write reparses as an
	// ordinary offer.
	_, err = FormatChallenge(legacy)
	require.ErrorIs(t, err, ErrLegacyUnicodeEscapedChallenge)
	_, err = FormatChallenge(plain)
	require.NoError(t, err)
	assert.Equal(t, plain.ToEcho(), legacy.ToEcho())
	assert.False(t, (*Challenge)(nil).LegacyUnicodeEscape())
}

func TestFormatAuthenticateStrictRejectsLossyJCSRequest(t *testing.T) {
	t.Parallel()

	challenge := &Challenge{
		ID:      "challenge-id",
		Method:  "tempo",
		Intent:  "charge",
		Request: map[string]any{"amount": json.Number("1234567890123456789")},
	}
	_, err := challenge.toAuthenticateStrict("api.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid challenge request")
	assert.Empty(t, challenge.toAuthenticate("api.example.com"))
}

func TestFormatAuthenticateStrictRejectsCRLF(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		realm   string
		mutate  func(*Challenge)
		wantErr string
	}{
		{
			name:    "realm line feed",
			realm:   "api.example.com\nnext",
			wantErr: "realm auth-param",
		},
		{
			name: "id carriage return",
			mutate: func(c *Challenge) {
				c.ID = "challenge\rid"
			},
			wantErr: "id auth-param",
		},
		{
			name: "description crlf",
			mutate: func(c *Challenge) {
				c.Description = "Line one\r\nLine two"
			},
			wantErr: "description auth-param",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			challenge := newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "100"})
			if tt.mutate != nil {
				tt.mutate(challenge)
			}
			realm := "api.example.com"
			if tt.realm != "" {
				realm = tt.realm
			}

			got, err := challenge.toAuthenticateStrict(realm)
			require.Error(t, err, "toAuthenticateStrict() = %q", got)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "CR or LF")
		})
	}
}

func TestFormatAuthenticateStrictRejectsEmptyRequiredAuthParams(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*Challenge)
		wantErr string
	}{
		{
			name:    "empty id",
			mutate:  func(c *Challenge) { c.ID = "" },
			wantErr: "mpp: missing required id auth-param",
		},
		{
			name:    "empty method",
			mutate:  func(c *Challenge) { c.Method = "" },
			wantErr: "mpp: missing required method auth-param",
		},
		{
			name:    "empty intent",
			mutate:  func(c *Challenge) { c.Intent = "" },
			wantErr: "mpp: missing required intent auth-param",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			challenge := newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "100"})
			tt.mutate(challenge)

			got, err := challenge.toAuthenticateStrict("api.example.com")
			require.Error(t, err, "toAuthenticateStrict() = %q", got)
			assert.EqualError(t, err, tt.wantErr)
			assert.Empty(t, got)
		})
	}
}

func TestFormatAuthenticateAlwaysEncodesRequest(t *testing.T) {
	t.Parallel()

	// request is a required auth-param, but it can never be empty: an absent
	// request object encodes to the empty JSON object. Assert that invariant so
	// the required-field guard on "request" cannot be reached by accident.
	challenge := &Challenge{ID: "ch_1", Method: "tempo", Intent: "charge"}

	got, err := challenge.toAuthenticateStrict("api.example.com")
	require.NoError(t, err)
	assert.Contains(t, got, `request="e30"`)
}

func TestFormatAuthenticateStrictDropsEmptyOptionalAuthParams(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Challenge)
		absent string
	}{
		{
			name:   "empty digest",
			mutate: func(c *Challenge) { c.Digest = "" },
			absent: "digest=",
		},
		{
			name:   "empty expires",
			mutate: func(c *Challenge) { c.Expires = "" },
			absent: "expires=",
		},
		{
			name:   "empty description",
			mutate: func(c *Challenge) { c.Description = "" },
			absent: "description=",
		},
		{
			name:   "nil opaque",
			mutate: func(c *Challenge) { c.Opaque = nil },
			absent: "opaque=",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			challenge := newChallenge("secret", "api.example.com", "tempo", "charge",
				map[string]any{"amount": "100"},
				WithDigest("sha-256=X48E9qOokqqrvdts8nOJRJN3OWDUoyWxBf7kbu9DBPE="),
				WithExpires("2026-01-29T12:05:00Z"),
				WithDescription("API access payment required"),
				WithMeta(map[string]string{"trace": "123"}),
			)
			tt.mutate(challenge)

			got, err := challenge.toAuthenticateStrict("api.example.com")
			require.NoError(t, err)
			assert.NotContains(t, got, tt.absent)

			// The remaining challenge is still complete and parseable.
			parsed, err := ParseChallenge(got)
			require.NoError(t, err)
			assert.Equal(t, challenge.ID, parsed.ID)
		})
	}
}

func TestFormatAuthenticateLenientKeepsDroppingEmptyAuthParams(t *testing.T) {
	t.Parallel()

	// The lenient formatter returns only a string, so callers cannot observe an
	// error. Its behavior must stay unchanged: empty auth-params are dropped.
	challenge := newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{"amount": "100"})
	challenge.ID = ""

	got := challenge.toAuthenticate("")

	assert.Equal(t, `Payment method="tempo", intent="charge", request="eyJhbW91bnQiOiIxMDAifQ"`, got)
	assert.NotContains(t, got, "id=")
	assert.NotContains(t, got, "realm=")
}

func TestFormatAuthenticateStripsCRLF(t *testing.T) {
	t.Parallel()

	challenge := newChallenge("secret", "api.example.com", "tempo", "charge",
		map[string]any{"amount": "100"},
		WithDescription("Line one\r\nX-Injected: pwned"))

	got := challenge.toAuthenticate("api.example.com")

	// The non-strict formatter must never emit CR or LF; otherwise the value
	// could split the HTTP response when written to a header.
	assert.NotContains(t, got, "\r", "header value must not contain CR")
	assert.NotContains(t, got, "\n", "header value must not contain LF")

	// The result must still be a well-formed, parseable challenge.
	parsed, err := ParseChallenge(got)
	require.NoError(t, err)
	assert.NotContains(t, parsed.Description, "\r")
	assert.NotContains(t, parsed.Description, "\n")
}

func TestParseChallenge(t *testing.T) {
	t.Parallel()

	minimal := newChallenge("secret", "api.example.com", "tempo", "charge", nil)
	minimal.Request = map[string]any{}
	optional := newChallenge(
		"secret",
		"api.example.com",
		"tempo",
		"charge",
		map[string]any{"amount": "100", "currency": "0xabc"},
		WithExpires("2026-01-01T00:00:00.000Z"),
		WithDigest("sha-256=:abc123:"),
		WithDescription("Pay for API access"),
		WithMeta(map[string]string{"trace": "123", "route": "paid"}),
		WithHeader(HeaderPaymentAuthorization),
	)

	tests := []struct {
		name    string
		header  string
		want    *Challenge
		wantErr string
	}{
		{
			name:   "roundtrip with empty request",
			header: minimal.toAuthenticate("api.example.com"),
			want:   minimal,
		},
		{
			name:   "roundtrip with optional fields",
			header: optional.toAuthenticate("api.example.com"),
			want:   optional,
		},
		{
			name: "unescaped quotes in description",
			header: `Payment id="ch_special", realm="api.example.com", method="tempo", intent="charge", ` +
				`request="eyJhbW91bnQiOiIxMDAifQ", description="Payment for "Premium" service — 50% off!"`,
			want: &Challenge{
				ID:          "ch_special",
				Method:      "tempo",
				Intent:      "charge",
				Request:     map[string]any{"amount": "100"},
				Realm:       "api.example.com",
				RequestB64:  "eyJhbW91bnQiOiIxMDAifQ",
				Description: "Payment for ",
			},
		},
		{
			name:    "invalid scheme",
			header:  `Bearer realm="api.example.com"`,
			wantErr: `expected Payment scheme`,
		},
		{
			name:    "missing required fields",
			header:  `Payment id="abc", method="tempo", intent="charge"`,
			wantErr: `missing required challenge fields`,
		},
		{
			name:    "invalid uppercase method",
			header:  `Payment id="abc", realm="api.example.com", method="Tempo", intent="charge", request="e30"`,
			wantErr: `invalid challenge method`,
		},
		{
			name:    "invalid method with digit",
			header:  `Payment id="abc", realm="api.example.com", method="tempo2", intent="charge", request="e30"`,
			wantErr: `invalid challenge method`,
		},
		{
			name:    "invalid punctuated method",
			header:  `Payment id="abc", realm="api.example.com", method="tempo-pay", intent="charge", request="e30"`,
			wantErr: `invalid challenge method`,
		},
		{
			name:    "duplicate auth params",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", intent="session", request="e30"`,
			wantErr: `duplicate auth-param`,
		},
		{
			name:   "mixed-case auth param names",
			header: `Payment ID="abc", Realm="api.example.com", METHOD="tempo", Intent="charge", Request="e30"`,
			want: &Challenge{
				ID:         "abc",
				Method:     "tempo",
				Intent:     "charge",
				Request:    map[string]any{},
				Realm:      "api.example.com",
				RequestB64: "e30",
			},
		},
		{
			name:    "case-variant duplicate auth params",
			header:  `Payment id="abc", ID="def", realm="api.example.com", method="tempo", intent="charge", request="e30"`,
			wantErr: `duplicate auth-param "ID"`,
		},
		{
			name:    "unterminated quoted auth param",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30", opaque="unterminated`,
			wantErr: `unterminated quoted auth-param`,
		},
		{
			name:    "malformed auth param key",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30", =="bad"`,
			wantErr: `malformed auth-param`,
		},
		{
			name:    "malformed trailing auth param",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30", expires`,
			wantErr: `malformed auth-param`,
		},
		{
			name:    "missing comma between auth params",
			header:  `Payment id="abc" realm="api.example.com", method="tempo", intent="charge", request="e30"`,
			wantErr: `malformed auth-param separator`,
		},
		{
			name:    "invalid request encoding",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="not-base64"`,
			wantErr: `invalid request field`,
		},
		{
			name:    "invalid credential header name",
			header:  `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30", header="not a header"`,
			wantErr: `unsupported credential header`,
		},
		{
			name: "omits default authorization header",
			header: newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{}, WithHeader(HeaderAuthorization)).
				toAuthenticate("api.example.com"),
			want: newChallenge("secret", "api.example.com", "tempo", "charge", map[string]any{}),
		},
		{
			name:    "header too large",
			header:  "Payment " + strings.Repeat("a", maxHeaderPayload),
			wantErr: `WWW-Authenticate header exceeds maximum size`,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, parse := range []struct {
				name string
				fn   func(string) (*Challenge, error)
			}{
				{name: "ParseChallenge", fn: ParseChallenge},
			} {
				got, err := parse.fn(tt.header)
				if tt.wantErr != "" {
					if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), tt.wantErr),
						"%s() error = %v, want substring %q", parse.name, err, tt.wantErr) {
						return
					}

					continue
				}
				if !assert.NoErrorf(t, err,
					"%s() unexpected error: %v", parse.name, err) {
					return
				}

				assertChallengeEqual(t, got, tt.want)
				if !assert.NotNilf(t, got.Request,
					"%s() returned nil Request, want empty object", parse.name) {
					return
				}

			}
		})
	}
}

func TestParseCredential(t *testing.T) {
	t.Parallel()

	credential := &Credential{
		Challenge: ChallengeEcho{
			ID:      "challenge-id",
			Realm:   "api.example.com",
			Method:  "tempo",
			Intent:  "charge",
			Request: b64EncodeAny(map[string]any{"amount": "100", "currency": "0xabc"}),
			Opaque:  map[string]string{"trace": "123", "route": "paid"},
		},
		Payload: map[string]any{"type": "hash", "hash": "0xabc123"},
		Source:  "did:pkh:eip155:42431:0x1234",
	}

	headerCredential := &Credential{
		Challenge: ChallengeEcho{
			ID:      "challenge-id",
			Realm:   "api.example.com",
			Method:  "tempo",
			Intent:  "charge",
			Request: b64EncodeAny(map[string]any{"amount": "100", "currency": "0xabc"}),
			Header:  HeaderPaymentAuthorization,
		},
		Payload: map[string]any{"type": "hash", "hash": "0xabc123"},
	}

	tests := []struct {
		name    string
		header  string
		want    *Credential
		wantErr string
	}{
		{
			name:   "roundtrip payment credential",
			header: credential.toAuthorization(),
			want:   credential,
		},
		{
			name:   "roundtrip preserves credential header",
			header: headerCredential.toAuthorization(),
			want:   headerCredential,
		},
		{
			name:    "merged authorization header",
			header:  `Digest realm="alpha,beta", nonce="123", ` + credential.toAuthorization(),
			wantErr: `expected Payment scheme`,
		},
		{
			name:    "multiple payment credentials",
			header:  credential.toAuthorization() + ", " + credential.toAuthorization(),
			wantErr: `single base64url token`,
		},
		{
			name:    "missing payment scheme",
			header:  "Bearer token",
			wantErr: `expected Payment scheme`,
		},
		{
			name:    "missing challenge object",
			header:  "Payment " + b64EncodeAny(map[string]any{"payload": map[string]any{}}),
			wantErr: `credential missing required field: challenge`,
		},
		{
			name:    "challenge must be object",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": "not-an-object", "payload": map[string]any{}}),
			wantErr: `credential challenge must be an object`,
		},
		{
			name:    "missing payload",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "tempo", "intent": "charge", "request": "e30"}}),
			wantErr: `credential missing required field: payload`,
		},
		{
			name:    "missing echoed challenge id",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"method": "tempo", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `credential challenge missing required field: id`,
		},
		{
			name:    "missing echoed challenge realm",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "tempo", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `credential challenge missing required field: realm`,
		},
		{
			name:    "null echoed challenge realm",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "realm": nil, "method": "tempo", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `credential challenge missing required field: realm`,
		},
		{
			name:   "empty echoed challenge realm",
			header: "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "realm": "", "method": "tempo", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			want:   &Credential{Challenge: ChallengeEcho{ID: "abc", Method: "tempo", Intent: "charge", Request: "e30"}, Payload: map[string]any{}},
		},
		{
			name:    "invalid uppercase method",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "Tempo", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `invalid credential challenge method`,
		},
		{
			name:    "invalid method with digit",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "tempo2", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `invalid credential challenge method`,
		},
		{
			name:    "invalid punctuated method",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "tempo-pay", "intent": "charge", "request": "e30"}, "payload": map[string]any{}}),
			wantErr: `invalid credential challenge method`,
		},
		{
			name:    "invalid opaque encoding",
			header:  "Payment " + b64EncodeAny(map[string]any{"challenge": map[string]any{"id": "abc", "method": "tempo", "intent": "charge", "request": "e30", "realm": "api.example.com", "opaque": "not-base64"}, "payload": map[string]any{}}),
			wantErr: `invalid credential opaque field`,
		},
		{
			name:    "authorization header too large",
			header:  "Payment " + strings.Repeat("a", maxAuthorizationPayload),
			wantErr: `Authorization header exceeds maximum size`,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, parse := range []struct {
				name string
				fn   func(string) (*Credential, error)
			}{
				{name: "ParseCredential", fn: ParseCredential},
			} {
				got, err := parse.fn(tt.header)
				if tt.wantErr != "" {
					if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), tt.wantErr),
						"%s() error = %v, want substring %q", parse.name, err, tt.wantErr) {
						return
					}

					continue
				}
				if !assert.NoErrorf(t, err,
					"%s() unexpected error: %v", parse.name, err) {
					return
				}

				assertCredentialEqual(t, got, tt.want)
			}
		})
	}
}

func assertChallengeEqual(t *testing.T, got, want *Challenge) {
	t.Helper()

	if got == nil || want == nil {
		if !assert.Equalf(t, want, got,
			"challenge mismatch: got %#v want %#v", got, want) {
			return
		}

		return
	}
	if !assert.Falsef(t, got.ID != want.ID || got.Realm != want.Realm || got.Method != want.Method || got.Intent != want.Intent,
		"challenge identity mismatch: got %#v want %#v", got, want) {
		return
	}
	if !assert.Falsef(t, got.RequestB64 != want.RequestB64 || got.Digest != want.Digest || got.Expires != want.Expires || got.Description != want.Description,
		"challenge metadata mismatch: got %#v want %#v", got, want) {
		return
	}
	if !assert.Truef(t, JSONEqual(got.Request, want.Request),
		"challenge request mismatch: got %#v want %#v", got.Request, want.Request) {
		return
	}
	if !assert.Equalf(t, want.Opaque, got.Opaque,
		"challenge opaque mismatch: got %#v want %#v", got.Opaque, want.Opaque) {
		return
	}
	if !assert.Equalf(t, want.Header, got.Header,
		"challenge header mismatch: got %q want %q", got.Header, want.Header) {
		return
	}

}

func assertCredentialEqual(t *testing.T, got, want *Credential) {
	t.Helper()

	if got == nil || want == nil {
		if !assert.Equalf(t, want, got,
			"credential mismatch: got %#v want %#v", got, want) {
			return
		}

		return
	}
	if !assert.Equalf(t, want.Source, got.Source,
		"credential source mismatch: got %q want %q", got.Source, want.Source) {
		return
	}
	if !assert.Equalf(t, want.Challenge, got.Challenge,
		"credential challenge mismatch: got %#v want %#v", got.Challenge, want.Challenge) {
		return
	}
	if !assert.Truef(t, JSONEqual(got.Payload, want.Payload),
		"credential payload mismatch: got %#v want %#v", got.Payload, want.Payload) {
		return
	}

}

func TestB64DecodePreservesLargeIntegers(t *testing.T) {
	// The challenge ID is an HMAC over the re-encoded request, so a decode that
	// cannot reproduce the digits it was given cannot reproduce the ID either.
	for _, literal := range []string{
		"9007199254740991",    // 2^53-1, the largest float64-exact integer
		"9007199254740993",    // 2^53+1
		"1234567890123456789", // ~1.23 tokens on an 18-decimal asset
		"18446744073709551615",
	} {
		encoded := b64EncodeAny(map[string]any{"amount": json.RawMessage(literal)})
		decoded, err := B64Decode(encoded)
		require.NoError(t, err)
		assert.Equal(t, literal, fmt.Sprint(decoded["amount"]),
			"amount %s must survive a decode without being rounded through float64", literal)
	}
}

func TestB64DecodeRejectsTrailingJSON(t *testing.T) {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(`{"amount":1}{"amount":2}`))

	_, err := B64Decode(encoded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected trailing data")
}

func TestIssuedChallengeVerifiesAfterWireRoundTrip(t *testing.T) {
	const (
		secret = "0123456789abcdef0123456789abcdef"
		realm  = "api"
	)

	// A challenge with JCS-safe integer values must verify after a round trip
	// through the WWW-Authenticate header.
	for _, amount := range []int64{
		1000,
		9007199254740991,
	} {
		request := map[string]any{"amount": amount, "asset": "usdc"}
		issued := newChallenge(secret, realm, "tempo", "charge", request)

		parsed, err := ParseChallenge(issued.toAuthenticate(realm))
		require.NoError(t, err)
		assert.True(t, parsed.verify(secret, realm),
			"challenge for amount %d was issued by this server and must verify", amount)
	}
}

func TestParseChallengeRequiresCommaSeparatedTokenAuthParams(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		header string
	}{
		{name: "params without commas", header: `Payment method="tempo" realm="api" intent="charge" request="e30" id="a"`},
		{name: "text after a closing quote", header: `Payment id="a", method="tempo", intent="charge", request="e30", realm="p"ay.example.com:8443"`},
		{name: "unquoted value followed by another param without a comma", header: `Payment id="a", method=tempo realm="api", intent="charge", request="e30"`},
		{name: "unquoted value with a non-token character", header: `Payment id="a", realm=api/v1, method="tempo", intent="charge", request="e30"`},
		{name: "empty unquoted value", header: `Payment id="a", realm=, method="tempo", intent="charge", request="e30"`},
		{name: "unquoted description with a space", header: `Payment id="a", realm="api", method="tempo", intent="charge", description=two words, request="e30"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseChallenge(tt.header)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "malformed auth-param")
			}
		})
	}
}

func TestParseChallengeReadsTokenValuesWithOWSAroundCommas(t *testing.T) {
	t.Parallel()

	got, err := ParseChallenge("Payment id=a ,realm=api.example.com ,  method=tempo,intent=charge , request=e30 ")
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, "a", got.ID)
	assert.Equal(t, "api.example.com", got.Realm)
	assert.Equal(t, "tempo", got.Method)
	assert.Equal(t, "charge", got.Intent)
}

func TestChallengesFromHeadersBesideOtherSchemes(t *testing.T) {
	t.Parallel()

	for _, header := range []string{
		`Payment id="a", realm="api", method="tempo", intent="charge", request="e30", Basic realm="x"`,
		`Basic realm="x", Payment id="a", realm="api", method="tempo", intent="charge", request="e30"`,
		`Payment id=a, realm=api, method=tempo, intent=charge, request=e30, Bearer token68==`,
	} {
		var found *Challenge
		for _, part := range SplitAuthenticate(header) {
			if c, err := ParseChallenge(part); err == nil {
				found = c
			}
		}
		if assert.NotNilf(t, found, "no Payment challenge in %q", header) {
			assert.Equal(t, "a", found.ID)
			assert.Equal(t, "api", found.Realm)
		}
	}
}

func TestChallengeExpiresRequiresRFC3339(t *testing.T) {
	for _, raw := range []string{
		`Payment id="ch_1", realm="api.example.com", method="tempo", intent="charge", request="e30", expires="Wed, 15 Jan 2025 12:05:00 GMT"`,
		`Payment id="ch_1", realm="api.example.com", method="tempo", intent="charge", request="e30", expires="1736942700"`,
	} {
		_, err := ParseChallenge(raw)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid expires")
	}

	ch := &Challenge{
		ID:      "ch_1",
		Realm:   "api.example.com",
		Method:  "tempo",
		Intent:  "charge",
		Request: map[string]any{},
		Expires: "15 January 2025",
	}
	_, err := FormatChallenge(ch)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid expires")
}

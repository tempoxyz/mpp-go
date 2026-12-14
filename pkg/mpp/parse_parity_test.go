package mpp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseChallengeFindsPaymentAmongOtherSchemes(t *testing.T) {
	t.Parallel()

	payment := `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30"`
	tests := []struct {
		name   string
		header string
	}{
		{name: "after Basic", header: `Basic realm="x", ` + payment},
		{name: "after Bearer", header: `Bearer realm="api", ` + payment},
		{name: "before Bearer", header: payment + `, Bearer realm="fallback"`},
		{name: "before Basic", header: payment + `, Basic realm="x"`},
		{name: "before token68", header: payment + `, Bearer token68==`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := ParseChallenge(tt.header)
			require.NoError(t, err)
			assert.Equal(t, "abc", c.ID)
			assert.Equal(t, "api.example.com", c.Realm)
			assert.Equal(t, "tempo", c.Method)
			assert.Equal(t, "charge", c.Intent)
		})
	}
}

func TestParseChallengeRejectsMalformedSuffix(t *testing.T) {
	t.Parallel()

	payment := `Payment id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30"`
	for _, suffix := range []string{
		`, header : "Payment-Authorization"`,
		`, header ; x`,
		`, header "x"`,
	} {
		_, err := ParseChallenge(payment + suffix)
		assert.ErrorContains(t, err, "malformed auth-param", suffix)
	}
}

func TestParseChallengeIgnoresPaymentInsideQuotes(t *testing.T) {
	t.Parallel()

	_, err := ParseChallenge(`Basic realm="Payment id=x"`)
	assert.ErrorContains(t, err, "expected Payment scheme")
}

func TestEmptyRealmRoundTrips(t *testing.T) {
	t.Parallel()

	c := newChallenge("secret", "", "tempo", "charge", map[string]any{"amount": "1"})
	header, err := FormatChallenge(c)
	require.NoError(t, err)
	assert.Contains(t, header, `realm=""`)

	parsed, err := ParseChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, "", parsed.Realm)
	assert.True(t, parsed.VerifyID("secret"))

	data, err := json.Marshal(c)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"realm":""`)

	echo, err := json.Marshal(c.ToEcho())
	require.NoError(t, err)
	assert.Contains(t, string(echo), `"realm":""`)

	cred, err := ParseCredential("Payment " + b64EncodeAny(map[string]any{
		"challenge": map[string]any{"id": "abc", "realm": "", "method": "tempo", "intent": "charge", "request": "e30"},
		"payload":   map[string]any{},
	}))
	require.NoError(t, err)
	assert.Equal(t, "", cred.Challenge.Realm)
}

func TestParseChallengeStillRequiresRealm(t *testing.T) {
	t.Parallel()

	_, err := ParseChallenge(`Payment id="abc", method="tempo", intent="charge", request="e30"`)
	assert.ErrorContains(t, err, "realm")
}

func TestParseCredentialRejectsNonStringChallengeFields(t *testing.T) {
	t.Parallel()

	base := func() map[string]any {
		return map[string]any{"id": "abc", "realm": "api.example.com", "method": "tempo", "intent": "charge", "request": "e30"}
	}
	tests := []struct {
		name    string
		field   string
		value   any
		wantErr string
	}{
		{name: "id array", field: "id", value: []any{"abc"}, wantErr: "id must be a string"},
		{name: "realm number", field: "realm", value: 1, wantErr: "realm must be a string"},
		{name: "method object", field: "method", value: map[string]any{}, wantErr: "method must be a string"},
		{name: "intent bool", field: "intent", value: true, wantErr: "intent must be a string"},
		{name: "expires bool", field: "expires", value: true, wantErr: "expires must be a string"},
		{name: "digest number", field: "digest", value: 1, wantErr: "digest must be a string"},
		{name: "description array", field: "description", value: []any{"x"}, wantErr: "description must be a string"},
		{name: "opaque number", field: "opaque", value: 1, wantErr: "opaque must be a string"},
		{name: "opaque array", field: "opaque", value: []any{"x"}, wantErr: "opaque must be a string"},
		{name: "opaque object with number", field: "opaque", value: map[string]any{"k": 1}, wantErr: "opaque must be a string"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			challenge := base()
			challenge[tt.field] = tt.value
			_, err := ParseCredential("Payment " + b64EncodeAny(map[string]any{"challenge": challenge, "payload": map[string]any{}}))
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestParseCredentialAcceptsNullOptionalChallengeFields(t *testing.T) {
	t.Parallel()

	cred, err := ParseCredential("Payment " + b64EncodeAny(map[string]any{
		"challenge": map[string]any{
			"id": "abc", "realm": "api.example.com", "method": "tempo", "intent": "charge", "request": "e30",
			"expires": nil, "digest": nil, "description": nil, "opaque": nil,
		},
		"payload": map[string]any{},
	}))
	require.NoError(t, err)
	assert.Equal(t, "abc", cred.Challenge.ID)
	assert.Empty(t, cred.Challenge.Expires)
}

func TestParseCredentialAcceptsLegacyOpaqueObject(t *testing.T) {
	t.Parallel()

	_, err := ParseCredential("Payment " + b64EncodeAny(map[string]any{
		"challenge": map[string]any{
			"id": "abc", "realm": "api.example.com", "method": "tempo", "intent": "charge", "request": "e30",
			"opaque": map[string]any{"k": "v"},
		},
		"payload": map[string]any{},
	}))
	require.NoError(t, err)
}

func TestChallengesFromResponseRejectsTabAfterScheme(t *testing.T) {
	t.Parallel()

	header, err := FormatChallenge(newTestChallenge(t))
	require.NoError(t, err)
	resp := &http.Response{StatusCode: http.StatusPaymentRequired, Header: http.Header{}}
	resp.Header.Add(HeaderWWWAuthenticate, "Payment\t"+header[len("Payment "):])

	_, err = ChallengesFromResponse(resp)
	assert.ErrorContains(t, err, "invalid Payment scheme separator")
}

func TestParseChallengeRejectsAuthParamGrammarViolations(t *testing.T) {
	t.Parallel()

	params := ` id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30"`
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{name: "tab separator", header: "Payment\t" + params[1:], want: "invalid Payment scheme separator"},
		{name: "tab after space", header: "Payment \t" + params[1:], want: "invalid Payment scheme separator"},
		{name: "control", header: "Payment" + params + ", description=\"a\x01b\"", want: "control character"},
		{name: "escaped delete", header: "Payment" + params + ", description=\"a\\\x7fb\"", want: "control character"},
		{name: "line feed", header: "Payment" + params + ", description=\"a\nb\"", want: "control character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseChallenge(tt.header)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestParseChallengeAcceptsTabsTheGrammarAllows(t *testing.T) {
	t.Parallel()

	params := `id="abc", realm="api.example.com", method="tempo", intent="charge", request="e30"`
	for _, header := range []string{
		"Payment \t, " + params,
		"Payment " + params + ", description=\"a\tb\"",
	} {
		c, err := ParseChallenge(header)
		require.NoError(t, err, header)
		assert.Equal(t, "abc", c.ID)
	}
}

func TestFormatChallengeRejectsControlCharacters(t *testing.T) {
	t.Parallel()

	c := newTestChallenge(t)
	c.Description = "a\x01b"
	_, err := FormatChallenge(c)
	assert.ErrorContains(t, err, "control characters")

	c.Description = "a\tb"
	_, err = FormatChallenge(c)
	assert.NoError(t, err)
}

func TestChallengeUnmarshalJSONOpaqueObject(t *testing.T) {
	t.Parallel()

	base := `{"id":"abc","realm":"api.example.com","method":"tempo","intent":"charge","request":{"amount":"1"},"opaque":`

	var c Challenge
	require.NoError(t, json.Unmarshal([]byte(base+`{"k":"v"}}`), &c))
	assert.Equal(t, map[string]string{"k": "v"}, c.Opaque)

	err := json.Unmarshal([]byte(base+`{"k":1}}`), &c)
	assert.ErrorContains(t, err, "opaque object values must be strings")
}

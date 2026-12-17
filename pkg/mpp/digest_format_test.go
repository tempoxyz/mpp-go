package mpp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseChallengeRejectsInvalidDigestFormat(t *testing.T) {
	const prefix = `Payment id="0", realm="api.example.com", method="a", intent="a", request="e30"`

	challenge, err := ParseChallenge(prefix + `, digest="sha-256=:AAAA:"`)
	require.NoError(t, err)
	require.Equal(t, "sha-256=:AAAA:", challenge.Digest)

	challenge, err = ParseChallenge(prefix)
	require.NoError(t, err)
	require.Empty(t, challenge.Digest)

	// mppx's Challenge schema requires a digest to start with "sha-256=".
	for _, digest := range []string{"sha-512=:AAAA:", "SHA-256=:AAAA:", " sha-256=:AAAA:", `\\sha-256=AAAA`, "AAAA"} {
		_, err := ParseChallenge(prefix + `, digest="` + digest + `"`)
		require.ErrorContains(t, err, "invalid digest format", digest)
	}
}

func TestParseCredentialRejectsInvalidEchoedDigestFormat(t *testing.T) {
	const challenge = `"id":"0","realm":"api.example.com","method":"a","intent":"a","request":"e30"`

	credential, err := ParseCredential(credentialHeader(`{"challenge":{` + challenge + `,"digest":"sha-256=:AAAA:"},"payload":{}}`))
	require.NoError(t, err)
	require.Equal(t, "sha-256=:AAAA:", credential.Challenge.Digest)

	_, err = ParseCredential(credentialHeader(`{"challenge":{` + challenge + `,"digest":"sha-512=:AAAA:"},"payload":{}}`))
	require.ErrorContains(t, err, "invalid digest format")
}

func TestFormatRejectsInvalidDigestFormat(t *testing.T) {
	// Format functions reject what their Parse counterpart rejects.
	challenge := &Challenge{ID: "0", Realm: "api.example.com", Method: "a", Intent: "a", Request: map[string]any{}, Digest: "sha-512=:AAAA:"}
	_, err := FormatChallenge(challenge)
	require.ErrorContains(t, err, "invalid digest format")

	challenge.Digest = "sha-256=:AAAA:"
	header, err := FormatChallenge(challenge)
	require.NoError(t, err)
	parsed, err := ParseChallenge(header)
	require.NoError(t, err)
	require.Equal(t, "sha-256=:AAAA:", parsed.Digest)

	credential := &Credential{
		Challenge: ChallengeEcho{ID: "0", Realm: "api.example.com", Method: "a", Intent: "a", Request: "e30", Digest: "sha-512=:AAAA:"},
		Payload:   map[string]any{},
	}
	_, err = FormatCredential(credential)
	require.ErrorContains(t, err, "invalid digest format")

	credential.Challenge.Digest = "sha-256=:AAAA:"
	authorization, err := FormatCredential(credential)
	require.NoError(t, err)
	roundTripped, err := ParseCredential(authorization)
	require.NoError(t, err)
	require.Equal(t, "sha-256=:AAAA:", roundTripped.Challenge.Digest)
}

func TestNewChallengeRejectsInvalidDigestFormat(t *testing.T) {
	_, err := NewChallengeWithError("secret", "api.example.com", "a", "a", map[string]any{}, WithDigest("sha-512=:AAAA:"))
	require.ErrorContains(t, err, "invalid digest format")

	challenge, err := NewChallengeWithError("secret", "api.example.com", "a", "a", map[string]any{}, WithDigest("sha-256=:AAAA:"))
	require.NoError(t, err)
	require.Equal(t, "sha-256=:AAAA:", challenge.Digest)
}

func TestUnmarshalChallengeRejectsInvalidDigestFormat(t *testing.T) {
	const fields = `"id":"0","realm":"api.example.com","method":"a","intent":"a","request":{}`

	var challenge Challenge
	require.NoError(t, json.Unmarshal([]byte(`{`+fields+`,"digest":"sha-256=:AAAA:"}`), &challenge))
	require.Equal(t, "sha-256=:AAAA:", challenge.Digest)

	err := json.Unmarshal([]byte(`{`+fields+`,"digest":"sha-512=:AAAA:"}`), &challenge)
	require.ErrorContains(t, err, "invalid digest format")
}

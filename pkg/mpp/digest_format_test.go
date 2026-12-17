package mpp

import (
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

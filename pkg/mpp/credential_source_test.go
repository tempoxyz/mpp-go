package mpp

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func credentialHeader(json string) string {
	return "Payment " + base64.RawURLEncoding.EncodeToString([]byte(json))
}

func TestParseCredentialRejectsNonStringSource(t *testing.T) {
	const challenge = `"challenge":{"id":"0","realm":"api.example.com","method":"a","intent":"a","request":"e30"},"payload":{}`

	credential, err := ParseCredential(credentialHeader("{" + challenge + `,"source":"did:pkh:eip155:4217:0x01"}`))
	require.NoError(t, err)
	require.Equal(t, "did:pkh:eip155:4217:0x01", credential.Source)

	credential, err = ParseCredential(credentialHeader("{" + challenge + "}"))
	require.NoError(t, err)
	require.Empty(t, credential.Source)

	// mppx's Credential.deserialize rejects every present source that is not
	// a string, null included.
	for _, source := range []string{"null", "1", "true", "{}", `["a"]`} {
		_, err := ParseCredential(credentialHeader("{" + challenge + `,"source":` + source + "}"))
		require.ErrorContains(t, err, "source", source)
	}

	// The fuzz input that found it.
	_, err = ParseCredential("Payment eyJjaGFsbGVuZ2UiOnsiaWQiOiIwIiwicmVhbG0iOiJhcGkuZXhhbXBsZS5jb20iLCJtZXRob2QiOiJhIiwiaW50ZW50IjoiYSIsInJlcXVlc3QiOiJlMzAifSwicGF5bG9hZCI6e30sInNvdXJjZSI6bnVsbH0")
	require.Error(t, err)
}

func TestParseCredentialRejectsNonObjectPayload(t *testing.T) {
	const challenge = `"challenge":{"id":"0","realm":"api.example.com","method":"a","intent":"a","request":"e30"}`
	for _, payload := range []string{"[]", "[{}]", "null", "1", `"s"`} {
		_, err := ParseCredential(credentialHeader("{" + challenge + `,"payload":` + payload + "}"))
		require.ErrorContains(t, err, "payload", payload)
	}
}

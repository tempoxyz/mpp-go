package mpp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Auth-param names are tokens (1*tchar, RFC 9110 §5.6.2), so an extension
// auth-param whose name holds tchars such as "." or "~" is read and ignored
// rather than failing the whole Payment Challenge, as in mppx.
func TestParseChallengeAcceptsTokenAuthParamNames(t *testing.T) {
	t.Parallel()

	challenge := newChallenge("test-secret-key-12345", "api.example.com", "tempo", "charge", map[string]any{"amount": "1000000"})
	header := challenge.toAuthenticate("api.example.com")

	for _, name := range []string{"ext.name", "x~y", "a!b", "c#d", "e$f", "g%h", "i&j", "k'l", "m*n", "o+p", "q^r", "s`t", "u|v"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			parsed, err := ParseChallenge(header + ", " + name + "=\"value\"")
			require.NoError(t, err)
			assert.Equal(t, challenge.ID, parsed.ID)
			assert.True(t, parsed.VerifyID("test-secret-key-12345"))
		})
	}
}

func TestParseChallengeRejectsNonTokenAuthParamNames(t *testing.T) {
	t.Parallel()

	challenge := newChallenge("test-secret-key-12345", "api.example.com", "tempo", "charge", map[string]any{"amount": "1000000"})
	header := challenge.toAuthenticate("api.example.com")

	for _, name := range []string{"a:b", "a/b", "a@b", "a[b]", "a\u00a0b"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseChallenge(header + ", " + name + "=\"value\"")
			require.Error(t, err)
		})
	}
}

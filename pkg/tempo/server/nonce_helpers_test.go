package chargeserver

import (
	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// testChallengeNonce is a fixed per-issuance nonce (16 bytes, base64url).
const testChallengeNonce = "AAECAwQFBgcICQoLDA0ODw"

// nonceChallenge is mpptest.NewChallenge with an issuance nonce added to the
// opaque metadata, as a server issues by default: push and proof credentials
// are accepted only for a challenge that carries one.
func nonceChallenge(secretKey, realm, method, intent string, request map[string]any, opts ...mpp.ChallengeOption) *mpp.Challenge {
	challenge := mpptest.NewChallenge(secretKey, realm, method, intent, request, opts...)
	if _, ok := challenge.Opaque[challengemeta.NonceKey]; ok {
		return challenge
	}
	meta := map[string]string{challengemeta.NonceKey: testChallengeNonce}
	for key, value := range challenge.Opaque {
		meta[key] = value
	}
	return mpptest.NewChallenge(secretKey, realm, method, intent, request, append(opts, mpp.WithMeta(meta))...)
}

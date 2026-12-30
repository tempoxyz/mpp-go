package server

import (
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// credentialGrace is IntentHooks.CredentialGrace, embedded in the intents
// NewIntent builds.
type credentialGrace time.Duration

func (g credentialGrace) boundGrace() time.Duration { return time.Duration(g) }

// boundGraceIntent is an intent whose Challenges bind the length of their
// grace when they are issued.
type boundGraceIntent interface{ boundGrace() time.Duration }

// issuedExpiryGrace returns the expiry grace marker (expiryGraceKey) of the
// Challenges issued for intent, or "" when they carry none.
func issuedExpiryGrace(intent Intent) string {
	if bound, ok := intent.(boundGraceIntent); ok {
		if grace := bound.boundGrace(); grace > 0 {
			return challengemeta.ExpiryGraceLengthValue(grace)
		}
		return ""
	}
	if issuer, ok := intent.(ExpiryGraceIssuer); ok && issuer.IssuesExpiryGrace() {
		return expiryGraceValue
	}
	return ""
}

// expiryGrace returns how long after its Challenge expires intent still
// accepts credential, zero for none: at most the length the Challenge was
// issued with, for an intent that binds it, else what an ExpiryGraceIntent
// grants a marked Challenge.
func expiryGrace(intent Intent, credential *mpp.Credential) time.Duration {
	opaque := credential.Challenge.Opaque
	if bound, ok := intent.(boundGraceIntent); ok {
		return min(bound.boundGrace(), challengemeta.ExpiryGraceLength(opaque))
	}
	if graced, ok := intent.(ExpiryGraceIntent); ok && hasExpiryGrace(opaque) {
		return max(graced.ExpiryGrace(credential), 0)
	}
	return 0
}

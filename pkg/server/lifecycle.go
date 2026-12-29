package server

import (
	"context"
	"fmt"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// validateCredential dispatches the advisory validation phase and rejects
// legacy intents rather than invoking their potentially mutating Verify hook.
func validateCredential(
	ctx context.Context,
	intent Intent,
	credential *mpp.Credential,
	request map[string]any,
	method string,
) (*Validation, error) {
	validating, ok := intent.(ValidatingIntent)
	if !ok {
		err := mpp.ErrVerificationFailed(fmt.Sprintf(
			"%s/%s does not support non-mutating credential validation",
			method,
			intent.Name(),
		))
		err.Details = map[string]any{"intent": intent.Name(), "method": method}
		return nil, err
	}
	return validating.Validate(ctx, credential, request)
}

// broadcastCredential dispatches the split lifecycle when available and keeps
// legacy intents on their combined Verify path.
func broadcastCredential(
	ctx context.Context,
	intent Intent,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error) {
	if broadcasting, ok := intent.(BroadcastingIntent); ok {
		return broadcasting.Broadcast(ctx, credential, request)
	}
	return intent.Verify(ctx, credential, request)
}

// prepareCredential binds an issued Credential to this handler (bindCredential),
// checks its expiry and resolves the intent for dispatch. Without a route there
// is no request to compare, so the HMAC-authenticated echoed request is the one
// the intent receives; every Credential that arrives with a route goes through
// VerifyOrChallenge, whose intent receives the route's own request.
func (m *Mpp) prepareCredential(credential *mpp.Credential) (Intent, map[string]any, error) {
	bound, err := bindCredential(credential, routeTerms{
		SecretKey:          m.secretKey,
		PreviousSecretKeys: m.previousSecretKeys,
		Realm:              m.realm,
		Method:             m.method.Name(),
		AcceptsIntent: func(name string) bool {
			intent, ok := m.method.Intents()[name]
			return ok && intent.Name() == name
		},
	})
	if err != nil {
		return nil, nil, err
	}
	echoed := &credential.Challenge
	intent := m.method.Intents()[echoed.Intent]
	if credentialExpired(intent, credential, bound.Expires, time.Now()) {
		return nil, nil, mpp.ErrPaymentExpired(echoed.Expires)
	}
	return intent, bound.Request, nil
}

// challengeExpired reports whether a challenge has expired at now. A challenge
// is no longer valid at its exact expiry instant, matching the Tempo charge
// verifier and mppx.
func challengeExpired(expires, now time.Time) bool {
	return !now.Before(expires)
}

// credentialExpired reports whether intent no longer accepts credential at
// now: its challenge has expired and, when intent is an ExpiryGraceIntent and
// the challenge carries the expiry grace marker, the grace it grants
// credential has passed too. Callers authenticate the echoed challenge, and
// with it the marker, before calling it.
func credentialExpired(intent Intent, credential *mpp.Credential, expires, now time.Time) bool {
	if !challengeExpired(expires, now) {
		return false
	}
	graced, ok := intent.(ExpiryGraceIntent)
	if !ok || !hasExpiryGrace(credential.Challenge.Opaque) {
		return true
	}
	grace := graced.ExpiryGrace(credential)
	return grace <= 0 || challengeExpired(expires.Add(grace), now)
}

package server

import (
	"fmt"
	"maps"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// routeTerms are the server's own settings for the route a Credential is
// presented on: what the server would issue a fresh Challenge for. The
// Credential's echoed Challenge is compared against them in bindCredential,
// the one place that decides whether a Credential belongs to a route.
type routeTerms struct {
	// SecretKey and PreviousSecretKeys authenticate the echoed Challenge ID.
	SecretKey          string
	PreviousSecretKeys []string
	// Realm and Method are the handler's own.
	Realm  string
	Method string
	// AcceptsIntent reports whether the route serves the echoed intent name.
	AcceptsIntent func(name string) bool
	// Route holds what the route's request fixes. Nil when the caller has no
	// route (Mpp.ValidateCredential and Mpp.BroadcastCredential), where the
	// HMAC-authenticated echo is the only record of the terms issued.
	Route *routeRequest
}

// routeRequest is the part of routeTerms that only a route knows.
type routeRequest struct {
	// Request is the request the route issues Challenges for.
	Request map[string]any
	// Meta is the route's application opaque metadata.
	Meta map[string]string
	// Body is the request body a digest must bind, nil when none.
	Body any
}

// boundCredential is a Credential bound to its route.
type boundCredential struct {
	// Challenge is the echoed Challenge rebuilt and authenticated with the
	// server's secret.
	Challenge *mpp.Challenge
	// Request is the request a method verifies the Credential against: the
	// route's own, never the Credential's echo, except without a route.
	Request map[string]any
	// Expires is the echoed Challenge's expiry.
	Expires time.Time
}

// bindCredential is the one place a Credential's echoed Challenge is compared
// with the server's settings, before any method sees the Credential. It checks,
// in the core specification's order:
//
//   - the echoed request decodes (malformed-credential);
//   - the Challenge ID is the HMAC the server's secret binds over the echoed
//     realm, method, intent, request, expiry, digest and opaque metadata
//     (invalid-challenge: not issued by this server);
//   - the echoed realm, method and intent are the server's;
//   - the echoed request is the route's request (amount, currency, recipient,
//     externalId, memo and the rest of methodDetails);
//   - the echoed expiry is present and well formed;
//   - the echoed opaque metadata is the route's application metadata;
//   - the echoed body digest is the digest of the route's request body.
//
// The first failure is returned as a *mpp.PaymentError. Expiry is the
// caller's, since a Credential that already paid may still recover its
// Receipt. Methods are handed bound.Request, so a method never has to
// compare, or trust, the echo itself.
func bindCredential(credential *mpp.Credential, terms routeTerms) (*boundCredential, error) {
	if credential == nil {
		return nil, mpp.ErrMalformedCredential("credential is required")
	}
	echoedRequest, err := echoedRequestMap(credential)
	if err != nil {
		return nil, mpp.ErrMalformedCredential(fmt.Sprintf("invalid echoed request: %v", err))
	}
	bound, err := boundChallenge(credential, echoedRequest, terms.SecretKey, terms.PreviousSecretKeys)
	if err != nil {
		return nil, mpp.ErrMalformedCredential(fmt.Sprintf("invalid echoed request: %v", err))
	}
	echoed := &credential.Challenge
	if bound == nil {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "challenge was not issued by this server")
	}
	if echoed.Realm != terms.Realm {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "realm mismatch")
	}
	if echoed.Method != terms.Method {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "method mismatch")
	}
	if !terms.AcceptsIntent(echoed.Intent) {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "intent mismatch")
	}
	request := echoedRequest
	if terms.Route != nil {
		if !requestBindingEqual(echoedRequest, terms.Route.Request) {
			return nil, mpp.ErrInvalidChallenge(
				echoed.ID,
				"credential request does not match this route's requirements",
			)
		}
		request = terms.Route.Request
	}
	if echoed.Expires == "" {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "missing required expires")
	}
	expires, err := mpp.ParseExpires(echoed.Expires)
	if err != nil {
		return nil, mpp.ErrInvalidChallenge(echoed.ID, "invalid expires format")
	}
	if terms.Route != nil {
		// The nonce is authenticated by the echoed HMAC, not compared with a
		// fresh challenge. Application metadata must still match exactly.
		if !maps.Equal(applicationMeta(echoed.Opaque), terms.Route.Meta) {
			return nil, mpp.ErrInvalidChallenge(
				echoed.ID,
				"credential opaque metadata does not match this route's requirements",
			)
		}
		if err := verifyBodyDigest(echoed.ID, echoed.Digest, terms.Route.Body); err != nil {
			return nil, err
		}
	}
	return &boundCredential{Challenge: bound, Request: request, Expires: expires}, nil
}

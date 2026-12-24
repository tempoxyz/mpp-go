package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// VerifyParams contains the parameters for VerifyOrChallenge.
type VerifyParams struct {
	// DisableChallengeNonce issues Challenges without the random, HMAC-bound
	// _mpp_nonce that by default makes every issued Challenge unique.
	// Verification accepts Challenges with and without a nonce either way.
	// Mpp.Charge sets it for a handler created WithChallengeNonce(false). See
	// WithChallengeNonce for the credentials Tempo charge then rejects.
	DisableChallengeNonce bool
	// Authorization is the incoming Authorization header value.
	Authorization string
	// Intent verifies Credentials for this request.
	Intent Intent
	// Request is the canonical request shape the Challenge binds to.
	Request map[string]any
	// Body is the actual request body bytes/string/object the digest binds to.
	// When set, issued challenges include a body digest and submitted
	// credentials must echo a digest matching this value (see
	// mpp.ComputeBodyDigest). A []byte or string, or a named type of either,
	// is digested as is; any other value as its json.Marshal output. An
	// io.Reader or a value json.Marshal cannot encode is an error.
	Body any
	// Realm is the expected server realm.
	Realm string
	// SecretKey signs and verifies Challenge IDs. It must be at least 32
	// bytes, as the core specification requires.
	SecretKey string
	// PreviousSecretKeys are secret keys used before a rotation: an echoed
	// Challenge bound with one of them still verifies, while new Challenges
	// are bound with SecretKey. Each must be at least 32 bytes.
	PreviousSecretKeys []string
	// Method is the payment method token, for example "tempo".
	Method string
	// Description is copied into a newly issued Challenge.
	Description string
	// Meta stores opaque Challenge metadata.
	Meta map[string]string
	// Expires overrides the default Challenge expiry.
	Expires string
	// Header selects the HTTP field for the Payment credential. Empty or
	// Authorization selects the default, Authorization, which is not
	// advertised; Payment-Authorization is advertised when set. Any other
	// value fails Challenge creation with mpp.ErrUnsupportedCredentialHeader.
	Header string
}

// VerifyResult is either a Challenge or a verified (Credential, Receipt) pair.
type VerifyResult struct {
	// Challenge is returned when the server needs the client to pay first.
	Challenge *mpp.Challenge
	// Credential is the parsed client credential on success.
	Credential *mpp.Credential
	// Receipt acknowledges successful verification.
	Receipt *mpp.Receipt

	// recovered is set when Receipt is that of an earlier settlement of the
	// same Credential for the same request, recovered without settling again.
	recovered bool
}

// IsChallenge reports whether the result is a Challenge the client must
// satisfy, rather than a verified payment. A nil result is not a challenge.
func (r *VerifyResult) IsChallenge() bool {
	return r != nil && r.Challenge != nil
}

// VerifyOrChallenge checks for a valid payment credential or generates a new challenge.
// Returns a Challenge if payment is required, or (Credential, Receipt) if verified.
//
// Logic:
//  1. If no authorization header, create new challenge
//  2. Extract "Payment" scheme from Authorization header
//  3. Parse credential (malformed-credential)
//  4. Recompute expected challenge ID from echoed parameters via HMAC
//  5. Constant-time compare IDs
//  6. Verify echoed fields match (realm, method, intent name, request,
//     opaque metadata, body digest): invalid-challenge
//  7. Check expiry (payment-expired)
//  8. Validate then broadcast split intents, or call legacy intent.Verify;
//     the method reports replays (invalid-challenge) before verifying the
//     payment (verification-failed or invalid-payload)
//  9. Return result
//
// This is the check order the core specification sets. Every rejected
// credential gets a fresh Challenge, except a method's verification-failed
// error, which keeps the echoed one.
func VerifyOrChallenge(ctx context.Context, params VerifyParams) (*VerifyResult, error) {
	if len(params.SecretKey) < minimumSecretKeyBytes {
		return nil, fmt.Errorf("server: secret key must be at least %d bytes", minimumSecretKeyBytes)
	}
	for _, key := range params.PreviousSecretKeys {
		if len(key) < minimumSecretKeyBytes {
			return nil, fmt.Errorf("server: previous secret key must be at least %d bytes", minimumSecretKeyBytes)
		}
	}
	expires := params.Expires
	if expires == "" {
		expires = mpp.ExpiresIn(5 * time.Minute)
	}

	// Build the challenge from server-side parameters. Used both for
	// issuing a fresh 402 and for verifying echoed credentials.
	opts := []mpp.ChallengeOption{mpp.WithExpires(expires)}
	if params.Description != "" {
		opts = append(opts, mpp.WithDescription(params.Description))
	}
	for _, key := range challengemeta.ReservedKeys {
		if _, reserved := params.Meta[key]; reserved {
			// Meta is server configuration: a reserved key is a server bug.
			return nil, fmt.Errorf("server: %s is reserved for challenge issuance", key)
		}
	}
	meta := maps.Clone(params.Meta)
	if issuer, ok := params.Intent.(ExpiryGraceIssuer); ok && issuer.IssuesExpiryGrace() {
		if meta == nil {
			meta = make(map[string]string)
		}
		meta[expiryGraceKey] = expiryGraceValue
	}
	if !params.DisableChallengeNonce {
		if meta == nil {
			meta = make(map[string]string)
		}
		nonce := make([]byte, challengeNonceBytes)
		if _, err := rand.Read(nonce); err != nil {
			return nil, fmt.Errorf("generating challenge nonce: %w", err)
		}
		meta[challengeNonceKey] = base64.RawURLEncoding.EncodeToString(nonce)
	}
	if meta != nil {
		opts = append(opts, mpp.WithMeta(meta))
	}

	if params.Header != "" {
		opts = append(opts, mpp.WithHeader(params.Header))
	}
	if params.Body != nil {
		body, err := bodyBytes(params.Body)
		if err != nil {
			return nil, err
		}
		opts = append(opts, mpp.WithDigest(mpp.ComputeBodyDigest(body)))
	}

	challenge, err := mpp.NewChallengeWithError(
		params.SecretKey,
		params.Realm,
		params.Method,
		params.Intent.Name(),
		params.Request,
		opts...,
	)
	if err != nil {
		return nil, fmt.Errorf("server: invalid challenge request: %w", err)
	}

	// 1. No authorization header — issue challenge.
	if params.Authorization == "" {
		return &VerifyResult{Challenge: challenge}, nil
	}

	// 2. Extract the Payment credential from Authorization. A credential
	// over the size servers must accept is malformed.
	if len(params.Authorization) > maxCredentialBytes {
		return challengeResultError(challenge, mpp.ErrMalformedCredential("Payment credential exceeds maximum size"))
	}
	authHeader, err := mpp.FindPaymentAuthorizationStrict(params.Authorization)
	if err != nil {
		return nil, mpp.ErrBadRequest(err.Error())
	}
	if authHeader == "" {
		return &VerifyResult{Challenge: challenge}, nil
	}

	// 3. Parse credential.
	credential, err := mpp.ParseCredential(authHeader)
	if err != nil {
		return challengeResultError(challenge, mpp.ErrMalformedCredential(err.Error()))
	}

	// 4-5. Recompute expected challenge ID and constant-time compare.
	// Reconstruct the echoed challenge request from base64.
	echoedRequest, err := echoedRequestMap(credential)
	if err != nil {
		return challengeResultError(
			challenge,
			mpp.ErrMalformedCredential(fmt.Sprintf("invalid echoed request: %v", err)),
		)
	}

	echoedChallenge, err := boundChallenge(credential, echoedRequest, params.SecretKey, params.PreviousSecretKeys)
	if err != nil {
		return challengeResultError(
			challenge,
			mpp.ErrMalformedCredential(fmt.Sprintf("invalid echoed request: %v", err)),
		)
	}

	if echoedChallenge == nil {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(
			credential.Challenge.ID,
			"challenge was not issued by this server",
		))
	}

	// 6. Verify echoed fields match.
	echoed := &credential.Challenge
	if echoed.Realm != params.Realm {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(echoed.ID, "realm mismatch"))
	}
	if echoed.Method != params.Method {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(echoed.ID, "method mismatch"))
	}
	if echoed.Intent != params.Intent.Name() {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(echoed.ID, "intent mismatch"))
	}

	if !requestBindingEqual(echoedRequest, params.Request) {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(
			echoed.ID,
			"credential request does not match this route's requirements",
		))
	}
	if echoed.Expires == "" {
		return challengeResultError(
			challenge,
			mpp.ErrInvalidChallenge(echoed.ID, "missing required expires"),
		)
	}
	expiresTime, err := mpp.ParseExpires(echoed.Expires)
	if err != nil {
		return challengeResultError(
			challenge,
			mpp.ErrInvalidChallenge(echoed.ID, "invalid expires format"),
		)
	}
	// The nonce is authenticated by the echoed HMAC, not compared with the
	// fresh challenge. Application metadata must still match exactly.
	if !maps.Equal(applicationMeta(echoed.Opaque), params.Meta) {
		return challengeResultError(challenge, mpp.ErrInvalidChallenge(
			echoed.ID,
			"credential opaque metadata does not match this route's requirements",
		))
	}
	if err := verifyBodyDigest(echoed.ID, echoed.Digest, params.Body); err != nil {
		return challengeResultError(challenge, err)
	}
	// A Credential sent again after its payment settled for this same
	// request, such as when its response was lost, gets the original
	// Receipt once instead of settling again (see paymentreplay.Applies).
	replayRequest, recoverable := paymentreplay.Applies(ctx, echoed)
	recoverer, _ := params.Intent.(paymentreplay.Recoverer)
	recoverable = recoverable && recoverer != nil
	recoverPayment := func() *VerifyResult {
		if !recoverable {
			return nil
		}
		receipt := recoverer.TakeSettledPayment(ctx, credential, replayRequest)
		if receipt == nil {
			return nil
		}
		return &VerifyResult{Credential: credential, Receipt: receipt, recovered: true}
	}

	// 7. Check expiry once the credential is known to be bound to this
	// route, as the core specification orders the checks, unless this same
	// Credential already paid for this request.
	if credentialExpired(params.Intent, credential, expiresTime, time.Now()) {
		if recovered := recoverPayment(); recovered != nil {
			return recovered, nil
		}
		return challengeResultError(challenge, mpp.ErrPaymentExpired(echoed.Expires))
	}

	// 9. Dispatch split intents through Broadcast and legacy intents through Verify.
	broadcastCtx := ctx
	if recoverable {
		broadcastCtx = paymentreplay.WithRecoverable(ctx, replayRequest)
	}
	receipt, err := broadcastCredential(broadcastCtx, params.Intent, credential, params.Request)
	if err != nil {
		// A duplicate of a Credential whose payment already settled for this
		// request gets that payment's Receipt once instead of the replay
		// error, or the expiry error when its Challenge expired while it was
		// being verified.
		if errors.Is(err, mpp.ErrorTypeInvalidChallenge) || errors.Is(err, mpp.ErrorTypePaymentExpired) {
			if recovered := recoverPayment(); recovered != nil {
				return recovered, nil
			}
		}
		var pe *mpp.PaymentError
		if errors.As(err, &pe) {
			// Keep a stage recorded on an error wrapping pe for PaymentFailed.
			var staged *mpp.PaymentError
			if errors.As(mpp.WithPaymentStage(pe, mpp.PaymentStage(err)), &staged) {
				pe = staged
			}
			if pe.Status != http.StatusPaymentRequired {
				return nil, pe
			}
			// A replayed credential (invalid-challenge) and an invalid
			// payload get a fresh Challenge.
			if pe.Type == mpp.ErrorTypeInvalidPayload || pe.Type == mpp.ErrorTypeInvalidChallenge {
				return challengeResultError(challenge, pe)
			}
			return challengeResultError(echoedChallenge, pe)
		}
		// An intent may reject a credential with the bare ErrVerification
		// sentinel: keep that a 402 verification failure with a fixed detail.
		if errors.Is(err, mpp.ErrVerification) {
			return challengeResultError(echoedChallenge, mpp.ErrVerificationFailed(mpp.ErrVerification.Error()).WithCause(err))
		}
		// Errors that are not payment errors are unexpected processing failures:
		// report them without their internal details instead of as a rejected
		// credential. The cause stays reachable through errors.Unwrap.
		return nil, mpp.ErrInternalPayment().WithCause(err)
	}

	// 9. Return result.
	return &VerifyResult{
		Credential: credential,
		Receipt:    receipt,
	}, nil
}

func challengeResultError(challenge *mpp.Challenge, err error) (*VerifyResult, error) {
	return &VerifyResult{Challenge: challenge}, err
}

func verifyBodyDigest(challengeID, digest string, body any) error {
	if body == nil {
		if digest != "" {
			return mpp.ErrInvalidChallenge(
				challengeID,
				"body digest present but request body was not provided",
			)
		}
		return nil
	}
	if digest == "" {
		return mpp.ErrInvalidChallenge(challengeID, "missing body digest")
	}
	data, err := bodyBytes(body)
	if err != nil {
		return err
	}
	if !mpp.VerifyBodyDigest(digest, data) {
		return mpp.ErrInvalidChallenge(challengeID, "body digest mismatch")
	}
	return nil
}

// echoedRequestMap decodes the echoed request from a credential's challenge echo.
func echoedRequestMap(cred *mpp.Credential) (map[string]any, error) {
	if cred.Challenge.Request == "" {
		return nil, nil
	}
	m, err := mpp.B64Decode(cred.Challenge.Request)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// hexAddressPattern matches an EVM address: 0x and 40 hex digits.
var hexAddressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// bindingAddressKeys are the request fields, top-level and in methodDetails,
// whose hex addresses bind case-insensitively.
var bindingAddressKeys = []string{"currency", "recipient"}

// requestBindingEqual reports whether a Credential's echoed request matches a
// route's request. Hex currency and recipient addresses compare
// case-insensitively, as mppx does, so a Challenge issued with a checksummed
// address binds to a route that carries it in lowercase; every other value,
// including other 0x-prefixed identifiers, compares exactly. The challenge ID
// still binds the exact echoed request.
func requestBindingEqual(echoed, route map[string]any) bool {
	if mpp.ChallengeBoundJSONEqual(echoed, route) {
		return true
	}
	echoed, ok := jsonRequestMap(echoed)
	if !ok {
		return false
	}
	route, ok = jsonRequestMap(route)
	if !ok {
		return false
	}
	return mpp.ChallengeBoundJSONEqual(lowercaseBindingAddresses(echoed), lowercaseBindingAddresses(route))
}

// jsonRequestMap returns request as decoded JSON: its JSON encoding, the one
// the challenge-bound comparison canonicalizes, decoded into map[string]any
// with exact numbers. A route request may hold Go-typed values, such as a
// named string type or a map[string]string or struct methodDetails, while an
// echoed request is always decoded JSON, so both are compared in this shape.
func jsonRequestMap(request map[string]any) (map[string]any, bool) {
	if request == nil {
		return nil, true
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(request); err != nil {
		return nil, false
	}
	decoder := json.NewDecoder(&buf)
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

// lowercaseBindingAddresses returns a copy of request, which must be decoded
// JSON (jsonRequestMap), with its hex currency and recipient addresses
// lowercased, leaving request unchanged.
func lowercaseBindingAddresses(request map[string]any) map[string]any {
	if request == nil {
		return nil
	}
	out := maps.Clone(request)
	lowercaseAddresses(out)
	if details, ok := out["methodDetails"].(map[string]any); ok {
		details = maps.Clone(details)
		lowercaseAddresses(details)
		out["methodDetails"] = details
	}
	return out
}

func lowercaseAddresses(fields map[string]any) {
	for _, key := range bindingAddressKeys {
		if value, ok := fields[key].(string); ok && hexAddressPattern.MatchString(value) {
			fields[key] = strings.ToLower(value)
		}
	}
}

// echoedChallengeOpts reconstructs ChallengeOptions from a credential's echoed challenge.
func echoedChallengeOpts(cred *mpp.Credential) []mpp.ChallengeOption {
	var opts []mpp.ChallengeOption
	if cred.Challenge.Expires != "" {
		opts = append(opts, mpp.WithExpires(cred.Challenge.Expires))
	}
	if cred.Challenge.Digest != "" {
		opts = append(opts, mpp.WithDigest(cred.Challenge.Digest))
	}
	if cred.Challenge.Opaque != nil {
		opts = append(opts, mpp.WithMeta(cred.Challenge.Opaque))
	}
	if cred.Challenge.Header != "" {
		// Bind the echoed spelling as-is: the challenge ID was computed over
		// the value the issuing server sent.
		opts = append(opts, mpp.WithEchoedHeader(cred.Challenge.Header))
	}
	return opts
}

// challengeNonceKey is the opaque metadata key of the issuance nonce, the
// key every MPP SDK uses. Verification also accepts the legacy _mppx_nonce
// that mppx and releases 0.7.0 to 0.9.0 issued; neither takes part in
// matching a Credential's opaque metadata against the route's
// (challengemeta.ReservedKeys).
const challengeNonceKey = challengemeta.NonceKey

// challengeNonceBytes is the size of the random issuance nonce, which is
// encoded as base64url without padding.
const challengeNonceBytes = 16

// maxCredentialBytes is the largest Payment credential field value servers
// accept (65536 octets): the core specification lets servers reject larger
// ones as malformed.
const maxCredentialBytes = 64 * 1024

// expiryGraceKey is the reserved opaque metadata key marking a Challenge
// whose intent accepts some of its Credentials for a while after it expires,
// as mppx's ChallengeMeta.withExpiryGrace. The Challenge HMAC binds it, so a
// Challenge issued without it never gets that grace.
const expiryGraceKey = challengemeta.ExpiryGraceKey

// expiryGraceValue is the value of expiryGraceKey on a marked Challenge.
const expiryGraceValue = challengemeta.ExpiryGraceValue

// hasExpiryGrace reports whether opaque carries the expiry grace marker, from
// this or an earlier release.
func hasExpiryGrace(opaque map[string]string) bool {
	return challengemeta.HasExpiryGrace(opaque)
}

func applicationMeta(meta map[string]string) map[string]string {
	result := maps.Clone(meta)
	for _, key := range challengemeta.ReservedKeys {
		delete(result, key)
	}
	return result
}

// boundChallenge rebuilds the echoed Challenge and checks that one of the
// configured keys issued its ID. Every key is checked.
func boundChallenge(credential *mpp.Credential, echoedRequest map[string]any, secretKey string, previous []string) (*mpp.Challenge, error) {
	rebuilt, err := mpp.NewChallengeWithError(
		secretKey,
		credential.Challenge.Realm,
		credential.Challenge.Method,
		credential.Challenge.Intent,
		echoedRequest,
		echoedChallengeOpts(credential)...,
	)
	if err != nil {
		return nil, err
	}
	currentMatches := mpp.ConstantTimeEqual(credential.Challenge.ID, rebuilt.ID)
	rebuilt.ID = credential.Challenge.ID
	previousMatches := len(previous) > 0 && rebuilt.VerifyIDWithKeys(previous...)
	if !currentMatches && !previousMatches {
		return nil, nil
	}
	return rebuilt, nil
}

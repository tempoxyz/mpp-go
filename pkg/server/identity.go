package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// IdentityStatus is the outcome of an identity verifier, as mppx's
// Identity.Verification status.
type IdentityStatus string

const (
	// IdentityValid accepts the request's identity.
	IdentityValid IdentityStatus = "valid"
	// IdentityMissing rejects a request that presents no identity proof
	// (401).
	IdentityMissing IdentityStatus = "missing"
	// IdentityInvalid rejects a proof that does not verify (401).
	IdentityInvalid IdentityStatus = "invalid"
	// IdentityForbidden rejects a verified identity the route does not allow
	// (403).
	IdentityForbidden IdentityStatus = "forbidden"
	// IdentityUnavailable rejects a request the verifier cannot check now,
	// such as when its issuer is unreachable (503).
	IdentityUnavailable IdentityStatus = "unavailable"
)

// identityPrecedence lists the rejected statuses from highest to lowest
// precedence: when several verifiers reject, the highest decides the status
// and reason.
var identityPrecedence = []IdentityStatus{IdentityForbidden, IdentityUnavailable, IdentityInvalid, IdentityMissing}

// identityStatusCodes is the HTTP status code of each rejected status.
var identityStatusCodes = map[IdentityStatus]int{
	IdentityMissing:     http.StatusUnauthorized,
	IdentityInvalid:     http.StatusUnauthorized,
	IdentityForbidden:   http.StatusForbidden,
	IdentityUnavailable: http.StatusServiceUnavailable,
}

// identityDefaultReasons is the reason of a rejection whose verifier gives
// none, as mppx's.
var identityDefaultReasons = map[IdentityStatus]string{
	IdentityMissing:     "Identity verification is required.",
	IdentityInvalid:     "The identity proof is invalid.",
	IdentityForbidden:   "This identity is not allowed.",
	IdentityUnavailable: "Identity verification is unavailable.",
}

// ProblemTypeAccessDenied is the problem type of a 403 identity rejection.
const ProblemTypeAccessDenied = "https://paymentauth.org/problems/access-denied"

// IdentityVerification is what an identity verifier returns for a request.
type IdentityVerification struct {
	// Status is the outcome. An unknown status rejects the request as
	// IdentityInvalid.
	Status IdentityStatus
	// Value is the verified identity for IdentityValid, which the handler
	// reads with IdentityValueFromContext or ChargeResult.IdentityValue.
	Value any
	// Reason is the rejection's text for the client. Empty uses the status's
	// default.
	Reason string
	// Header holds response headers for a rejection, such as
	// WWW-Authenticate for a bearer token.
	Header http.Header
}

// IdentityVerifier checks a request's identity, such as an application
// bearer token, before payment. The HTTP flows (ChargeRequest,
// ComposeRequest, ChargeMiddleware, ComposeMiddleware and the Gin, Echo and
// Fiber adapters) run the verifiers of an offer's ChargeParams.Identity once
// per request, before they issue a Challenge or read the Payment
// credential, as mppx's route identity. Verifiers are compared by pointer:
// create each once and reuse it.
type IdentityVerifier struct {
	// Verify checks the request. It must not read the request body.
	Verify func(r *http.Request) IdentityVerification
	// ReadsAuthorization marks a verifier that reads the Authorization
	// header. Its offers must come from an Mpp created WithRequiresAuth, so
	// the Payment credential travels in Payment-Authorization; any other
	// offer is a configuration error.
	ReadsAuthorization bool

	members []*IdentityVerifier
}

// AnyOfValue is the value of an AnyOf verifier: the index of its first valid
// member and that member's value.
type AnyOfValue struct {
	// Index is the position of the first valid member.
	Index int
	// Value is that member's value.
	Value any
}

// AnyOf returns a verifier that accepts the first of several verifiers that
// verifies. Every member runs, so each presented proof is checked. When none
// verifies, the member status with the highest precedence (forbidden, then
// unavailable, invalid and missing) decides the status and reason, with
// every member's headers. It reads Authorization when any member does.
func AnyOf(first, second *IdentityVerifier, more ...*IdentityVerifier) *IdentityVerifier {
	members := append([]*IdentityVerifier{first, second}, more...)
	reads := false
	for _, member := range members {
		if member != nil && member.ReadsAuthorization {
			reads = true
		}
	}
	return &IdentityVerifier{ReadsAuthorization: reads, members: members}
}

// readsAuthorization reports whether v or any AnyOf member, at any depth,
// reads Authorization now: a member's flag set after AnyOf was built still
// counts.
func (v *IdentityVerifier) readsAuthorization() bool {
	if v == nil {
		return false
	}
	if v.ReadsAuthorization {
		return true
	}
	for _, member := range v.members {
		if member.readsAuthorization() {
			return true
		}
	}
	return false
}

// IdentityError is an identity rejection: the response an HTTP flow returns
// when an offer's identity verifiers reject the request. No Challenge is
// issued and no Payment credential is verified or settled.
type IdentityError struct {
	// Status is the rejection's status.
	Status IdentityStatus
	// Reason is the rejection's text for the client.
	Reason string
	// Header holds the verifiers' response headers.
	Header http.Header

	// credential reports whether the request carried a Payment credential.
	credential bool
}

// Error returns the rejection's status and reason.
func (e *IdentityError) Error() string {
	return "identity " + string(e.Status) + ": " + e.Reason
}

// StatusCode returns the HTTP status code of the rejection: 401 for missing
// or invalid, 403 for forbidden, 503 for unavailable and 500 for any other
// status.
func (e *IdentityError) StatusCode() int {
	if code, ok := identityStatusCodes[e.Status]; ok {
		return code
	}
	return http.StatusInternalServerError
}

// ServeHTTP writes the rejection as mppx does: Cache-Control: no-store and
// the verifiers' headers, then the reason as text/plain or, for a 403, an
// application/problem+json access-denied problem whose detail adds that no
// payment was settled when the request carried no Payment credential.
func (e *IdentityError) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	header := w.Header()
	for name, values := range e.Header {
		for _, value := range values {
			header.Add(name, value)
		}
	}
	header.Set("Cache-Control", "no-store")
	code := e.StatusCode()
	if code != http.StatusForbidden {
		header.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(e.Reason)) //nolint:gosec // G705: served as text/plain, as mppx sends the reason
		return
	}
	detail := e.Reason
	if !strings.HasSuffix(detail, ".") && !strings.HasSuffix(detail, "!") && !strings.HasSuffix(detail, "?") {
		detail += "."
	}
	if !e.credential {
		detail += " No payment was settled."
	}
	body, _ := json.Marshal(map[string]any{
		"type":   ProblemTypeAccessDenied,
		"title":  "Access Denied",
		"status": code,
		"detail": detail,
	})
	header.Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// errIdentityTransport reports route identity outside an HTTP flow.
var errIdentityTransport = errors.New("server: route identity requires the HTTP transport")

// errIdentityAuthorization reports a verifier that reads Authorization on an
// Mpp that reads its Payment credential from Authorization.
var errIdentityAuthorization = errors.New("server: an identity verifier on this route reads Authorization: create the server WithRequiresAuth(true)")

// errIdentityVerify reports a verifier with no Verify function.
var errIdentityVerify = errors.New("server: identity verifier has no Verify function")

// identityContext runs each verifier at most once per request, so a
// verifier several offers share checks its proof once.
type identityContext struct {
	request  *http.Request
	outcomes map[*IdentityVerifier]IdentityVerification
	values   map[*IdentityVerifier]any
}

// evaluate runs one verifier, or each AnyOf member, at most once.
func (c *identityContext) evaluate(v *IdentityVerifier) IdentityVerification {
	if outcome, ok := c.outcomes[v]; ok {
		return outcome
	}
	var outcome IdentityVerification
	if v.members != nil {
		outcomes := make([]IdentityVerification, len(v.members))
		for i, member := range v.members {
			outcomes[i] = c.evaluate(member)
		}
		outcome = combineAnyOf(outcomes)
	} else {
		outcome = safeVerify(v, c.request)
	}
	c.outcomes[v] = outcome
	return outcome
}

// safeVerify runs v.Verify, failing closed: a panic is unavailable.
func safeVerify(v *IdentityVerifier, r *http.Request) (outcome IdentityVerification) {
	defer func() {
		if recover() != nil {
			outcome = IdentityVerification{Status: IdentityUnavailable}
		}
	}()
	return v.Verify(r)
}

// combineAnyOf accepts the first valid outcome, otherwise decides a
// rejection from every outcome.
func combineAnyOf(outcomes []IdentityVerification) IdentityVerification {
	for i, outcome := range outcomes {
		if outcome.Status == IdentityValid {
			return IdentityVerification{Status: IdentityValid, Value: AnyOfValue{Index: i, Value: outcome.Value}}
		}
	}
	rejection := decideIdentity(outcomes)
	if rejection.Status == IdentityMissing {
		rejection.Reason = "None of the accepted identity proofs was presented."
	}
	return IdentityVerification{Status: rejection.Status, Reason: rejection.Reason, Header: rejection.Header}
}

// verify runs verifiers: nil when every one is valid, recording each value
// at every AnyOf level, otherwise the rejection decided by precedence.
func (c *identityContext) verify(verifiers []*IdentityVerifier) *IdentityError {
	var rejected []IdentityVerification
	for _, verifier := range verifiers {
		outcome := c.evaluate(verifier)
		if outcome.Status != IdentityValid {
			rejected = append(rejected, outcome)
			continue
		}
		c.record(verifier, outcome.Value)
	}
	if len(rejected) == 0 {
		return nil
	}
	return decideIdentity(rejected)
}

// record stores a valid verifier's value and, for AnyOf, its valid member's.
func (c *identityContext) record(v *IdentityVerifier, value any) {
	c.values[v] = value
	if anyOf, ok := value.(AnyOfValue); ok && v.members != nil {
		c.record(v.members[anyOf.Index], anyOf.Value)
	}
}

// decideIdentity decides one rejection from rejected outcomes: the first
// outcome with the highest precedence decides the status and reason, and
// every outcome's headers are merged.
func decideIdentity(outcomes []IdentityVerification) *IdentityError {
	rank := func(status IdentityStatus) int {
		for i, s := range identityPrecedence {
			if s == status {
				return i
			}
		}
		return len(identityPrecedence)
	}
	var winner *IdentityError
	header := http.Header{}
	for _, outcome := range outcomes {
		normalized := normalizeIdentity(outcome)
		for name, values := range normalized.Header {
			for _, value := range values {
				// A verifier reached twice, such as one shared by two AnyOf
				// members, sends its challenge once.
				if !slices.Contains(header.Values(name), value) {
					header.Add(name, value)
				}
			}
		}
		if winner == nil || rank(normalized.Status) < rank(winner.Status) {
			winner = normalized
		}
	}
	winner.Header = header
	return winner
}

// normalizeIdentity maps a rejected outcome to its fixed status and reason,
// failing closed: an unknown status is invalid.
func normalizeIdentity(outcome IdentityVerification) *IdentityError {
	if _, known := identityStatusCodes[outcome.Status]; !known {
		return &IdentityError{
			Status: IdentityInvalid,
			Reason: "The identity verifier returned an unknown status.",
			Header: outcome.Header,
		}
	}
	reason := outcome.Reason
	if reason == "" {
		reason = identityDefaultReasons[outcome.Status]
	}
	return &IdentityError{Status: outcome.Status, Reason: reason, Header: outcome.Header}
}

// checkIdentityVerifier reports a nil verifier or one with no Verify
// function, at any AnyOf level.
func checkIdentityVerifier(v *IdentityVerifier) error {
	if v == nil || (v.Verify == nil && v.members == nil) {
		return errIdentityVerify
	}
	for _, member := range v.members {
		if err := checkIdentityVerifier(member); err != nil {
			return err
		}
	}
	return nil
}

// identityOutcome is the identity check of one request's offers.
type identityOutcome struct {
	// accepted lists the offers whose verifiers are all valid, with their
	// Identity cleared.
	accepted []composedEntry
	// rejected lists the other offers.
	rejected []composedEntry
	// rejections holds each rejected offer's rejection, in rejected's order.
	rejections []*IdentityError
	// rejection is the first rejected offer's rejection.
	rejection *IdentityError
	// values holds every valid verifier's value.
	values map[*IdentityVerifier]any
}

// verifyIdentity runs the identity verifiers of every entry once for r, a
// verifier several entries share only once.
func verifyIdentity(entries []composedEntry, r *http.Request) (identityOutcome, error) {
	hasIdentity := false
	for _, entry := range entries {
		for _, verifier := range entry.params.Identity {
			if err := checkIdentityVerifier(verifier); err != nil {
				return identityOutcome{}, err
			}
			if verifier.readsAuthorization() && !entry.mpp.requiresAuth {
				return identityOutcome{}, errIdentityAuthorization
			}
			hasIdentity = true
		}
	}
	if !hasIdentity {
		return identityOutcome{accepted: entries}, nil
	}
	ctx := &identityContext{
		request:  r,
		outcomes: map[*IdentityVerifier]IdentityVerification{},
		values:   map[*IdentityVerifier]any{},
	}
	outcome := identityOutcome{accepted: make([]composedEntry, 0, len(entries)), values: ctx.values}
	credential := hasPaymentCredential(r.Header)
	for _, entry := range entries {
		rejection := ctx.verify(entry.params.Identity)
		entry.params.Identity = nil
		if rejection == nil {
			outcome.accepted = append(outcome.accepted, entry)
			continue
		}
		rejection.credential = credential
		if outcome.rejection == nil {
			outcome.rejection = rejection
		}
		outcome.rejected = append(outcome.rejected, entry)
		outcome.rejections = append(outcome.rejections, rejection)
	}
	return outcome, nil
}

// hasPaymentCredential reports whether header carries a Payment credential
// in Authorization or Payment-Authorization.
func hasPaymentCredential(header http.Header) bool {
	for _, name := range []string{mpp.HeaderAuthorization, mpp.HeaderPaymentAuthorization} {
		for _, value := range header.Values(name) {
			// Any Payment scheme counts, even in a header the strict
			// extractor refuses (oversized or with several credentials); an
			// oversized header of another scheme carries none.
			for _, item := range mpp.SplitAuthenticate(value) {
				name, _, _ := strings.Cut(strings.TrimSpace(item), " ")
				if strings.EqualFold(name, mpp.SchemePayment) {
					return true
				}
			}
		}
	}
	return false
}

type identityValuesKey struct{}

// ContextWithIdentity returns ctx carrying the identity values result
// verified, which IdentityValueFromContext reads. ChargeMiddleware,
// ComposeMiddleware and the Gin, Echo and Fiber adapters add them for the
// protected handler.
func ContextWithIdentity(ctx context.Context, result *ChargeResult) context.Context {
	if result == nil || len(result.identity) == 0 {
		return ctx
	}
	return context.WithValue(ctx, identityValuesKey{}, result.identity)
}

// IdentityValueFromContext returns the value verifier verified for the
// request, as mppx's identity results. An AnyOf verifier's value is an
// AnyOfValue; its valid member's own value is recorded too.
func IdentityValueFromContext(ctx context.Context, verifier *IdentityVerifier) (any, bool) {
	values, _ := ctx.Value(identityValuesKey{}).(map[*IdentityVerifier]any)
	value, ok := values[verifier]
	return value, ok
}

// IdentityValue returns the value verifier verified for the request this
// result answers.
func (r *ChargeResult) IdentityValue(verifier *IdentityVerifier) (any, bool) {
	if r == nil {
		return nil, false
	}
	value, ok := r.identity[verifier]
	return value, ok
}

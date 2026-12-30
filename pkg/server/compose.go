package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Offer pairs an Mpp instance with the ChargeParams of one payment option.
// Pass several to Compose, ComposeRequest or ComposeMiddleware to offer
// multiple payment options for one resource. It is the preferred name for
// ComposeConfig.
type Offer = ComposeConfig

// ComposeConfig pairs an Mpp instance with the ChargeParams for one payment
// method and intent (ChargeParams.Intent, charge by default). Pass one or more of these to ComposeMiddleware to advertise multiple
// payment options on a single route. New code can use its alias Offer.
type ComposeConfig struct {
	Mpp    *Mpp
	Params ChargeParams
}

// composedEntry is a frozen, pre-resolved config entry used at request time.
type composedEntry struct {
	mpp    *Mpp
	params ChargeParams
	// requestHeaders reports that params carry the HTTP request's raw
	// Authorization and Payment-Authorization values, as ChargeMiddleware
	// passed them before the shared flow, so request builders also see an
	// application credential such as a Bearer API key.
	requestHeaders bool
}

// withRequestHeaders returns a copy of entries whose params carry the raw
// Authorization and Payment-Authorization values of header: the first field
// line of each, except that the field credential arrived in (source) carries
// the field line holding credential, so Charge verifies the credential
// composePaymentCredential found even when it is in a later field line.
func withRequestHeaders(entries []composedEntry, header http.Header, credential string, source credentialSource) []composedEntry {
	authorization := header.Get(mpp.HeaderAuthorization)
	paymentAuthorization := header.Get(mpp.HeaderPaymentAuthorization)
	switch source {
	case sourceAuthorization:
		authorization = fieldLineWith(header, mpp.HeaderAuthorization, credential, authorization)
	case sourcePaymentAuthorization:
		paymentAuthorization = fieldLineWith(header, mpp.HeaderPaymentAuthorization, credential, paymentAuthorization)
	}
	bound := make([]composedEntry, len(entries))
	for i, entry := range entries {
		entry.params.Authorization = authorization
		entry.params.PaymentAuthorization = paymentAuthorization
		entry.requestHeaders = true
		bound[i] = entry
	}
	return bound
}

// fieldLineWith returns the field line of header field name that carries
// credential, as paymentCredentialField found it, or first when credential is
// empty or no line carries it.
func fieldLineWith(header http.Header, name, credential, first string) string {
	if credential == "" {
		return first
	}
	for _, value := range header.Values(name) {
		if value == credential {
			return value
		}
		if found, err := mpp.FindPaymentAuthorizationStrict(value); err == nil && found == credential {
			return value
		}
	}
	return first
}

// ComposeMiddleware creates an http.Handler middleware that supports multiple
// payment methods on a single route.
//
// When no credential is present, it fans out to every configured method and
// returns a merged 402 response with one WWW-Authenticate header per method.
// When a credential is present, it dispatches to the matching method by
// comparing the credential's echoed method, intent, and canonical request.
//
// All configs must share the same realm. ComposeMiddleware panics if configs
// is empty, any Mpp is nil, or realms differ.
func ComposeMiddleware(configs ...ComposeConfig) func(http.Handler) http.Handler {
	if len(configs) == 0 {
		panic("server: ComposeMiddleware requires at least one ComposeConfig")
	}
	entries, _, err := newComposedEntries(configs, true)
	if err != nil {
		panic(err.Error())
	}
	return paymentFlow{entries: entries}.middleware()
}

// ComposeRequest runs a composed charge for an HTTP request, like
// ComposeMiddleware does for each request, reading the Payment credential,
// body and route scope from r (see Mpp.ChargeRequest). An offer whose
// Params.MppxScope is set keeps that scope.
//
// It always returns a non-nil result. Write it with its ServeHTTP method
// before anything else, as for Mpp.ChargeRequest: that writes the 402 or
// problem response, or, for a verified payment, sets the Payment-Receipt
// header for the resource the handler then writes.
func ComposeRequest(r *http.Request, offers ...Offer) (*ChargeResult, error) {
	entries, _, err := newComposedEntries(offers, false)
	return paymentFlow{entries: entries, err: err}.serveRequest(r)
}

// newComposedEntries validates configs and freezes them into entries that
// share one realm. With buildRequests it also checks that every config can
// issue its offers now, which ComposeMiddleware does once at construction.
func newComposedEntries(configs []ComposeConfig, buildRequests bool) ([]composedEntry, string, error) {
	if len(configs) == 0 {
		return nil, "", fmt.Errorf("server: compose requires at least one ComposeConfig")
	}
	if configs[0].Mpp == nil {
		return nil, "", fmt.Errorf("server: ComposeConfig[0].Mpp is nil")
	}

	realm := configs[0].Mpp.realm
	entries := make([]composedEntry, len(configs))
	for i, cfg := range configs {
		if cfg.Mpp == nil {
			return nil, "", fmt.Errorf("server: ComposeConfig[%d].Mpp is nil", i)
		}
		if cfg.Mpp.realm != realm {
			return nil, "", fmt.Errorf("server: ComposeConfig[%d] realm %q differs from [0] realm %q", i, cfg.Mpp.realm, realm)
		}
		if buildRequests {
			if _, err := cfg.Mpp.buildChargeRequests(cfg.Params); err != nil && !errors.Is(err, ErrOfferUnavailable) {
				return nil, "", fmt.Errorf("server: ComposeConfig[%d] buildChargeRequest: %w", i, err)
			}
		}
		entries[i] = composedEntry{
			mpp:    cfg.Mpp,
			params: cfg.Params,
		}
	}
	return entries, realm, nil
}

// Compose runs a composed charge for transports other than HTTP, such as
// MCP, that carry the Payment credential themselves. authorization is the
// credential formatted as an Authorization value ("Payment <base64url>"), or
// empty when the client sent none.
//
// Without a credential it returns every offered Challenge in offer order.
// With one it verifies it against the offer whose method, intent and request
// it echoes, like ComposeMiddleware. A malformed credential returns every
// Challenge its method and intent offer (or every Challenge) with a
// malformed-credential error. Each offer's ChargeParams are used as given:
// set Body or MppxScope there to bind them. The result is nil only when err
// is non-nil and no Challenge could be issued.
func Compose(ctx context.Context, authorization string, offers ...Offer) (*ChargeResult, error) {
	// Offers are not built up front: an offer that can no longer be issued,
	// such as a sponsored one close to its fixed Expires, must not reject a
	// Credential for another offer.
	entries, _, err := newComposedEntries(offers, false)
	if err != nil {
		return nil, err
	}
	// ParseCredential takes a single "Payment <token>" value: pick it out of
	// a merged Authorization value first, as the HTTP flows do.
	if credential, err := mpp.FindPaymentAuthorizationStrict(authorization); err == nil && credential != "" {
		authorization = credential
	}
	result, err := paymentFlow{entries: entries}.run(ctx, authorization, sourceAny, "", nil)
	if err != nil && !result.IsChallenge() {
		return nil, err
	}
	return result, err
}

// composeRetryResult answers a credential rejected with err, such as a
// malformed one, with every Challenge its method and intent offer, or every
// Challenge when none match, and the Mpp that issued each.
func composeRetryResult(
	ctx context.Context,
	entries []composedEntry,
	cred *mpp.Credential,
	body []byte,
	scope string,
	err error,
) (*ChargeResult, []*Mpp, error) {
	var challenges []*mpp.Challenge
	var issuers []*Mpp
	if cred != nil {
		for _, entry := range findEntriesByMethodIntent(entries, cred) {
			offered, chErr := freshComposeChallenges(ctx, entry, body, scope)
			if chErr != nil {
				continue
			}
			challenges = append(challenges, offered...)
			issuers = append(issuers, issuedBy(entry.mpp, len(offered))...)
		}
	}
	if len(challenges) == 0 {
		var collectErr error
		challenges, issuers, collectErr = collectComposeChallenges(ctx, entries, body, scope)
		if collectErr != nil {
			return failedFlow(composeChallengeCollectionError(err, collectErr))
		}
	}
	result, err := challengeResult(challenges, err)
	return result, issuers, err
}

// collectComposeChallenges issues every offer's Challenges, in offer order,
// and returns the Mpp that issued each. It fails when any offer fails.
func collectComposeChallenges(ctx context.Context, entries []composedEntry, body []byte, scope string) ([]*mpp.Challenge, []*Mpp, error) {
	var challenges []*mpp.Challenge
	var issuers []*Mpp
	for _, entry := range entries {
		offered, err := freshComposeChallenges(ctx, entry, body, scope)
		if err != nil {
			return nil, nil, err
		}
		challenges = append(challenges, offered...)
		issuers = append(issuers, issuedBy(entry.mpp, len(offered))...)
	}
	if len(challenges) == 0 {
		return nil, nil, errNoChallenges
	}
	return challenges, issuers, nil
}

// freshComposeChallenges issues every Challenge offered by one compose entry.
// The flow reports them to ChallengeCreated once it returns them.
func freshComposeChallenges(ctx context.Context, entry composedEntry, body []byte, scope string) ([]*mpp.Challenge, error) {
	params := entry.requestParams("", sourceAny, scope, body)
	result, err := entry.mpp.chargeWithEvents(ctx, params, false)
	if errors.Is(err, ErrOfferUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return result.Challenges, nil
}

// requestParams returns the entry's ChargeParams bound to one request: the
// Payment credential, the request scope unless the params set their own, and
// a non-empty body. For an HTTP request the params keep the request's raw
// Authorization and Payment-Authorization values; when issuing Challenges
// (credential empty) a value carrying a Payment credential is left out, so
// Charge issues a Challenge rather than verifying it.
func (entry composedEntry) requestParams(credential string, source credentialSource, scope string, body []byte) ChargeParams {
	params := entry.params
	switch {
	case !entry.requestHeaders:
		params.Authorization, params.PaymentAuthorization = credentialFields(credential, source)
	case credential == "":
		params.Authorization = withoutPaymentCredential(params.Authorization)
		params.PaymentAuthorization = withoutPaymentCredential(params.PaymentAuthorization)
	}
	params = params.WithDefaultScope(scope)
	if len(body) > 0 {
		params.Body = body
	}
	return params
}

// credentialFields returns the Authorization and Payment-Authorization values
// that carry credential as it arrived from source: only the field it was sent
// in, or both for a transport other than HTTP.
func credentialFields(credential string, source credentialSource) (authorization, paymentAuthorization string) {
	switch source {
	case sourceAuthorization:
		return credential, ""
	case sourcePaymentAuthorization:
		return "", credential
	default:
		return credential, credential
	}
}

// withoutPaymentCredential returns value, an Authorization or
// Payment-Authorization header value, or empty when it carries a Payment
// credential, readable or not.
func withoutPaymentCredential(value string) string {
	if credential, err := mpp.FindPaymentAuthorizationStrict(value); err != nil || credential != "" {
		return ""
	}
	return value
}

// composeChallengeCollectionError reports that no challenge could be issued in
// answer to a malformed credential. The collection failure is the primary
// error: the client's malformed-credential PaymentError is kept only as text,
// so the response is the server failure, not a client error with no offer.
func composeChallengeCollectionError(malformed, collectErr error) error {
	return fmt.Errorf("server: issuing challenges after malformed credential (%v): %w", malformed, collectErr)
}

// findEntriesByMethodIntent returns every compose entry whose method and intent
// match the credential. Multiple configs can share method+intent while differing
// by amount, currency, or opaque metadata; reissue all of them so the client can
// retry the option it originally selected.
func findEntriesByMethodIntent(entries []composedEntry, cred *mpp.Credential) []composedEntry {
	var matched []composedEntry
	for _, entry := range entries {
		if entry.offersMethodIntent(cred) {
			matched = append(matched, entry)
		}
	}
	return matched
}

// findMatchingEntry selects the entry whose method, intent, and canonical
// request match the credential. This allows multiple entries with the same
// method+intent but different amounts, currencies, or opaque metadata.
// authorization is the Payment credential cred was parsed from; offers are
// built against it as received, not a re-encoding of cred, which can grow
// past the header size limit. Only entries that read their credential from
// source are considered. Offers are built from the same request-bound params
// (scope and body) the flow issues Challenges from, so a builder that reads
// them offers the same requests it issued. Of several exact matches, it
// considers those the credential is bound to (bindCredential, as their Charge
// checks: secret key, body digest and the rest), and selects the one that
// marks its Challenges with the same grace for expired Credentials, else the
// one that gives the credential the longest, as mppx: the time plays no part,
// so a Credential always reaches the same offer and its records of used
// payments. An exact match that refuses the credential is selected only when
// no other accepts it. Without an exact match, such as for a credential scoped
// to another route, it falls back to an entry with the credential's request,
// then for its method and intent, then for its method alone, whose Charge then
// rejects the credential with retry Challenges.
func findMatchingEntry(entries []composedEntry, cred *mpp.Credential, authorization string, source credentialSource, scope string, body []byte) (composedEntry, bool, error) {
	echoedRequest, err := echoedRequestMap(cred)
	if err != nil {
		return composedEntry{}, false, mpp.ErrMalformedCredential(fmt.Sprintf("invalid echoed request: %v", err)).WithCause(err)
	}

	// Prefer an exact match on method + intent + request.
	var (
		best      *composedEntry
		bestGrace time.Duration
		// refusing is the first exact match the Credential is not bound to,
		// such as one with another secret key.
		refusing *composedEntry
	)
	for i, entry := range entries {
		if !source.accepts(entry.mpp) || !entry.offersMethodIntent(cred) {
			continue
		}
		params := entry.requestParams(authorization, source, scope, body)
		requests, err := entry.mpp.buildChargeRequests(params)
		if errors.Is(err, ErrOfferUnavailable) {
			continue
		}
		var meta map[string]string
		if err == nil {
			meta, err = params.challengeMeta()
		}
		if err != nil {
			if best != nil || refusing != nil {
				// An offer has the Credential's terms: one after it that can't
				// be built doesn't reject it.
				continue
			}
			return composedEntry{}, false, err
		}
		if !maps.Equal(applicationMeta(cred.Challenge.Opaque), meta) {
			continue
		}
		offered := slices.IndexFunc(requests, func(request map[string]any) bool {
			return requestBindingEqual(echoedRequest, request)
		})
		if offered < 0 {
			continue
		}
		intent, err := methodIntent(entry.mpp.method, entry.params.intentName())
		if err != nil {
			continue // offersMethodIntent resolved it.
		}
		terms := VerifyParams{
			SecretKey:          entry.mpp.secretKey,
			PreviousSecretKeys: entry.mpp.previousSecretKeys,
			Realm:              entry.mpp.realm,
			Method:             entry.mpp.method.Name(),
			Intent:             intent,
			Request:            requests[offered],
			Meta:               meta,
			Body:               params.Body,
		}.routeTerms()
		if _, err := bindCredential(cred, terms); err != nil {
			if refusing == nil {
				refusing = &entries[i]
			}
			continue
		}
		if issuedExpiryGrace(intent) == cred.Challenge.Opaque[expiryGraceKey] {
			return entry, true, nil
		}
		if grace := expiryGrace(intent, cred); best == nil || grace > bestGrace {
			best, bestGrace = &entries[i], grace
		}
	}
	if best == nil {
		best = refusing
	}
	if best != nil {
		return *best, true, nil
	}

	// Fall back to method + intent, then to method only (let Charge return
	// the precise error with retry Challenges). An entry that offers nothing
	// for this request can issue no retry Challenges, so it is skipped.
	available := func(entry composedEntry) bool {
		_, err := entry.mpp.buildChargeRequests(entry.requestParams(authorization, source, scope, body))
		return !errors.Is(err, ErrOfferUnavailable)
	}
	hasTerms := func(entry composedEntry) bool {
		requests, err := entry.mpp.buildChargeRequests(entry.requestParams(authorization, source, scope, body))
		return err == nil && slices.ContainsFunc(requests, func(request map[string]any) bool {
			return requestBindingEqual(echoedRequest, request)
		})
	}
	// The offer with the Credential's terms rejects it first, as in mppx, so its
	// retry Challenge is for the offer the client is paying, such as one in the
	// currency of its session channel.
	for _, entry := range entries {
		if source.accepts(entry.mpp) && entry.offersMethodIntent(cred) && hasTerms(entry) {
			return entry, true, nil
		}
	}
	for _, entry := range entries {
		if source.accepts(entry.mpp) && entry.offersMethodIntent(cred) && available(entry) {
			return entry, true, nil
		}
	}
	for _, entry := range entries {
		if source.accepts(entry.mpp) && cred.Challenge.Method == entry.mpp.method.Name() && available(entry) {
			return entry, true, nil
		}
	}

	return composedEntry{}, false, nil
}

// offersMethodIntent reports whether the entry offers the credential's
// method and intent: the entry's own intent (ChargeParams.Intent), not any
// intent its method supports, so a route offering one method's charge and
// session matches each Credential to the offer of its intent.
func (entry composedEntry) offersMethodIntent(cred *mpp.Credential) bool {
	method := entry.mpp.method
	if cred.Challenge.Method != method.Name() {
		return false
	}
	intent, err := methodIntent(method, entry.params.intentName())
	return err == nil && cred.Challenge.Intent == intent.Name()
}

// offersMethod reports whether any entry offers the credential's method,
// whatever field it reads its credential from.
func offersMethod(entries []composedEntry, cred *mpp.Credential) bool {
	for _, entry := range entries {
		if cred.Challenge.Method == entry.mpp.method.Name() {
			return true
		}
	}
	return false
}

// offersMethodFrom reports whether any entry that reads its credential from
// source offers the credential's method.
func offersMethodFrom(entries []composedEntry, cred *mpp.Credential, source credentialSource) bool {
	for _, entry := range entries {
		if source.accepts(entry.mpp) && cred.Challenge.Method == entry.mpp.method.Name() {
			return true
		}
	}
	return false
}

// composePaymentCredential returns the one Payment credential header carries
// and the field it arrived in. Every Authorization and Payment-Authorization
// value is checked: more than one Payment credential in a request is an error
// (400 bad-request, as the core specification requires). A credential in a
// field no entry reads (Authorization for entries created WithRequiresAuth,
// Payment-Authorization for the others) is ignored, as if absent.
func composePaymentCredential(entries []composedEntry, header http.Header) (string, credentialSource, error) {
	needsDefault := false
	needsAuth := false
	for _, entry := range entries {
		if entry.mpp.requiresAuth {
			needsAuth = true
		} else {
			needsDefault = true
		}
	}

	authorization, err := paymentCredentialField(header, mpp.HeaderAuthorization)
	if err != nil {
		return "", sourceAny, err
	}
	paymentAuthorization, err := paymentCredentialField(header, mpp.HeaderPaymentAuthorization)
	if err != nil {
		return "", sourceAny, err
	}
	if authorization != "" && paymentAuthorization != "" {
		return "", sourceAny, errMultiplePaymentCredentials
	}
	if paymentAuthorization != "" && needsAuth {
		return paymentAuthorization, sourcePaymentAuthorization, nil
	}
	if authorization != "" && needsDefault {
		return authorization, sourceAuthorization, nil
	}
	return "", sourceAuthorization, nil
}

// errMultiplePaymentCredentials reports a request carrying more than one
// Payment credential.
var errMultiplePaymentCredentials = errors.New("mpp: multiple Payment credentials")

// paymentCredentialField returns the Payment credential in the values of the
// header field name, or an error when they carry more than one. A value over
// the size servers must accept is returned as is when it uses the Payment
// scheme, so parsing rejects it as a malformed credential.
func paymentCredentialField(header http.Header, name string) (string, error) {
	var found string
	for _, value := range header.Values(name) {
		credential := ""
		if len(value) > maxCredentialBytes {
			// Count every Payment credential first, so an oversized value
			// carrying several still gets 400 rather than malformed-credential.
			payments := 0
			for _, part := range mpp.SplitAuthenticate(value) {
				scheme, token, _ := strings.Cut(strings.TrimSpace(part), " ")
				if strings.EqualFold(scheme, mpp.SchemePayment) && strings.TrimSpace(token) != "" {
					payments++
				}
			}
			if payments > 1 {
				return "", errMultiplePaymentCredentials
			}
			if payments == 1 {
				credential = value
			}
		} else {
			var err error
			credential, err = mpp.FindPaymentAuthorizationStrict(value)
			if err != nil {
				return "", errMultiplePaymentCredentials
			}
		}
		if credential == "" {
			continue
		}
		if found != "" {
			return "", errMultiplePaymentCredentials
		}
		found = credential
	}
	return found, nil
}

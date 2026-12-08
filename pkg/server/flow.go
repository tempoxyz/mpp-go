package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/internal/acceptpayment"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// paymentFlow is the framework-neutral charge flow behind ChargeMiddleware,
// ComposeMiddleware, ChargeRequest, ComposeRequest, Compose and the Gin, Echo
// and Fiber adapters. A single-offer flow behaves as a composition of one.
//
// The flow returns a *ChargeResult: a verified (Credential, Receipt) pair the
// transport serves the resource for, or Challenges and an error that
// ChargeResult.ServeHTTP writes as the 402 or problem response.
type paymentFlow struct {
	entries []composedEntry
	// err is a configuration error every request reports.
	err error
	// acceptPayment is the request's parsed Accept-Payment header, nil when
	// absent or malformed.
	acceptPayment []acceptpayment.Entry
}

// errNoChargeResult reports a nil *ChargeResult written as a response.
var errNoChargeResult = errors.New("server: no charge result")

// middleware serves next for every request the flow verifies a payment for,
// and writes the payment response for every other request.
func (f paymentFlow) middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			result, err := f.serveRequest(r)
			if err != nil || result.IsChallenge() {
				result.ServeHTTP(w, r)
				return
			}
			r = r.WithContext(ContextWithIdentity(r.Context(), result))
			serveVerified(next, w, r, result.Credential, result.Receipt)
		})
	}
}

// serveRequest runs the flow for an HTTP request: the Payment credential from
// its headers, its body (restored for the protected handler) and its scope.
// It always returns a non-nil result.
func (f paymentFlow) serveRequest(r *http.Request) (*ChargeResult, error) {
	body, err := ReadRequestBody(r)
	if err != nil {
		return failedResult(RequestBodyError(err))
	}
	if f.err != nil {
		return failedResult(f.err)
	}
	if f.requiresHTTPS() && !usedHTTPS(r) {
		// HTTPS-only mode: no Challenge is issued and no Credential read
		// over plain HTTP, as mppx's requireHttps.
		return failedResult(mpp.ErrBadRequest("Payment requires HTTPS"))
	}
	identity, err := verifyIdentity(f.entries, r)
	if err != nil {
		return failedResult(err)
	}
	if len(identity.accepted) == 0 {
		// Every offer rejects the request's identity: no Challenge is
		// issued and no Payment credential read, as mppx's route identity.
		// A Credential that echoes one rejected offer gets that offer's
		// rejection, as mppx calls the matched handler first.
		if credential, _, err := composePaymentCredential(f.entries, r.Header); err == nil && credential != "" {
			if rejection := echoedRejection(identity, credential); rejection != nil {
				return failedResult(rejection)
			}
		}
		return failedResult(identity.rejection)
	}
	result, err := f.serveIdentified(r, body, identity)
	result.identity = identity.values
	return result, err
}

// serveIdentified runs the flow for an HTTP request whose identity some
// offers accept: only those offers issue Challenges and accept Credentials,
// and a Credential that only a rejected offer issued gets the rejection.
func (f paymentFlow) serveIdentified(r *http.Request, body []byte, identity identityOutcome) (*ChargeResult, error) {
	credential, source, err := composePaymentCredential(f.entries, r.Header)
	if identity.rejection != nil && err == nil && credential != "" {
		if rejection := echoedRejection(identity, credential); rejection != nil {
			return failedResult(rejection)
		}
	}
	f.entries = identity.accepted
	if err != nil {
		// The client sent a Payment credential that cannot be read, which a
		// direct Charge reports to PaymentFailed too.
		err = mpp.ErrBadRequest(err.Error())
		f.paymentFailed(r.Context(), nil, err)
		return failedResult(err)
	}
	// Builders and Charge see the request's raw headers, including an
	// application Authorization value on a WithRequiresAuth route, while
	// source still decides which offers accept the credential.
	f.entries = withRequestHeaders(f.entries, r.Header, credential, source)
	if values := r.Header.Values(mpp.HeaderAcceptPayment); acceptPaymentSize(values) <= acceptpayment.MaxServerHeaderBytes {
		// A malformed or oversized header is ignored: every offer is
		// returned in server order (core specification, Accept-Payment).
		if header := strings.Join(values, ", "); header != "" {
			f.acceptPayment, _ = acceptpayment.Parse(header)
		}
	}
	// The request a payment pays for, so that the same Credential sent
	// again for it can recover the payment (see paymentreplay.Applies).
	// A request with a verified identity is never recoverable: neither the
	// Challenge nor the settled record binds the identity that paid, so a
	// copy of the Credential would hand the paid response to another
	// signed-in user.
	ctx := r.Context()
	if len(identity.values) == 0 {
		ctx = paymentreplay.WithRequest(ctx, paymentreplay.Request{Method: r.Method, URL: requestURL(r)})
	}
	return f.run(ctx, credential, source, ScopeFromHTTPRequest(r, ""), body)
}

// requestURL identifies the resource r requests: its host and request target
// (path and query).
func requestURL(r *http.Request) string {
	host := r.Host
	target := r.RequestURI
	if r.URL != nil {
		if host == "" {
			host = r.URL.Host
		}
		target = r.URL.RequestURI()
	}
	return strings.ToLower(host) + target
}

// echoedRejection returns the rejection of the rejected offer whose method
// and intent credential echoes, or nil when it echoes an accepted offer's or
// none.
func echoedRejection(identity identityOutcome, credential string) *IdentityError {
	cred, err := mpp.ParseCredential(credential)
	if err != nil {
		return nil
	}
	for _, entry := range identity.accepted {
		if entry.offersMethodIntent(cred) {
			return nil
		}
	}
	for i, entry := range identity.rejected {
		if entry.offersMethodIntent(cred) {
			return identity.rejections[i]
		}
	}
	return nil
}

// requiresHTTPS reports whether any offer's Mpp is in HTTPS-only mode.
func (f paymentFlow) requiresHTTPS() bool {
	for _, entry := range f.entries {
		if entry.mpp != nil && entry.mpp.requireHTTPS {
			return true
		}
	}
	return false
}

// usedHTTPS reports whether r arrived over HTTPS: its first
// X-Forwarded-Proto value is https or, without that header, it arrived over
// TLS or for a loopback host (localhost, 127.0.0.0/8, ::1), as mppx's
// Https.allowsRequest.
func usedHTTPS(r *http.Request) bool {
	if values := r.Header.Values("X-Forwarded-Proto"); len(values) > 0 {
		first, _, _ := strings.Cut(values[0], ",")
		return strings.EqualFold(strings.TrimSpace(first), "https")
	}
	if r.TLS != nil {
		return true
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() && (ip.To4() != nil || host == "::1")
}

// credentialSource is the field a Payment credential arrived in.
type credentialSource int

const (
	// sourceAny is a credential a transport other than HTTP carries, such as
	// MCP, which every offer accepts.
	sourceAny credentialSource = iota
	// sourceAuthorization is the Authorization header, which only offers
	// whose Mpp is not created WithRequiresAuth accept.
	sourceAuthorization
	// sourcePaymentAuthorization is the Payment-Authorization header, which
	// only offers whose Mpp is created WithRequiresAuth accept.
	sourcePaymentAuthorization
)

// accepts reports whether m reads its Payment credential from source.
func (s credentialSource) accepts(m *Mpp) bool {
	switch s {
	case sourceAuthorization:
		return !m.requiresAuth
	case sourcePaymentAuthorization:
		return m.requiresAuth
	default:
		return true
	}
}

// selectedBy reports whether the Challenge cred echoes selected source, the
// field the credential arrived in: Authorization unless the Challenge named
// another header. A transport other than HTTP carries any credential.
func (s credentialSource) selectedBy(cred *mpp.Credential) bool {
	switch s {
	case sourceAuthorization:
		return cred.Challenge.Header == ""
	case sourcePaymentAuthorization:
		return strings.EqualFold(cred.Challenge.Header, mpp.HeaderPaymentAuthorization)
	default:
		return true
	}
}

// run verifies credential, the Payment credential ("Payment <base64url>") or
// empty when the client sent none, against the offer it echoes, binding scope
// and body into every offer that sets no scope of its own. source is the
// field credential arrived in; an offer that reads its credential from
// another field never accepts it. It always returns a non-nil result whose
// err field is the returned error.
//
// It reports ChallengeCreated for the Challenges the result returns, and only
// once the whole set is issued and can be serialized.
func (f paymentFlow) run(ctx context.Context, credential string, source credentialSource, scope string, body []byte) (*ChargeResult, error) {
	result, issuers, err := f.charge(ctx, credential, source, scope, body)
	issuers = f.negotiate(result, issuers)
	if challenges := result.offers(); len(issuers) == len(challenges) && challengesDelivered(err, challenges) {
		for i, challenge := range challenges {
			issuers[i].challengesCreated(ctx, []*mpp.Challenge{challenge})
		}
	}
	return result, err
}

// charge runs the flow, returning with the result the Mpp that issued each
// Challenge it offers.
func (f paymentFlow) charge(ctx context.Context, credential string, source credentialSource, scope string, body []byte) (*ChargeResult, []*Mpp, error) {
	if f.err != nil {
		return failedFlow(f.err)
	}
	for _, entry := range f.entries {
		if len(entry.params.Identity) > 0 {
			// Only serveRequest verifies route identity, and it clears
			// Identity before it runs the flow.
			return failedFlow(errIdentityTransport)
		}
	}
	if credential == "" {
		challenges, issuers, err := collectComposeChallenges(ctx, f.entries, body, scope)
		if err != nil {
			return failedFlow(err)
		}
		result, err := challengeResult(challenges, nil)
		return result, issuers, err
	}

	cred, err := mpp.ParseCredential(credential)
	if err != nil {
		err = mpp.ErrMalformedCredential(err.Error())
		f.paymentFailed(ctx, nil, err)
		return composeRetryResult(ctx, f.entries, nil, body, scope, err)
	}
	if !source.selectedBy(cred) {
		// The core specification ignores a credential in a field its
		// Challenge did not select, as if absent.
		return f.charge(ctx, "", source, scope, body)
	}
	entry, ok, err := findMatchingEntry(f.entries, cred, credential, source, scope, body)
	if err != nil {
		f.paymentFailed(ctx, cred, err)
		if isMalformedCredential(err) {
			return composeRetryResult(ctx, f.entries, cred, body, scope, err)
		}
		return failedFlow(err)
	}
	if !ok {
		if offersMethodFrom(f.entries, cred, source) {
			// This field's offer for the method offers nothing for this
			// request now, such as an amount below its minimum: refuse the
			// Credential and answer with the Challenges the route offers.
			err := mpp.ErrInvalidChallenge(cred.Challenge.ID, "offer is no longer available")
			f.paymentFailed(ctx, cred, err)
			return composeRetryResult(ctx, f.entries, cred, body, scope, err)
		}
		if offersMethod(f.entries, cred) {
			// The offer for this method reads its credential from the other
			// header. The core specification ignores a credential in a field
			// the Challenge did not select, as if absent: answer with every
			// offer's Challenges, which name the header to send it in.
			return f.charge(ctx, "", source, scope, body)
		}
		err := mpp.ErrMethodUnsupported(cred.Challenge.Method + "/" + cred.Challenge.Intent)
		f.paymentFailed(ctx, cred, err)
		return failedFlow(err)
	}

	result, err := entry.mpp.chargeWithEvents(ctx, entry.requestParams(credential, source, scope, body), false)
	if result == nil {
		return failedFlow(err)
	}
	return result, issuedBy(entry.mpp, len(result.offers())), err
}

// negotiate orders the Challenges result offers by the request's
// Accept-Payment q-values and drops those it gives q=0 or does not match,
// as the core specification's Accept-Payment section says servers SHOULD and
// mppx does. When no offer is acceptable, or the request sent no valid
// header, every offer stays in server order. It returns issuers in the same
// order as the kept Challenges.
func (f paymentFlow) negotiate(result *ChargeResult, issuers []*Mpp) []*Mpp {
	if len(f.acceptPayment) == 0 || result == nil || len(result.Challenges) == 0 {
		return issuers
	}
	challenges := result.Challenges
	order := acceptpayment.Rank(len(challenges), func(i int) (string, string) {
		return challenges[i].Method, challenges[i].Intent
	}, f.acceptPayment)
	if len(order) == 0 {
		return issuers
	}
	ranked := make([]*mpp.Challenge, len(order))
	var rankedIssuers []*Mpp
	if len(issuers) == len(challenges) {
		rankedIssuers = make([]*Mpp, len(order))
	}
	kept := false
	for i, index := range order {
		ranked[i] = challenges[index]
		if rankedIssuers != nil {
			rankedIssuers[i] = issuers[index]
		}
		kept = kept || challenges[index] == result.Challenge
	}
	// Challenge is the offer a submitted Credential echoed, else the first.
	if !kept || result.Challenge == challenges[0] {
		result.Challenge = ranked[0]
	}
	result.Challenges = ranked
	if rankedIssuers == nil {
		return issuers
	}
	return rankedIssuers
}

func failedFlow(err error) (*ChargeResult, []*Mpp, error) {
	result, err := failedResult(err)
	return result, nil, err
}

// issuedBy returns n issuers, all m.
func issuedBy(m *Mpp, n int) []*Mpp {
	issuers := make([]*Mpp, n)
	for i := range issuers {
		issuers[i] = m
	}
	return issuers
}

// paymentFailed reports a Credential the flow rejected before dispatching it
// to an offer's Charge, to the PaymentFailed hook of every distinct Mpp.
func (f paymentFlow) paymentFailed(ctx context.Context, credential *mpp.Credential, err error) {
	payments := make([]*Mpp, 0, len(f.entries))
	for _, entry := range f.entries {
		payments = append(payments, entry.mpp)
	}
	paymentFailedOnce(ctx, payments, credential, err)
}

// paymentFailedOnce calls the PaymentFailed hook of every distinct, non-nil
// Mpp in payments once.
func paymentFailedOnce(ctx context.Context, payments []*Mpp, credential *mpp.Credential, err error) {
	seen := make(map[*Mpp]bool, len(payments))
	for _, payment := range payments {
		if payment == nil || seen[payment] {
			continue
		}
		seen[payment] = true
		payment.paymentFailed(ctx, credential, err)
	}
}

func failedResult(err error) (*ChargeResult, error) {
	return &ChargeResult{err: err}, err
}

func challengeResult(challenges []*mpp.Challenge, err error) (*ChargeResult, error) {
	return &ChargeResult{Challenge: challenges[0], Challenges: challenges, err: err}, err
}

func isMalformedCredential(err error) bool {
	return errors.Is(err, mpp.ErrorTypeMalformedCredential)
}

// ChargeRequest runs the charge for an HTTP request, as ChargeMiddleware does
// for each request. It reads the Payment credential from the Authorization
// header (Payment-Authorization for a handler created WithRequiresAuth), the
// body (restoring r.Body for the handler) and, unless params.MppxScope is
// set, the route scope (see ScopeFromHTTPRequest), overriding the matching
// params fields.
//
// It always returns a non-nil result. Write it with its ServeHTTP method
// before anything else: when err is non-nil or the result IsChallenge, that
// writes the 402 or problem response. Otherwise the payment is verified, the
// result carries its Credential and Receipt, and ServeHTTP sets the
// Payment-Receipt and Cache-Control: private headers for the resource the
// handler then writes.
func (m *Mpp) ChargeRequest(r *http.Request, params ChargeParams) (*ChargeResult, error) {
	return m.flow(params).serveRequest(r)
}

func (m *Mpp) flow(params ChargeParams) paymentFlow {
	if m == nil {
		return paymentFlow{err: errors.New("server: Mpp is nil")}
	}
	return paymentFlow{entries: []composedEntry{{mpp: m, params: params}}}
}

// acceptPaymentSize returns the length of values joined with ", ".
func acceptPaymentSize(values []string) int {
	size := 0
	for i, value := range values {
		if i > 0 {
			size += len(", ")
		}
		size += len(value)
	}
	return size
}

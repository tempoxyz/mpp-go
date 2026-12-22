// Package server provides the server-side MPP payment handler.
//
// It implements the HTTP 402 challenge/credential flow: when a request
// arrives without payment credentials, it returns a 402 with a
// WWW-Authenticate challenge. When valid credentials are provided,
// it verifies them and returns a receipt.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo/tempoparams"
)

// Intent is the interface for payment intents (server-side verification).
type Intent interface {
	Name() string
	Verify(ctx context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error)
}

// ValidatingIntent supports non-mutating credential validation.
//
// Validate must not consume replay state, sign transactions, broadcast, or
// otherwise mutate payment state. Callers must use BroadcastCredential to
// accept a payment after validation.
type ValidatingIntent interface {
	Intent
	Validate(ctx context.Context, credential *mpp.Credential, request map[string]any) (*Validation, error)
}

// BroadcastingIntent supports a split validation and settlement lifecycle.
//
// Broadcast must revalidate the credential before performing its terminal
// payment operation. Verify remains the compatibility path for callers that do
// not use the split lifecycle explicitly.
type BroadcastingIntent interface {
	ValidatingIntent
	Broadcast(ctx context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error)
}

// ExpiryGraceIntent may be implemented by an Intent that keeps accepting some
// Credentials for a bounded time after their Challenge expires: payments the
// intent can prove completed before the expiry, but whose Credential arrived
// later. The intent enforces that proof itself. ExpiryGrace returns how long
// after the expiry it still accepts credential; zero or less gives none. A
// well-formed expires is still required.
//
// The grace applies only to a Challenge that carries the expiry grace marker
// (_mppx_expiry_grace) in its HMAC-bound opaque metadata, as in mppx. Server
// issuance sets it when the intent is an ExpiryGraceIssuer that reports
// IssuesExpiryGrace, so a Challenge issued without it, by an earlier release
// or with no grace configured, is rejected at its expiry.
type ExpiryGraceIntent interface {
	Intent
	ExpiryGrace(credential *mpp.Credential) time.Duration
}

// ExpiryGraceIssuer may be implemented by an ExpiryGraceIntent whose grace
// is configured: when IssuesExpiryGrace reports true, the Challenges issued
// for it carry the expiry grace marker that the grace requires.
type ExpiryGraceIssuer interface {
	ExpiryGraceIntent
	IssuesExpiryGrace() bool
}

// Validation describes a credential accepted without consuming or broadcasting it.
type Validation struct {
	// Challenge is the server-issued challenge echoed by the credential.
	Challenge mpp.ChallengeEcho
	// Credential is the accepted credential.
	Credential *mpp.Credential
	// Details contains method-specific validation metadata.
	Details map[string]any
	// Intent is the validated payment intent.
	Intent string
	// Method is the validated payment method.
	Method string
	// Request is the challenge request bound to the credential.
	Request map[string]any
	// Source is the optional payer identity.
	Source string
}

// VerifyFunc is the legacy combined credential verification hook.
type VerifyFunc func(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error)

// ValidateFunc performs an advisory credential check without mutating payment state.
type ValidateFunc func(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*Validation, error)

// BroadcastFunc finalizes a validated credential and may mutate payment state.
type BroadcastFunc func(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error)

// IntentHooks configures either a legacy Verify hook or split Validate and Broadcast hooks.
type IntentHooks struct {
	// Verify configures the legacy combined verification path.
	Verify VerifyFunc
	// Validate configures the advisory phase of a split verification path.
	Validate ValidateFunc
	// Broadcast configures the settlement phase of a split verification path.
	Broadcast BroadcastFunc
}

type verifyHookIntent struct {
	name   string
	verify VerifyFunc
}

type splitHookIntent struct {
	name      string
	validate  ValidateFunc
	broadcast BroadcastFunc
}

var _ BroadcastingIntent = (*splitHookIntent)(nil)

// NewIntent builds an Intent from either Verify or Validate and Broadcast hooks.
func NewIntent(name string, hooks IntentHooks) (Intent, error) {
	if name == "" {
		return nil, fmt.Errorf("server: intent name is required")
	}
	if hooks.Verify != nil && hooks.Validate == nil && hooks.Broadcast == nil {
		return &verifyHookIntent{name: name, verify: hooks.Verify}, nil
	}
	if hooks.Verify == nil && hooks.Validate != nil && hooks.Broadcast != nil {
		return &splitHookIntent{name: name, validate: hooks.Validate, broadcast: hooks.Broadcast}, nil
	}
	return nil, fmt.Errorf("server: intent hooks require either Verify or both Validate and Broadcast")
}

func (i *verifyHookIntent) Name() string { return i.name }

func (i *verifyHookIntent) Verify(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error) {
	return i.verify(ctx, credential, request)
}

func (i *splitHookIntent) Name() string { return i.name }

// Validate performs the configured non-mutating credential check.
func (i *splitHookIntent) Validate(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*Validation, error) {
	return i.validate(ctx, credential, request)
}

// Broadcast revalidates the credential before invoking the settlement hook.
func (i *splitHookIntent) Broadcast(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error) {
	if _, err := i.Validate(ctx, credential, request); err != nil {
		return nil, err
	}
	return i.broadcast(ctx, credential, request)
}

func (i *splitHookIntent) Verify(
	ctx context.Context,
	credential *mpp.Credential,
	request map[string]any,
) (*mpp.Receipt, error) {
	return i.Broadcast(ctx, credential, request)
}

// Method is the interface for server-side payment methods.
type Method interface {
	Name() string
	Intents() map[string]Intent
}

// ChargeRequestBuilder lets a method provide a canonical request shape for the
// generic charge helper. Tempo uses this to normalize human amounts and nest
// method-specific fields under methodDetails.
type ChargeRequestBuilder interface {
	BuildChargeRequest(params ChargeParams) (map[string]any, error)
}

// ChallengeRebuilder lets a method build the retry Challenge after it rejects
// a Credential from a fresh request, as mppx's rebuildChallengeOnFailure:
// Charge builds the method's requests again without the Credential (keeping
// the request body), as a fresh 402 would, so the retry reflects state that
// verification changed, such as a retired single-use recipient. A rebuild
// that fails, panics or takes longer than 2 seconds falls back to the
// original Challenge, which methods that don't implement it, or return false,
// always reuse.
type ChallengeRebuilder interface {
	RebuildChallengeOnFailure() bool
}

// ErrOfferUnavailable is wrapped by the error a ChargeRequestBuilder or
// ChargeOffersBuilder returns when its method can't offer the charge, as
// mppx's canOffer returning false: for example an amount below the payment
// network's minimum. Compose leaves that method's offer out of the 402; Charge
// returns the error.
var ErrOfferUnavailable = errors.New("server: offer unavailable")

// ChargeOffersBuilder lets a method issue several ordered charge offers for one
// charge, for example one per accepted currency. Charge issues one Challenge
// per returned request and verifies a Credential against the offer it echoes.
// When a method implements both interfaces, BuildChargeRequests takes
// precedence for Charge.
type ChargeOffersBuilder interface {
	BuildChargeRequests(params ChargeParams) ([]map[string]any, error)
}

// minimumSecretKeyBytes is the shortest secret key accepted for HMAC-bound
// challenge IDs. It matches the canonical mppx reference (assertSecretKey).
const minimumSecretKeyBytes = 32

// keygenCommand generates a secret key long enough for New.
const keygenCommand = "openssl rand -hex 32"

// errNoSecretKey is New's error when it gets no secret key and MPP_SECRET_KEY
// is unset or empty.
var errNoSecretKey = fmt.Errorf("server: no secret key: pass one to server.New or set MPP_SECRET_KEY to at least %d bytes (generate one with %s)", minimumSecretKeyBytes, keygenCommand)

// Mpp is the server-side payment handler.
type Mpp struct {
	method    Method
	realm     string
	secretKey string
	// previousSecretKeys still verify Challenges issued before a rotation.
	previousSecretKeys []string
	requiresAuth       bool
	// requireHTTPS refuses HTTP requests that did not use HTTPS.
	requireHTTPS bool
	// noChallengeNonce is set by WithChallengeNonce(false).
	noChallengeNonce bool
	// events is a pointer so Mpp stays comparable.
	events *Events
}

// Option configures an Mpp instance.
type Option func(*Mpp)

// WithRequiresAuth advertises header="Payment-Authorization" so Payment
// credentials leave Authorization available for application authentication.
func WithRequiresAuth(enabled bool) Option {
	return func(m *Mpp) {
		m.requiresAuth = enabled
	}
}

// WithPreviousSecretKeys sets secret keys this handler used before a
// rotation: Challenges bound with any of them still verify, while new
// Challenges are bound with the current secret key, as mppx's secretKey
// array ([current, ...previous]). Each key must be at least 32 bytes; New
// fails otherwise. Keep a previous key until all Challenges it bound have
// expired and any applicable redemption grace period has ended.
func WithPreviousSecretKeys(keys ...string) Option {
	return func(m *Mpp) {
		m.previousSecretKeys = append([]string(nil), keys...)
	}
}

// WithRequireHTTPS sets HTTPS-only mode, mppx's requireHttps. In it, an HTTP
// payment flow answers a request that did not use HTTPS with 400 bad-request
// ("Payment requires HTTPS") and no Challenge, and does not read its
// Credential: the request used HTTPS when its first X-Forwarded-Proto value
// is https or, without that header, it arrived over TLS or for a loopback
// host (localhost, 127.0.0.0/8, ::1). Behind a TLS-terminating proxy, have
// the proxy set X-Forwarded-Proto. It defaults to the MPP_REQUIRE_HTTPS
// environment variable (1 or true turns it on), read by New. Transports other
// than HTTP, such as MCP, are not affected.
func WithRequireHTTPS(enabled bool) Option {
	return func(m *Mpp) {
		m.requireHTTPS = enabled
	}
}

// WithChallengeNonce sets whether every Challenge this handler issues is made
// unique by a random _mpp_nonce (16 bytes, base64url without padding) bound
// into its opaque metadata, so identical charges never share a Challenge ID.
// It is enabled by default, as in every MPP SDK. Verification accepts
// Challenges with and without a nonce either way, and ignores _mpp_nonce and
// the legacy _mppx_nonce when it matches opaque metadata against the route's.
// Without a nonce, Tempo charge accepts only pull (transaction) credentials and
// rejects push (hash, Zone) and proof credentials, as mppx does with
// challengeNonce: false. Issuance does not check this: set Tempo charge's
// supported modes to pull and accept no Zones, or its clients pay on chain and
// then get invalid-challenge. Zero-amount charges, paid only with a proof,
// cannot be paid without a nonce.
func WithChallengeNonce(enabled bool) Option {
	return func(m *Mpp) {
		m.noChallengeNonce = !enabled
	}
}

// New creates an Mpp instance.
//
// An empty secretKey defaults to DetectSecretKey (MPP_SECRET_KEY). An empty
// realm stays empty, as before, because the realm is bound into every
// Challenge and replicas with different realms reject each other's
// Challenges; pass DetectRealm() for the environment's realm. New returns an error when method is nil,
// when secretKey is empty and MPP_SECRET_KEY is unset, or when the secret key
// is shorter than 32 bytes, since a weak secret yields forgeable, HMAC-bound
// challenge IDs.
func New(method Method, realm, secretKey string, opts ...Option) (*Mpp, error) {
	if isNilMethod(method) {
		return nil, fmt.Errorf("server: payment method is required")
	}
	if secretKey == "" {
		secretKey, _ = DetectSecretKey()
		if secretKey == "" {
			return nil, errNoSecretKey
		}
	}
	if len(secretKey) < minimumSecretKeyBytes {
		return nil, fmt.Errorf("server: secret key must be at least %d bytes (generate one with %s)", minimumSecretKeyBytes, keygenCommand)
	}
	m := &Mpp{
		method:       method,
		realm:        realm,
		secretKey:    secretKey,
		requireHTTPS: DetectRequireHTTPS(),
	}
	for _, opt := range opts {
		opt(m)
	}
	for _, key := range m.previousSecretKeys {
		if len(key) < minimumSecretKeyBytes {
			return nil, fmt.Errorf("server: previous secret key must be at least %d bytes", minimumSecretKeyBytes)
		}
	}
	return m, nil
}

// isNilMethod reports whether method is nil or a typed nil pointer, map,
// slice, func or channel, whose Name or Intents call would panic.
func isNilMethod(method Method) bool {
	if method == nil {
		return true
	}
	v := reflect.ValueOf(method)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}

// methodIntent returns the intent method registers under name. The key must
// equal the intent's Name: Charge signs Name into the Challenge, and
// ValidateCredential and BroadcastCredential look the intent up by that signed
// name, so a key that differs would verify Credentials with another intent.
func methodIntent(method Method, name string) (Intent, error) {
	intent, ok := method.Intents()[name]
	if !ok || intent == nil {
		return nil, fmt.Errorf("method %q does not support %s intent", method.Name(), name)
	}
	if got := intent.Name(); got != name {
		return nil, fmt.Errorf("method %q registers intent %q under key %q: keys must equal the intent's Name", method.Name(), got, name)
	}
	return intent, nil
}

// Realm returns the WWW-Authenticate realm used by this payment handler.
func (m *Mpp) Realm() string {
	return m.realm
}

// RequiresAuth reports whether Payment credentials use Payment-Authorization.
func (m *Mpp) RequiresAuth() bool {
	return m.requiresAuth
}

// CredentialHeader returns the HTTP field this handler expects for Payment credentials.
func (m *Mpp) CredentialHeader() string {
	if m.requiresAuth {
		return mpp.HeaderPaymentAuthorization
	}
	return mpp.HeaderAuthorization
}

func (m *Mpp) advertisedCredentialHeader() string {
	if m.requiresAuth {
		return mpp.HeaderPaymentAuthorization
	}
	return ""
}

func (m *Mpp) paymentCredentialValue(authorization, paymentAuthorization string) string {
	if m.requiresAuth {
		return paymentAuthorization
	}
	return authorization
}

// ValidateCredential validates an issued credential without consuming or broadcasting it.
func (m *Mpp) ValidateCredential(ctx context.Context, credential *mpp.Credential) (*Validation, error) {
	intent, request, err := m.prepareCredential(credential)
	if err != nil {
		return nil, err
	}
	return validateCredential(ctx, intent, credential, request, m.method.Name())
}

// BroadcastCredential validates and settles an issued credential.
func (m *Mpp) BroadcastCredential(ctx context.Context, credential *mpp.Credential) (*mpp.Receipt, error) {
	intent, request, err := m.prepareCredential(credential)
	if err != nil {
		return nil, err
	}
	return broadcastCredential(ctx, intent, credential, request)
}

// VerifyCredential is a backwards-compatible alias for BroadcastCredential.
func (m *Mpp) VerifyCredential(ctx context.Context, credential *mpp.Credential) (*mpp.Receipt, error) {
	return m.BroadcastCredential(ctx, credential)
}

// ChargeParams contains the parameters for a charge operation.
//
// Authorization, PaymentAuthorization, Body and MppxScope describe the
// incoming request rather than the price. ChargeRequest, ChargeMiddleware and
// the framework adapters set them from the HTTP request; set them yourself
// only when calling Charge for another transport.
type ChargeParams struct {
	// Intent is the method intent this offer is for, such as "session", and
	// the key Charge looks up in the method's Intents. Empty means charge.
	// Offers of an intent other than charge carry the generic request built
	// from Amount, Currency, Recipient, ExternalID, FeePayer and ChainID:
	// ChargeRequestBuilder and ChargeOffersBuilder build charge requests only.
	Intent string
	// Authorization is the incoming Authorization header value. ChargeRequest
	// sets it from the request.
	Authorization string
	// PaymentAuthorization is the incoming Payment-Authorization header value.
	// Used when the handler was created with WithRequiresAuth(true).
	// ChargeRequest sets it from the request.
	PaymentAuthorization string
	// Amount is the human-readable charge amount.
	Amount string
	// Currency overrides the method's default currency.
	Currency string
	// Recipient overrides the method's default recipient.
	Recipient string
	// ExternalID is copied into the request and echoed back in the Receipt.
	ExternalID string
	// Body is the actual request body to bind via the challenge digest. It is
	// digested as VerifyParams.Body is. ChargeRequest sets it from a
	// non-empty request body.
	Body any
	// Expires overrides the default Challenge expiry.
	Expires string
	// Description is exposed in the server-generated Challenge.
	Description string
	// Splits adds Tempo split-payment transfers under methodDetails.splits.
	Splits []tempoparams.SplitParams
	// Memo is a 32-byte hex Tempo memo the primary transfer must carry,
	// advertised as methodDetails.memo. Leave it empty to use the client's
	// attribution memo instead: push (hash) credentials must carry the
	// attribution memo for the Challenge, while pull (transaction)
	// credentials may carry it, another memo or none. A route with Memo
	// accepts only pull credentials: every payer on the route carries the
	// same memo, so it cannot bind an unsigned hash credential to one
	// Challenge. The Tempo method drops push from such a route's
	// supportedModes, refuses hash credentials for it, and rejects Memo
	// combined with push-only SupportedModes.
	Memo string
	// Identity lists the route identity verifiers this offer requires, as
	// mppx's route identity: an HTTP flow (ChargeMiddleware,
	// ComposeMiddleware, ChargeRequest, ComposeRequest and the Gin, Echo and
	// Fiber adapters) runs them, each once per request, before it issues a
	// Challenge or reads a Payment credential, and answers a rejection with
	// 401, 403 or 503 instead of a 402. Charge, Compose and the MCP
	// transport return an error when it is set.
	Identity []*IdentityVerifier
	// FeePayer requests the sponsored Tempo flow when the method supports it.
	// A Tempo method with a fee payer sponsors every route without it.
	FeePayer bool
	// DisableFeePayer opts this route out of sponsorship (mppx's
	// feePayer: false): its Tempo challenge does not offer the fee payer.
	DisableFeePayer bool
	// FeePayerURL is no longer supported: the Tempo charge method returns an
	// error when it is set.
	//
	// Deprecated: configure the fee payer on the server with the Tempo
	// method's Config.FeePayerURL or Config.HostedFeePayer; challenges no
	// longer carry it, as in mppx.
	FeePayerURL string
	// SupportedModes advertises the Tempo submission modes allowed for this challenge.
	SupportedModes []tempoparams.ChargeMode
	// Zones overrides the Tempo method's accepted Zones for this challenge
	// (methodDetails.zones): clients may then pay it with a withdrawal from
	// one of those Zones.
	Zones *tempoparams.Zones
	// ChainID overrides the method's default Tempo chain ID.
	ChainID int
	// Meta stores opaque Challenge metadata.
	Meta map[string]string
	// MppxScope is the route scope, such as "GET /items/:id", bound into the
	// Challenge's HMAC-bound opaque metadata as _mppx_scope, as mppx's scope
	// option is. A Credential is accepted only on a route binding the same
	// scope. When neither MppxScope nor Meta["_mppx_scope"] is set,
	// ChargeRequest and the middlewares set it from the request (see
	// ScopeFromHTTPRequest and WithDefaultScope). Setting both to different
	// values is a server error.
	MppxScope string
}

// intentName returns the method intent the params are for: Intent, or
// charge when it is empty.
func (p ChargeParams) intentName() string {
	if p.Intent == "" {
		return mpp.IntentCharge
	}
	return p.Intent
}

// mppxScopeKey is the reserved opaque metadata key of the route scope, as in
// mppx (Scope.reservedMetaKey).
const mppxScopeKey = "_mppx_scope"

// WithDefaultScope returns p with MppxScope set to scope, unless scope is
// empty or p already binds a scope through MppxScope or Meta["_mppx_scope"].
// Like mppx's framework adapters, the middlewares bind a request's route
// scope only to handlers without a scope of their own.
func (p ChargeParams) WithDefaultScope(scope string) ChargeParams {
	if scope == "" || p.MppxScope != "" {
		return p
	}
	// Presence, not value, as in challengeMeta: an explicit Meta scope,
	// even an empty one, is the handler's own.
	if _, ok := p.Meta[mppxScopeKey]; ok {
		return p
	}
	p.MppxScope = scope
	return p
}

// challengeMeta returns the opaque metadata bound into the params'
// Challenges: Meta with MppxScope under _mppx_scope, as mppx's Scope.merge.
func (p ChargeParams) challengeMeta() (map[string]string, error) {
	if p.MppxScope == "" {
		return p.Meta, nil
	}
	if current, ok := p.Meta[mppxScopeKey]; ok {
		if current != p.MppxScope {
			return nil, fmt.Errorf("server: conflicting scope values: MppxScope (%s) does not match Meta[%q] (%s)", p.MppxScope, mppxScopeKey, current)
		}
		return p.Meta, nil
	}
	meta := make(map[string]string, len(p.Meta)+1)
	for k, v := range p.Meta {
		meta[k] = v
	}
	meta[mppxScopeKey] = p.MppxScope
	return meta, nil
}

// ChargeResult is either a Challenge or a verified (Credential, Receipt) pair.
// When the same Credential is sent again for the same request after its
// payment settled (its response was lost), the result carries the earlier
// Receipt and the paid handler runs again to rebuild the response, as in
// mppx; do work that must happen once per payment in Events.PaymentSucceeded,
// which a recovery does not call.
type ChargeResult struct {
	// Challenge is returned when the client still needs to satisfy the payment.
	// With several offers it is the offer the submitted Credential echoed, or
	// the first offer otherwise.
	Challenge *mpp.Challenge
	// Challenges lists every offered Challenge in presentation order whenever
	// Challenge is set. It contains a single element for single-offer methods.
	Challenges []*mpp.Challenge
	// Credential is the verified client credential on success.
	Credential *mpp.Credential
	// Receipt acknowledges a successfully verified payment.
	Receipt *mpp.Receipt

	// err is the error returned with this result, written by ServeHTTP.
	err error
	// recovered is set when Receipt is that of an earlier settlement of the
	// same Credential for the same request: no new payment happened, so
	// PaymentSucceeded is not called again.
	recovered bool
	// identity holds the values the request's identity verifiers verified.
	identity map[*IdentityVerifier]any
}

// IsChallenge returns true if the result is a 402 challenge. A nil result is
// not a challenge.
func (r *ChargeResult) IsChallenge() bool {
	return r != nil && r.Challenge != nil
}

// ServeHTTP writes the payment response for the result. Call it for every
// result, before writing the resource, so a paid response carries its
// Payment-Receipt:
//
//	res, err := payment.ChargeRequest(r, params)
//	res.ServeHTTP(w, r)
//	if err != nil || res.IsChallenge() {
//		return // the 402 or problem response is written
//	}
//	// The payment is verified: write the resource.
//
// For a Challenge, or an error returned with the result, it writes them as
// WritePaymentResponse does: the 402 offering every Challenge, or the
// problem details with retry Challenges. For a verified payment it only sets
// the Payment-Receipt and Cache-Control: private headers, leaving the status
// and body to the caller. A nil result writes a 500 internal payment error.
func (r *ChargeResult) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	switch {
	case r == nil:
		WritePaymentResponse(w, errNoChargeResult)
	case r.err != nil || r.Challenge != nil:
		WritePaymentResponse(w, r.err, r.offers()...)
	default:
		receipt, _ := mpp.FormatReceiptWithError(r.Receipt)
		setPaymentReceiptForStatus(w.Header(), http.StatusOK, receipt)
	}
}

// offers returns every Challenge the result offers.
func (r *ChargeResult) offers() []*mpp.Challenge {
	if len(r.Challenges) > 0 {
		return r.Challenges
	}
	if r.Challenge != nil {
		return []*mpp.Challenge{r.Challenge}
	}
	return nil
}

// buildChargeRequest produces the canonical request map for a charge operation.
func (m *Mpp) buildChargeRequest(params ChargeParams) (map[string]any, error) {
	if builder, ok := m.method.(ChargeRequestBuilder); ok && params.intentName() == mpp.IntentCharge {
		request, err := builder.BuildChargeRequest(params)
		if err != nil {
			return nil, err
		}
		return request, nil
	}
	request := map[string]any{
		"amount":   params.Amount,
		"currency": params.Currency,
	}
	if params.Recipient != "" {
		request["recipient"] = params.Recipient
	}
	if params.ExternalID != "" {
		request["externalId"] = params.ExternalID
	}
	if params.FeePayer {
		request["feePayer"] = true
	}
	if params.ChainID != 0 {
		request["chainId"] = params.ChainID
	}
	return request, nil
}

// buildChargeRequests produces the ordered canonical request maps offered for
// a charge operation.
func (m *Mpp) buildChargeRequests(params ChargeParams) ([]map[string]any, error) {
	builder, ok := m.method.(ChargeOffersBuilder)
	if !ok || params.intentName() != mpp.IntentCharge {
		request, err := m.buildChargeRequest(params)
		if err != nil {
			return nil, err
		}
		return []map[string]any{request}, nil
	}
	requests, err := builder.BuildChargeRequests(params)
	if err != nil {
		return nil, err
	}
	if len(requests) == 0 {
		return nil, fmt.Errorf("server: method %q returned no charge offers", m.method.Name())
	}
	return requests, nil
}

// selectChargeOffer returns the index of the offer echoed by the Payment
// credential in authorization. It falls back to the first offer when there is
// no credential or no offer matches, so VerifyOrChallenge reports the error.
func selectChargeOffer(authorization string, requests []map[string]any) int {
	if len(requests) < 2 {
		return 0
	}
	header, err := mpp.FindPaymentAuthorizationStrict(authorization)
	if err != nil || header == "" {
		return 0
	}
	credential, err := mpp.ParseCredential(header)
	if err != nil {
		return 0
	}
	echoed, err := echoedRequestMap(credential)
	if err != nil {
		return 0
	}
	for i, request := range requests {
		if mpp.ChallengeBoundJSONEqual(echoed, request) {
			return i
		}
	}
	return 0
}

// Charge handles a charge, or the intent params.Intent names, with
// human-readable amounts, for any transport: params carries the Credential (Authorization or
// PaymentAuthorization) and the request Body and MppxScope to bind. For an
// HTTP request, ChargeRequest reads those from the request instead.
//
// Methods implementing ChargeOffersBuilder may offer several requests; Charge
// then returns one Challenge per offer and verifies a Credential against the
// offer it echoes. The result is nil only when err is non-nil and no
// Challenge could be issued.
func (m *Mpp) Charge(ctx context.Context, params ChargeParams) (*ChargeResult, error) {
	return m.chargeWithEvents(ctx, params, true)
}

// chargeWithEvents runs Charge and reports its outcome to the handler's
// events. With challengeEvents false it leaves ChallengeCreated to a composed
// flow, which reports only the Challenges it returns.
func (m *Mpp) chargeWithEvents(ctx context.Context, params ChargeParams, challengeEvents bool) (*ChargeResult, error) {
	authorization := m.paymentCredentialValue(params.Authorization, params.PaymentAuthorization)
	result, err := m.charge(ctx, params)
	if result != nil {
		result.err = err
	}
	m.emitCharge(ctx, authorization, result, err, challengeEvents)
	return result, err
}

func (m *Mpp) charge(ctx context.Context, params ChargeParams) (*ChargeResult, error) {
	intent, err := methodIntent(m.method, params.intentName())
	if err != nil {
		return nil, err
	}

	requests, err := m.buildChargeRequests(params)
	if err != nil {
		return nil, err
	}
	meta, err := params.challengeMeta()
	if err != nil {
		return nil, err
	}

	if len(params.Identity) > 0 {
		// Only an HTTP flow verifies route identity, and it clears Identity
		// before it charges.
		return nil, errIdentityTransport
	}

	// Share one expiry so every offer in a response expires together.
	expires := params.Expires
	if expires == "" {
		expires = mpp.ExpiresIn(5 * time.Minute)
	}
	authorization := m.paymentCredentialValue(params.Authorization, params.PaymentAuthorization)
	selected := selectChargeOffer(authorization, requests)
	verifyParams := VerifyParams{
		DisableChallengeNonce: m.noChallengeNonce,
		Authorization:         authorization,
		Intent:                intent,
		Request:               requests[selected],
		Body:                  params.Body,
		Realm:                 m.realm,
		SecretKey:             m.secretKey,
		PreviousSecretKeys:    m.previousSecretKeys,
		Method:                m.method.Name(),
		Description:           params.Description,
		Meta:                  meta,
		Expires:               expires,
		Header:                m.advertisedCredentialHeader(),
	}
	result, err := VerifyOrChallenge(ctx, verifyParams)
	if result == nil {
		return nil, err
	}

	// A payment-outcome-unknown 402 carries no Challenge, so a rebuild would
	// be discarded.
	if result.verifyFailed && !IsPaymentOutcomeUnknown(err) {
		challenges, rebuiltRequests := m.rebuildRetryChallenges(ctx, params, verifyParams)
		// The retry Challenge must be the offer the Credential paid: a rebuild
		// may drop or reorder offers, so match it by currency, and keep the
		// original Challenges when the offer is gone.
		if index := sameOfferIndex(requests, selected, rebuiltRequests); challenges != nil && index >= 0 {
			return &ChargeResult{Challenge: challenges[index], Challenges: challenges}, err
		}
	}

	chargeResult := &ChargeResult{
		Challenge:  result.Challenge,
		Credential: result.Credential,
		Receipt:    result.Receipt,
		recovered:  result.recovered,
	}
	if result.Challenge != nil {
		challenges, offerErr := chargeOfferChallenges(ctx, verifyParams, requests, selected, result.Challenge)
		if offerErr != nil {
			return nil, offerErr
		}
		chargeResult.Challenges = challenges
	}
	return chargeResult, err
}

// retryChallengeTimeout is the longest wait for a ChallengeRebuilder rebuild
// of the retry Challenges, as mppx's retryChallengeTimeoutMs. The failed
// verification's 402 and PaymentFailed wait on it.
var retryChallengeTimeout = 2 * time.Second

// rebuildRetryChallenges issues the Challenges a fresh 402 would after the
// method rejected a Credential, when the method is a ChallengeRebuilder that
// opts in, with the requests they were issued for. It returns nil, keeping
// the original Challenge, when the method doesn't opt in or the rebuild fails
// or outlasts retryChallengeTimeout. As on a fresh 402, the request builder
// sees the request's headers without the Payment credential, so an
// application credential such as a Bearer key stays.
func (m *Mpp) rebuildRetryChallenges(ctx context.Context, params ChargeParams, verifyParams VerifyParams) ([]*mpp.Challenge, []map[string]any) {
	rebuilder, ok := m.method.(ChallengeRebuilder)
	if !ok || !rebuilder.RebuildChallengeOnFailure() {
		return nil, nil
	}
	params.Authorization = withoutPaymentCredential(params.Authorization)
	params.PaymentAuthorization = withoutPaymentCredential(params.PaymentAuthorization)
	verifyParams.Authorization = ""
	ctx, cancel := context.WithTimeout(ctx, retryChallengeTimeout)
	defer cancel()
	type rebuild struct {
		challenges []*mpp.Challenge
		requests   []map[string]any
	}
	rebuilt := make(chan rebuild, 1)
	go func() {
		var challenges []*mpp.Challenge
		var requests []map[string]any
		defer func() {
			_ = recover()
			if challenges == nil {
				requests = nil
			}
			rebuilt <- rebuild{challenges: challenges, requests: requests}
		}()
		built, err := m.buildChargeRequests(params)
		if err != nil {
			return
		}
		requests = built
		issued := make([]*mpp.Challenge, len(requests))
		for i, request := range requests {
			verifyParams.Request = request
			result, err := VerifyOrChallenge(ctx, verifyParams)
			if err != nil || result == nil || result.Challenge == nil {
				return
			}
			issued[i] = result.Challenge
		}
		challenges = issued
	}()
	select {
	case result := <-rebuilt:
		return result.challenges, result.requests
	case <-ctx.Done():
		return nil, nil
	}
}

// sameOfferIndex returns the index of the request in rebuilt that is the
// same offer as requests[selected] (the only offer of a method that makes
// one, otherwise the one with the same currency), or -1 when there is none
// or more than one.
func sameOfferIndex(requests []map[string]any, selected int, rebuilt []map[string]any) int {
	if len(requests) == 1 && len(rebuilt) == 1 {
		return 0
	}
	currency, _ := requests[selected]["currency"].(string)
	index := -1
	for i, request := range rebuilt {
		if other, _ := request["currency"].(string); other == currency {
			if index >= 0 {
				return -1
			}
			index = i
		}
	}
	return index
}

// chargeOfferChallenges issues a fresh Challenge for every offer, reusing the
// already issued Challenge for the selected offer.
func chargeOfferChallenges(
	ctx context.Context,
	params VerifyParams,
	requests []map[string]any,
	selected int,
	selectedChallenge *mpp.Challenge,
) ([]*mpp.Challenge, error) {
	challenges := make([]*mpp.Challenge, len(requests))
	params.Authorization = ""
	for i, request := range requests {
		if i == selected {
			challenges[i] = selectedChallenge
			continue
		}
		params.Request = request
		result, err := VerifyOrChallenge(ctx, params)
		if err != nil {
			return nil, err
		}
		challenges[i] = result.Challenge
	}
	return challenges, nil
}

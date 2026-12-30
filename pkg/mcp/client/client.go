package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentlifecycle"
	"github.com/tempoxyz/mpp-go/pkg/internal/tempoproof"
	"github.com/tempoxyz/mpp-go/pkg/mcp/internal/payment"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// maxPaymentAttempts bounds the paid retries of one tool call.
const maxPaymentAttempts = 3

const methodCallTool = "tools/call"

// ErrPaymentDeclined is returned, wrapped, when the approval hook declines a
// payment. It is client.ErrPaymentDeclined, which the HTTP client returns
// when an OnChallenge hook declines, so errors.Is matches either.
var ErrPaymentDeclined = mppclient.ErrPaymentDeclined

// ErrPaymentReconciliationRequired indicates a submitted payment must be
// reconciled before retrying a tool call: a hash Credential's transfer is
// already on chain, and an invalid-challenge, payment-expired or
// payment-outcome-unknown answer to any sent Credential can mean it already
// settled (a replay, a settled call sent again after its Challenge expired, or
// a broadcast still pending), so paying the fresh Challenge could pay twice.
// Use errors.As to obtain its ReconciliationError.
var ErrPaymentReconciliationRequired = errors.New("mpp: reconcile the sent payment before paying another challenge")

// ReconciliationError preserves the submitted Credential and the server's
// answer. If confirmation failed before a Credential was available, Credential
// is nil: use errors.As on Cause for *client.PaymentOutcomeUnknownError
// and reconcile its TransactionHash before attempting another payment.
type ReconciliationError struct {
	Credential *mpp.Credential
	Cause      error
}

func (e *ReconciliationError) Error() string { return ErrPaymentReconciliationRequired.Error() }
func (e *ReconciliationError) Unwrap() error {
	return errors.Join(ErrPaymentReconciliationRequired, e.Cause)
}

// OnChallenge is called before the selected Challenge is paid, as mppx's
// McpClient.wrap onChallenge. It has the semantics and signature of
// client.OnChallengeFunc, which the HTTP client takes with
// client.WithOnChallenge, so one hook converts to either:
// mcpclient.OnChallenge(fn).
//
// createCredential creates the method's Credential; it runs the method at
// most once per Challenge, and later calls return the first result. The hook
// can:
//
//   - return (nil, nil) to pay with the method's Credential (the one
//     createCredential already made, if it was called),
//   - return a Credential, from createCredential or built another way, to
//     send it,
//   - return an error wrapping ErrPaymentDeclined, without calling
//     createCredential, to decline: nothing is paid and the tool call fails
//     with an error matching ErrPaymentDeclined,
//   - return any other error to stop without paying: the tool call fails
//     with that error, wrapped. It matches ErrPaymentDeclined only when no
//     Credential was created, since the method may already have paid.
//
// It is not called when a Credential already sent goes again: after
// payment-expired or payment-outcome-unknown, for a push Credential, and, with
// Config.MaxPayments or Config.MaxResends set, for a Challenge already paid in
// the call.
type OnChallenge func(
	ctx context.Context,
	challenge *mpp.Challenge,
	createCredential func(ctx context.Context) (*mpp.Credential, error),
) (*mpp.Credential, error)

// OrderChallenges filters and sorts the payable Challenges before one is
// paid; the first one returned that passes the realm checks is paid. It has
// the semantics and signature of client.OrderChallenges, which the HTTP
// client takes with client.WithOrderChallenges, so one hook converts to
// either: mcpclient.OrderChallenges(fn).
type OrderChallenges func(
	ctx context.Context,
	candidates []mppclient.ChallengeCandidate,
) ([]mppclient.ChallengeCandidate, error)

// Config configures payment handling for an MCP client.
type Config struct {
	// Methods are the payment methods the client can pay with.
	Methods []mppclient.Method
	// OnChallenge, when set, runs before every payment and can supply the
	// Credential or decline.
	OnChallenge OnChallenge
	// OrderChallenges, when set, filters and sorts payable Challenges.
	OrderChallenges OrderChallenges
	// ValidateTempoProofSession, when set, also authorizes the session for a
	// zero-amount Tempo proof's realm before a proof is signed or reused;
	// return an error to refuse. Most clients leave it nil: a proof is then
	// bound to the session's transport, so only a session the client connected
	// with Connect (a StreamableClientTransport with HTTPClient's redirect guard), to
	// an endpoint whose origin the method trusts for the realm (by default an
	// HTTPS endpoint on the default port whose hostname is the realm), gets
	// one, whichever session relays the challenge. Set it for sessions without
	// an endpoint (stdio, in-memory or wrapped transports), which are otherwise
	// refused proofs. It cannot authorize a Streamable HTTP session whose
	// client follows cross-origin redirects, which is always refused; compare the
	// session pointer with sessions you connected yourself, never with a name
	// or realm the peer sent. WithOnChallenge does not bypass it, and the
	// method's OriginValidator still runs with the session's origin.
	ValidateTempoProofSession func(context.Context, *mcp.ClientSession, string) error
	// PaymentPreferences ranks Challenges by "method/intent" q-values.
	PaymentPreferences mppclient.PaymentPreferences
	// MaxPayments, when set, is the most new Credentials one tool call may
	// create, whatever they pay: a zero-amount proof counts, as does a
	// Credential OnChallenge returns. One that couldn't be created counts only
	// if funds may have moved. 0 pays nothing. It bounds how many payments a
	// call makes, not their amount. WithMaxPayments overrides it for a call.
	//
	// A call that would go over MaxPayments or MaxResends ends with a
	// *client.PaymentLimitExceededError whose Limit names it ("maxPayments" or
	// "maxResends") and Reason is "count", before a hook runs or a Credential is
	// created or sent. With either set, a server that asks again for a
	// Challenge already paid in the call, with the same ID and terms, gets the
	// same Credential again, the caller's own included, instead of a new one,
	// unless it says that the Credential failed (such as verification-failed). A call sends at most
	// three Credentials in all, besides one the caller attaches to it, whatever
	// the limits. Payment layers stacked on one client count a call together,
	// and its tightest limit holds.
	MaxPayments *int
	// MaxResends, when set, is the most times one tool call may send again a
	// Credential it already sent, for the same Challenge. 0 sends each
	// Credential once. See MaxPayments. WithMaxResends overrides it for a call.
	MaxResends *int
}

type wrapper struct {
	config atomic.Pointer[Config]
}

var wrappers sync.Map // weak.Pointer[mcp.Client] -> *wrapper

// Middleware returns sending middleware that pays for tool calls, to install
// with c.AddSendingMiddleware(mcpclient.Middleware(config)). It is the
// explicit form of Wrap: every session of c, connected before or after,
// uses it, and installing it again adds a second payment layer rather than
// replacing the first.
func Middleware(config Config) mcp.Middleware {
	w := new(wrapper)
	w.config.Store(cloneConfig(config))
	return w.middleware
}

func cloneConfig(config Config) *Config {
	config.Methods = append([]mppclient.Method(nil), config.Methods...)
	config.PaymentPreferences = maps.Clone(config.PaymentPreferences)
	config.MaxPayments = cloneLimit(config.MaxPayments)
	config.MaxResends = cloneLimit(config.MaxResends)
	return &config
}

func cloneLimit(limit *int) *int {
	if limit == nil {
		return nil
	}
	return new(*limit)
}

// Wrap adds automatic payment handling to tool calls made through sessions of
// c and returns c. Sessions connected before and after Wrap both use it.
// Calling Wrap again on the same client replaces its payment configuration.
// Middleware installs the same handling without Wrap's per-client registry.
func Wrap(c *mcp.Client, config Config) *mcp.Client {
	key := weak.Make(c)
	w := new(wrapper)
	actual, loaded := wrappers.LoadOrStore(key, w)
	w = actual.(*wrapper)
	w.config.Store(cloneConfig(config))
	if !loaded {
		runtime.AddCleanup(c, func(key weak.Pointer[mcp.Client]) { wrappers.Delete(key) }, key)
		c.AddSendingMiddleware(w.middleware)
	}
	return c
}

type onChallengeKey struct{}

type onChallengeOverride struct {
	fn OnChallenge
}

// WithOnChallenge returns a context whose tool calls use fn instead of the
// configured Config.OnChallenge, as mppx's per-call onChallenge option. A nil
// fn pays without asking, as mppx's null. It replaces any per-call hook ctx
// already carries: the innermost override wins.
func WithOnChallenge(ctx context.Context, fn OnChallenge) context.Context {
	return context.WithValue(ctx, onChallengeKey{}, onChallengeOverride{fn: fn})
}

// onChallenge returns the hook a tool call runs: the call's innermost
// WithOnChallenge, else Config.OnChallenge, as in mppx.
func (config *Config) onChallenge(ctx context.Context) OnChallenge {
	if override, ok := ctx.Value(onChallengeKey{}).(onChallengeOverride); ok {
		return override.fn
	}
	return config.OnChallenge
}

func (w *wrapper) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != methodCallTool {
			return next(ctx, method, req)
		}
		params, ok := req.GetParams().(*mcp.CallToolParams)
		session, sessionOK := req.GetSession().(*mcp.ClientSession)
		if !ok || params == nil || !sessionOK {
			return next(ctx, method, req)
		}
		config := w.config.Load()
		limits, ctx, nextCtx, limitsErr := config.callLimits(ctx, session)
		if limitsErr != nil {
			return nil, limitsErr
		}
		// last is the Credential the last call carried, by the caller or by
		// this middleware, and the lifecycle's Sent key the Challenge it
		// answers. As in mppx's MCP client and the HTTP Transport, last is sent
		// again only when the call may not pay again (a push Credential was
		// sent, or payment-expired answered it) and the answer offers that same
		// Challenge; any other payment-required answer gets a new Credential,
		// even for that same Challenge. After an invalid-payload problem the
		// rejected Credential is never sent again. The lifecycle decides
		// whether the call may create a new Credential, send last again or stop:
		// it counts the rounds, and remembers the unknown outcome of a
		// Credential this middleware sent (payment-outcome-unknown), after which
		// only that Credential may be sent again, and a call that ends without a
		// settled payment returns a ReconciliationError.
		var last *mpp.Credential
		var lastMethod mppclient.Method
		// sentPush is the last push credential (a Tempo hash or zone
		// credential, whose payment is already on chain) submitted for this
		// call, by the caller or by this middleware: as in the HTTP
		// Transport, the call may then only resend it, never pay a new
		// Challenge, which would pay twice.
		var sentPush *mpp.Credential
		options := paymentlifecycle.Options{MaxRounds: maxPaymentAttempts}
		authorization, parseErr := payment.Authorization(params.Meta)
		if parseErr != nil {
			return nil, parseErr
		}
		if authorization != "" {
			credential, parseErr := mpp.ParseCredential(authorization)
			if parseErr != nil {
				return nil, parseErr
			}
			key, keyErr := echoCredentialKey(credential.Challenge)
			if keyErr != nil {
				return nil, keyErr
			}
			last = credential
			options.Attached, options.AttachedKey = true, key.String()
			limits.attached(options.AttachedKey, last)
			if isPushCredential(credential) {
				sentPush = credential
				// As in HTTP, allow an exact resend through a single
				// matching handler, never guessing between validators.
				for _, method := range config.Methods {
					if method.Name() == credential.Challenge.Method && method.Intent() == credential.Challenge.Intent {
						if lastMethod != nil {
							lastMethod = nil
							break
						}
						lastMethod = method
					}
				}
			}
		}
		lifecycle := paymentlifecycle.New(options)
		// resend sends last again: the lifecycle selects the Challenge it
		// pays and then sends it, so a Credential is sent again only when it
		// may be. It sends nothing once the call reached MaxResends.
		resend := func(key string) (sent bool, result mcp.Result, err error) {
			selection, derr := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: key})
			if derr != nil || selection.Status != paymentlifecycle.StatusSelected {
				return false, nil, nil
			}
			if !limits.resend() {
				_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
				return false, nil, nil
			}
			if _, derr := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventSend, Resent: true}); derr != nil {
				return false, nil, nil
			}
			limits.sending(last)
			result, err = next(nextCtx, method, &mcp.ClientRequest[mcp.Params]{Session: session, Params: withCredential(params, last)})
			return true, result, err
		}
		result, err := next(nextCtx, method, req)
		for {
			state := lifecycle.State()
			// A ReconciliationError from a payment layer nearer the
			// transport is final: it still carries the server's answer
			// for diagnostics, but that answer must not start another
			// payment round here, which could pay twice.
			var reconciliation *ReconciliationError
			if errors.As(err, &reconciliation) {
				_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventAnswer})
				return result, err
			}
			problemType := mpp.ErrorType(answerProblemType(result, err))
			if state.Sent != nil && problemType == mpp.ErrorTypePaymentOutcomeUnknown {
				if err == nil && hasReceipt(result) {
					// A result with a Receipt settled the payment.
					_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventAnswer, Receipt: true})
					return result, nil
				}
				// payment-outcome-unknown answering a sent Credential means it
				// may have settled: paying any Challenge could pay twice. As in
				// mppx and the HTTP Transport, the Credential this middleware
				// sent goes again, unchanged and without asking any hook, since
				// it settles the same payment. The caller's Credential, and a
				// push Credential, whose payment is already on chain, are left
				// to reconcile. It is checked before the answer is read as
				// payment-required, which needs a Challenge: this SDK's server
				// sends it with none.
				decided, derr := lifecycle.Dispatch(paymentlifecycle.Event{
					Type:      paymentlifecycle.EventChallenge,
					Problem:   problemType,
					Broadcast: sentPush != nil,
				})
				if derr != nil {
					return nil, derr
				}
				if decided.Status != paymentlifecycle.StatusDone {
					if sent, resent, resentErr := resend(decided.SentKey()); sent {
						result, err = resent, resentErr
						continue
					}
				}
				cause := err
				if cause == nil {
					cause = errors.New("mpp: tool result answered the sent credential with payment-outcome-unknown")
				}
				return result, limits.end(&ReconciliationError{Credential: last, Cause: cause})
			}
			data, invalidPayload, ok := paymentRequired(result, err)
			if !ok {
				_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventAnswer})
				if state.Unknown && (err != nil || (!hasReceipt(result) && (isToolError(result) || requiresPayment(result)))) {
					// An error, or a payment-required result that offers no
					// Challenge, answering the Credential sent again doesn't
					// say that its payment failed.
					cause := err
					if cause == nil {
						cause = errors.New("mpp: tool call failed after the sent credential was answered with payment-outcome-unknown")
					}
					return result, &ReconciliationError{Credential: last, Cause: cause}
				}
				if sentPush != nil && err != nil {
					return result, &ReconciliationError{Credential: sentPush, Cause: err}
				}
				return result, err
			}
			if refusesCredential(data, err) {
				limits.refuse()
			}
			problemType = ""
			if typ, isString := data.Problem["type"].(string); isString {
				problemType = mpp.ErrorType(typ)
			}
			// payment-expired answering a sent Credential does not say
			// whether it settled: servers check expiry before the payment, so
			// a call that was paid and is sent again after the Challenge
			// expires gets the same answer. Only that same Credential may be
			// sent again, when the Challenge selected is the one it answers:
			// paying a new Challenge could pay twice, so the answer is final,
			// as in the HTTP Transport. A push Credential's payment is
			// already on chain, so it too may only be sent again.
			expired := state.Sent != nil && problemType == mpp.ErrorTypePaymentExpired
			decided, derr := lifecycle.Dispatch(paymentlifecycle.Event{
				Type:       paymentlifecycle.EventChallenge,
				Problem:    problemType,
				ResendOnly: sentPush != nil || expired,
			})
			if derr != nil {
				return nil, derr
			}
			// The call stays resend-only after payment-expired, so a later
			// answer that is not payment-expired still keeps the sent
			// Credential for reconciliation.
			expired = expired || (decided.ResendOnly && sentPush == nil)
			if state.Sent != nil && problemType == mpp.ErrorTypeInvalidChallenge {
				// invalid-challenge answering a sent Credential can mean it
				// was already settled (a replay): paying the fresh Challenge
				// would pay twice, so the answer is final, as in the HTTP
				// Transport.
				cause := err
				if cause == nil {
					cause = errors.New("mpp: tool result rejected the sent credential as invalid-challenge")
				}
				return result, &ReconciliationError{Credential: last, Cause: cause}
			}
			refusal := isPaymentRefusal(err)
			if state.Unknown {
				// Only the Credential whose outcome is unknown may be sent
				// again, when its Challenge is among those offered, as in the
				// HTTP Transport: nothing is selected or paid. A payment
				// layer's own refusal is final here too.
				if decided.Status != paymentlifecycle.StatusDone {
					key := decided.SentKey()
					if invalidPayload || refusal || !offersChallenge(data, key) {
						key = ""
					}
					if sent, resent, resentErr := resend(key); sent {
						result, err = resent, resentErr
						continue
					}
				}
				cause := err
				if cause == nil {
					cause = errors.New("mpp: tool result requires payment after the sent credential was answered with payment-outcome-unknown")
				}
				return result, limits.end(&ReconciliationError{Credential: last, Cause: cause})
			}
			// A payment layer's own refusal is a final decision, even when
			// it carries the server's payment-required answer: like the
			// retry limit, it never starts another payment round, but keeps
			// a Credential that must be reconciled.
			if decided.Status == paymentlifecycle.StatusDone || refusal {
				if sentPush != nil {
					return result, &ReconciliationError{Credential: sentPush, Cause: err}
				}
				if expired {
					return result, &ReconciliationError{Credential: last, Cause: expiredCause(err, nil)}
				}
				return result, err
			}
			cause := err
			if cause == nil {
				cause = errors.New("mpp: tool result requires payment")
			}
			// As in mppx, a Credential the server rejected, such as with
			// verification-failed, is not sent again: the Challenge gets a
			// new one. Only a call that may not pay again resends it, and
			// never after invalid-payload, which rejects the Credential
			// itself.
			var resending *mpp.Credential
			if decided.ResendOnly && !invalidPayload {
				resending = last
			}
			paid, key, credential, unpayable, payErr := config.pay(ctx, session, lifecycle, limits, decided, params, data, resending, &lastMethod, cause)
			if payErr != nil && sentPush != nil {
				return result, limits.end(&ReconciliationError{Credential: sentPush, Cause: errors.Join(err, payErr)})
			}
			if expired && payErr != nil {
				// Whatever stopped the resend (a fresh Challenge selected,
				// none payable, every origin rejected), the sent Credential
				// is kept for reconciliation.
				return result, limits.end(&ReconciliationError{Credential: last, Cause: expiredCause(err, payErr)})
			}
			if limits.exceeded != "" {
				return result, limits.end(payErr)
			}
			if unpayable && state.Sent != nil {
				// A payment-required answer to a Credential without a
				// Challenge this client may pay (such as a rejected
				// Credential) is the server's final answer, as in mppx.
				return result, err
			}
			if payErr != nil {
				return nil, payErr
			}
			send := paymentlifecycle.Event{
				Type:     paymentlifecycle.EventSend,
				Key:      key,
				Resent:   resending != nil && credential == resending,
				Attached: limits.attachedFor(key, credential),
			}
			if _, derr := lifecycle.Dispatch(send); derr != nil {
				return nil, derr
			}
			last = credential
			limits.sending(last)
			if isPushCredential(credential) {
				sentPush = credential
			}
			result, err = next(nextCtx, method, &mcp.ClientRequest[mcp.Params]{Session: session, Params: paid})
		}
	}
}

// expiredCause returns the cause of a ReconciliationError for a
// payment-expired answer to a sent Credential: the server's answer, joined
// with the error that stopped the resend unless that error is
// ErrPaymentReconciliationRequired (which the ReconciliationError already
// matches) or already wraps the answer.
func expiredCause(answer, payErr error) error {
	if answer == nil {
		answer = errors.New("mpp: tool result answered the sent credential with payment-expired")
	}
	if payErr == nil || errors.Is(payErr, ErrPaymentReconciliationRequired) {
		return answer
	}
	if errors.Is(payErr, answer) {
		return payErr
	}
	return errors.Join(answer, payErr)
}

// offersChallenge reports whether data offers the Challenge key identifies.
func offersChallenge(data *mpp.MCPPaymentRequiredData, key string) bool {
	for _, challenge := range data.Challenges {
		if challenge == nil {
			continue
		}
		if offered, err := newCredentialKey(challenge); err == nil && offered.String() == key {
			return true
		}
	}
	return false
}

// isToolError reports whether result is a tool result that reports an error.
func isToolError(result mcp.Result) bool {
	toolResult, ok := result.(*mcp.CallToolResult)
	return ok && toolResult != nil && toolResult.IsError
}

// requiresPayment reports whether result is a tool result that carries
// payment-required metadata, with or without Challenges.
func requiresPayment(result mcp.Result) bool {
	toolResult, ok := result.(*mcp.CallToolResult)
	return ok && toolResult != nil && toolResult.Meta[mpp.MCPPaymentRequiredMetaKey] != nil
}

// hasReceipt reports whether result is a tool result that carries a Receipt.
func hasReceipt(result mcp.Result) bool {
	toolResult, ok := result.(*mcp.CallToolResult)
	return ok && toolResult != nil && toolResult.Meta[mpp.MCPReceiptMetaKey] != nil
}

// credentialKey identifies a Credential by the whole Challenge it pays, so a
// re-offer that keeps the ID but changes the request (such as a proof
// challenge re-offered with a nonzero amount) never reuses it.
type credentialKey struct {
	id, method, intent string
	challenge          string
}

// String returns the key as the lifecycle keys a Challenge.
func (k credentialKey) String() string {
	return k.id + "\x00" + k.method + "\x00" + k.intent + "\x00" + k.challenge
}

func newCredentialKey(challenge *mpp.Challenge) (credentialKey, error) {
	// The echo is what a Credential for challenge carries.
	return echoCredentialKey(challenge.ToEcho())
}

// echoCredentialKey returns the key of the Challenge a Credential echoes.
// The echo leaves out display fields such as the description.
func echoCredentialKey(echo mpp.ChallengeEcho) (credentialKey, error) {
	echo.Header = mpp.AdvertisedCredentialHeader(echo.Header)
	encoded, err := json.Marshal(echo)
	if err != nil {
		return credentialKey{}, fmt.Errorf("mpp: encoding challenge: %w", err)
	}
	return credentialKey{id: echo.ID, method: echo.Method, intent: echo.Intent, challenge: string(encoded)}, nil
}

// isPushCredential reports whether a credential names a payment the client
// already made on chain: a Tempo hash or zone credential.
func isPushCredential(credential *mpp.Credential) bool {
	if credential == nil {
		return false
	}
	switch credential.Payload["type"] {
	case "hash", "zone":
		return true
	}
	return false
}

// pushResend restores only the exact offer the previous method paid when
// its matcher no longer allows a new payment. The normal selector still
// enforces expiry, preference and wire validity.
type pushResend struct {
	mppclient.Method
	paid string
}

func (r *pushResend) CanHandleChallenge(ch *mpp.Challenge) bool {
	key, err := newCredentialKey(ch)
	return err == nil && key.String() == r.paid
}

// pay selects a Challenge and returns a copy of the original call's params
// with a Credential for it in their metadata, the key of the Challenge the Credential
// pays and the Credential. The lifecycle (decided is the state its challenge
// transition led to) decides what may go: when it is resend-only (a push
// Credential was sent, or payment-expired answered the sent Credential) and
// last is set, the selected Challenge is the one last answers, it sends last
// again; with another Challenge it returns ErrPaymentReconciliationRequired
// instead of creating a Credential. Otherwise it approves and pays the
// selected Challenge. unpayable reports that the answer offers no Challenge a
// Method may pay.
//
// With MaxPayments or MaxResends set, a selected Challenge already paid in the
// call gets the Credential sent for it again. A payment or resend over a limit
// fails before any hook runs, with limits.exceeded set and cause.
func (config *Config) pay(
	ctx context.Context,
	session *mcp.ClientSession,
	lifecycle *paymentlifecycle.Lifecycle,
	limits *callLimits,
	decided paymentlifecycle.State,
	original *mcp.CallToolParams,
	data *mpp.MCPPaymentRequiredData,
	last *mpp.Credential,
	lastMethod *mppclient.Method,
	cause error,
) (params *mcp.CallToolParams, key string, credential *mpp.Credential, unpayable bool, err error) {
	resendOnly, lastKey := decided.ResendOnly, decided.SentKey()
	// A round that fails after its Challenge was selected ends the request,
	// so a helper kept from it creates nothing.
	defer func() {
		if status := lifecycle.State().Status; err != nil && (status == paymentlifecycle.StatusSelected || status == paymentlifecycle.StatusPaying) {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
		}
	}()
	offered := make([]mpp.Challenge, 0, len(data.Challenges))
	for _, challenge := range data.Challenges {
		if challenge != nil {
			offered = append(offered, *challenge)
		}
	}
	if len(offered) == 0 {
		// Every offered Challenge selected an unsupported credential header
		// and was dropped: none may be paid.
		return nil, "", nil, true, fmt.Errorf("%w: every offered challenge selects an unsupported credential header: %w: %w",
			mppclient.ErrNoMethodFound, mpp.ErrUnsupportedCredentialHeader, cause)
	}
	methods := config.Methods
	if resendOnly && isPushCredential(last) && *lastMethod != nil {
		methods = append(methods[:len(methods):len(methods)], &pushResend{Method: *lastMethod, paid: lastKey})
	}
	candidates, err := mppclient.SelectChallengeCandidates(offered, methods, config.PaymentPreferences)
	if err != nil {
		return nil, "", nil, false, err
	}
	// The resend ranks last among handlers for this exact offer.
	// Only the original payer can validate the existing Credential;
	// a different handler matching the same offer cannot replace it.
	ranked := candidates[:0]
	for _, c := range candidates {
		if r, ok := c.Method.(*pushResend); ok {
			for len(ranked) > 0 && ranked[len(ranked)-1].Challenge == c.Challenge {
				ranked = ranked[:len(ranked)-1]
			}
			c.Method = r.Method
		}
		ranked = append(ranked, c)
	}
	candidates = ranked
	if config.OrderChallenges != nil {
		candidates, err = config.OrderChallenges(ctx, candidates)
		if err != nil {
			return nil, "", nil, false, err
		}
	}
	if len(candidates) == 0 {
		available := make([]string, len(offered))
		for i, challenge := range offered {
			available[i] = challenge.Method + "." + challenge.Intent
		}
		installed := make([]string, len(config.Methods))
		for i, method := range config.Methods {
			installed[i] = method.Name() + "." + method.Intent()
		}
		return nil, "", nil, true, fmt.Errorf(
			"%w: server offers: %s; client has: %s: %w",
			mppclient.ErrNoMethodFound,
			strings.Join(available, ", "),
			strings.Join(installed, ", "),
			cause,
		)
	}
	var rejected error
	payable := candidates[:0:0]
	for _, candidate := range candidates {
		if err := config.checkOrigin(ctx, session, candidate); err != nil {
			rejected = err
			continue
		}
		payable = append(payable, candidate)
	}
	if len(payable) == 0 {
		return nil, "", nil, false, &originRefusalError{err: fmt.Errorf("%w: %w", rejected, cause)}
	}
	selected := payable[0]
	selectedKey, err := newCredentialKey(selected.Challenge)
	if err != nil {
		return nil, "", nil, false, err
	}
	// A resend-only call selects only the Challenge last answers (never one
	// whose Credential was rejected as invalid-payload, which is not sent
	// again).
	selectKey := selectedKey.String()
	if resendOnly && last == nil {
		selectKey = ""
	}
	selection, err := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: selectKey})
	if err != nil {
		return nil, "", nil, false, err
	}
	if resendOnly {
		if selection.Status == paymentlifecycle.StatusSelected && limits.resend() {
			// The same Challenge again: the outcome of its Credential is still
			// pending, so send that Credential again rather than paying twice.
			return withCredential(original, last), selectKey, last, false, nil
		}
		// A hash or zone credential proves an already-broadcast payment, and an
		// expired Credential may already have settled. A fresh challenge must not
		// create another payment for the same tool call.
		return nil, "", nil, false, ErrPaymentReconciliationRequired
	}

	if sent := limits.sentFor(selectKey); sent != nil {
		if !limits.resend() {
			return nil, "", nil, false, cause
		}
		return withCredential(original, sent), selectKey, sent, false, nil
	}
	if !limits.mayPay() {
		return nil, "", nil, false, cause
	}

	credential, err = createCredential(ctx, lifecycle, limits, selection, config.onChallenge(ctx), selected, cause)
	if err != nil {
		var unknown *mppclient.PaymentOutcomeUnknownError
		if errors.As(err, &unknown) {
			return nil, "", nil, false, &ReconciliationError{Credential: unknown.Credential, Cause: err}
		}
		if errors.Is(err, ErrPaymentDeclined) {
			// Declined before a Credential was created: nothing was paid.
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventDecline})
		}
		return nil, "", nil, false, err
	}
	if credential == nil {
		return nil, "", nil, false, fmt.Errorf("mpp: method %q created no credential", selected.Challenge.Method)
	}
	// Send the Credential in its canonical wire form.
	credential, err = canonicalCredential(credential)
	if err != nil {
		return nil, "", nil, false, err
	}
	// The Credential is keyed by the Challenge its canonical form echoes,
	// which a later answer must offer again for it to be resent: an
	// OnChallenge hook may return one it built itself or changed in place.
	paidKey, err := echoCredentialKey(credential.Challenge)
	if err != nil {
		return nil, "", nil, false, err
	}
	if !limits.send(paidKey.String(), credential) {
		if limits.ownErr != nil {
			cause = limits.ownErr
		}
		return nil, "", nil, false, cause
	}
	*lastMethod = nil
	if paidKey == selectedKey {
		*lastMethod = selected.Method
	}
	return withCredential(original, credential), paidKey.String(), credential, false, nil
}

// createCredential runs hook, when set, and otherwise creates the selected
// method's Credential. The method runs at most once: it may pay on every
// call, so a hook that calls createCredential and then returns (nil, nil),
// or calls it twice, even concurrently, must not pay twice; concurrent calls
// wait for the first and get its result. A payment still settling is resumed
// for the same Challenge, not paid again under a new one. MCP carries no
// origin for the method to check.
func createCredential(ctx context.Context, lifecycle *paymentlifecycle.Lifecycle, limits *callLimits, selection paymentlifecycle.State, hook OnChallenge, selected mppclient.ChallengeCandidate, cause error) (*mpp.Credential, error) {
	var (
		mu                sync.Mutex
		created, finished bool
		createdVal        *mpp.Credential
		createdErr        error
	)
	limits.own, limits.ownErr = nil, nil
	create := func(ctx context.Context) (*mpp.Credential, error) {
		mu.Lock()
		defer mu.Unlock()
		if created {
			return createdVal, createdErr
		}
		if finished {
			return nil, errors.New("mpp: challenge hook already returned")
		}
		created = true
		createdVal, createdErr = lifecycle.CreateCredential(selection, func(create paymentlifecycle.Create) (*mpp.Credential, error) {
			return limits.create(ctx, func(ctx context.Context, failed func(error)) (*mpp.Credential, error) {
				return paymentctx.RetryPending(ctx, maxPaymentAttempts, func() (*mpp.Credential, error) {
					credential, err := create(ctx, selected.Method, selected.Challenge)
					failed(err)
					return credential, err
				})
			})
		})
		if createdErr != nil {
			createdVal = nil
			createdErr = fmt.Errorf("mpp: creating credential for method %q: %w", selected.Challenge.Method, createdErr)
		}
		return createdVal, createdErr
	}
	if hook == nil {
		return create(ctx)
	}
	credential, err := hook(ctx, selected.Challenge, create)
	if credential == nil && err == nil {
		return create(ctx)
	}
	// Wait for an in-flight create, and prevent a late call from paying
	// after the hook chose another Credential or declined.
	mu.Lock()
	defer mu.Unlock()
	finished = true
	var unknown *mppclient.PaymentOutcomeUnknownError
	if errors.As(createdErr, &unknown) {
		return nil, createdErr
	}
	if err != nil {
		switch {
		case created && createdErr != nil && err == createdErr: //nolint:errorlint // identity: the hook returned the method's error unchanged
			// A payment-method failure the hook forwarded unchanged. A hook
			// error that only wraps it may add a decline or a payment-required
			// answer, so it is hidden below like any other.
			return nil, err
		case created && createdErr != nil:
			return nil, fmt.Errorf("mpp: onChallenge after creating credential failed: %w", errors.Join(afterCreateError{err: err}, createdErr))
		case created:
			// The method may already have paid: not a decline.
			return nil, fmt.Errorf("mpp: onChallenge after creating credential: %w", afterCreateError{err: err})
		case errors.Is(err, ErrPaymentDeclined):
			return nil, fmt.Errorf("%w: %w", err, cause)
		default:
			return nil, fmt.Errorf("%w: onChallenge: %w", ErrPaymentDeclined, err)
		}
	}
	return credential, nil
}

// afterCreateError is an OnChallenge hook's error returned after the hook
// called createCredential, when the method may already have paid. errors.Is
// matches what the hook's error matches except ErrPaymentDeclined, since this
// is no decline, and errors.As does not reach into it, so a payment-required
// answer the hook's error wraps never starts another payment round in an
// outer payment layer.
type afterCreateError struct {
	err error
}

func (e afterCreateError) Error() string {
	return e.err.Error()
}

// Is reports whether the hook's error matches target, other than
// ErrPaymentDeclined.
func (e afterCreateError) Is(target error) bool {
	return target != ErrPaymentDeclined && errors.Is(e.err, target)
}

// originRefusalError marks an error as an origin refusal from a payment
// layer's checkOrigin, so an outer layer recognizes it and does not treat
// it as a server answer to retry. Unwrap keeps the full error chain intact
// for errors.Is and errors.As.
type originRefusalError struct {
	err error
}

func (e *originRefusalError) Error() string { return e.err.Error() }
func (e *originRefusalError) Unwrap() error { return e.err }

// isPaymentRefusal reports whether err is a payment layer's own refusal to
// pay: a decline, a no-compatible-method error, an origin refusal or a
// payment limit.
func isPaymentRefusal(err error) bool {
	var originRefusal *originRefusalError
	return errors.Is(err, ErrPaymentDeclined) || errors.Is(err, mppclient.ErrNoMethodFound) ||
		errors.Is(err, mppclient.ErrPaymentLimitExceeded) || errors.As(err, &originRefusal)
}

func withCredential(original *mcp.CallToolParams, credential *mpp.Credential) *mcp.CallToolParams {
	params := *original
	params.Meta = maps.Clone(original.Meta)
	if params.Meta == nil {
		params.Meta = mcp.Meta{}
	}
	params.Meta[mpp.MCPCredentialMetaKey] = credential
	return &params
}

// checkOrigin asks the candidate's method, when it implements
// client.OriginValidator, whether it may pay a Challenge from the server at
// the session's transport origin (see sessionOrigin), nil when the session
// has none. Other methods keep the built-in rule: a zero-amount tempo/charge
// Challenge is paid only when that origin owns its realm.
//
// A proof authenticates the payer at the realm, so it is bound to the session
// that received the challenge: a session without a transport origin gets one
// only when Config.ValidateTempoProofSession authorizes it, so a server cannot
// relay another server's challenge through a shared client.
func (config *Config) checkOrigin(ctx context.Context, session *mcp.ClientSession, candidate mppclient.ChallengeCandidate) error {
	challenge := candidate.Challenge
	// origin is the session's endpoint even when its HTTP client follows
	// cross-origin redirects, so such a session is told apart from stdio and
	// refused proofs even when the hook approves it.
	origin, redirectSafe := sessionEndpoint(session)
	if tempoproof.IsProofChallenge(challenge) {
		switch {
		case origin != nil && !redirectSafe:
			// A redirect could carry the proof to another server, whatever the
			// hook says, so the hook only vouches for origin-less sessions.
			return tempoproof.RealmError(challenge.Realm, "", "connect with mcpclient.Connect, or set the transport's HTTPClient to mcpclient.HTTPClient(nil)")
		case config.ValidateTempoProofSession != nil:
			if session == nil {
				return tempoproof.RealmError(challenge.Realm, "", "the request has no MCP session")
			}
			if err := config.ValidateTempoProofSession(ctx, session, challenge.Realm); err != nil {
				return err
			}
		case origin == nil:
			return tempoproof.RealmError(challenge.Realm, "", "connect with mcpclient.Connect (or set the transport's HTTPClient to mcpclient.HTTPClient(nil)), or authorize the session with Config.ValidateTempoProofSession")
		}
	}
	if !redirectSafe {
		// A redirect could carry any Credential to another server, so a
		// method sees no origin (as on stdio) rather than the endpoint's. A
		// proof from such an endpoint was refused above.
		origin = nil
	}
	if validator, ok := candidate.Method.(mppclient.OriginValidator); ok {
		return validator.ValidateOrigin(origin, challenge)
	}
	if !tempoproof.IsProofChallenge(challenge) || tempoproof.OriginOwnsRealm(origin, challenge.Realm) {
		return nil
	}
	return tempoproof.RealmError(challenge.Realm, tempoproof.Origin(origin), "trust it with the Tempo method's Config.TrustedProofRealms")
}

// IsPaymentRequiredError reports whether err is an MCP payment-required error,
// a payment-verification-failed error whose httpStatus is 402 or absent, or an
// invalid-params error with an invalid-payload problem, that offers at least
// one Challenge,
// including one whose every Challenge selects an unsupported credential
// header (mpp.ErrUnsupportedCredentialHeader), which no Method may pay.
func IsPaymentRequiredError(err error) bool {
	_, _, ok := paymentRequired(nil, err)
	return ok
}

// paymentRequired returns the payment-required data of a tool call's error
// or, when it succeeded, of its result metadata. Only a payment-required
// answer starts a new round, as in mppx: a -32042 error, a -32043 error whose
// httpStatus is 402 or absent, a result with payment-required metadata, or an
// invalid-params (-32602) error whose problem is invalid-payload, which is how
// servers report a rejected Credential payload. Any other answer, such as
// another invalid-params error, is final. invalidPayload reports an
// invalid-payload problem, whose Credential must be created again, as the
// HTTP Transport does.
func paymentRequired(result mcp.Result, err error) (data *mpp.MCPPaymentRequiredData, invalidPayload, ok bool) {
	if err != nil {
		var wireErr *jsonrpc.Error
		if !errors.As(err, &wireErr) {
			return nil, false, false
		}
		switch wireErr.Code {
		case mpp.MCPPaymentRequiredCode:
			data, ok = decodePaymentRequired(wireErr.Data)
		case mpp.MCPPaymentVerificationFailedCode:
			data, ok = decodePaymentRequired(wireErr.Data)
			if ok && data.HTTPStatus != 0 && data.HTTPStatus != http.StatusPaymentRequired {
				return nil, false, false
			}
		case mpp.MCPInvalidParamsCode:
			data, ok = decodePaymentRequired(wireErr.Data)
			if ok && !isInvalidPayload(data) {
				return nil, false, false
			}
		}
		if !ok {
			return nil, false, false
		}
		return data, isInvalidPayload(data), true
	}
	toolResult, isTool := result.(*mcp.CallToolResult)
	if !isTool || toolResult == nil {
		return nil, false, false
	}
	value, present := toolResult.Meta[mpp.MCPPaymentRequiredMetaKey]
	if !present {
		return nil, false, false
	}
	raw, marshalErr := json.Marshal(value)
	if marshalErr != nil {
		return nil, false, false
	}
	data, ok = decodePaymentRequired(raw)
	if !ok {
		return nil, false, false
	}
	return data, isInvalidPayload(data), true
}

// isInvalidPayload reports whether data's problem is invalid-payload: the
// server rejected the Credential's payload.
func isInvalidPayload(data *mpp.MCPPaymentRequiredData) bool {
	return data.Problem["type"] == string(mpp.ErrorTypeInvalidPayload)
}

// refusesCredential reports whether a payment-required answer says that the
// Credential sent failed, such as verification-failed, rather than only asking
// for payment: by its problem type, or by err's code when it has none.
func refusesCredential(data *mpp.MCPPaymentRequiredData, err error) bool {
	if problemType, ok := data.Problem["type"].(string); ok {
		return problemType != string(mpp.ErrorTypePaymentRequired)
	}
	var wireErr *jsonrpc.Error
	return errors.As(err, &wireErr) && wireErr.Code == mpp.MCPPaymentVerificationFailedCode
}

// answerProblemType returns the problem type of a tool call's answer: the
// problem in a JSON-RPC error's data, or in a tool result's
// payment-required metadata, with or without Challenges. It returns "" when
// the answer has none.
func answerProblemType(result mcp.Result, err error) string {
	var raw json.RawMessage
	if err != nil {
		var wireErr *jsonrpc.Error
		if !errors.As(err, &wireErr) {
			return ""
		}
		raw = wireErr.Data
	} else if toolResult, ok := result.(*mcp.CallToolResult); ok && toolResult != nil {
		value, present := toolResult.Meta[mpp.MCPPaymentRequiredMetaKey]
		if !present {
			return ""
		}
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return ""
		}
		raw = encoded
	}
	var answer struct {
		Problem struct {
			Type string `json:"type"`
		} `json:"problem"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &answer) != nil {
		return ""
	}
	return answer.Problem.Type
}

func decodePaymentRequired(raw json.RawMessage) (*mpp.MCPPaymentRequiredData, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var data mpp.MCPPaymentRequiredData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, false
	}
	for _, challenge := range data.Challenges {
		if challenge == nil || challenge.ID == "" || challenge.Method == "" || challenge.Intent == "" {
			return nil, false
		}
	}
	if len(data.Challenges) == 0 && !offeredChallenges(raw) {
		return nil, false
	}
	return &data, true
}

// offeredChallenges reports whether payment-required data lists any
// Challenge, including ones MCPPaymentRequiredData dropped because they
// select an unsupported credential header: such a response still requires
// payment, but has no Challenge a Method may pay.
func offeredChallenges(raw json.RawMessage) bool {
	var offered struct {
		Challenges []json.RawMessage `json:"challenges"`
	}
	return json.Unmarshal(raw, &offered) == nil && len(offered.Challenges) > 0
}

// Receipt returns the payment receipt in a tool result's
// _meta["org.paymentauth/receipt"], or nil when it has none.
func Receipt(result *mcp.CallToolResult) (*mpp.MCPReceipt, error) {
	if result == nil {
		return nil, nil
	}
	value, ok := result.Meta[mpp.MCPReceiptMetaKey]
	if !ok {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid MCP receipt: %w", err)
	}
	var receipt mpp.MCPReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// mcpPackage is the import path of the MCP Go SDK's mcp package.
var mcpPackage = reflect.TypeFor[mcp.ClientSession]().PkgPath()

// Connect connects c to the Streamable HTTP endpoint of transport, like
// c.Connect, with the transport's HTTPClient (http.DefaultClient when nil)
// wrapped by HTTPClient so it refuses cross-origin redirects. Sessions
// connected this way get zero-amount Tempo proofs for realms their endpoint's
// origin is trusted for, with no other configuration. transport is copied,
// not modified.
func Connect(ctx context.Context, c *mcp.Client, transport *mcp.StreamableClientTransport, opts *mcp.ClientSessionOptions) (*mcp.ClientSession, error) {
	if transport == nil {
		return nil, errors.New("mpp: Connect needs a StreamableClientTransport")
	}
	safe := *transport
	if !refusesCrossOriginRedirects(safe.HTTPClient) {
		safe.HTTPClient = HTTPClient(safe.HTTPClient)
	}
	return c.Connect(ctx, &safe, opts)
}

// HTTPClient returns a copy of base (http.DefaultClient when nil) whose
// CheckRedirect refuses every redirect away from the origin of the request it
// follows, after base's own CheckRedirect (or net/http's 10-redirect limit).
// Connect sets it for you; otherwise give it to mcp.StreamableClientTransport
// as HTTPClient: zero-amount Tempo
// proofs are signed only for Streamable HTTP sessions whose client refuses
// cross-origin redirects, since a redirect would deliver the proof to another
// server than the endpoint whose origin vouched for the realm.
//
// It is not inlined, so every client it returns shares one CheckRedirect code
// pointer, which refusesCrossOriginRedirects recognizes.
//
//go:noinline
func HTTPClient(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	c := *base
	prior := base.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prior != nil {
			if err := prior(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && tempoproof.Origin(req.URL) != tempoproof.Origin(via[0].URL) {
			return fmt.Errorf("mpp: refusing cross-origin redirect from %q to %q", tempoproof.Origin(via[0].URL), tempoproof.Origin(req.URL))
		}
		return nil
	}
	return &c
}

// sameOriginHook is the code pointer of the CheckRedirect closure HTTPClient
// installs; every client HTTPClient returns shares it.
var sameOriginHook = reflect.ValueOf(HTTPClient(nil).CheckRedirect).Pointer()

// refusesCrossOriginRedirects reports whether c's CheckRedirect is the one
// HTTPClient installs, which refuses every cross-origin redirect whatever
// hook it wraps. Any other hook could allow some origins, so it does not
// count, nor does a nil client or hook (net/http follows redirects).
func refusesCrossOriginRedirects(c *http.Client) bool {
	return c != nil && c.CheckRedirect != nil && reflect.ValueOf(c.CheckRedirect).Pointer() == sameOriginHook
}

// sessionOrigin returns sessionEndpoint's endpoint when its HTTP client
// refuses cross-origin redirects, and nil otherwise.
func sessionOrigin(session *mcp.ClientSession) *url.URL {
	if endpoint, redirectSafe := sessionEndpoint(session); redirectSafe {
		return endpoint
	}
	return nil
}

// sessionEndpoint returns the endpoint URL of the mcp.StreamableClientTransport
// session was connected with, or nil when it has none: other transports
// (stdio, in-memory, SSE, a wrapped transport), a nil session, or an SDK
// version whose layout this does not recognize, so it fails closed.
// redirectSafe reports whether the transport's HTTP client was built by
// HTTPClient, so it refuses cross-origin redirects; http.DefaultClient, the
// SDK's default, follows them.
//
// The endpoint is what this client configured and dialed, not anything the
// server sent, so it identifies the server the way a request URL does over
// HTTP. The SDK does not export a session's transport, so it is read with
// reflection; TestSessionOriginReadsStreamableEndpoint pins the layout.
func sessionEndpoint(session *mcp.ClientSession) (endpoint *url.URL, redirectSafe bool) {
	if session == nil {
		return nil, false
	}
	conn := reflect.ValueOf(session).Elem().FieldByName("mcpConn")
	if conn.Kind() != reflect.Interface || conn.IsNil() {
		return nil, false
	}
	conn = conn.Elem()
	if conn.Kind() != reflect.Pointer || conn.IsNil() {
		return nil, false
	}
	if typ := conn.Type().Elem(); typ.PkgPath() != mcpPackage || typ.Name() != "streamableClientConn" {
		return nil, false
	}
	raw := conn.Elem().FieldByName("url")
	if raw.Kind() != reflect.String {
		return nil, false
	}
	u, err := url.Parse(raw.String())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, false
	}
	// The connection sends with this client, http.DefaultClient when nil.
	field := conn.Elem().FieldByName("client")
	if !field.IsValid() || field.Type() != reflect.TypeFor[*http.Client]() || !field.CanAddr() {
		return u, false
	}
	c := *(**http.Client)(unsafe.Pointer(field.UnsafeAddr()))
	if c == nil {
		c = http.DefaultClient
	}
	return u, refusesCrossOriginRedirects(c)
}

package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/bodydigest"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentlifecycle"
	"github.com/tempoxyz/mpp-go/pkg/internal/tempoproof"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Transport is an http.RoundTripper that handles 402 Payment Required responses.
// It wraps an inner transport and automatically negotiates payment.
type Transport struct {
	methods            map[methodKey][]Method
	methodList         []Method
	inner              http.RoundTripper
	paymentPreferences []paymentPreference
	acceptPayment      string
	configErr          error
	onChallenge        OnChallengeFunc
	maxRetries         int
	orderChallenges    OrderChallenges
	// requireHTTPS refuses to pay a Challenge for a URL that is not HTTPS.
	requireHTTPS bool
	// spending holds the WithMaxPayment and WithAuthorize options.
	spending spending
	// payRedirects lets a Transport driven without a Client pay a redirected
	// request when it stays on the origin of the original request. Only
	// NewHTTPClient sets it, since its CheckRedirect refuses other origins.
	payRedirects bool
}

const defaultMaxPaymentRetries = 3

// credentialKey identifies a Challenge by its ID and the fields a Credential
// echoes, which the ID binds for a native MPP server, leaving out display
// fields such as the description.
type credentialKey struct {
	id     string
	method methodKey
	echo   string
}

// String returns the key as the lifecycle keys a Challenge.
func (k credentialKey) String() string {
	return k.id + "\x00" + k.method.name + "\x00" + k.method.intent + "\x00" + k.echo
}

func newCredentialKey(echo mpp.ChallengeEcho) credentialKey {
	echo.Header = mpp.AdvertisedCredentialHeader(echo.Header)
	encoded, _ := json.Marshal(echo)
	return credentialKey{
		id:     echo.ID,
		method: methodKey{name: echo.Method, intent: echo.Intent},
		echo:   string(encoded),
	}
}

type paymentStateContextKey struct{}

// paymentState is shared, through the request context, between one Client.Do
// call, its CheckRedirect hook and the Transport rounds it drives.
type paymentState struct {
	// origin is the origin the caller asked Client.Do to fetch.
	origin string

	mu sync.Mutex
	// unknown is the last PaymentOutcomeUnknownError the Transport returned,
	// kept so Client.Do can restore it when net/http replaces the error.
	unknown *PaymentOutcomeUnknownError
}

type transportConfig struct {
	paymentPreferences PaymentPreferences
	onChallenge        OnChallengeFunc
	maxRetries         *int
	orderChallenges    OrderChallenges
	requireHTTPS       *bool
	spending           spending
}

// OnChallengeFunc is called when the transport has selected a 402 challenge it
// can pay, before any credential is created. It mirrors mppx's onChallenge.
//
// createCredential creates a credential with the selected method; ctx can carry
// method-specific context for this request. It runs the method at most once per
// challenge: later calls return the first result. The hook can:
//
//   - return (nil, nil) to let the transport create the credential itself, or
//     to use the one createCredential already made,
//   - return a credential, from createCredential or built another way, to send it,
//   - return an error wrapping ErrPaymentDeclined, without calling
//     createCredential, to decline the payment: RoundTrip does not pay and
//     returns the 402 response, body unread, with a nil error, as mppx does,
//   - return any other error to stop: RoundTrip returns that error, wrapped,
//     and does not pay. It matches ErrPaymentDeclined only when no
//     credential was created: after createCredential succeeded the payment
//     may already have been made, so the error is not reported as a decline,
//     and an ErrPaymentDeclined returned then is an error, not a 402.
//
// It is not called when the transport sends the last request's credential
// again: after a payment-expired answer to it, a response to a paid HEAD
// request without a problem, or a push credential, when the 402 offers again
// the challenge it answers. Any other 402 that offers that challenge again,
// such as a verification failure, gets a new credential, as in mppx.
type OnChallengeFunc func(
	ctx context.Context,
	challenge *mpp.Challenge,
	createCredential func(ctx context.Context) (*mpp.Credential, error),
) (*mpp.Credential, error)

func newTransport(methods []Method, inner http.RoundTripper, config *transportConfig) *Transport {
	if inner == nil {
		inner = http.DefaultTransport
	}
	m := make(map[methodKey][]Method, len(methods))
	for _, method := range methods {
		key := keyForMethod(method)
		m[key] = append(m[key], method)
	}
	preferences, header, err := resolvePaymentPreferences(methods, config.paymentPreferences)
	if err == nil {
		err = config.spending.validate()
	}
	if err == nil && reachesPaymentTransport(inner) {
		err = errNestedTransport
	}
	maxRetries := defaultMaxPaymentRetries
	if config.maxRetries != nil {
		maxRetries = *config.maxRetries
		if maxRetries < 0 && err == nil {
			err = fmt.Errorf("mpp: max payment retries must not be negative, got %d", maxRetries)
		}
	}
	return &Transport{
		methods:            m,
		methodList:         append([]Method(nil), methods...),
		inner:              inner,
		paymentPreferences: preferences,
		acceptPayment:      header,
		configErr:          err,
		onChallenge:        config.onChallenge,
		maxRetries:         maxRetries,
		orderChallenges:    config.orderChallenges,
		requireHTTPS:       requireHTTPS(config.requireHTTPS),
		spending:           config.spending,
	}
}

// requireHTTPS returns the configured HTTPS-only mode, else whether the
// MPP_REQUIRE_HTTPS environment variable is 1 or true, as mppx reads it.
func requireHTTPS(configured *bool) bool {
	if configured != nil {
		return *configured
	}
	value := strings.ToLower(strings.TrimSpace(os.Getenv("MPP_REQUIRE_HTTPS")))
	return value == "1" || value == "true"
}

// checkSecureURL fails with ErrHTTPSRequired unless a Credential may be sent
// to u in HTTPS-only mode: an https URL, or any URL for a loopback host.
func checkSecureURL(u *url.URL) error {
	if u != nil && strings.EqualFold(u.Scheme, "https") {
		return nil
	}
	if u != nil && isLoopbackHost(u.Hostname()) {
		return nil
	}
	origin := ""
	if u != nil {
		origin = requestOrigin(u)
	}
	return fmt.Errorf("%w: refusing to send a payment credential to %s", ErrHTTPSRequired, origin)
}

// isLoopbackHost reports whether host is localhost, in 127.0.0.0/8 or ::1.
func isLoopbackHost(host string) bool {
	// The environment proxy bypass only recognizes this literal spelling.
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() && (ip.To4() != nil || host == "::1")
}

// RoundTrip implements http.RoundTripper with automatic 402 handling.
func (t *Transport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	if t.configErr != nil {
		closeRequestBody(req)
		return nil, t.configErr
	}
	if enclosedBy(req) {
		closeRequestBody(req)
		return nil, errNestedTransport
	}

	req = withoutEnclosingMark(req)
	req, final := withFinalPayments(req)
	baseRequest, preferences := t.prepareRequest(req)
	request := baseRequest
	// sentCred is the Credential the last request carried, and sentChallenge
	// the Challenge it answers: the only Credential a later round may send
	// again (after payment-expired, a paid HEAD request or a push Credential),
	// as in mppx's client Fetch. The lifecycle decides whether it may go
	// again; these hold what goes.
	var sentMethod Method
	// sentHeader and sentAuthorization are the field and value that carried the
	// Credential the Transport sent last, to send it again as it was.
	var sentHeader, sentAuthorization string
	// unknown is the error for payment-outcome-unknown answering a Credential
	// the Transport sent: the payment may still settle, so for the rest of the
	// request only that Credential may be sent again (the lifecycle's Unknown),
	// and a request that stops without a settled payment returns this error,
	// as mppx reports it.
	var unknown *PaymentOutcomeUnknownError
	// digest is the request body's digest, read once for every offer of
	// every round that binds one.
	var digest requestDigest
	// A credential the caller set on the request is sent with the first
	// round, so its outcome is as unknown as one the Transport created.
	// A Payment credential the caller set in Authorization or
	// Payment-Authorization that the client cannot parse (callerUnreadable)
	// may name a payment already made, so the client does not pay again for
	// it.
	callerSent, callerUnreadable, sentChallenge, sentCred := callerCredential(baseRequest.Header)
	// Only a Credential the caller set, readable or in a credential field,
	// is refused over plain HTTP: a Payment-shaped value in another header
	// that does not parse is metadata, not a Credential.
	if t.requireHTTPS && (sentCred != nil || callerUnreadable) {
		if err := checkSecureURL(baseRequest.URL); err != nil {
			closeRequestBody(baseRequest)
			return nil, err
		}
	}
	options := paymentlifecycle.Options{Attached: callerSent, MaxRounds: t.maxRetries}
	if sentChallenge != nil && sentCred != nil {
		options.AttachedKey = newCredentialKey(sentCred.Challenge).String()
	}
	// The lifecycle decides whether this request may create a new Credential,
	// send the last one again, or stop.
	lifecycle := paymentlifecycle.New(options)
	// A 402 returned after this Transport sent its own Credential is the
	// answer to that Credential. A Transport this one is nested in (through
	// a wrapper that sends a request enclosedBy does not recognize as the
	// forwarded one) never saw it, so the 402 is marked for it not to pay a new
	// Challenge. A Credential that came with the request belongs to the
	// caller (or to an outer Transport), which handles its own answer, so its
	// 402 is not marked.
	defer func() {
		if sent := lifecycle.State().Sent; err == nil && sent != nil && !sent.Attached && resp != nil && resp.StatusCode == http.StatusPaymentRequired {
			final.mark(resp)
		}
	}()

	for {
		marked := request.WithContext(context.WithValue(request.Context(), enclosingTransportContextKey{}, newEnclosingMark(request)))
		resp, err = t.inner.RoundTrip(marked)
		if resp != nil && resp.Request != nil {
			// Hand callers the request without the mark, so one they send
			// again, or derive a request from, is not refused as nested. A
			// Response.Request the inner RoundTripper set to another request,
			// such as a copy of the marked one, is kept without the mark.
			if resp.Request == marked {
				resp.Request = request
			} else {
				resp.Request = withoutEnclosingMark(resp.Request)
			}
		}
		state := lifecycle.State()
		if err != nil {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
			if state.Sent != nil {
				// The server may have settled the payment before the
				// connection failed: retrying could pay twice.
				return nil, recordPaymentUnknown(req, &PaymentOutcomeUnknownError{
					Challenge:       sentChallenge,
					Credential:      sentCred,
					Err:             err,
					TransactionHash: pushedTransactionHash(sentCred),
				})
			}
			return nil, err
		}
		if resp.StatusCode != http.StatusPaymentRequired {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventAnswer, Receipt: resp.Header.Get(mpp.HeaderPaymentReceipt) != ""})
			if state.Unknown && resp.StatusCode >= http.StatusMultipleChoices {
				if _, receiptErr := mpp.ReceiptFromResponse(resp); receiptErr != nil {
					// A redirect or error answering the Credential sent again doesn't
					// say that its payment failed, unless a Receipt says that
					// it settled.
					closeUnread(resp)
					return nil, recordPaymentUnknown(req, unknown.withLaterAnswer(resp, nil))
				}
			}
			return resp, nil
		}
		// answer ends the request with the 402 as the server's final answer.
		answer := func() (*http.Response, error) {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventAnswer})
			return resp, nil
		}
		if final.marked(resp) {
			// A Transport nested inside this one already sent a Credential
			// for this request, and this 402 answers it: paying a new
			// Challenge could pay twice.
			return answer()
		}

		problem := responseProblem(resp)
		var problemType mpp.ErrorType
		if problem != nil {
			problemType = problem.Type
		}
		if problemType == mpp.ErrorTypePaymentOutcomeUnknown && state.Sent == nil {
			return answer()
		}
		// An expired caller or Stripe credential may already have settled: the
		// Transport cannot tell whether the server checked expiry before it
		// charged (this SDK's server does; another server may answer
		// payment-expired after a slow charge settled). Let the caller
		// reconcile it instead of automatically authorizing a replacement, as
		// mppx's fetch client does for any Credential it sent.
		stripeSent := state.Sent != nil && sentChallenge != nil && sentChallenge.Method == "stripe"
		if !state.Unknown && problemType == mpp.ErrorTypePaymentExpired && (state.Attached() || stripeSent) {
			return answer()
		}

		// pushed reports whether the last request carried a push credential (a
		// hash credential's transfer or a zone credential's withdrawal,
		// already on chain) or one the client cannot parse: its payment may
		// have settled, so no new Challenge is paid. pushedByTransport reports
		// that the Transport sent the push credential: a 402 offering a new
		// Challenge to it is reported with the transaction hash below, even on
		// the last round the retry limit allows.
		pushed := state.Sent != nil && ((sentCred != nil && isPushCredential(sentCred)) || callerUnreadable)
		pushedByTransport := state.Sent != nil && !state.Attached() && sentCred != nil && isPushCredential(sentCred)
		// A response to HEAD carries no body, so a 402 to a paid HEAD retry
		// cannot say whether the Credential was rejected or already settled
		// (invalid-challenge): it may be a replay, so no new Challenge is paid.
		// Only a Credential that was sent counts: a Payment-shaped value in
		// another header is metadata. A push Credential is handled above.
		unknownHead := state.Sent != nil && sentCred != nil && !pushed && problem == nil && baseRequest.Method == http.MethodHead
		// The lifecycle reads the answer. It ends the request after the last
		// round, after invalid-challenge answering a sent Credential (possibly
		// a replay) and after payment-outcome-unknown answering a Credential
		// the Transport cannot send again. payment-expired answering a
		// Credential the Transport sent, payment-outcome-unknown answering one
		// it can send again, a push Credential and a paid HEAD request, whose
		// payment may have settled, leave it resend-only: only that Credential
		// may go again, since paying a new Challenge could pay twice.
		next, err := t.advance(lifecycle, resp, paymentlifecycle.Event{
			Type:       paymentlifecycle.EventChallenge,
			Problem:    problemType,
			Broadcast:  pushed && problemType == mpp.ErrorTypePaymentOutcomeUnknown,
			ResendOnly: pushed || unknownHead,
		})
		if err != nil {
			return nil, err
		}
		if next.Status == paymentlifecycle.StatusDone {
			if problemType == mpp.ErrorTypePaymentOutcomeUnknown {
				// Preserve the sent credential for explicit reconciliation without
				// authorizing a different payment from any accompanying offers.
				// A Credential the caller set, and a push Credential, whose
				// payment is already on chain, are left to reconcile.
				closeUnread(resp)
				return nil, recordPaymentUnknown(req, &PaymentOutcomeUnknownError{
					Challenge: sentChallenge, Credential: sentCred,
					Err: problem, TransactionHash: pushedTransactionHash(sentCred),
				})
			}
			if state.Unknown {
				closeUnread(resp)
				return nil, recordPaymentUnknown(req, unknown.withLaterAnswer(resp, problem))
			}
			// The offers of an invalid-challenge answer are still ranked and
			// checked, so an OrderChallenges or origin error is reported
			// rather than the 402; no Credential is created or sent for it.
			if !pushedByTransport && next.Reason != paymentlifecycle.ReasonInvalidChallenge {
				return resp, nil
			}
		}
		if next.Unknown && next.Status == paymentlifecycle.StatusChallenged {
			// As mppx does, the Credential the Transport sent goes again,
			// unchanged and without asking any hook: it settles the same
			// payment. payment-outcome-unknown offers no Challenge, so it goes
			// without one; any other 402 doesn't say that the payment whose
			// outcome was unknown failed either, so the Credential goes again
			// only when the Challenge it answers is offered again, as in mppx.
			// An OnChallenge hook can answer another one than was selected.
			later := problemType != mpp.ErrorTypePaymentOutcomeUnknown
			if !later {
				unknown = &PaymentOutcomeUnknownError{
					Challenge: sentChallenge, Credential: sentCred,
					Err: problem, TransactionHash: pushedTransactionHash(sentCred),
				}
			}
			key := next.SentKey()
			if later && (problemType == mpp.ErrorTypeInvalidPayload || !t.offersChallenge(resp.Header, newCredentialKey(sentCred.Challenge).String())) {
				key = ""
			}
			selection, err := t.advance(lifecycle, resp, paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: key})
			if err != nil {
				return nil, err
			}
			var retry *http.Request
			resend := selection.Status == paymentlifecycle.StatusSelected
			if resend {
				var cloneErr error
				retry, cloneErr = t.cloneRequest(baseRequest)
				if resend = cloneErr == nil; !resend {
					_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
				}
			}
			closeUnread(resp)
			if !resend {
				if later {
					return nil, recordPaymentUnknown(req, unknown.withLaterAnswer(resp, problem))
				}
				return nil, recordPaymentUnknown(req, unknown)
			}
			if _, err := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventSend, Resent: true}); err != nil {
				return nil, err
			}
			setPaymentCredential(retry.Header, sentHeader, sentAuthorization)
			request = retry
			continue
		}

		challenges, errs := t.parseChallenges(resp.Header)
		_ = errs // Non-Payment or malformed headers are silently skipped.
		var reconcile Method
		if pushedByTransport {
			reconcile = sentMethod
		} else if state.Attached() && sentCred != nil && isPushCredential(sentCred) {
			// A caller-supplied push has no recorded payer. Only restore
			// its exact offer when the origin validator is unambiguous.
			methods := t.methods[methodKey{name: sentCred.Challenge.Method, intent: sentCred.Challenge.Intent}]
			if len(methods) == 1 {
				reconcile = methods[0]
			}
		}
		candidates, excluded, reoffered := t.rankChallenges(challenges, preferences, time.Now().UTC(), reconcile, next.SentKey())
		if len(candidates) > 0 && t.orderChallenges != nil {
			candidates, err = t.orderCandidates(baseRequest.Context(), candidates)
			if err != nil && pushedByTransport {
				// errors.As must find this payment before any nested hook payment.
				return nil, errors.Join(pushedPaymentUnknown(req, resp, sentChallenge, sentCred, problem), err)
			}
			if err != nil {
				drainAndClose(resp.Body)
				return nil, err
			}
		}
		if len(candidates) == 0 {
			if pushedByTransport && reoffered {
				return nil, pushedPaymentUnknown(req, resp, sentChallenge, sentCred, problem)
			}
			// A 402 answering a paid retry without a payable challenge (such
			// as a rejected credential) is the server's final answer. A 402
			// to the unpaid request is an error, as in mppx.
			if state.Sent != nil {
				return resp, nil
			}
			drainAndClose(resp.Body)
			missing := newNoMethodFoundError(challenges, t.configuredMethods())
			if excluded != nil {
				return nil, fmt.Errorf("%w: %w", excluded, missing)
			}
			return nil, missing
		}
		invalidPayload := problemType == mpp.ErrorTypeInvalidPayload
		// payable reports whether this round may pay a new Challenge: not
		// when the lifecycle is resend-only or done (see above).
		payable := next.Status == paymentlifecycle.StatusChallenged && !next.ResendOnly
		if t.requireHTTPS && payable {
			// Refused before any offer is approved (WithAuthorize,
			// WithMaxPayment) or any Credential is created, so nothing is
			// signed or paid and the error is ErrHTTPSRequired.
			if err := checkSecureURL(baseRequest.URL); err != nil {
				drainAndClose(resp.Body)
				return nil, err
			}
		}
		var selected challengeCandidate
		var rejected []ChallengeRejection
		// authorize is the spending approval a method that implements
		// paymentctx.Authorizer runs itself, before a new payment only.
		var authorize func(context.Context, *big.Int) error
		for _, candidate := range candidates {
			if err := t.validatePaymentOrigin(request, candidate); err != nil {
				rejected = append(rejected, ChallengeRejection{Challenge: candidate.challenge, Err: err})
				continue
			}
			if payable {
				// A request that cannot be sent again pays nothing, so it
				// fails before any offer is approved.
				if t.spending.enabled() && !replayable(baseRequest) {
					drainAndClose(resp.Body)
					return nil, fmt.Errorf("mpp: cloning request for retry: %w", errBodyNotReplayable)
				}
				// A Challenge that binds another body's digest was issued
				// for another request: it is refused like an offer from
				// another origin, before any approval or Credential.
				if err := digest.check(baseRequest, candidate.challenge); err != nil {
					rejected = append(rejected, ChallengeRejection{Challenge: candidate.challenge, Err: err})
					continue
				}
				// Spending options refuse before any Credential is created,
				// so nothing is signed or paid (mppx's maxPayment and
				// authorize). They decide whether the selected offer is
				// paid, not which offer is selected: as in mppx, a refusal
				// fails the request instead of paying a later offer.
				// A resumed payment's approval is deferred to the method,
				// which runs it only if it pays anew, and so is that of a
				// payment that may add a fee, which the method runs with the
				// fee it reads just before paying (see createCredential for
				// an OnChallenge hook's own Credential).
				deferred, err := t.spending.approve(baseRequest.Context(), candidate.method, candidate.challenge)
				if err != nil {
					rejected = append(rejected, ChallengeRejection{Challenge: candidate.challenge, Err: err})
					break
				}
				authorize = deferred
			}
			selected = candidate
			break
		}
		if selected.challenge == nil {
			if pushedByTransport {
				// Only offers from another origin: none is paid, and the
				// pushed payment is still the one to reconcile.
				return nil, pushedPaymentUnknown(req, resp, sentChallenge, sentCred, problem)
			}
			drainAndClose(resp.Body)
			return nil, &ChallengesRejectedError{Rejections: rejected}
		}

		key := newCredentialKey(selected.challenge.ToEcho())
		var selection paymentlifecycle.State
		// cred is the Credential sent again, when the round only resends.
		var cred *mpp.Credential
		switch {
		case next.Status == paymentlifecycle.StatusDone:
			// The retry limit, or invalid-challenge, ended the request, but
			// the Credential it answers is a push payment the Transport sent:
			// the 402 is final only when it offers that same Challenge again
			// (and doesn't reject its payload); any other offer is answered
			// with the transaction hash to reconcile.
			if next.Reason == paymentlifecycle.ReasonInvalidChallenge || (key.String() == next.SentKey() && !invalidPayload) {
				return resp, nil
			}
			return nil, pushedPaymentUnknown(req, resp, sentChallenge, sentCred, problem)
		case next.ResendOnly:
			// When this round may not pay (see above), the Challenge the last
			// request answered, offered again, gets the same Credential.
			// Otherwise, as in mppx, every round gets a new Credential, even
			// for that same Challenge: a 402 such as verification-failed
			// rejected the Credential, so sending it again would only get the
			// same answer (a Stripe charge's resent Credential is answered as
			// already processed). An invalid-payload problem rejects the
			// Credential itself, so it is never sent again.
			resendKey := key.String()
			if invalidPayload {
				resendKey = ""
			}
			selection, err = t.advance(lifecycle, resp, paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: resendKey})
			if err != nil {
				return nil, err
			}
			if selection.Status != paymentlifecycle.StatusSelected {
				// Only resending the same Credential is safe here. A push
				// credential's payment (a hash credential's transfer or a zone
				// credential's withdrawal) is already on chain: when the
				// Transport sent it, it returns the transaction hash to
				// reconcile, as mppx does. A credential the caller set, or one
				// the client cannot parse, is the caller's to reconcile: the
				// 402 is returned.
				if pushedByTransport {
					return nil, pushedPaymentUnknown(req, resp, sentChallenge, sentCred, problem)
				}
				return resp, nil
			}
			cred = sentCred
		default:
			selection, err = t.advance(lifecycle, resp, paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: key.String()})
			if err != nil {
				return nil, err
			}
		}

		// Prepare the retry before paying for it. A credential created for a
		// request that cannot be sent again is spent without ever reaching
		// the server.
		retry, err := t.cloneRequest(baseRequest)
		if err != nil {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
			drainAndClose(resp.Body)
			// The inner RoundTripper already received, and closed, the
			// request body: closing it again here would double-close it.
			return nil, fmt.Errorf("mpp: cloning request for retry: %w", err)
		}

		created := cred == nil
		if created {
			cred, err = t.createCredentialFor(baseRequest.Context(), lifecycle, selection, selected, challengeOrigin(request.URL), authorize)
			if err != nil {
				if retry.Body != nil {
					_ = retry.Body.Close()
				}
				var outcome *PaymentOutcomeUnknownError
				if errors.As(err, &outcome) {
					_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
					if state := paymentStateFrom(req.Context()); state != nil {
						state.mu.Lock()
						state.unknown = outcome
						state.mu.Unlock()
					}
					// A stalled 402 body must not delay reconciliation after broadcast.
					_ = resp.Body.Close()
					return nil, err
				}
				// The OnChallenge hook declined with ErrPaymentDeclined
				// before any credential was created: nothing was paid, so
				// the 402 is the answer, returned with its body unread.
				if hookDeclined(err) {
					_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventDecline})
					return resp, nil
				}
				_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
				drainAndClose(resp.Body)
				return nil, err
			}
		}
		if created {
			// The method may already have broadcast a payment: close the 402
			// without reading the rest of its body, which a stalled server
			// could otherwise use to hold back the paid retry.
			_ = resp.Body.Close()
		} else {
			drainAndClose(resp.Body)
		}

		authorization, err := mpp.FormatCredential(cred)
		if err != nil {
			_, _ = lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventFailed})
			if retry.Body != nil {
				_ = retry.Body.Close()
			}
			return nil, err
		}
		send := paymentlifecycle.Event{Type: paymentlifecycle.EventSend, Resent: !created}
		if created {
			send.Key = key.String()
		}
		if _, err := lifecycle.Dispatch(send); err != nil {
			if retry.Body != nil {
				_ = retry.Body.Close()
			}
			return nil, err
		}
		sentHeader, sentAuthorization = selected.challenge.CredentialHeader(), authorization
		setPaymentCredential(retry.Header, sentHeader, sentAuthorization)
		request = retry
		sentMethod = selected.method
		sentChallenge, sentCred = selected.challenge, cred
	}
}

// advance feeds event to the lifecycle and returns the state it leads to. An
// event the lifecycle does not allow is a bug in the flow: resp is closed
// unread and the error returned, so nothing is paid on a state the flow
// misread.
func (t *Transport) advance(lifecycle *paymentlifecycle.Lifecycle, resp *http.Response, event paymentlifecycle.Event) (paymentlifecycle.State, error) {
	state, err := lifecycle.Dispatch(event)
	if err != nil {
		closeUnread(resp)
		return state, err
	}
	return state, nil
}

// PaymentOutcomeUnknownError is returned by Transport.RoundTrip, and so by
// Client.Do wrapped in a *url.Error, when the request carrying a payment
// credential failed without a response or the server reported an unknown
// settlement outcome. That includes a credential the caller
// set on the request itself (any header whose value uses the Payment scheme).
// It is also returned when a push credential the Transport sent (a Tempo hash
// or zone credential, whose payment is already on chain) is answered with a
// 402 offering a new Challenge: paying it would pay twice, so TransactionHash
// names the payment to reconcile instead, as mppx does.
// A push broadcast whose inclusion could not be confirmed also returns this
// error, with TransactionHash set and no Credential sent.
// The server may have settled the payment, so do not blindly retry: reconcile
// it using Challenge and Credential. It matches mppx's
// PaymentOutcomeUnknownError.
//
// When an http.Client with a Timeout times out, net/http replaces the
// RoundTrip error with its own timeout error, so a bare Transport inside such
// a client cannot preserve this type. client.Client restores it: its Do
// returns a *url.Error whose Err is a PaymentOutcomeUnknownError wrapping the
// timeout, and Timeout still reports true.
//
// A credential the Transport created, other than a push credential, is first
// sent again, unchanged and within the retry limit, when the server answers it
// with payment-outcome-unknown. This error is returned when the request still
// ends without a settled payment.
type PaymentOutcomeUnknownError struct {
	// Challenge is the challenge the credential paid for. For a credential
	// the caller set on the request, it holds the challenge fields the
	// credential echoes (the request in RequestB64), or is nil when the
	// credential cannot be parsed.
	Challenge *mpp.Challenge
	// Credential is the credential sent with the failed request, or nil
	// when a caller-set credential cannot be parsed.
	Credential *mpp.Credential
	// Err is the error the paid request failed with: for a 402 answering a
	// push credential, its problem details, or nil when it carries none. For
	// a credential sent again after payment-outcome-unknown, it joins that
	// problem with the later answer that ended the request, if any.
	Err error
	// TransactionHash is the hash of the transaction a push credential named
	// (a hash or zone credential, already broadcast before it was sent),
	// whichever way the outcome became unknown; empty otherwise.
	TransactionHash string
}

func (e *PaymentOutcomeUnknownError) Error() string {
	id := ""
	if e.Challenge != nil {
		id = e.Challenge.ID
	}
	msg := fmt.Sprintf("mpp: payment outcome is unknown after sending a credential for challenge %q; do not blindly retry", id)
	if e.Credential == nil && e.TransactionHash != "" {
		// net/http may keep only the text when Client.Timeout fires.
		msg = fmt.Sprintf("mpp: payment outcome is unknown after broadcasting transaction %q; do not blindly retry", e.TransactionHash)
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the error the paid request failed with.
func (e *PaymentOutcomeUnknownError) Unwrap() error { return e.Err }

// withLaterAnswer returns a copy of e that also reports resp, the answer to
// the credential sent again: its problem, or its status when it has none.
func (e *PaymentOutcomeUnknownError) withLaterAnswer(resp *http.Response, problem *mpp.PaymentError) *PaymentOutcomeUnknownError {
	later := *e
	if problem != nil {
		later.Err = errors.Join(e.Err, problem)
	} else {
		later.Err = errors.Join(e.Err, fmt.Errorf("mpp: the credential sent again was answered with HTTP status %d", resp.StatusCode))
	}
	return &later
}

// Timeout reports whether the paid request failed because it timed out.
func (e *PaymentOutcomeUnknownError) Timeout() bool {
	var timeout interface{ Timeout() bool }
	return errors.As(e.Err, &timeout) && timeout.Timeout()
}

// setPaymentCredential attaches a Payment credential to the field name, as
// mppx's setCredentialHeader does. It first drops the Payment members of
// Authorization and Payment-Authorization (field names in any case), so a
// retry never carries a stale credential in the field the new Challenge does
// not select; that field's other members, such as an application's Bearer
// token, are kept. The selected field is replaced by the new credential.
func setPaymentCredential(header http.Header, name, value string) {
	for key, values := range header {
		if !strings.EqualFold(key, mpp.HeaderAuthorization) && !strings.EqualFold(key, mpp.HeaderPaymentAuthorization) {
			continue
		}
		var kept []string
		changed := false
		for _, v := range values {
			rest, removed := withoutPaymentMembers(v)
			if !removed {
				kept = append(kept, v)
				continue
			}
			changed = true
			if rest != "" {
				kept = append(kept, rest)
			}
		}
		if !changed {
			continue
		}
		if len(kept) == 0 {
			delete(header, key)
		} else {
			header[key] = kept
		}
	}
	header.Set(name, value)
}

// withoutPaymentMembers removes the Payment members of a credential field
// value, split as servers split them (mpp.SplitAuthenticate, so a comma inside
// a quoted auth-param does not start a member) with the scheme compared case
// insensitively. Other members are kept unchanged. removed reports whether the
// value held any.
func withoutPaymentMembers(value string) (rest string, removed bool) {
	members := mpp.SplitAuthenticate(value)
	kept := make([]string, 0, len(members))
	for _, member := range members {
		if isPaymentMember(member) {
			removed = true
			continue
		}
		kept = append(kept, member)
	}
	if !removed {
		return value, false
	}
	return strings.Join(kept, ", "), true
}

// isPaymentMember reports whether member uses the Payment scheme.
func isPaymentMember(member string) bool {
	n := len(mpp.SchemePayment)
	return len(member) >= n && strings.EqualFold(member[:n], mpp.SchemePayment) &&
		(len(member) == n || member[n] == ' ' || member[n] == '\t')
}

// callerCredential reports whether header carries a Payment credential the
// caller set, and parses it when it can. Authorization and
// Payment-Authorization, the fields servers read credentials from, come first,
// and every value of both is checked: of those that parse, a push credential
// is preferred, since its payment is already on chain. unreadable reports a
// Payment credential in either field that does not parse: it may name a
// payment already made. Only when neither field holds a Payment credential is
// another field used (a challenge may name a custom credential field), and a
// Payment-shaped value there that does not parse is not unreadable, so
// unrelated metadata such as "X-Status: Payment pending" cannot block payment,
// unless it is a credential refused only for its realm or header.
// unreadable also reports a credential read without its realm: a server that
// requires realm refuses it before any replay check, so its 402 cannot show
// whether an earlier server already settled it, and paying the new Challenge
// could pay twice.
func callerCredential(header http.Header) (sent, unreadable bool, challenge *mpp.Challenge, cred *mpp.Credential) {
	supported, other := paymentCredentialValues(header)
	if len(supported) > 0 {
		for _, value := range supported {
			parsed, realmless, err := parseCallerCredential(value)
			if err != nil {
				unreadable = true
				continue
			}
			unreadable = unreadable || realmless
			if cred == nil || (!isPushCredential(cred) && isPushCredential(parsed)) {
				cred = parsed
			}
		}
		return true, unreadable, challengeFromEcho(cred), cred
	}
	if len(other) == 0 {
		return false, false, nil, nil
	}
	// Every value is read, since header map order is random: one that
	// parses is the caller's Credential, whichever field holds it.
	for _, value := range other {
		cred, realmless, err := parseCallerCredential(value)
		if err == nil {
			return true, realmless, challengeFromEcho(cred), cred
		}
		// A value that passed every check but realm or header is a
		// credential, not metadata, even when its compatibility read fails.
		// So is one refused only for its digest.
		unreadable = unreadable || errors.Is(err, errCallerCredentialUnreadable) || isInvalidDigest(err)
	}
	return true, unreadable, nil, nil
}

// errCallerCredentialUnreadable marks a caller's credential that the strict
// parse refused only for its realm or header and that the compatibility read
// could not recover.
var errCallerCredentialUnreadable = errors.New("mpp: caller credential unreadable")

// parseCallerCredential parses a Payment credential the caller set. realmless
// reports a credential whose challenge echo has no realm, read as empty.
func parseCallerCredential(value string) (cred *mpp.Credential, realmless bool, err error) {
	// The caller's own credential is read as leniently as before
	// ParseCredential became strict: any run of spaces and tabs may separate
	// the scheme from the token. Servers still require one space or more.
	if scheme, token, ok := strings.Cut(strings.TrimSpace(value), " "); ok {
		value = scheme + " " + strings.TrimLeft(token, " \t")
	} else if scheme, token, ok := strings.Cut(strings.TrimSpace(value), "\t"); ok {
		value = scheme + " " + strings.TrimLeft(token, " \t")
	}
	cred, err = mpp.ParseCredential(value)
	if err == nil {
		return cred, false, nil
	}
	// The caller's own credential may predate a stricter parse: its echo
	// may omit realm (servers now require it) or name a header a received
	// challenge may not select. It still names the payment the caller made
	// (a push credential's is already on chain), so read it with a missing
	// realm as empty and, when the header is the problem, without that header.
	// Only those two failures fall back: both are found after the size and
	// encoding checks, so a credential that fails those stays unreadable.
	if !errors.Is(err, mpp.ErrUnsupportedCredentialHeader) && !isMissingRealm(err) {
		return nil, false, err
	}
	legacy, realmless, legacyErr := parseLegacyCallerCredential(value, false)
	if legacyErr != nil && (errors.Is(err, mpp.ErrUnsupportedCredentialHeader) || errors.Is(legacyErr, mpp.ErrUnsupportedCredentialHeader)) {
		legacy, realmless, legacyErr = parseLegacyCallerCredential(value, true)
	}
	if legacyErr != nil {
		// The rewrite can push an in-limit value over the size limit: the
		// value is still a credential, so it is reported as unreadable.
		// Any other failure is a check the strict parse had not reached,
		// so the value is malformed and that failure is returned.
		if isOverSizeLimit(legacyErr) {
			return nil, false, fmt.Errorf("%w: %w", errCallerCredentialUnreadable, err)
		}
		return nil, false, legacyErr
	}
	return legacy, realmless, nil
}

// isOverSizeLimit reports whether err is ParseCredential's refusal of a
// value over the size limit.
func isOverSizeLimit(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), "Authorization header exceeds maximum size")
}

// isInvalidDigest reports whether err is ParseCredential's refusal of a
// challenge echo whose digest is not a sha-256= value. That check runs after
// every other check, so the value is a well-formed credential that names a
// payment the caller may already have made.
func isInvalidDigest(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), "invalid digest format")
}

// isMissingRealm reports whether err is ParseCredential's refusal of a
// challenge echo without realm.
func isMissingRealm(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), "credential challenge missing required field: realm")
}

// challengeFromEcho returns the Challenge cred echoes, or nil for a nil cred.
func challengeFromEcho(cred *mpp.Credential) *mpp.Challenge {
	if cred == nil {
		return nil
	}
	echo := cred.Challenge
	return &mpp.Challenge{
		ID:         echo.ID,
		Method:     echo.Method,
		Intent:     echo.Intent,
		Realm:      echo.Realm,
		RequestB64: echo.Request,
		Digest:     echo.Digest,
		Expires:    echo.Expires,
		Opaque:     echo.Opaque,
		Header:     echo.Header,
	}
}

// parseLegacyCallerCredential parses a Payment credential after reading a
// missing or null realm in its challenge echo as empty and, when dropHeader is
// set, removing the echo's header member.
func parseLegacyCallerCredential(value string, dropHeader bool) (cred *mpp.Credential, realmless bool, err error) {
	_, token, _ := strings.Cut(value, " ")
	data, err := mpp.B64Decode(strings.TrimSpace(token))
	if err != nil {
		return nil, false, err
	}
	challenge, ok := data["challenge"].(map[string]any)
	if !ok {
		return nil, false, errors.New("mpp: credential challenge must be an object")
	}
	if realm, ok := challenge["realm"]; !ok || realm == nil {
		challenge["realm"] = ""
		realmless = true
	}
	if dropHeader {
		delete(challenge, "header")
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, false, err
	}
	cred, err = mpp.ParseCredential(mpp.SchemePayment + " " + base64.RawURLEncoding.EncodeToString(encoded))
	if err != nil {
		return nil, false, err
	}
	return cred, realmless, nil
}

// paymentCredentialValues returns every header element that uses the Payment
// auth scheme: supported holds those in Authorization and
// Payment-Authorization (field names in any case), other those in every other
// field, since a challenge may name a custom credential field. Values are
// split as servers split them (mpp.SplitAuthenticate), so a comma inside a
// quoted auth-param of another scheme does not start a Payment element.
func paymentCredentialValues(header http.Header) (supported, other []string) {
	for name, values := range header {
		isSupported := strings.EqualFold(name, mpp.HeaderAuthorization) || strings.EqualFold(name, mpp.HeaderPaymentAuthorization)
		for _, value := range values {
			for _, part := range mpp.SplitAuthenticate(value) {
				part = strings.TrimSpace(part)
				scheme, token, _ := strings.Cut(part, " ")
				token = strings.TrimSpace(token)
				// SplitAuthenticate keeps auth-params that follow a token
				// ("Payment <token>, realm=x") in the same part. The caller's
				// credential is the token before the first comma, read as
				// "Payment <token>" in every field, as before strict parsing.
				token, _, _ = strings.Cut(token, ",")
				token = strings.TrimSpace(token)
				// A credential is the scheme and one token; this keeps
				// prose such as "payment received" in other fields out.
				if !strings.EqualFold(scheme, mpp.SchemePayment) || token == "" || strings.ContainsAny(token, " \t") {
					continue
				}
				credential := scheme + " " + token
				if isSupported {
					supported = append(supported, credential)
				} else {
					other = append(other, credential)
				}
			}
		}
	}
	return supported, other
}

// closeRequestBody closes req.Body, as http.RoundTripper requires even when
// RoundTrip returns an error.
func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// createCredential runs the OnChallenge hook, when set, and otherwise creates
// the credential with the selected method.
//
// origin is the origin of the server that issued the challenge, or "" when
// unknown. A method that fails with paymentctx.ErrSettlementPending is asked
// again for the same challenge, up to the payment-retry limit.
//
// authorize is the spending approval deferred to the method for a resumed
// payment, or one that may add a fee, or nil. It masks any approval ctx inherited, and runs before an
// OnChallenge hook's own Credential is sent, since that Credential did not
// come from the method that would resume the payment.
func (t *Transport) createCredential(ctx context.Context, selected challengeCandidate, origin string, authorize func(context.Context, *big.Int) error) (*mpp.Credential, error) {
	// A selection of its own: one 402 answered by one new Credential.
	lifecycle := paymentlifecycle.New(paymentlifecycle.Options{MaxRounds: max(t.maxRetries, 1)})
	if _, err := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventChallenge}); err != nil {
		return nil, err
	}
	selection, err := lifecycle.Dispatch(paymentlifecycle.Event{Type: paymentlifecycle.EventSelect, Key: newCredentialKey(selected.challenge.ToEcho()).String()})
	if err != nil {
		return nil, err
	}
	return t.createCredentialFor(ctx, lifecycle, selection, selected, origin, authorize)
}

// createCredentialFor is createCredential for the Challenge the lifecycle's
// selected state selected: the method's CreateCredential runs only through the
// lifecycle's create transition (see paymentlifecycle.Lifecycle.CreateCredential).
func (t *Transport) createCredentialFor(ctx context.Context, lifecycle *paymentlifecycle.Lifecycle, selection paymentlifecycle.State, selected challengeCandidate, origin string, authorize func(context.Context, *big.Int) error) (*mpp.Credential, error) {
	// create runs the method at most once: a method may broadcast a payment on
	// every call, so a hook that calls createCredential and then returns
	// (nil, nil), or calls it twice, must not pay twice.
	var (
		mu                sync.Mutex
		created, finished bool
		createdErr        error
		createdVal        *mpp.Credential
		// createdCopy is what the method's Credential paid, kept apart from
		// createdVal so a hook that changes that Credential can't change it.
		createdCopy mpp.Credential
	)
	create := func(ctx context.Context) (*mpp.Credential, error) {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return nil, errors.New("mpp: challenge hook already returned")
		}
		if created {
			return createdVal, createdErr
		}
		created = true
		// The method learns which server issued the challenge, and a payment
		// still settling is resumed for the same challenge rather than paid
		// again under a new one.
		ctx = paymentctx.WithOrigin(ctx, origin)
		ctx = paymentctx.WithAuthorize(ctx, authorize)
		createdVal, createdErr = lifecycle.CreateCredential(selection, func(create paymentlifecycle.Create) (*mpp.Credential, error) {
			return paymentctx.RetryPending(ctx, max(t.maxRetries, 1), func() (*mpp.Credential, error) {
				return create(ctx, selected.method, selected.challenge)
			})
		})
		if createdErr != nil {
			createdVal = nil
			createdErr = fmt.Errorf("mpp: creating credential for method %q: %w", selected.challenge.Method, createdErr)
		} else if createdVal != nil {
			createdCopy = copyCredential(createdVal)
		}
		return createdVal, createdErr
	}
	if t.onChallenge == nil {
		return create(ctx)
	}
	cred, err := t.onChallenge(ctx, selected.challenge, create)
	if cred == nil && err == nil {
		return create(ctx)
	}
	// Join a create already in progress and seal the callback before
	// inspecting the result. A retained callback must not start a payment.
	mu.Lock()
	finished = true
	mu.Unlock()
	// Once a broadcast may have succeeded, the hook cannot substitute
	// another payment or turn that outcome into a clean decline.
	var unknown *PaymentOutcomeUnknownError
	if errors.As(createdErr, &unknown) {
		return nil, createdErr
	}
	if err != nil {
		// Pass a payment-method failure the hook forwarded through unchanged;
		// only errors the hook made itself are reported as a decline.
		if created && createdErr != nil && errors.Is(err, createdErr) {
			return nil, err
		}
		// A hook that declines after the method failed is not a clean
		// decline either: the method may have paid before failing.
		if created && createdErr != nil {
			return nil, fmt.Errorf("mpp: onChallenge after creating credential failed: %w", errors.Join(err, createdErr))
		}
		// A hook that failed after createCredential made a credential did not
		// decline: the method may already have paid.
		if created && createdErr == nil {
			return nil, fmt.Errorf("mpp: onChallenge after creating credential: %w", err)
		}
		return nil, &declinedError{err: err}
	}
	// The method's Credential, or a copy that pays the same Challenge with the
	// same payload, needs no approval here: the method ran the approval itself
	// or resumed a payment already approved. Any other Credential the hook
	// returns, built on its own or in place of the method's, is approved
	// before it is sent.
	if authorize != nil && (!created || createdErr != nil || !samePayment(cred, &createdCopy)) {
		// It pays no fee the method would add, so only the amount is
		// approved.
		if err := authorize(paymentctx.WithAuthorize(ctx, nil), nil); err != nil {
			return nil, err
		}
	}
	return cred, nil
}

// copyCredential deep-copies the parts of a Credential that say what it pays:
// the echoed Challenge and the payload.
func copyCredential(cred *mpp.Credential) mpp.Credential {
	out := *cred
	out.Challenge.Opaque = maps.Clone(cred.Challenge.Opaque)
	out.Payload, _ = cloneJSONValue(cred.Payload).(map[string]any)
	return out
}

// samePayment reports whether cred answers the same Challenge with the same
// payload as want. The payer Source may differ.
//
// Payloads are compared as JSON, as the server reads them: a Credential the
// hook parsed back from its header holds json.Number where the method's held
// an int64, and still pays the same.
func samePayment(cred, want *mpp.Credential) bool {
	return reflect.DeepEqual(cred.Challenge, want.Challenge) && sameJSON(cred.Payload, want.Payload)
}

// sameJSON reports whether a and b encode to the same JSON value.
func sameJSON(a, b map[string]any) bool {
	av, aok := jsonValue(a)
	bv, bok := jsonValue(b)
	return aok && bok && reflect.DeepEqual(av, bv)
}

// jsonValue decodes the JSON encoding of v, keeping numbers as json.Number.
func jsonValue(v map[string]any) (any, bool) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var out any
	if err := decoder.Decode(&out); err != nil {
		return nil, false
	}
	return out, true
}

// declinedError is an error an OnChallengeFunc returned to decline a
// payment. It matches both ErrPaymentDeclined and the hook's error.
type declinedError struct {
	err error
}

func (e *declinedError) Error() string { return "mpp: onChallenge: " + e.err.Error() }

func (e *declinedError) Unwrap() []error { return []error{ErrPaymentDeclined, e.err} }

// hookDeclined reports whether err is an OnChallengeFunc's decline, made
// before any credential was created, whose own error matches
// ErrPaymentDeclined.
func hookDeclined(err error) bool {
	var declined *declinedError
	return errors.As(err, &declined) && errors.Is(declined.err, ErrPaymentDeclined)
}

// orderCandidates runs the OrderChallenges hook on the ranked candidates and
// returns its order. Entries without a Challenge or a Method for its method
// and intent are dropped.
func (t *Transport) orderCandidates(ctx context.Context, ranked []challengeCandidate) ([]challengeCandidate, error) {
	exported := make([]ChallengeCandidate, len(ranked))
	for i, candidate := range ranked {
		exported[i] = ChallengeCandidate{Challenge: candidate.challenge, Method: candidate.method, Quality: candidate.quality}
	}
	ordered, err := t.orderChallenges(ctx, exported)
	if err != nil {
		return nil, fmt.Errorf("mpp: orderChallenges: %w", err)
	}
	result := make([]challengeCandidate, 0, len(ordered))
	for _, candidate := range ordered {
		if candidate.Challenge == nil || candidate.Method == nil ||
			candidate.Method.Name() != candidate.Challenge.Method || candidate.Method.Intent() != candidate.Challenge.Intent {
			continue
		}
		result = append(result, challengeCandidate{challenge: candidate.Challenge, method: candidate.Method, quality: candidate.Quality})
	}
	return result, nil
}

// responseProblem returns the decoded problem of a 402 response body, or nil
// when it is not problem details. It restores the body it reads, so the
// response can still be returned to the caller. The problem type decides
// whether the Transport may pay again (not after invalid-challenge) or may
// only send the same credential again (after payment-expired).
func responseProblem(resp *http.Response) *mpp.PaymentError {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/problem+json" || resp.Body == nil {
		return nil
	}
	prefix, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body = &peekedBody{Reader: io.MultiReader(bytes.NewReader(prefix), resp.Body), Closer: resp.Body}
	if readErr != nil {
		return nil
	}
	var problem struct {
		mpp.PaymentError
		// Code shadows PaymentError.Code, so a "code" member that is not a
		// string (an extension other producers may give another meaning)
		// does not fail the decode of the other members.
		Code json.RawMessage `json:"code"`
	}
	if err := json.NewDecoder(bytes.NewReader(prefix)).Decode(&problem); err != nil {
		// Optional peer fields must not hide the terminal payment outcome.
		var kind struct {
			Type mpp.ErrorType `json:"type"`
		}
		if err := json.Unmarshal(prefix, &kind); err != nil {
			return nil
		}
		return &mpp.PaymentError{Type: kind.Type}
	}
	if len(problem.Code) > 0 && problem.Code[0] == '"' {
		_ = json.Unmarshal(problem.Code, &problem.PaymentError.Code)
	}
	return &problem.PaymentError
}

// peekedBody replays a response body prefix that was read for inspection.
type peekedBody struct {
	io.Reader
	io.Closer
}

// challengeCandidates ranks payable offers by preference, then offer order.
// Only report a reason when no candidate survived selection. An ordering hook
// that later removes a valid offer must not turn that into an expiry error.
func (t *Transport) challengeCandidates(challenges []mpp.Challenge, preferences []paymentPreference, now time.Time) (candidates []challengeCandidate, excluded error) {
	ranked, reason, _ := t.rankChallenges(challenges, preferences, now, nil, "")
	return ranked, reason
}

func (t *Transport) rankChallenges(challenges []mpp.Challenge, preferences []paymentPreference, now time.Time, reconcile Method, paid string) (candidates []challengeCandidate, excluded error, reoffered bool) {
	candidates = make([]challengeCandidate, 0, len(challenges))
	for i := range challenges {
		ch := &challenges[i]
		methods := t.methods[methodKey{name: ch.Method, intent: ch.Intent}]
		if len(methods) == 0 {
			continue
		}
		preference, ok := bestPaymentPreference(ch, preferences)
		if !ok || preference.Quality == 0 {
			continue
		}
		if ch.Expires != "" {
			if err := mpp.CheckExpires(ch.Expires, now); err != nil {
				if excluded == nil && errors.Is(err, mpp.ErrorTypePaymentExpired) {
					excluded = err
				}
				continue
			}
		}
		// Rank the exact paid offer in place, even when it is too late
		// to start another payment. Only the existing Credential can be
		// resent. Remember other offers for reconciliation without
		// exposing matcher-rejected offers to the ordering hook.
		if reconcile != nil && ch.Method == reconcile.Name() && ch.Intent == reconcile.Intent() && !ch.LegacyUnicodeEscape() {
			reoffered = true
			if newCredentialKey(ch.ToEcho()).String() == paid {
				candidates = append(candidates, challengeCandidate{challenge: ch, method: reconcile, quality: preference.Quality})
				continue
			}
		}
		for _, method := range methods {
			if matcher, ok := method.(ChallengeMatcher); ok && !matcher.CanHandleChallenge(ch) {
				continue
			}
			if ch.LegacyUnicodeEscape() {
				excluded = mpp.ErrLegacyUnicodeEscapedChallenge
				continue
			}
			candidates = append(candidates, challengeCandidate{
				challenge: ch,
				method:    method,
				quality:   preference.Quality,
			})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].quality > candidates[j].quality
	})
	if len(candidates) > 0 {
		return candidates, nil, reoffered
	}
	return candidates, excluded, reoffered
}

type challengeCandidate struct {
	challenge *mpp.Challenge
	method    Method
	quality   float64
}

func (t *Transport) prepareRequest(req *http.Request) (*http.Request, []paymentPreference) {
	if header, ok := headerValue(req.Header, mpp.HeaderAcceptPayment); ok {
		if preferences, err := parseAcceptPayment(header); err == nil {
			return req, preferences
		}
		return req, t.paymentPreferences
	}
	if t.acceptPayment == "" {
		return req, t.paymentPreferences
	}
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	clone.Header.Set(mpp.HeaderAcceptPayment, t.acceptPayment)
	return clone, t.paymentPreferences
}

func headerValue(header http.Header, name string) (string, bool) {
	for key, values := range header {
		if strings.EqualFold(key, name) {
			return strings.Join(values, ", "), true
		}
	}
	return "", false
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}

// cloneRequest creates a copy of the request suitable for retry.
// It uses req.GetBody if available to replay the request body.
func (t *Transport) cloneRequest(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return clone, nil
	}
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("getting request body for retry: %w", err)
		}
		clone.Body = body
		return clone, nil
	}
	return nil, errBodyNotReplayable
}

var errBodyNotReplayable = errors.New("request body was consumed and GetBody is not set; cannot retry")

// errChallengeDigestMismatch refuses a Challenge whose digest is not the
// SHA-256 digest of the request body the Transport would pay for.
var errChallengeDigestMismatch = errors.New("mpp: challenge digest does not match the request body")

// requestDigest checks offers' body digests against a request's body, which
// it reads and hashes at most once.
type requestDigest struct {
	done  bool
	value string
	err   error
}

// check refuses challenge when it binds a body digest that is not the digest
// of req's body, read through GetBody so req is unchanged. A request whose
// body cannot be read again is not checked: cloneRequest refuses to retry it
// before any Credential is created.
func (d *requestDigest) check(req *http.Request, challenge *mpp.Challenge) error {
	if challenge.Digest == "" || !replayable(req) {
		return nil
	}
	if !d.done {
		d.value, d.err = bodyDigest(req)
		d.done = true
	}
	if d.err != nil {
		return d.err
	}
	if bodydigest.Normalize(challenge.Digest) != d.value {
		return errChallengeDigestMismatch
	}
	return nil
}

// bodyDigest returns the SHA-256 digest of req's body, without colons, read
// through GetBody. The read stops when req's context ends: the body is
// closed, so a stalled reader does not hold RoundTrip past its deadline. The
// body is closed exactly once, whether the context or the finished read
// closes it.
func bodyDigest(req *http.Request) (string, error) {
	hash := sha256.New()
	if req.Body != nil && req.Body != http.NoBody {
		body, err := req.GetBody()
		if err != nil {
			return "", fmt.Errorf("mpp: reading request body to check challenge digest: %w", err)
		}
		closeBody := sync.OnceFunc(func() { _ = body.Close() })
		stop := context.AfterFunc(req.Context(), closeBody)
		_, err = io.Copy(hash, body)
		stop()
		closeBody()
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return "", fmt.Errorf("mpp: reading request body to check challenge digest: %w", ctxErr)
		}
		if err != nil {
			return "", fmt.Errorf("mpp: reading request body to check challenge digest: %w", err)
		}
	}
	return "sha-256=" + base64.StdEncoding.EncodeToString(hash.Sum(nil)), nil
}

// replayable reports whether cloneRequest can copy req's body for a retry.
func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// parseChallenges extracts Payment challenges from WWW-Authenticate headers.
// Returns successfully parsed challenges and any parse errors. A challenge
// that fails to parse, including one that selects an unsupported credential
// header (mpp.ErrUnsupportedCredentialHeader), gets no credential.
func (t *Transport) parseChallenges(header http.Header) ([]mpp.Challenge, []error) {
	var challenges []mpp.Challenge
	var errs []error
	for _, h := range header.Values(mpp.HeaderWWWAuthenticate) {
		for _, part := range mpp.SplitAuthenticate(h) {
			part = strings.TrimSpace(part)
			// The scheme ends at a space or tab, as mpp.ParseChallenge accepts.
			scheme, _, ok := strings.Cut(strings.ReplaceAll(part, "\t", " "), " ")
			if !ok || !strings.EqualFold(scheme, mpp.SchemePayment) {
				continue
			}
			ch, err := mpp.ParseChallenge(part)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			challenges = append(challenges, *ch)
		}
	}
	return challenges, errs
}

// enclosingTransportContextKey marks the context of a request a Transport
// sends through its inner RoundTripper with what identifies that request
// (enclosingMark). The contexts hooks and methods receive do not carry it,
// so a request they send is not nested.
type enclosingTransportContextKey struct{}

// enclosingMark identifies the request a Transport sent through its inner
// RoundTripper: its target, and the Accept-Payment value it carried, if any.
type enclosingMark struct {
	target           string
	acceptPayment    string
	hasAcceptPayment bool
}

func newEnclosingMark(req *http.Request) enclosingMark {
	value, ok := headerValue(req.Header, mpp.HeaderAcceptPayment)
	return enclosingMark{target: enclosingTarget(req), acceptPayment: value, hasAcceptPayment: ok}
}

// enclosingTarget is the method, origin and path of a request a Transport
// sent through its inner RoundTripper. A wrapper may add a query or headers
// to that request on its way down, so only these are compared.
func enclosingTarget(req *http.Request) string {
	if req.URL == nil {
		return ""
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	return method + " " + requestOrigin(req.URL) + req.URL.EscapedPath()
}

// enclosedBy reports whether req is a request an enclosing Transport sent,
// possibly rewritten on its way down: its context carries the mark of an
// enclosing Transport, and it either is for the marked target or has the
// Accept-Payment value that Transport sent, which a copy of its request keeps.
// A request for another target without that value, which code below that
// Transport builds from the same context, such as a handler called in process
// that pays an upstream API, is a separate request and is not refused, even
// with an Accept-Payment preference of its own.
func enclosedBy(req *http.Request) bool {
	mark, ok := req.Context().Value(enclosingTransportContextKey{}).(enclosingMark)
	if !ok {
		return false
	}
	if mark.target == enclosingTarget(req) {
		return true
	}
	value, ok := headerValue(req.Header, mpp.HeaderAcceptPayment)
	return ok && mark.hasAcceptPayment && value == mark.acceptPayment
}

// withoutEnclosingMark returns req without the mark of an enclosing
// Transport, so the contexts this Transport gives its hooks and methods, and
// the response's request, do not carry it: a request they send is their own,
// not a nested one.
func withoutEnclosingMark(req *http.Request) *http.Request {
	if req.Context().Value(enclosingTransportContextKey{}) == nil {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), enclosingTransportContextKey{}, nil))
}

// maxUnwrapDepth bounds the walk of an Unwrap chain, so a RoundTripper that
// unwraps to itself cannot hang construction.
const maxUnwrapDepth = 64

// reachesPaymentTransport reports whether rt is a payment Transport, or wraps
// one through RoundTrippers that implement Unwrap() http.RoundTripper. A
// wrapper that does not implement it is opaque: a Transport behind it is
// refused when a request reaches it (enclosedBy).
func reachesPaymentTransport(rt http.RoundTripper) bool {
	for range maxUnwrapDepth {
		switch v := rt.(type) {
		case nil:
			return false
		case *Transport:
			return true
		case interface{ Unwrap() http.RoundTripper }:
			rt = v.Unwrap()
		default:
			return false
		}
	}
	return false
}

// errNestedTransport is returned by a Transport whose inner RoundTripper is,
// or reaches, another payment Transport. The inner Transport would pay a 402
// with its own methods, spending options and hooks before the outer one saw
// it, so neither pays.
var errNestedTransport = errors.New("mpp: a payment Transport cannot send through another payment Transport")

type finalPaymentsContextKey struct{}

// finalPayments is shared, through the request context, by nested
// Transports that enclosedBy does not refuse: it records the 402 responses
// that answer a Credential an inner Transport sent, which an outer Transport
// returns without paying.
type finalPayments struct {
	mu        sync.Mutex
	responses map[*http.Response]struct{}
}

// withFinalPayments returns req with a finalPayments in its context, reusing
// one an outer Transport already added.
func withFinalPayments(req *http.Request) (*http.Request, *finalPayments) {
	if final, ok := req.Context().Value(finalPaymentsContextKey{}).(*finalPayments); ok {
		return req, final
	}
	final := &finalPayments{}
	return req.WithContext(context.WithValue(req.Context(), finalPaymentsContextKey{}, final)), final
}

func (f *finalPayments) mark(resp *http.Response) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.responses == nil {
		f.responses = make(map[*http.Response]struct{})
	}
	f.responses[resp] = struct{}{}
}

func (f *finalPayments) marked(resp *http.Response) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.responses[resp]
	return ok
}

func withPaymentOrigin(ctx context.Context, origin string) context.Context {
	return withPaymentState(ctx, &paymentState{origin: origin})
}

func withPaymentState(ctx context.Context, state *paymentState) context.Context {
	return context.WithValue(ctx, paymentStateContextKey{}, state)
}

func paymentStateFrom(ctx context.Context) *paymentState {
	state, _ := ctx.Value(paymentStateContextKey{}).(*paymentState)
	return state
}

func paymentOrigin(ctx context.Context) string {
	if state := paymentStateFrom(ctx); state != nil {
		return state.origin
	}
	return ""
}

// requestOrigin returns the origin of requestURL with its scheme and host
// lowercased and a default port (443 for https, 80 for http) dropped, so
// https://h and https://h:443 compare equal.
func requestOrigin(requestURL *url.URL) string {
	return tempoproof.Origin(requestURL)
}

// challengeOrigin returns the origin of the server that answered requestURL
// with a challenge, or "" when the URL names no host.
func challengeOrigin(requestURL *url.URL) string {
	if requestURL == nil || requestURL.Scheme == "" || requestURL.Host == "" {
		return ""
	}
	return requestOrigin(requestURL)
}

func sameOriginURL(requestURL *url.URL, origin string) bool {
	return requestOrigin(requestURL) == origin
}

func (t *Transport) validatePaymentOrigin(req *http.Request, candidate challengeCandidate) error {
	challenge := candidate.challenge
	origin := paymentOrigin(req.Context())
	if origin == "" && t.payRedirects {
		// NewHTTPClient's CheckRedirect keeps redirects on the origin of the
		// request the caller sent, the first in the redirect chain.
		first := req
		for first.Response != nil {
			if first.Response.Request == nil {
				// A broken chain hides the request the caller sent: fail
				// closed rather than trust this redirected request's origin.
				return fmt.Errorf("mpp: refusing payment after redirect to %q; the redirect chain does not lead back to the original request", requestOrigin(req.URL))
			}
			first = first.Response.Request
		}
		origin = requestOrigin(first.URL)
	}
	if origin == "" {
		// Standalone Transport: no trusted origin was pinned into the context
		// (that only happens when the Transport is driven through Client.Do).
		// We cannot compare against the caller's intended origin, so fall back
		// to the request URL — but first refuse if this request was produced by
		// a redirect. net/http sets Request.Response only on redirect
		// follow-ups, so its presence means the caller never chose this origin
		// and we must not auto-pay it.
		if req.Response != nil {
			return fmt.Errorf("mpp: refusing payment after redirect to %q; drive the Transport through client.Client for redirect-safe payments", requestOrigin(req.URL))
		}
		origin = requestOrigin(req.URL)
	}
	if !sameOriginURL(req.URL, origin) {
		return fmt.Errorf("mpp: refusing payment for redirected origin %q", requestOrigin(req.URL))
	}
	// The method decides whether the server at this origin may receive its
	// credential, such as a Tempo proof that authenticates the payer at the
	// challenge realm.
	if validator, ok := candidate.method.(OriginValidator); ok {
		return validator.ValidateOrigin(req.URL, challenge)
	}
	// Methods that do not validate origins keep the built-in rule for
	// zero-amount tempo/charge proofs: the server must own the realm.
	if tempoproof.IsProofChallenge(challenge) && !tempoproof.OriginOwnsRealm(req.URL, challenge.Realm) {
		return tempoproof.RealmError(challenge.Realm, requestOrigin(req.URL), "")
	}
	return nil
}

// ChallengesRejectedError is returned when the client pays no Challenge a
// configured Method could pay, before creating any Credential: the origin
// checks refused each one, or the spending options (WithMaxPayment,
// WithAuthorize) refused the one selected. Its message names each refused
// Challenge and why, as
// pympp's NoMethodFoundError does. It unwraps to each refusal, so errors.Is
// and errors.As still find ErrPaymentLimitExceeded and
// *PaymentLimitExceededError.
type ChallengesRejectedError struct {
	// Rejections pairs each refused Challenge with its refusal, in the order
	// the Challenges were considered.
	Rejections []ChallengeRejection
}

// ChallengeRejection is one Challenge the client refused and why.
type ChallengeRejection struct {
	Challenge *mpp.Challenge
	Err       error
}

func (e *ChallengesRejectedError) Error() string {
	reasons := make([]string, len(e.Rejections))
	for i, r := range e.Rejections {
		reasons[i] = sanitizeServerText(r.Challenge.Method+"."+r.Challenge.Intent) + ": " + rejectionReason(r.Err)
	}
	return "mpp: no offered challenge could be paid. Rejected: " + strings.Join(reasons, "; ")
}

// Unwrap returns each refusal.
func (e *ChallengesRejectedError) Unwrap() []error {
	errs := make([]error, len(e.Rejections))
	for i, r := range e.Rejections {
		errs[i] = r.Err
	}
	return errs
}

// maxRejectionReason caps one refusal's text in a ChallengesRejectedError.
const maxRejectionReason = 300

// rejectionReason says why a Challenge was refused, without the "mpp: "
// prefix. A spending limit names the currency and network it refused.
func rejectionReason(err error) string {
	var limit *PaymentLimitExceededError
	reason := err.Error()
	if errors.As(err, &limit) && limit.detail != "" {
		reason = limit.detail
	}
	reason = strings.TrimSuffix(strings.TrimPrefix(reason, "mpp: "), ".")
	return sanitizeText(reason, maxRejectionReason)
}

// configuredMethods returns the methods the Transport was built with, in
// configuration order.
func (t *Transport) configuredMethods() []Method {
	return t.methodList
}

// pushedPaymentUnknown closes resp, a 402 offering a new Challenge to the
// push credential the Transport sent, and returns the
// *PaymentOutcomeUnknownError naming its transaction, recorded on req's
// payment state. The body is closed without draining it, so a server that
// stalls it can't hold back the error.
func pushedPaymentUnknown(req *http.Request, resp *http.Response, challenge *mpp.Challenge, credential *mpp.Credential, problem *mpp.PaymentError) error {
	closeUnread(resp)
	unknown := &PaymentOutcomeUnknownError{
		Challenge:       challenge,
		Credential:      credential,
		TransactionHash: pushedTransactionHash(credential),
	}
	if problem != nil {
		unknown.Err = problem
	}
	return recordPaymentUnknown(req, unknown)
}

// recordPaymentUnknown records unknown on req's payment state, so Client.Do
// can restore it when net/http replaces the error, and returns it.
func recordPaymentUnknown(req *http.Request, unknown *PaymentOutcomeUnknownError) error {
	if state := paymentStateFrom(req.Context()); state != nil {
		state.mu.Lock()
		state.unknown = unknown
		state.mu.Unlock()
	}
	return unknown
}

// closeUnread closes resp without reading the rest of its body, which a
// stalled server could otherwise use to hold back what follows.
func closeUnread(resp *http.Response) {
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
}

// offersChallenge reports whether a 402's headers offer the Challenge key
// identifies.
func (t *Transport) offersChallenge(header http.Header, key string) bool {
	challenges, _ := t.parseChallenges(header)
	for i := range challenges {
		if newCredentialKey(challenges[i].ToEcho()).String() == key {
			return true
		}
	}
	return false
}

// pushedTransactionHash returns the hash of the transaction a push credential
// names, or "" when credential is nil or not a push credential.
func pushedTransactionHash(credential *mpp.Credential) string {
	if credential == nil || !isPushCredential(credential) {
		return ""
	}
	hash, _ := credential.Payload["hash"].(string)
	return hash
}

// isPushCredential reports whether a credential names a payment the client
// already made on chain: a Tempo hash or zone credential.
func isPushCredential(credential *mpp.Credential) bool {
	switch credential.Payload["type"] {
	case "hash", "zone":
		return true
	}
	return false
}

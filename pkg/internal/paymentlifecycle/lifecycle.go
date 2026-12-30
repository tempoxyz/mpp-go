// Package paymentlifecycle is the payment lifecycle of one client request: an
// HTTP request through the Transport, or an MCP tool call. It is a port of
// mppx's client PaymentLifecycle and keeps the same money rules: the client
// pays at most once per round, pays nothing more once a payment's outcome is
// unknown, after payment-expired only sends the same Credential again, and
// sends at most MaxRounds Credentials. After payment-outcome-unknown, which
// offers no Challenge, it also only sends the same Credential again, and
// remembers the unknown outcome so a flow that stops without a settled
// payment reports the Credential it sent.
//
// Transition is pure (time arrives in events) and returns the next state or an
// error. Lifecycle.CreateCredential is the one place in this module that
// calls a Method's CreateCredential, once the create transition allows it, so
// the lifecycle alone decides whether a flow may create and sign a new
// Credential, send the same one again, or stop.
//
// The transitions, as in mppx (the reason is that of the done state):
//
//	| From             | Event     | Guard                                            | To                       |
//	| ---------------- | --------- | ------------------------------------------------ | ------------------------ |
//	| waiting          | challenge | rounds >= MaxRounds                              | done (exhausted)         |
//	| waiting          | challenge | a Credential was sent; invalid-challenge         | done (invalid-challenge) |
//	| waiting          | challenge | a Credential was sent; Broadcast                 | done (broadcast)         |
//	| waiting          | challenge | the caller's Credential; outcome unknown         | done (outcome-unknown)   |
//	| waiting          | challenge | the client sent it; payment-expired              | challenged, resend-only  |
//	| waiting          | challenge | the client sent it; outcome unknown              | challenged, resend-only  |
//	| waiting          | challenge | otherwise                                        | challenged               |
//	| waiting          | answer    | Receipt                                          | done (receipt)           |
//	| waiting          | answer    | otherwise                                        | done (answered)          |
//	| waiting          | failed    |                                                  | done (failed)            |
//	| challenged       | select    | resend-only; not the Challenge sent last         | done (resend-only)       |
//	| challenged       | select    | not resend-only; Expires passed or malformed     | error                    |
//	| challenged       | select    | otherwise                                        | selected                 |
//	| selected         | create    | not resend-only                                  | paying                   |
//	| selected         | send      | Resent; the Credential sent last, this Challenge | waiting, rounds + 1      |
//	| selected, paying | send      | not Resent; not resend-only                      | waiting, rounds + 1      |
//	| selected, paying | decline   |                                                  | done (declined)          |
//
// payment-outcome-unknown answering a Credential sets Unknown for the rest of
// the request, on the last round too. Every other event is a *TransitionError.
// done is terminal.
//
// Differences from mppx, which this SDK's flows need to keep their behavior:
//
//   - Event.ResendOnly lets a flow that knows a Credential's payment may
//     already have settled (a push payment, a paid HEAD request, which has no
//     problem to read, or a Credential the caller attached to an MCP call that
//     payment-expired answered) allow only that Credential to go again. It
//     leads to the transition payment-expired causes for a Credential the
//     client sent.
//   - A Credential the caller attached may carry a key (Options.AttachedKey),
//     so a resend-only request can send it again for the Challenge it pays: a
//     Send with Resent needs the selected key to equal the key of the
//     Credential sent last, whoever sent it.
//   - Event.Attached lets the MCP client, under per-call limits, send the
//     caller's Credential again for its Challenge without making it its own:
//     Sent keeps Attached, so an unknown outcome is still the caller's to
//     reconcile.
//   - Flows skip an expired offer before they select (it is not a candidate,
//     rather than failing the request), so they leave Event.Expires empty;
//     Transition still enforces it for a flow that sets it.
package paymentlifecycle

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Status is where a lifecycle is.
type Status string

// The statuses of a lifecycle.
const (
	StatusWaiting    Status = "waiting"
	StatusChallenged Status = "challenged"
	StatusSelected   Status = "selected"
	StatusPaying     Status = "paying"
	StatusDone       Status = "done"
)

// Reason says why a lifecycle is done, by the row of the table that ended it.
type Reason string

// The reasons a lifecycle is done.
const (
	ReasonAnswered         Reason = "answered"
	ReasonDeclined         Reason = "declined"
	ReasonExhausted        Reason = "exhausted"
	ReasonInvalidChallenge Reason = "invalid-challenge"
	ReasonOutcomeUnknown   Reason = "outcome-unknown"
	ReasonResendOnly       Reason = "resend-only"
	ReasonBroadcast        Reason = "broadcast"
	ReasonReceipt          Reason = "receipt"
	ReasonFailed           Reason = "failed"
)

// Sent is the Credential sent last: attached by the caller to the first
// request, or sent by the client.
type Sent struct {
	// Attached reports that the caller set the Credential on the request.
	Attached bool
	// Key identifies the Challenge the Credential pays, when the flow can
	// send it again for that Challenge; empty otherwise.
	Key string
}

// State is a lifecycle state. A State is a value: Transition never changes
// the one it is given, and a Sent it holds is never modified.
type State struct {
	Status Status
	// MaxRounds is the most Credentials the client sends for the request, and
	// Rounds how many it sent (not the caller's).
	MaxRounds int
	Rounds    int
	// ResendOnly is set once payment-expired or payment-outcome-unknown,
	// which don't say whether it settled, answers a Credential the client
	// sent: only that Credential may go again.
	ResendOnly bool
	// Unknown is set once payment-outcome-unknown answers a Credential: its
	// payment may still settle, so a flow that stops without a settled payment
	// reports the Credential it sent.
	Unknown bool
	// Sent is the Credential sent last, or nil before any.
	Sent *Sent
	// Key is the flow's key for the Challenge selected (or being paid).
	Key string
	// Reason says why the lifecycle is done.
	Reason Reason

	// revision counts transitions, so a State identifies the transition that
	// produced it even when two have the same fields.
	revision int
}

// Attached reports whether the Credential sent last is the caller's.
func (s State) Attached() bool { return s.Sent != nil && s.Sent.Attached }

// SentKey returns the key of the Challenge the Credential sent last pays.
func (s State) SentKey() string {
	if s.Sent == nil {
		return ""
	}
	return s.Sent.Key
}

// EventType is the kind of an Event.
type EventType string

// The events a flow feeds the lifecycle.
const (
	// EventChallenge: a 402 asks for payment.
	EventChallenge EventType = "challenge"
	// EventAnswer: the server answered without a 402, or with one carrying a
	// Receipt for a charge.
	EventAnswer EventType = "answer"
	// EventFailed: the request carrying a Credential failed without a
	// response, or the round failed before sending one, so a helper kept from
	// it creates nothing.
	EventFailed EventType = "failed"
	// EventSelect: the flow selected a Challenge, by Key.
	EventSelect EventType = "select"
	// EventCreate: the client starts creating its own Credential for the
	// selected Challenge.
	EventCreate EventType = "create"
	// EventSend: a new Credential goes out for the Challenge Key names, or,
	// Resent, the last one again.
	EventSend EventType = "send"
	// EventDecline: onChallenge declined to pay the selected Challenge.
	EventDecline EventType = "decline"
)

// Event is an event a flow feeds the lifecycle. Each type reads only the
// fields documented for it.
type Event struct {
	Type EventType

	// Problem is the problem type of a 402 (EventChallenge).
	Problem mpp.ErrorType
	// Broadcast reports that the 402 answers a push payment (EventChallenge).
	Broadcast bool
	// ResendOnly reports that the 402 doesn't say whether the Credential sent
	// last settled, so only that Credential may go again (EventChallenge).
	ResendOnly bool

	// Receipt reports that a 402 carries a Receipt (EventAnswer).
	Receipt bool

	// Key is the flow's key for the Challenge (EventSelect and EventSend). It
	// is empty for a Credential that pays no Challenge the client can send it
	// again for.
	Key string
	// Expires and Now: the selected Challenge's expires, checked at Now
	// (EventSelect).
	Expires string
	Now     time.Time

	// Resent reports that the Credential sent last goes again (EventSend).
	Resent bool
	// Attached reports that the Credential sent is the caller's (EventSend
	// without Resent, which keeps what Sent says).
	Attached bool
}

// TransitionError is returned for an event the lifecycle doesn't define in
// the current state.
type TransitionError struct {
	State Status
	Event EventType
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("Payment lifecycle: %q is not allowed in state %q.", e.Event, e.State)
}

// Transition returns the state event leads to from state. It returns a
// *TransitionError for an event state doesn't allow, and the error
// mpp.CheckExpires returns for an expired or malformed Challenge expiry.
func Transition(state State, event Event) (State, error) {
	to := func(status Status, change func(*State)) State {
		next := state
		next.Status, next.Key, next.Reason = status, "", ""
		next.revision++
		if change != nil {
			change(&next)
		}
		return next
	}
	done := func(reason Reason, change func(*State)) State {
		return to(StatusDone, func(next *State) {
			next.Reason = reason
			if change != nil {
				change(next)
			}
		})
	}
	fail := func() (State, error) {
		return State{}, &TransitionError{State: state.Status, Event: event.Type}
	}
	sent := state.Sent
	switch event.Type {
	case EventChallenge:
		if state.Status != StatusWaiting {
			return fail()
		}
		unknown := sent != nil && event.Problem == mpp.ErrorTypePaymentOutcomeUnknown
		remember := func(next *State) { next.Unknown = next.Unknown || unknown }
		switch {
		case state.Rounds >= state.MaxRounds:
			return done(ReasonExhausted, remember), nil
		case sent != nil && event.Problem == mpp.ErrorTypeInvalidChallenge:
			return done(ReasonInvalidChallenge, nil), nil
		case sent != nil && event.Broadcast:
			return done(ReasonBroadcast, nil), nil
		// The client doesn't send the caller's Credential again, and its payment may still settle.
		case sent != nil && sent.Attached && unknown:
			return done(ReasonOutcomeUnknown, remember), nil
		case sent != nil && (event.ResendOnly ||
			(!sent.Attached && (unknown || event.Problem == mpp.ErrorTypePaymentExpired))):
			return to(StatusChallenged, func(next *State) {
				next.ResendOnly = true
				remember(next)
			}), nil
		}
		return to(StatusChallenged, nil), nil
	case EventAnswer:
		if state.Status != StatusWaiting {
			return fail()
		}
		if event.Receipt {
			return done(ReasonReceipt, nil), nil
		}
		return done(ReasonAnswered, nil), nil
	case EventFailed:
		if state.Status != StatusWaiting && state.Status != StatusSelected && state.Status != StatusPaying {
			return fail()
		}
		return done(ReasonFailed, nil), nil
	case EventSelect:
		if state.Status != StatusChallenged {
			return fail()
		}
		if state.ResendOnly {
			if event.Key != "" && sent != nil && event.Key == sent.Key {
				return to(StatusSelected, func(next *State) { next.Key = event.Key }), nil
			}
			return done(ReasonResendOnly, nil), nil
		}
		// A Credential sent again (above) goes as it is: whether its
		// Challenge has since expired is the server's to answer, since it may
		// already have settled.
		if event.Expires != "" {
			if err := mpp.CheckExpires(event.Expires, event.Now); err != nil {
				return State{}, err
			}
		}
		return to(StatusSelected, func(next *State) { next.Key = event.Key }), nil
	case EventCreate:
		if state.Status != StatusSelected || state.ResendOnly {
			return fail()
		}
		return to(StatusPaying, func(next *State) { next.Key = state.Key }), nil
	case EventSend:
		if state.Status != StatusSelected && state.Status != StatusPaying {
			return fail()
		}
		if !event.Resent {
			if state.ResendOnly {
				return fail()
			}
			return to(StatusWaiting, func(next *State) {
				next.Rounds++
				next.Sent = &Sent{Attached: event.Attached, Key: event.Key}
			}), nil
		}
		// Only the Credential sent last goes again, as it is, and only for
		// the Challenge it pays.
		bound := sent != nil && state.Key != "" && state.Key == sent.Key
		if state.Status != StatusSelected || !bound {
			return fail()
		}
		return to(StatusWaiting, func(next *State) { next.Rounds++ }), nil
	case EventDecline:
		if state.Status != StatusSelected && state.Status != StatusPaying {
			return fail()
		}
		return done(ReasonDeclined, nil), nil
	}
	return fail()
}

// Options start a Lifecycle.
type Options struct {
	// Attached reports that the caller set a Credential on the first request.
	Attached bool
	// AttachedKey is the key of the Challenge the caller's Credential pays,
	// when the flow can read it.
	AttachedKey string
	// MaxRounds is the most Credentials the client sends for the request.
	MaxRounds int
}

// Lifecycle is the payment lifecycle of one request: the current State, and
// Dispatch to apply an Event to it. It is safe for concurrent use, since an
// onChallenge hook may keep a helper past its round.
type Lifecycle struct {
	mu    sync.Mutex
	state State
}

// New starts the lifecycle of one request, in waiting.
func New(options Options) *Lifecycle {
	state := State{Status: StatusWaiting, MaxRounds: options.MaxRounds}
	if options.Attached {
		state.Sent = &Sent{Attached: true, Key: options.AttachedKey}
	}
	return &Lifecycle{state: state}
}

// State returns the current state.
func (l *Lifecycle) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// Dispatch applies event to the lifecycle and returns the new state. A failed
// transition leaves the state as it was.
func (l *Lifecycle) Dispatch(event Event) (State, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next, err := Transition(l.state, event)
	if err != nil {
		return l.state, err
	}
	l.state = next
	return next, nil
}

// Method is what a payment method offers the lifecycle: the call
// CreateCredential makes. client.Method satisfies it.
type Method interface {
	CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error)
}

// Create calls a method's CreateCredential for the selected Challenge.
type Create func(ctx context.Context, method Method, challenge *mpp.Challenge) (*mpp.Credential, error)

// CreateCredential creates the client's own Credential for the Challenge the
// selected state (as the select transition returned it) selected, by the
// create transition: none once the lifecycle has left that state, so a helper
// kept from an earlier round creates nothing. run gets the one function in
// this SDK that calls a method's CreateCredential, to wrap in spending
// checks, and may call it again to resume a payment still settling for the
// same Challenge.
func (l *Lifecycle) CreateCredential(selected State, run func(create Create) (*mpp.Credential, error)) (*mpp.Credential, error) {
	l.mu.Lock()
	if l.state != selected {
		err := &TransitionError{State: l.state.Status, Event: EventCreate}
		l.mu.Unlock()
		return nil, err
	}
	next, err := Transition(l.state, Event{Type: EventCreate})
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	l.state = next
	l.mu.Unlock()
	return run(func(ctx context.Context, method Method, challenge *mpp.Challenge) (*mpp.Credential, error) {
		return method.CreateCredential(ctx, challenge)
	})
}

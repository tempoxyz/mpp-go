package paymentlifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

const (
	invalidChallenge = mpp.ErrorTypeInvalidChallenge
	paymentExpired   = mpp.ErrorTypePaymentExpired
	outcomeUnknown   = mpp.ErrorTypePaymentOutcomeUnknown
)

var (
	now  = time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	past = "2025-01-15T11:55:00Z"
)

// base is a state with a limit of three rounds and nothing else set.
func base(status Status, change func(*State)) State {
	state := State{Status: status, MaxRounds: 3}
	if change != nil {
		change(&state)
	}
	return state
}

// sentA is a Credential the client sent for Challenge "a".
func sentA() *Sent { return &Sent{Key: "a"} }

// states are fixtures, named by what they set up.
var states = map[string]State{
	"waiting":          base(StatusWaiting, nil),
	"waitingAttached":  base(StatusWaiting, func(s *State) { s.Sent = &Sent{Attached: true} }),
	"waitingSent":      base(StatusWaiting, func(s *State) { s.Rounds, s.Sent = 1, sentA() }),
	"waitingLastRound": base(StatusWaiting, func(s *State) { s.Rounds, s.Sent = 3, sentA() }),
	"challenged":       base(StatusChallenged, nil),
	"challengedResendOnly": base(StatusChallenged, func(s *State) {
		s.ResendOnly, s.Rounds, s.Sent = true, 1, sentA()
	}),
	"selected":     base(StatusSelected, func(s *State) { s.Key = "a" }),
	"selectedSent": base(StatusSelected, func(s *State) { s.Key, s.Rounds, s.Sent = "a", 1, sentA() }),
	"selectedResendOnly": base(StatusSelected, func(s *State) {
		s.Key, s.ResendOnly, s.Rounds, s.Sent = "a", true, 1, sentA()
	}),
	"paying": base(StatusPaying, func(s *State) { s.Key = "a" }),
	"done":   base(StatusDone, func(s *State) { s.Reason = ReasonDeclined }),
}

// events holds one event of each type.
var events = map[EventType]Event{
	EventChallenge: {Type: EventChallenge},
	EventAnswer:    {Type: EventAnswer},
	EventFailed:    {Type: EventFailed},
	EventSelect:    {Type: EventSelect, Key: "a", Now: now},
	EventCreate:    {Type: EventCreate},
	EventSend:      {Type: EventSend, Key: "a"},
	EventDecline:   {Type: EventDecline},
}

// rules has one case per row of the table in the package documentation
// (those of mppx's PaymentLifecycle), plus the rows of the ResendOnly event.
// want holds the fields the row sets; MaxRounds is always three.
var rules = []struct {
	name  string
	from  string
	event Event
	want  State
}{
	{
		name: "a 402 after the last round is final", from: "waitingLastRound", event: events[EventChallenge],
		want: State{Status: StatusDone, Reason: ReasonExhausted, Rounds: 3, Sent: sentA()},
	},
	{
		name: "invalid-challenge answering a Credential is final: it may have settled", from: "waitingSent",
		event: Event{Type: EventChallenge, Problem: invalidChallenge},
		want:  State{Status: StatusDone, Reason: ReasonInvalidChallenge, Rounds: 1, Sent: sentA()},
	},
	{
		name: "a 402 answering a push payment leaves its outcome unknown", from: "waitingSent",
		event: Event{Type: EventChallenge, Broadcast: true},
		want:  State{Status: StatusDone, Reason: ReasonBroadcast, Rounds: 1, Sent: sentA()},
	},
	{
		name: "payment-expired answering a Credential the client sent allows only resending it", from: "waitingSent",
		event: Event{Type: EventChallenge, Problem: paymentExpired},
		want:  State{Status: StatusChallenged, ResendOnly: true, Rounds: 1, Sent: sentA()},
	},
	{
		name: "payment-outcome-unknown answering the caller's Credential is final: it may still settle", from: "waitingAttached",
		event: Event{Type: EventChallenge, Problem: outcomeUnknown},
		want:  State{Status: StatusDone, Reason: ReasonOutcomeUnknown, Unknown: true, Sent: &Sent{Attached: true}},
	},
	{
		name: "payment-outcome-unknown answering a Credential the client sent allows only resending it", from: "waitingSent",
		event: Event{Type: EventChallenge, Problem: outcomeUnknown},
		want:  State{Status: StatusChallenged, ResendOnly: true, Unknown: true, Rounds: 1, Sent: sentA()},
	},
	{
		name: "payment-outcome-unknown after the last round is final and remembered", from: "waitingLastRound",
		event: Event{Type: EventChallenge, Problem: outcomeUnknown},
		want:  State{Status: StatusDone, Reason: ReasonExhausted, Unknown: true, Rounds: 3, Sent: sentA()},
	},
	{
		name: "a first 402 starts a round, whatever problem it carries", from: "waiting",
		event: Event{Type: EventChallenge, Broadcast: true, Problem: invalidChallenge},
		want:  State{Status: StatusChallenged},
	},
	{
		name: "payment-expired answering the caller's Credential lets the client pay", from: "waitingAttached",
		event: Event{Type: EventChallenge, Problem: paymentExpired},
		want:  State{Status: StatusChallenged, Sent: &Sent{Attached: true}},
	},
	{
		name: "a flow that knows a Credential may have settled allows only resending it", from: "waitingSent",
		event: Event{Type: EventChallenge, ResendOnly: true},
		want:  State{Status: StatusChallenged, ResendOnly: true, Rounds: 1, Sent: sentA()},
	},
	{
		name: "a Receipt on a 402 leaves the outcome unknown", from: "waitingSent",
		event: Event{Type: EventAnswer, Receipt: true},
		want:  State{Status: StatusDone, Reason: ReasonReceipt, Rounds: 1, Sent: sentA()},
	},
	{
		name: "an answer without a 402 ends the request", from: "waitingSent", event: events[EventAnswer],
		want: State{Status: StatusDone, Reason: ReasonAnswered, Rounds: 1, Sent: sentA()},
	},
	{
		name: "a paid request that fails without a response leaves the outcome unknown", from: "waitingSent", event: events[EventFailed],
		want: State{Status: StatusDone, Reason: ReasonFailed, Rounds: 1, Sent: sentA()},
	},
	{
		name: "a round that fails before sending ends the request", from: "selected", event: events[EventFailed],
		want: State{Status: StatusDone, Reason: ReasonFailed},
	},
	{
		name: "a round that fails while creating its Credential ends the request", from: "paying", event: events[EventFailed],
		want: State{Status: StatusDone, Reason: ReasonFailed},
	},
	{
		name: "after payment-expired, another Challenge ends the request", from: "challengedResendOnly",
		event: Event{Type: EventSelect, Key: "b", Now: now},
		want:  State{Status: StatusDone, Reason: ReasonResendOnly, ResendOnly: true, Rounds: 1, Sent: sentA()},
	},
	{
		name: "selects a Challenge", from: "challenged",
		event: Event{Type: EventSelect, Expires: "2025-01-15T12:05:00Z", Key: "a", Now: now},
		want:  State{Status: StatusSelected, Key: "a"},
	},
	{
		name: "creates the client's own Credential", from: "selected", event: events[EventCreate],
		want: State{Status: StatusPaying, Key: "a"},
	},
	{
		name: "sends the Credential the client sent last again, keeping its Challenge", from: "selectedSent",
		event: Event{Type: EventSend, Resent: true},
		want:  State{Status: StatusWaiting, Rounds: 2, Sent: sentA()},
	},
	{
		name: "sends a new Credential, the client's own or one a hook supplied", from: "paying",
		event: Event{Type: EventSend, Key: "b"},
		want:  State{Status: StatusWaiting, Rounds: 1, Sent: &Sent{Key: "b"}},
	},
	{
		name: "declines to pay", from: "selected", event: events[EventDecline],
		want: State{Status: StatusDone, Reason: ReasonDeclined},
	},
	{
		name: "declines to pay after the client created its own Credential", from: "paying", event: events[EventDecline],
		want: State{Status: StatusDone, Reason: ReasonDeclined},
	},
}

func TestTransitionRules(t *testing.T) {
	for _, tc := range rules {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Transition(states[tc.from], tc.event)
			require.NoError(t, err)
			want := tc.want
			want.MaxRounds = 3
			got.revision = 0
			assert.Equal(t, want, got)
		})
	}
}

// allows lists the event types each status allows under some guard; every
// other pair is undefined.
var allows = map[Status][]EventType{
	StatusWaiting:    {EventChallenge, EventAnswer, EventFailed},
	StatusChallenged: {EventSelect},
	StatusSelected:   {EventCreate, EventSend, EventDecline, EventFailed},
	StatusPaying:     {EventSend, EventDecline, EventFailed},
	StatusDone:       nil,
}

// byStatus is one fixture per status.
var byStatus = map[Status]State{
	StatusWaiting:    states["waitingSent"],
	StatusChallenged: states["challenged"],
	StatusSelected:   states["selected"],
	StatusPaying:     states["paying"],
	StatusDone:       states["done"],
}

// The caller's Credential, sent by the client, stays the caller's, so its
// unknown outcome is final.
func TestSendKeepsTheCallersCredentialAttached(t *testing.T) {
	sent, err := Transition(states["selected"], Event{Type: EventSend, Key: "a", Attached: true})
	require.NoError(t, err)
	assert.Equal(t, &Sent{Attached: true, Key: "a"}, sent.Sent)
	assert.Equal(t, 1, sent.Rounds)
	done, err := Transition(sent, Event{Type: EventChallenge, Problem: outcomeUnknown})
	require.NoError(t, err)
	assert.Equal(t, ReasonOutcomeUnknown, done.Reason)
	assert.True(t, done.Unknown)
}

func TestRulesCoverEveryAllowedPair(t *testing.T) {
	for status, types := range allows {
		for _, eventType := range types {
			covered := false
			for _, tc := range rules {
				covered = covered || (states[tc.from].Status == status && tc.event.Type == eventType)
			}
			assert.True(t, covered, "%s + %s", status, eventType)
		}
	}
}

// guarded lists events a state allows only under a guard, sent where the
// guard fails.
func TestTransitionGuards(t *testing.T) {
	with := func(state State, change func(*State)) State {
		change(&state)
		return state
	}
	resent := Event{Type: EventSend, Resent: true}
	for _, tc := range []struct {
		name  string
		from  State
		event Event
	}{
		{"create after payment-expired", states["selectedResendOnly"], events[EventCreate]},
		{"a second create for the same Challenge", states["paying"], events[EventCreate]},
		{"a new Credential after payment-expired", states["selectedResendOnly"], events[EventSend]},
		{"resending before the client sent a Credential", states["selected"], resent},
		{"resending a caller-attached Credential without a key", with(states["selected"], func(s *State) { s.Sent = &Sent{Attached: true} }), resent},
		{"resending for another Challenge than the one it pays", with(states["selectedSent"], func(s *State) { s.Key = "b" }), resent},
		{"resending for a Challenge without a key", with(states["selectedSent"], func(s *State) { s.Key, s.Sent = "", &Sent{} }), resent},
		{"resending after creating a new Credential", with(states["selectedSent"], func(s *State) { s.Status = StatusPaying }), resent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Transition(tc.from, tc.event)
			var transition *TransitionError
			assert.ErrorAs(t, err, &transition)
		})
	}

	t.Run("a Credential the caller attached goes again for the Challenge it pays", func(t *testing.T) {
		state := with(states["selected"], func(s *State) { s.Sent = &Sent{Attached: true, Key: "a"} })
		got, err := Transition(state, resent)
		require.NoError(t, err)
		assert.Equal(t, StatusWaiting, got.Status)
		assert.Equal(t, &Sent{Attached: true, Key: "a"}, got.Sent)
	})
}

func TestTransitionUndefinedPairs(t *testing.T) {
	for status, state := range byStatus {
		for _, event := range events {
			if allowed(allows[status], event.Type) {
				continue
			}
			t.Run(string(event.Type)+" in "+string(status), func(t *testing.T) {
				_, err := Transition(state, event)
				require.EqualError(t, err, "Payment lifecycle: \""+string(event.Type)+"\" is not allowed in state \""+string(status)+"\".")
			})
		}
	}
}

func allowed(types []EventType, want EventType) bool {
	for _, got := range types {
		if got == want {
			return true
		}
	}
	return false
}

func TestTransitionDoesNotChangeItsInput(t *testing.T) {
	for name, state := range states {
		for _, event := range events {
			before := state
			var beforeSent Sent
			if state.Sent != nil {
				beforeSent = *state.Sent
			}
			_, _ = Transition(state, event)
			assert.Equal(t, before, state, "%s + %s", name, event.Type)
			if state.Sent != nil {
				assert.Equal(t, beforeSent, *state.Sent, "%s + %s", name, event.Type)
			}
		}
	}
}

func TestSelectChecksExpires(t *testing.T) {
	selectWith := func(expires string) (State, error) {
		return Transition(states["challenged"], Event{Type: EventSelect, Expires: expires, Key: "a", Now: now})
	}

	t.Run("an expired Challenge is not paid", func(t *testing.T) {
		_, err := selectWith(past)
		require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
	})
	t.Run("a Challenge expiring now has expired", func(t *testing.T) {
		_, err := selectWith(now.Format("2006-01-02T15:04:05.000Z"))
		require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
	})
	t.Run("a Challenge whose expires can not be read is not paid", func(t *testing.T) {
		_, err := selectWith("soon")
		require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
		require.ErrorContains(t, err, "malformed expires timestamp")
	})
	t.Run("a Challenge that has not expired is selected", func(t *testing.T) {
		got, err := selectWith("2025-01-15T12:05:00Z")
		require.NoError(t, err)
		assert.Equal(t, StatusSelected, got.Status)
	})
	t.Run("a Credential sent again after payment-expired skips the check", func(t *testing.T) {
		got, err := Transition(states["challengedResendOnly"], Event{Type: EventSelect, Expires: past, Key: "a", Now: now})
		require.NoError(t, err)
		assert.Equal(t, StatusSelected, got.Status)
		assert.Equal(t, "a", got.Key)
	})
}

// A failed transition leaves the lifecycle where it was.
func TestLifecycleKeepsItsStateAfterAFailedTransition(t *testing.T) {
	lifecycle := New(Options{MaxRounds: 3})
	before := lifecycle.State()
	_, err := lifecycle.Dispatch(Event{Type: EventCreate})
	require.Error(t, err)
	assert.Equal(t, before, lifecycle.State())
}

// Requests that paid twice, or could have, before the rule that stops them.
func TestDoublePayRegressions(t *testing.T) {
	dispatch := func(t *testing.T, lifecycle *Lifecycle, event Event) State {
		t.Helper()
		state, err := lifecycle.Dispatch(event)
		require.NoError(t, err)
		return state
	}
	rejected := func(t *testing.T, lifecycle *Lifecycle, event Event) {
		t.Helper()
		_, err := lifecycle.Dispatch(event)
		var transition *TransitionError
		require.ErrorAs(t, err, &transition)
	}
	paid := func(t *testing.T) *Lifecycle {
		lifecycle := New(Options{MaxRounds: 3})
		dispatch(t, lifecycle, Event{Type: EventChallenge})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		dispatch(t, lifecycle, Event{Type: EventCreate})
		dispatch(t, lifecycle, Event{Type: EventSend, Key: "a"})
		return lifecycle
	}

	t.Run("after payment-expired only the same Credential goes again, for the rest of the request", func(t *testing.T) {
		lifecycle := paid(t)
		dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: paymentExpired})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		rejected(t, lifecycle, Event{Type: EventCreate})
		rejected(t, lifecycle, Event{Type: EventSend, Key: "a"})
		dispatch(t, lifecycle, Event{Type: EventSend, Resent: true})
		// A later answer without the problem doesn't say the Credential failed either.
		dispatch(t, lifecycle, Event{Type: EventChallenge})
		got := dispatch(t, lifecycle, Event{Type: EventSelect, Key: "b", Now: now})
		assert.Equal(t, StatusDone, got.Status)
		assert.Equal(t, ReasonResendOnly, got.Reason)
	})

	t.Run("after payment-outcome-unknown only the same Credential goes again, and the outcome stays unknown", func(t *testing.T) {
		lifecycle := paid(t)
		dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: outcomeUnknown})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		rejected(t, lifecycle, Event{Type: EventCreate})
		dispatch(t, lifecycle, Event{Type: EventSend, Resent: true})
		// A later payment-expired, or a fresh Challenge, doesn't settle it.
		dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: paymentExpired})
		got := dispatch(t, lifecycle, Event{Type: EventSelect, Key: "b", Now: now})
		assert.Equal(t, StatusDone, got.Status)
		assert.Equal(t, ReasonResendOnly, got.Reason)
		assert.True(t, got.Unknown)
	})

	t.Run("a Credential sent again keeps the Challenge it pays", func(t *testing.T) {
		lifecycle := paid(t)
		dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: paymentExpired})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		assert.Equal(t, sentA(), dispatch(t, lifecycle, Event{Type: EventSend, Resent: true}).Sent)
		dispatch(t, lifecycle, Event{Type: EventChallenge})
		assert.Equal(t, StatusSelected, dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now}).Status)
	})

	t.Run("invalid-challenge answering a caller-attached Credential is final", func(t *testing.T) {
		lifecycle := New(Options{Attached: true, MaxRounds: 3})
		got := dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: invalidChallenge})
		assert.Equal(t, StatusDone, got.Status)
		assert.Equal(t, ReasonInvalidChallenge, got.Reason)
	})

	t.Run("payment-expired answering a caller-attached Credential lets the client pay", func(t *testing.T) {
		lifecycle := New(Options{Attached: true, MaxRounds: 3})
		dispatch(t, lifecycle, Event{Type: EventChallenge, Problem: paymentExpired})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		assert.Equal(t, StatusPaying, dispatch(t, lifecycle, Event{Type: EventCreate}).Status)
	})

	t.Run("a push payment a 402 answers is not paid again, even with payment-expired", func(t *testing.T) {
		got := dispatch(t, paid(t), Event{Type: EventChallenge, Broadcast: true, Problem: paymentExpired})
		assert.Equal(t, StatusDone, got.Status)
		assert.Equal(t, ReasonBroadcast, got.Reason)
	})

	t.Run("a caller-attached Credential a flow keeps goes again only for its Challenge", func(t *testing.T) {
		lifecycle := New(Options{Attached: true, AttachedKey: "a", MaxRounds: 3})
		dispatch(t, lifecycle, Event{Type: EventChallenge, ResendOnly: true})
		dispatch(t, lifecycle, Event{Type: EventSelect, Key: "a", Now: now})
		rejected(t, lifecycle, Event{Type: EventCreate})
		got := dispatch(t, lifecycle, Event{Type: EventSend, Resent: true})
		assert.True(t, got.Sent.Attached)
		assert.Equal(t, 1, got.Rounds)

		other := New(Options{Attached: true, AttachedKey: "a", MaxRounds: 3})
		dispatch(t, other, Event{Type: EventChallenge, ResendOnly: true})
		assert.Equal(t, ReasonResendOnly, dispatch(t, other, Event{Type: EventSelect, Key: "b", Now: now}).Reason)
	})

	t.Run("stops after MaxRounds Credentials, a limit that is not positive included", func(t *testing.T) {
		for _, maxRounds := range []int{0, -1} {
			got := dispatch(t, New(Options{MaxRounds: maxRounds}), Event{Type: EventChallenge})
			assert.Equal(t, StatusDone, got.Status)
			assert.Equal(t, ReasonExhausted, got.Reason)
		}
	})
}

type recordingMethod struct {
	calls      []*mpp.Challenge
	credential *mpp.Credential
}

func (m *recordingMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls = append(m.calls, challenge)
	return m.credential, nil
}

func TestCreateCredential(t *testing.T) {
	challenge := &mpp.Challenge{ID: "a", Method: "test", Intent: "charge", Realm: "example.com"}
	selected := func(t *testing.T) (*Lifecycle, State) {
		t.Helper()
		lifecycle := New(Options{MaxRounds: 3})
		_, err := lifecycle.Dispatch(Event{Type: EventChallenge})
		require.NoError(t, err)
		state, err := lifecycle.Dispatch(Event{Type: EventSelect, Key: "a", Now: now})
		require.NoError(t, err)
		return lifecycle, state
	}
	run := func(method Method) func(create Create) (*mpp.Credential, error) {
		return func(create Create) (*mpp.Credential, error) {
			return create(context.Background(), method, challenge)
		}
	}

	t.Run("calls the method once the lifecycle allows it", func(t *testing.T) {
		method := &recordingMethod{credential: &mpp.Credential{}}
		lifecycle, state := selected(t)
		credential, err := lifecycle.CreateCredential(state, run(method))
		require.NoError(t, err)
		assert.Same(t, method.credential, credential)
		assert.Equal(t, []*mpp.Challenge{challenge}, method.calls)
		assert.Equal(t, StatusPaying, lifecycle.State().Status)
	})

	t.Run("creates nothing a second time for the same Challenge", func(t *testing.T) {
		method := &recordingMethod{credential: &mpp.Credential{}}
		lifecycle, state := selected(t)
		_, err := lifecycle.CreateCredential(state, run(method))
		require.NoError(t, err)
		ran := false
		_, err = lifecycle.CreateCredential(state, func(Create) (*mpp.Credential, error) {
			ran = true
			return nil, nil
		})
		var transition *TransitionError
		require.ErrorAs(t, err, &transition)
		assert.False(t, ran)
		assert.Len(t, method.calls, 1)
	})

	t.Run("creates nothing from a helper kept from an earlier round", func(t *testing.T) {
		method := &recordingMethod{credential: &mpp.Credential{}}
		lifecycle, stale := selected(t)
		_, err := lifecycle.Dispatch(Event{Type: EventSend, Key: "a"})
		require.NoError(t, err)
		_, err = lifecycle.Dispatch(Event{Type: EventChallenge})
		require.NoError(t, err)
		next, err := lifecycle.Dispatch(Event{Type: EventSelect, Key: "b", Now: now})
		require.NoError(t, err)

		_, err = lifecycle.CreateCredential(stale, run(method))
		var transition *TransitionError
		require.ErrorAs(t, err, &transition)
		assert.Empty(t, method.calls)

		_, err = lifecycle.CreateCredential(next, run(method))
		require.NoError(t, err)
		assert.Len(t, method.calls, 1)
	})

	t.Run("creates nothing after payment-expired", func(t *testing.T) {
		method := &recordingMethod{credential: &mpp.Credential{}}
		lifecycle, _ := selected(t)
		for _, event := range []Event{
			{Type: EventSend, Key: "a"},
			{Type: EventChallenge, Problem: paymentExpired},
		} {
			_, err := lifecycle.Dispatch(event)
			require.NoError(t, err)
		}
		state, err := lifecycle.Dispatch(Event{Type: EventSelect, Key: "a", Now: now})
		require.NoError(t, err)
		_, err = lifecycle.CreateCredential(state, run(method))
		var transition *TransitionError
		require.ErrorAs(t, err, &transition)
		assert.Empty(t, method.calls)
	})

	t.Run("returns the method's error", func(t *testing.T) {
		lifecycle, state := selected(t)
		want := errors.New("signer unavailable")
		_, err := lifecycle.CreateCredential(state, func(Create) (*mpp.Credential, error) { return nil, want })
		require.ErrorIs(t, err, want)
	})
}

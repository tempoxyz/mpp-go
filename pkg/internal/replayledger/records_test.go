package replayledger

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// testData is a record's own data in the test codec.
type testData struct{ Note string }

type testRecord struct {
	Expires int64  `json:"expires"`
	Lease   int64  `json:"lease,omitempty"`
	Note    string `json:"note,omitempty"`
	Owner   string `json:"owner,omitempty"`
	State   string `json:"state"`
}

type testCodec struct{}

func (testCodec) Encode(e Entry[testData]) string {
	record := testRecord{Expires: e.Expires.UnixMilli(), Note: e.Data.Note, Owner: e.Owner}
	switch e.State {
	case StateReserved:
		record.State, record.Lease = "reserved", e.Lease.UnixMilli()
	case StatePending:
		record.State = "pending"
	default:
		record.State = "served"
	}
	value, _ := json.Marshal(record)
	return string(value)
}

func (testCodec) Decode(value string, now time.Time) (Entry[testData], bool) {
	var record testRecord
	if json.Unmarshal([]byte(value), &record) != nil || record.Expires <= now.UnixMilli() {
		return Entry[testData]{}, false
	}
	entry := Entry[testData]{Owner: record.Owner, Lease: time.UnixMilli(record.Lease), Expires: time.UnixMilli(record.Expires), Data: testData{Note: record.Note}}
	switch record.State {
	case "reserved":
		entry.State = StateReserved
	case "pending":
		entry.State = StatePending
	case "served":
		entry.State = StateServed
	default:
		return Entry[testData]{}, false
	}
	return entry, true
}

func newTestRecords() (*Records[testData], store.AtomicStore) {
	s := store.NewMemoryStore()
	return NewRecords[testData](s, testCodec{}), s
}

func TestReserveClaimsOnceAndLeaseLapsesToPending(t *testing.T) {
	ctx := context.Background()
	r, _ := newTestRecords()
	expires := time.Now().Add(time.Hour)

	entry, disposition, err := r.Reserve(ctx, "k", "a", time.Now().Add(time.Minute), expires, testData{Note: "first"})
	require.NoError(t, err)
	require.Equal(t, Reserved, disposition)
	require.Equal(t, "a", entry.Owner)

	// A request holding a live lease is in flight for everyone else.
	_, disposition, err = r.Reserve(ctx, "k", "b", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, InFlight, disposition)

	// Once the lease ran out, the claim is kept as pending, with its data.
	r2, _ := newTestRecords()
	_, disposition, err = r2.Reserve(ctx, "k", "a", time.Now().Add(-time.Second), expires, testData{Note: "first"})
	require.NoError(t, err)
	require.Equal(t, Reserved, disposition)
	entry, disposition, err = r2.Reserve(ctx, "k", "b", time.Now().Add(time.Minute), expires, testData{Note: "second"})
	require.NoError(t, err)
	require.Equal(t, Recovering, disposition)
	require.Equal(t, "first", entry.Data.Note)
	require.Empty(t, entry.Owner)
	entry, disposition, err = r2.Reserve(ctx, "k", "c", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, Recovering, disposition, "pending stays pending until resolved")
	require.Equal(t, "first", entry.Data.Note)
}

func TestReserveRefusesADeadlineInTheCurrentMillisecond(t *testing.T) {
	r, s := newTestRecords()
	// Stored in milliseconds, this deadline has already passed.
	expires := time.Now().Truncate(time.Millisecond).Add(time.Millisecond - time.Nanosecond)
	_, disposition, err := r.Reserve(context.Background(), "k", "a", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, InFlight, disposition)
	_, exists, err := s.Get(context.Background(), "k")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestMarkUnknownKeepsTheClaimInsteadOfReleasing(t *testing.T) {
	ctx := context.Background()
	r, s := newTestRecords()
	expires := time.Now().Add(time.Hour)
	_, _, err := r.Reserve(ctx, "k", "a", time.Now().Add(time.Minute), expires, testData{Note: "x"})
	require.NoError(t, err)

	kept, err := r.MarkUnknown(ctx, "k", func(current Entry[testData], live bool) Entry[testData] {
		require.True(t, live)
		require.Equal(t, StateReserved, current.State)
		return Entry[testData]{Expires: current.Expires, Data: current.Data}
	})
	require.NoError(t, err)
	require.Equal(t, expires.UnixMilli(), kept.UnixMilli())

	// The owner's release no longer matches: the record is pending, not its
	// reservation, so the claim stays for recovery.
	r.Release(ctx, "k", "a")
	value, ok, _ := s.Get(ctx, "k")
	require.True(t, ok)
	require.Contains(t, value, "pending")

	entry, disposition, err := r.Reserve(ctx, "k", "b", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, Recovering, disposition)
	require.Equal(t, "x", entry.Data.Note)

	// Only the recovery that settles it as not charged releases it.
	r.Release(ctx, "k", Unowned)
	_, ok, _ = s.Get(ctx, "k")
	require.False(t, ok)
}

func TestReleaseOnlyFreesTheOwnReservation(t *testing.T) {
	ctx := context.Background()
	r, s := newTestRecords()
	expires := time.Now().Add(time.Hour)
	_, _, err := r.Reserve(ctx, "k", "a", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	r.Release(ctx, "k", "b")
	_, ok, _ := s.Get(ctx, "k")
	require.True(t, ok, "another owner cannot release")
	r.Release(ctx, "k", Unowned)
	_, ok, _ = s.Get(ctx, "k")
	require.True(t, ok, "recovery does not release a live reservation")
	r.Release(ctx, "k", "a")
	_, ok, _ = s.Get(ctx, "k")
	require.False(t, ok)
	_, disposition, err := r.Reserve(ctx, "k", "c", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, Reserved, disposition)
}

func TestCommitServesOnce(t *testing.T) {
	ctx := context.Background()
	r, _ := newTestRecords()
	expires := time.Now().Add(time.Hour)
	_, _, err := r.Reserve(ctx, "k", "a", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)

	served, err := r.Commit(ctx, "k", expires)
	require.NoError(t, err)
	require.True(t, served)
	served, err = r.Commit(ctx, "k", expires)
	require.NoError(t, err)
	require.False(t, served, "a served record is a replay")

	_, disposition, err := r.Reserve(ctx, "k", "b", time.Now().Add(time.Minute), expires, testData{})
	require.NoError(t, err)
	require.Equal(t, AlreadyServed, disposition)

	// A served record is final: an unknown outcome never moves it back.
	kept, err := r.MarkUnknown(ctx, "k", func(Entry[testData], bool) Entry[testData] {
		return Entry[testData]{Expires: expires}
	})
	require.NoError(t, err)
	require.True(t, kept.IsZero())
}

func TestDropAfterRemovesOnlyExpiredRecords(t *testing.T) {
	ctx := context.Background()
	r, s := newTestRecords()
	expired, err := json.Marshal(testRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), State: "pending"})
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "gone", string(expired)))
	live, err := json.Marshal(testRecord{Expires: time.Now().Add(time.Hour).UnixMilli(), State: "pending"})
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "kept", string(live)))
	r.DropAfter("gone", time.Now())
	r.DropAfter("kept", time.Now())
	require.Eventually(t, func() bool {
		_, ok, _ := s.Get(ctx, "gone")
		return !ok
	}, 2*time.Second, 10*time.Millisecond)
	_, ok, _ := s.Get(ctx, "kept")
	require.True(t, ok)
}

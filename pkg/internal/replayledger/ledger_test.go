package replayledger

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

var testKey = Key{Namespace: "mppx:charge:proof:", ID: "challenge-1"}

// plainStore hides MemoryStore's TryClaim and ReleaseClaim, so the ledger
// runs on the Update fallback every AtomicStore supports.
type plainStore struct{ store.AtomicStore }

func eachStore(t *testing.T, run func(t *testing.T, s store.AtomicStore)) {
	t.Run("claimer", func(t *testing.T) { run(t, store.NewMemoryStore()) })
	t.Run("update", func(t *testing.T) { run(t, plainStore{store.NewMemoryStore()}) })
}

func TestKeyStringIsNamespaceThenID(t *testing.T) {
	require.Equal(t, "mppx:charge:proof:challenge-1", testKey.String())
}

func TestClaimOwnership(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		expires := time.Now().Add(time.Hour)

		result, err := l.Claim(ctx, testKey, "a", expires)
		require.NoError(t, err)
		require.Equal(t, Claimed, result)
		result, err = l.Claim(ctx, testKey, "b", expires)
		require.NoError(t, err)
		require.Equal(t, Already, result)

		// Another owner cannot free the claim; the owner can.
		require.NoError(t, l.Release(ctx, testKey, "b"))
		result, _ = l.Claim(ctx, testKey, "b", expires)
		require.Equal(t, Already, result)
		require.NoError(t, l.Release(ctx, testKey, "a"))
		result, err = l.Claim(ctx, testKey, "b", expires)
		require.NoError(t, err)
		require.Equal(t, Claimed, result)
	})
}

func TestUnownedClaimCannotBeReleased(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		result, err := l.Claim(ctx, testKey, Unowned, time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, Claimed, result)
		for _, owner := range []string{Unowned, "a"} {
			require.NoError(t, l.Release(ctx, testKey, owner))
		}
		result, _ = l.Claim(ctx, testKey, "a", time.Now().Add(time.Hour))
		require.Equal(t, Already, result)
	})
}

func TestClaimIsStoredAsMppxReplayMarker(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemoryStore()
	expires := time.UnixMilli(time.Now().Add(time.Hour).UnixMilli())
	_, err := New(s).Claim(ctx, testKey, "a", expires)
	require.NoError(t, err)
	want, err := store.NewReplayMarker(expires, "a")
	require.NoError(t, err)
	got, ok, err := s.Get(ctx, testKey.String())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want, got)

	_, err = New(s).Claim(ctx, Key{Namespace: "n:", ID: "unowned"}, Unowned, expires)
	require.NoError(t, err)
	want, err = store.NewReplayMarker(expires)
	require.NoError(t, err)
	got, _, _ = s.Get(ctx, "n:unowned")
	require.Equal(t, want, got)
}

func TestClaimExpiry(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		// A deadline that is not in the future is never claimed.
		result, err := l.Claim(ctx, testKey, "a", time.Now().Add(-time.Second))
		require.NoError(t, err)
		require.Equal(t, Already, result)

		result, err = l.Claim(ctx, testKey, "a", time.Now().Add(150*time.Millisecond))
		require.NoError(t, err)
		require.Equal(t, Claimed, result)
		result, _ = l.Claim(ctx, testKey, "b", time.Now().Add(time.Hour))
		require.Equal(t, Already, result)

		require.Eventually(t, func() bool {
			result, err := l.Claim(ctx, testKey, "b", time.Now().Add(time.Hour))
			return err == nil && result == Claimed
		}, 2*time.Second, 25*time.Millisecond, "a claim lapses at its expiry")
	})
}

func TestValueWrittenByEarlierReleasesKeepsBlocking(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		require.NoError(t, s.Put(ctx, testKey.String(), "challenge-1"))
		used, err := l.Used(ctx, testKey)
		require.NoError(t, err)
		require.True(t, used)
		result, err := l.Claim(ctx, testKey, "a", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, Already, result)
		require.NoError(t, l.Release(ctx, testKey, "a"))
		value, ok, _ := s.Get(ctx, testKey.String())
		require.True(t, ok)
		require.Equal(t, "challenge-1", value)
	})
}

func TestUsed(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemoryStore()
	l := New(s)
	used, err := l.Used(ctx, testKey)
	require.NoError(t, err)
	require.False(t, used)

	// A lapsed marker is not used, a live one is.
	lapsed, err := store.NewReplayMarker(time.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, testKey.String(), lapsed))
	used, err = l.Used(ctx, testKey)
	require.NoError(t, err)
	require.False(t, used)

	result, err := l.Claim(ctx, testKey, "a", time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, Claimed, result)
	used, err = l.Used(ctx, testKey)
	require.NoError(t, err)
	require.True(t, used)
}

func TestConcurrentClaimsHaveOneWinner(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		l := New(s)
		var winners atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, err := l.Begin()
				require.NoError(t, err)
				result, err := a.Claim(context.Background(), testKey, time.Now().Add(time.Hour))
				require.NoError(t, err)
				if result == Claimed {
					winners.Add(1)
				}
			}()
		}
		wg.Wait()
		require.Equal(t, int32(1), winners.Load())
	})
}

func TestAttemptReleasesItsClaimsAfterFailure(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		expires := time.Now().Add(time.Hour)
		other := Key{Namespace: "mppx:charge:", ID: "0xabc"}

		a, err := l.Begin()
		require.NoError(t, err)
		require.NotEmpty(t, a.Owner())
		for _, key := range []Key{testKey, other} {
			result, err := a.Claim(ctx, key, expires)
			require.NoError(t, err)
			require.Equal(t, Claimed, result)
		}
		// A claim the attempt lost is not its to release.
		b := l.BeginAs("someone-else")
		result, err := b.Claim(ctx, testKey, expires)
		require.NoError(t, err)
		require.Equal(t, Already, result)
		require.NoError(t, b.Release(ctx))

		require.Equal(t, Pending, a.Outcome())
		require.NoError(t, a.Release(ctx))
		require.Equal(t, Failed, a.Outcome())

		// A retry can claim both keys again.
		retry, err := l.Begin()
		require.NoError(t, err)
		for _, key := range []Key{testKey, other} {
			result, err := retry.Claim(ctx, key, expires)
			require.NoError(t, err)
			require.Equal(t, Claimed, result)
		}
	})
}

func TestAttemptDoesNotReleaseAClaimAnotherAttemptMade(t *testing.T) {
	ctx := context.Background()
	l := New(store.NewMemoryStore())
	expires := time.Now().Add(time.Hour)
	first := l.BeginAs("first")
	_, err := first.Claim(ctx, testKey, expires)
	require.NoError(t, err)
	second := l.BeginAs("second")
	result, err := second.Claim(ctx, testKey, expires)
	require.NoError(t, err)
	require.Equal(t, Already, result)
	require.NoError(t, second.Release(ctx))
	result, _ = l.Claim(ctx, testKey, "third", expires)
	require.Equal(t, Already, result, "the first attempt's claim survives")
}

func TestUnknownOutcomeKeepsTheClaimForRecovery(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.AtomicStore) {
		ctx := context.Background()
		l := New(s)
		expires := time.Now().Add(time.Hour)
		a, err := l.Begin()
		require.NoError(t, err)
		_, err = a.Claim(ctx, testKey, expires)
		require.NoError(t, err)

		a.MarkUnknown()
		require.Equal(t, Unknown, a.Outcome())
		// A failure that follows must not free what may have been paid.
		require.NoError(t, a.Release(ctx))
		require.Equal(t, Unknown, a.Outcome())
		a.Commit()
		require.Equal(t, Unknown, a.Outcome(), "the first outcome decides")

		retry, err := l.Begin()
		require.NoError(t, err)
		result, err := retry.Claim(ctx, testKey, expires)
		require.NoError(t, err)
		require.Equal(t, Already, result)
		used, err := l.Used(ctx, testKey)
		require.NoError(t, err)
		require.True(t, used)
	})
}

func TestCommittedAttemptKeepsItsClaims(t *testing.T) {
	ctx := context.Background()
	l := New(store.NewMemoryStore())
	a, err := l.Begin()
	require.NoError(t, err)
	_, err = a.Claim(ctx, testKey, time.Now().Add(time.Hour))
	require.NoError(t, err)
	a.Commit()
	require.Equal(t, Committed, a.Outcome())
	require.NoError(t, a.Release(ctx))
	require.Equal(t, Committed, a.Outcome())
	result, _ := l.Claim(ctx, testKey, "b", time.Now().Add(time.Hour))
	require.Equal(t, Already, result)
}

func TestReleaseReportsStoreErrorsAndKeepsReleasing(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore()
	failing := &releaseFailingStore{AtomicStore: plainStore{mem}, failKey: testKey.String()}
	l := New(failing)
	a, err := l.Begin()
	require.NoError(t, err)
	other := Key{Namespace: "mppx:charge:", ID: "0xabc"}
	for _, key := range []Key{testKey, other} {
		_, err = a.Claim(ctx, key, time.Now().Add(time.Hour))
		require.NoError(t, err)
	}
	require.ErrorContains(t, a.Release(ctx), "release failed")
	_, ok, _ := mem.Get(ctx, other.String())
	require.False(t, ok, "the other claim is released despite the first error")
}

type releaseFailingStore struct {
	store.AtomicStore
	failKey string
}

func (s *releaseFailingStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	if key == s.failKey {
		current, ok, _ := s.Get(ctx, key)
		if change, err := fn(current, ok); err == nil && change.Op == store.ChangeDelete {
			return nil, errReleaseFailed
		}
	}
	return s.AtomicStore.Update(ctx, key, fn)
}

var errReleaseFailed = errString("release failed")

type errString string

func (e errString) Error() string { return string(e) }

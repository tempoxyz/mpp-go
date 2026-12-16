package redisstore

import (
	"context"
	"strconv"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/expiring"
	"github.com/tempoxyz/mpp-go/pkg/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

var _ storetest.Store = (*Store)(nil)

// newTestStore returns a st on a fresh miniredis server.
func newTestStore(t *testing.T, ttl time.Duration) (*Store, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	return New(client, ttl), server
}

func TestStoreContract(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T) (storetest.Store, storetest.Elapse) {
		st, server := newTestStore(t, 0)
		return st, func(d time.Duration) {
			time.Sleep(d)
			// PutIfAbsentUntil's EXAT rounds expiries up to whole seconds.
			server.FastForward(d + time.Second)
		}
	})
}

// update runs s.Update, dropping its result.
func update(ctx context.Context, s store.AtomicStore, key string, fn store.UpdateFunc) error {
	_, err := s.Update(ctx, key, fn)
	return err
}

func TestStorePutWithTTLUsesPX(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, time.Minute)
	require.NoError(t, st.Put(ctx, "k", "v", store.PutOptions{TTL: time.Hour}))
	assert.Equal(t, time.Hour, server.TTL("k"), "a Put TTL replaces the store's ttl")
	require.NoError(t, st.Put(ctx, "ms", "v", store.PutOptions{TTL: 1500 * time.Microsecond}))
	assert.Equal(t, 2*time.Millisecond, server.TTL("ms"), "the TTL is rounded up to whole milliseconds")
	require.NoError(t, st.Put(ctx, "k", "v"))
	assert.Equal(t, time.Minute, server.TTL("k"), "a Put without a TTL takes the store's ttl")
}

func TestStoreTryClaimSetsPXAT(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, time.Minute)
	claimed, err := store.TryClaim(ctx, st, "k", time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("k").Seconds(), 2, "a claim expires at its deadline, not the store's ttl")

	// A lapsed marker without a Redis expiry is replaced through the
	// compare-and-swap fallback, which also keeps the claim until expires.
	require.NoError(t, server.Set("lapsed", `{"expires":1,"type":"mppx:replay"}`))
	claimed, err = store.TryClaim(ctx, st, "lapsed", time.Now().Add(time.Hour), "a")
	require.NoError(t, err)
	require.True(t, claimed)
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("lapsed").Seconds(), 2)
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, 0)

	ok, err := st.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(10*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	server.FastForward(11 * time.Second)
	var present bool
	require.NoError(t, update(ctx, st, "k", func(_ string, ok bool) (store.Change, error) {
		present = ok
		return store.Change{}, nil
	}))
	assert.False(t, present, "an expired entry is missing to the callback")

	// ChangeSet replaces a live claim's expiry, as Put does.
	ok, err = st.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(10*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, update(ctx, st, "k", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
	}))
	assert.Zero(t, server.TTL("k"))
}

func TestStoreUpdateUsesTTL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, time.Minute)

	require.NoError(t, update(ctx, st, "k", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "v"}, nil
	}))
	assert.Equal(t, time.Minute, server.TTL("k"), "ChangeSet writes with the st's ttl, as Put does")
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, 0)

	calls := 0
	_, err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		calls++
		// Another writer changes the key before every commit.
		require.NoError(t, server.Set("k", strconv.Itoa(calls)))
		return store.Change{Op: store.ChangeSet, Value: "mine"}, nil
	})
	var conflict *store.UpdateConflictError
	require.ErrorAs(t, err, &conflict)
	assert.EqualError(t, err, `Redis store update of "k" conflicted 32 times.`, "mppx's message")
	assert.Equal(t, store.DefaultUpdateMaxAttempts, calls)
	value, err := server.Get("k")
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(calls), value)
}

func TestStoreUpdateHonorsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	st, server := newTestStore(t, 0)

	_, err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		require.NoError(t, server.Set("k", "other"))
		cancel()
		return store.Change{Op: store.ChangeSet, Value: "mine"}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestStorePutWithOwnExpiryStoresValueAsIs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, 0)
	value := "{\"expires\":1,\"type\":\"mppx:settled\"}"
	require.NoError(t, st.Put(expiring.WithOwnExpiry(ctx), "k", value, store.PutOptions{TTL: time.Hour}))
	stored, err := server.Get("k")
	require.NoError(t, err)
	assert.Equal(t, value, stored, "a value that records its own expiry is stored unwrapped")
	assert.Equal(t, time.Hour, server.TTL("k"), "Redis still reclaims it")
}

func TestStorePutIfAbsentReplacesExpiredRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, 0)
	// An mppx server whose client has no PSETEX leaves records without a
	// Redis expiry.
	expired := "{\"expires\":1,\"type\":\"mppx:expiring\",\"value\":\"old\"}"
	live, _ := expiring.Record("\"live\"", time.Now().Add(time.Hour).UnixMilli())
	require.NoError(t, server.Set("absent", expired))
	require.NoError(t, server.Set("until", expired))
	require.NoError(t, server.Set("live", live))

	ok, err := st.PutIfAbsent(ctx, "absent", "claim")
	require.NoError(t, err)
	assert.True(t, ok, "an expired record reads as missing, so the key is unused")
	got, _ := server.Get("absent")
	assert.Equal(t, "claim", got)
	assert.Zero(t, server.TTL("absent"))

	ok, err = st.PutIfAbsentUntil(ctx, "until", "claim", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, ok)
	got, _ = server.Get("until")
	assert.Equal(t, "claim", got)
	assert.Positive(t, server.TTL("until"), "the replacement keeps the claim's expiry")

	ok, err = st.PutIfAbsent(ctx, "live", "claim")
	require.NoError(t, err)
	assert.False(t, ok, "a live record keeps the key")
	got, _ = server.Get("live")
	assert.Equal(t, live, got)
}

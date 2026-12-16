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
			// EXAT rounds expiries up to whole seconds.
			server.FastForward(d + time.Second)
		}
	})
}

func TestStorePutUntilUsesAbsoluteDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, time.Minute)
	require.NoError(t, store.Put(ctx, st, "k", "v", store.PutOptions{TTL: time.Hour}))
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("k").Seconds(), 2, "PutUntil ignores the store's ttl")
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
	require.NoError(t, st.Update(ctx, "k", func(_ string, ok bool) (store.Change, error) {
		present = ok
		return store.Change{}, nil
	}))
	assert.False(t, present, "an expired entry is missing to the callback")

	// ChangeSet replaces a live claim's expiry, as Put does.
	ok, err = st.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(10*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
	}))
	assert.Zero(t, server.TTL("k"))
}

func TestStoreUpdateUsesTTL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, time.Minute)

	require.NoError(t, st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "v"}, nil
	}))
	assert.Equal(t, time.Minute, server.TTL("k"), "ChangeSet writes with the st's ttl, as Put does")
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t, 0)

	calls := 0
	err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		calls++
		// Another writer changes the key before every commit.
		require.NoError(t, server.Set("k", strconv.Itoa(calls)))
		return store.Change{Op: store.ChangeSet, Value: "mine"}, nil
	})
	require.ErrorIs(t, err, store.ErrUpdateConflict)
	assert.Equal(t, store.DefaultUpdateMaxAttempts, calls)
	value, err := server.Get("k")
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(calls), value)
}

func TestStoreUpdateHonorsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	st, server := newTestStore(t, 0)

	err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
		require.NoError(t, server.Set("k", "other"))
		cancel()
		return store.Change{Op: store.ChangeSet, Value: "mine"}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}

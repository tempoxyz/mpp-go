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

	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/storetest"
)

var _ tempo.AtomicStore = (*Store)(nil)

// newTestStore returns a store on a fresh miniredis server.
func newTestStore(t *testing.T, ttl time.Duration) (*Store, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	return New(client, ttl), server
}

func TestStoreUpdate(t *testing.T) {
	t.Parallel()
	storetest.RunAtomicStore(t, func(t *testing.T) tempo.AtomicStore {
		store, _ := newTestStore(t, 0)
		return store
	})
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, server := newTestStore(t, 0)

	ok, err := store.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(10*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	server.FastForward(11 * time.Second)
	var present bool
	require.NoError(t, store.Update(ctx, "k", func(_ string, ok bool) (tempo.Change, error) {
		present = ok
		return tempo.Change{}, nil
	}))
	assert.False(t, present, "an expired entry is missing to the callback")

	// ChangeSet replaces a live claim's expiry, as Put does.
	ok, err = store.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(10*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
		return tempo.Change{Op: tempo.ChangeSet, Value: "kept"}, nil
	}))
	assert.Zero(t, server.TTL("k"))
}

func TestStoreUpdateUsesTTL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, server := newTestStore(t, time.Minute)

	require.NoError(t, store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
		return tempo.Change{Op: tempo.ChangeSet, Value: "v"}, nil
	}))
	assert.Equal(t, time.Minute, server.TTL("k"), "ChangeSet writes with the store's ttl, as Put does")
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, server := newTestStore(t, 0)

	calls := 0
	err := store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
		calls++
		// Another writer changes the key before every commit.
		require.NoError(t, server.Set("k", strconv.Itoa(calls)))
		return tempo.Change{Op: tempo.ChangeSet, Value: "mine"}, nil
	})
	require.ErrorIs(t, err, tempo.ErrUpdateConflict)
	assert.Equal(t, tempo.DefaultUpdateMaxAttempts, calls)
	value, err := server.Get("k")
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(calls), value)
}

func TestStoreUpdateHonorsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	store, server := newTestStore(t, 0)

	err := store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
		require.NoError(t, server.Set("k", "other"))
		cancel()
		return tempo.Change{Op: tempo.ChangeSet, Value: "mine"}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}

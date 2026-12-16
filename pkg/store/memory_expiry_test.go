package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryStorePutClearsExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()

	require.NoError(t, store.Put(ctx, "k", "v", PutOptions{TTL: 20 * time.Millisecond}))
	require.NoError(t, store.Put(ctx, "k", "kept"))
	time.Sleep(30 * time.Millisecond)
	value, found, err := store.Get(ctx, "k")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "kept", value)

	ok, err := TryClaim(ctx, store, "k", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, ok, "a value that never expires blocks a claim")
	require.NoError(t, store.Delete(ctx, "k"))
	ok, err = TryClaim(ctx, store, "k", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestMemoryStoreSweepsExpiredClaims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()

	ok, err := TryClaim(ctx, store, "stale", time.Now().Add(10*time.Millisecond))
	require.NoError(t, err)
	require.True(t, ok)
	time.Sleep(20 * time.Millisecond)
	store.mu.Lock()
	store.lastSweep = time.Time{}
	store.mu.Unlock()

	ok, err = TryClaim(ctx, store, "fresh", time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.True(t, ok)
	store.mu.Lock()
	defer store.mu.Unlock()
	assert.NotContains(t, store.values, "stale")
	assert.NotContains(t, store.expiries, "stale")
	assert.Contains(t, store.values, "fresh")
}

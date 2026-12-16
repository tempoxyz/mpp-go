package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

func TestMemoryStoreContract(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(*testing.T) (storetest.Store, storetest.Elapse) {
		return store.NewMemoryStore(), storetest.Sleep
	})
}

// atomicOnly hides every method but store.AtomicStore's, so TryClaim falls
// back to Update, as it does for a custom store without PutIfAbsentUntil.
type atomicOnly struct{ s store.AtomicStore }

func (a atomicOnly) Get(ctx context.Context, key string) (string, bool, error) {
	return a.s.Get(ctx, key)
}
func (a atomicOnly) Put(ctx context.Context, key, value string) error {
	return a.s.Put(ctx, key, value)
}
func (a atomicOnly) PutIfAbsent(ctx context.Context, key, value string) (bool, error) {
	return a.s.PutIfAbsent(ctx, key, value)
}
func (a atomicOnly) Delete(ctx context.Context, key string) error { return a.s.Delete(ctx, key) }
func (a atomicOnly) Update(ctx context.Context, key string, fn store.UpdateFunc) error {
	return a.s.Update(ctx, key, fn)
}

func TestClaimsThroughUpdate(t *testing.T) {
	t.Parallel()
	storetest.RunClaims(t, func(*testing.T) (store.AtomicStore, storetest.Elapse) {
		return atomicOnly{store.NewMemoryStore()}, storetest.Sleep
	})
}

func TestClaimsReadMppxMarkers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := atomicOnly{store.NewMemoryStore()}

	// A claim an mppx server wrote through its update fallback, which keeps
	// it after its expiry.
	require.NoError(t, s.Put(ctx, "lapsed", `{"expires":1,"owner":"a","type":"mppx:replay"}`))
	claimed, err := store.TryClaim(ctx, s, "lapsed", time.Now().Add(time.Hour), "")
	require.NoError(t, err)
	assert.True(t, claimed, "an expired marker is unclaimed")

	require.NoError(t, s.Put(ctx, "live", `{"expires":9e15,"owner":"a","type":"mppx:replay"}`))
	claimed, err = store.TryClaim(ctx, s, "live", time.Now().Add(time.Hour), "")
	require.NoError(t, err)
	assert.False(t, claimed)
	require.NoError(t, store.ReleaseClaim(ctx, s, "live", "a"))
	_, ok, err := s.Get(ctx, "live")
	require.NoError(t, err)
	assert.False(t, ok, "its owner releases an mppx claim")
}

func TestPutWithTTLNeedsExpiringPutStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := atomicOnly{store.NewMemoryStore()}
	require.ErrorIs(t, store.Put(ctx, s, "k", "v", store.PutOptions{TTL: time.Minute}), store.ErrExpiryUnsupported)
	_, ok, err := s.Get(ctx, "k")
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, store.Put(ctx, s, "k", "v", store.PutOptions{}))
	value, _, err := s.Get(ctx, "k")
	require.NoError(t, err)
	assert.Equal(t, "v", value)
}

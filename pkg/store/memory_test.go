package store_test

import (
	"context"
	"reflect"
	"strconv"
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

// atomicOnly hides every method but store.AtomicStore's, so TryClaim and
// ReleaseClaim fall back to Update, as they do for a custom store without
// TryClaim and ReleaseClaim methods.
type atomicOnly struct{ s store.AtomicStore }

func (a atomicOnly) Get(ctx context.Context, key string) (string, bool, error) {
	return a.s.Get(ctx, key)
}
func (a atomicOnly) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	return a.s.Put(ctx, key, value, options...)
}
func (a atomicOnly) Delete(ctx context.Context, key string) error { return a.s.Delete(ctx, key) }
func (a atomicOnly) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	return a.s.Update(ctx, key, fn)
}

// claimOnly is a custom store with a TryClaim fast path but no ReleaseClaim,
// which mppx rejects owned claims on.
type claimOnly struct {
	atomicOnly
	calls int
}

func (c *claimOnly) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	c.calls++
	return store.TryClaim(ctx, c.atomicOnly, key, expires, owner...)
}

func TestClaimsThroughUpdate(t *testing.T) {
	t.Parallel()
	storetest.RunClaims(t, func(*testing.T) (store.AtomicStore, storetest.Elapse) {
		return atomicOnly{store.NewMemoryStore()}, storetest.Sleep
	})
}

func TestOwnedClaimsNeedReleaseClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &claimOnly{atomicOnly: atomicOnly{store.NewMemoryStore()}}

	_, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour), "a")
	require.ErrorIs(t, err, store.ErrOwnedClaimUnsupported)
	_, err = store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour), "")
	require.ErrorIs(t, err, store.ErrOwnedClaimUnsupported, "an empty owner is still an owner")
	assert.Zero(t, s.calls, "rejected before recording a claim")
	_, ok, err := s.Get(ctx, "k")
	require.NoError(t, err)
	assert.False(t, ok)

	claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, claimed, "unowned claims use the fast path")
	assert.Equal(t, 1, s.calls)
	require.ErrorIs(t, store.ReleaseClaim(ctx, s, "k", "a"), store.ErrOwnedClaimUnsupported)
}

func TestReplayMarkerRoundsExpiresUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := atomicOnly{store.NewMemoryStore()}
	expires := time.Now().Add(time.Hour).Truncate(time.Millisecond).Add(500 * time.Microsecond)
	claimed, err := store.TryClaim(ctx, s, "k", expires)
	require.NoError(t, err)
	require.True(t, claimed)
	value, _, err := s.Get(ctx, "k")
	require.NoError(t, err)
	marker, err := store.NewReplayMarker(expires)
	require.NoError(t, err)
	assert.Equal(t, marker, value)
	assert.Contains(t, value, `"expires":`+strconv.FormatInt(expires.UnixMilli()+1, 10),
		"a claim never lapses before its deadline")
}

func TestMemoryStoreDropsReplayMarkersAtTheirExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	expires := time.Now().Add(50 * time.Millisecond)
	marker, err := store.NewReplayMarker(expires)
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "put", marker))
	_, err = s.Update(ctx, "update", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: marker}, nil
	})
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "ttl", marker, store.PutOptions{TTL: time.Hour}))
	time.Sleep(80 * time.Millisecond)
	for _, key := range []string{"put", "update", "ttl"} {
		_, ok, err := s.Get(ctx, key)
		require.NoError(t, err)
		assert.False(t, ok, "%s: a replay marker expires at its own expires, as in mppx's memory store", key)
	}
}

func TestUpdateConflictErrorMessage(t *testing.T) {
	t.Parallel()
	err := &store.UpdateConflictError{Label: "SQL store", Key: "k", Attempts: 32}
	assert.EqualError(t, err, `SQL store update of "k" conflicted 32 times.`)
}

func TestPutExpiry(t *testing.T) {
	t.Parallel()
	now := time.Now()
	_, ok, err := store.PutExpiry(now, nil)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = store.PutExpiry(now, []store.PutOptions{{}})
	require.NoError(t, err)
	assert.False(t, ok, "a zero TTL never expires, like an absent ttlMs")
	at, ok, err := store.PutExpiry(now, []store.PutOptions{{TTL: time.Minute}})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, now.Add(time.Minute), at)
	_, _, err = store.PutExpiry(now, []store.PutOptions{{TTL: -time.Minute}})
	require.Error(t, err)
	_, _, err = store.PutExpiry(now, []store.PutOptions{{}, {}})
	require.Error(t, err)
}

func TestStoreHasOnlyMppxMethods(t *testing.T) {
	t.Parallel()
	// mppx's base Store is get, put and delete; claims and atomic updates
	// are AtomicStore's, through TryClaim, ReleaseClaim and Update.
	var names []string
	for typ, i := reflect.TypeFor[store.Store](), 0; i < typ.NumMethod(); i++ {
		names = append(names, typ.Method(i).Name)
	}
	assert.Equal(t, []string{"Delete", "Get", "Put"}, names)
	names = nil
	for typ, i := reflect.TypeFor[store.AtomicStore](), 0; i < typ.NumMethod(); i++ {
		names = append(names, typ.Method(i).Name)
	}
	assert.Equal(t, []string{"Delete", "Get", "Put", "Update"}, names)
}

func TestMemoryStoreLegacyClaims(t *testing.T) {
	t.Parallel()
	storetest.RunLegacyClaims(t, func(*testing.T) (store.AtomicStore, storetest.Seed, storetest.Elapse) {
		s := store.NewMemoryStore()
		seed := func(t *testing.T, key, value string, expiresAt time.Time) {
			var options []store.PutOptions
			if !expiresAt.IsZero() {
				options = append(options, store.PutOptions{TTL: time.Until(expiresAt)})
			}
			require.NoError(t, s.Put(context.Background(), key, value, options...))
		}
		return s, seed, storetest.Sleep
	})
}

func TestChangeOpString(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "noop", store.ChangeNoop.String())
	assert.Equal(t, "set", store.ChangeSet.String())
	assert.Equal(t, "delete", store.ChangeDelete.String())
}

package redisstore_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/internal/expiring"
	"github.com/tempoxyz/mpp-go/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo/redisstore"
)

var _ storetest.Store = (*redisstore.Store)(nil)

// newTestStore returns a st on a fresh miniredis server.
func newTestStore(t *testing.T) (*redisstore.Store, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	return redisstore.New(client), server
}

func TestStoreContract(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T) (storetest.Store, storetest.Elapse) {
		st, server := newTestStore(t)
		return st, func(d time.Duration) {
			time.Sleep(d)
			server.FastForward(d)
		}
	})
}

func TestStoreLegacyClaims(t *testing.T) {
	t.Parallel()
	storetest.RunLegacyClaims(t, func(t *testing.T) (store.AtomicStore, storetest.Seed, storetest.Elapse) {
		st, server := newTestStore(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { client.Close() })
		return st, legacySeed(client), func(d time.Duration) {
			time.Sleep(d)
			// Released PutIfAbsentUntil's EXAT rounds expiries up to whole
			// seconds.
			server.FastForward(d + time.Second)
		}
	})
}

// legacySeed writes replay keys with the commands earlier releases'
// PutIfAbsent (SET NX) and PutIfAbsentUntil (SET NX EXAT, rounded up to whole
// seconds) used.
func legacySeed(client redis.Cmdable) storetest.Seed {
	return func(t *testing.T, key, value string, expiresAt time.Time) {
		t.Helper()
		ctx := context.Background()
		if expiresAt.IsZero() {
			set, err := client.SetNX(ctx, key, value, 0).Result()
			require.NoError(t, err)
			require.True(t, set)
			return
		}
		deadline := expiresAt.Truncate(time.Second)
		if deadline.Before(expiresAt) {
			deadline = deadline.Add(time.Second)
		}
		require.NoError(t, client.SetArgs(ctx, key, value, redis.SetArgs{Mode: "NX", ExpireAt: deadline}).Err())
	}
}

// update runs s.Update, dropping its result.
func update(ctx context.Context, s store.AtomicStore, key string, fn store.UpdateFunc) error {
	_, err := s.Update(ctx, key, fn)
	return err
}

func TestStorePutWithTTLUsesPX(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)
	require.NoError(t, st.Put(ctx, "k", "v", store.PutOptions{TTL: time.Hour}))
	assert.Equal(t, time.Hour, server.TTL("k"))
	require.NoError(t, st.Put(ctx, "ms", "v", store.PutOptions{TTL: 1500 * time.Microsecond}))
	assert.Equal(t, 2*time.Millisecond, server.TTL("ms"), "the TTL is rounded up to whole milliseconds")
	require.NoError(t, st.Put(ctx, "k", "v"))
	assert.Zero(t, server.TTL("k"), "a Put without a TTL never expires")
}

func TestStoreTryClaimSetsPXAT(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)
	claimed, err := store.TryClaim(ctx, st, "k", time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("k").Seconds(), 2, "a claim expires at its deadline")

	// A lapsed marker without a Redis expiry is replaced through the
	// compare-and-swap fallback, which also keeps the claim until expires.
	require.NoError(t, server.Set("lapsed", `{"expires":1,"type":"mppx:replay"}`))
	claimed, err = store.TryClaim(ctx, st, "lapsed", time.Now().Add(time.Hour), "a")
	require.NoError(t, err)
	require.True(t, claimed)
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("lapsed").Seconds(), 2)
}

func TestStoreLapsedMarkerReadsAsMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)
	// miniredis drops keys only on FastForward, so Redis still holds the
	// marker after its own expires, as it does until the end of the EXAT
	// second.
	claimed, err := store.TryClaim(ctx, st, "k", time.Now().Add(20*time.Millisecond))
	require.NoError(t, err)
	require.True(t, claimed)
	time.Sleep(30 * time.Millisecond)
	require.True(t, server.Exists("k"))

	_, ok, err := st.Get(ctx, "k")
	require.NoError(t, err)
	assert.False(t, ok, "Get reports a lapsed marker as missing")
	present := true
	require.NoError(t, update(ctx, st, "k", func(_ string, ok bool) (store.Change, error) {
		present = ok
		return store.Change{}, nil
	}))
	assert.False(t, present, "Update reports a lapsed marker as missing")
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)

	require.NoError(t, st.Put(ctx, "k", "claim", store.PutOptions{TTL: 10 * time.Second}))
	server.FastForward(11 * time.Second)
	var present bool
	require.NoError(t, update(ctx, st, "k", func(_ string, ok bool) (store.Change, error) {
		present = ok
		return store.Change{}, nil
	}))
	assert.False(t, present, "an expired entry is missing to the callback")

	// ChangeSet replaces a live claim's expiry, as Put does.
	require.NoError(t, st.Put(ctx, "k", "claim", store.PutOptions{TTL: 10 * time.Second}))
	require.NoError(t, update(ctx, st, "k", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
	}))
	assert.Zero(t, server.TTL("k"))
}

func TestStoreValuesWithoutTTLNeverExpire(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)

	require.NoError(t, st.Put(ctx, "put", "v"))
	require.NoError(t, update(ctx, st, "update", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: "v"}, nil
	}))
	server.FastForward(time.Hour)
	for _, key := range []string{"put", "update"} {
		assert.Zero(t, server.TTL(key), key)
		value, ok, err := st.Get(ctx, key)
		require.NoError(t, err)
		assert.True(t, ok, "%s never expires, as in mppx", key)
		assert.Equal(t, "v", value)
	}
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)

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
	st, server := newTestStore(t)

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
	st, server := newTestStore(t)
	value := "{\"expires\":1,\"type\":\"mppx:settled\"}"
	require.NoError(t, st.Put(expiring.WithOwnExpiry(ctx), "k", value, store.PutOptions{TTL: time.Hour}))
	stored, err := server.Get("k")
	require.NoError(t, err)
	assert.Equal(t, value, stored, "a value that records its own expiry is stored unwrapped")
	assert.Equal(t, time.Hour, server.TTL("k"), "Redis still reclaims it")
}

func TestStoreTryClaimReplacesExpiredRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)
	// An mppx server whose client has no PSETEX leaves records without a
	// Redis expiry.
	expired := "{\"expires\":1,\"type\":\"mppx:expiring\",\"value\":\"old\"}"
	live, _ := expiring.Record("\"live\"", time.Now().Add(time.Hour).UnixMilli())
	require.NoError(t, server.Set("expired", expired))
	require.NoError(t, server.Set("live", live))

	expires := time.Now().Add(time.Hour)
	claimed, err := store.TryClaim(ctx, st, "expired", expires)
	require.NoError(t, err)
	assert.True(t, claimed, "an expired record reads as missing, so the key is unused")
	got, _ := server.Get("expired")
	_, isMarker := store.MarkerExpiry(got)
	assert.True(t, isMarker, "the claim replaced the record")
	assert.Positive(t, server.TTL("expired"), "the replacement keeps the claim's expiry")

	claimed, err = store.TryClaim(ctx, st, "live", expires)
	require.NoError(t, err)
	assert.False(t, claimed, "a live record keeps the key")
	got, _ = server.Get("live")
	assert.Equal(t, live, got)
}

package redisstore_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo/redisstore"
)

// redisAddrEnv names the environment variable with the address of a Redis
// server (6.2 or later) to also run the contract against, such as
// localhost:6379. The test flushes its database, so point it at a server no
// one else uses. Without it, the tests run on miniredis only.
const redisAddrEnv = "MPP_TEST_REDIS_ADDR"

func TestStoreContractRedis(t *testing.T) {
	addr := os.Getenv(redisAddrEnv)
	if addr == "" {
		t.Skip(redisAddrEnv + " is not set")
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { client.Close() })
	// The contract runs sequentially and reuses keys, so each store starts
	// from an empty database.
	storetest.Run(t, func(t *testing.T) (storetest.Store, storetest.Elapse) {
		require.NoError(t, client.FlushDB(context.Background()).Err())
		return redisstore.New(client), func(d time.Duration) { time.Sleep(d) }
	})
	storetest.RunLegacyClaims(t, func(t *testing.T) (store.AtomicStore, storetest.Seed, storetest.Elapse) {
		require.NoError(t, client.FlushDB(context.Background()).Err())
		return redisstore.New(client), legacySeed(client), func(d time.Duration) {
			// Released PutIfAbsentUntil's EXAT rounds expiries up to whole
			// seconds.
			time.Sleep(d + time.Second)
		}
	})
}

// mppxRecord is the value mppx's Store.redis writes for
// put(key, value, { ttlMs }): Json.stringify({ expires, type: 'mppx:expiring', value }).
func mppxRecord(expires time.Time, value string) string {
	return fmt.Sprintf(`{"expires":%d,"type":"mppx:expiring","value":%s}`, expires.UnixMilli(), value)
}

func TestStoreWritesMppxExpiringRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)

	before := time.Now()
	require.NoError(t, st.Put(ctx, "k", `{"amount":"1"}`, store.PutOptions{TTL: time.Minute}))
	after := time.Now()
	raw, err := server.Get("k")
	require.NoError(t, err)
	match := regexp.MustCompile(`^\{"expires":(\d+),"type":"mppx:expiring","value":\{"amount":"1"\}\}$`).FindStringSubmatch(raw)
	require.NotNil(t, match, "mppx's record shape, keys in its order: %s", raw)
	expires, err := strconv.ParseInt(match[1], 10, 64)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, expires, before.Add(time.Minute).UnixMilli())
	assert.LessOrEqual(t, expires, after.Add(time.Minute).UnixMilli()+1)
	assert.Equal(t, time.Minute, server.TTL("k"), "Redis also expires it, as mppx's PSETEX")

	// A value of the record's own shape is escaped, as mppx's escape does.
	const shaped = `{"expires":1,"type":"mppx:expiring","value":"inner"}`
	require.NoError(t, st.Put(ctx, "shaped", shaped))
	raw, err = server.Get("shaped")
	require.NoError(t, err)
	assert.Equal(t, `{"expires":8640000000000000,"type":"mppx:expiring","value":`+shaped+"}", raw)
	assert.Zero(t, server.TTL("shaped"))
	require.NoError(t, update(ctx, st, "shaped", func(string, bool) (store.Change, error) {
		return store.Change{Op: store.ChangeSet, Value: shaped}, nil
	}))
	raw, err = server.Get("shaped")
	require.NoError(t, err)
	assert.Equal(t, `{"expires":8640000000000000,"type":"mppx:expiring","value":`+shaped+"}", raw, "Update escapes it too")

	// A value without a TTL, and a value that is not JSON, are stored as is.
	require.NoError(t, st.Put(ctx, "plain", `{"amount":"1"}`))
	raw, err = server.Get("plain")
	require.NoError(t, err)
	assert.Equal(t, `{"amount":"1"}`, raw)
	require.NoError(t, st.Put(ctx, "text", "v", store.PutOptions{TTL: time.Minute}))
	raw, err = server.Get("text")
	require.NoError(t, err)
	assert.Equal(t, "v", raw)
	assert.Equal(t, time.Minute, server.TTL("text"))
}

func TestStoreReadsMppxExpiringRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, server := newTestStore(t)

	// Written by mppx with PSETEX.
	require.NoError(t, server.Set("live", mppxRecord(time.Now().Add(time.Minute), `{"amount":"1"}`)))
	server.SetTTL("live", time.Minute)
	value, ok, err := st.Get(ctx, "live")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, `{"amount":"1"}`, value)
	require.NoError(t, update(ctx, st, "live", func(current string, ok bool) (store.Change, error) {
		assert.True(t, ok)
		assert.Equal(t, `{"amount":"1"}`, current, "Update sees the value, not the record")
		return store.Change{Op: store.ChangeSet, Value: `{"amount":"2"}`}, nil
	}))
	raw, err := server.Get("live")
	require.NoError(t, err)
	assert.Equal(t, `{"amount":"2"}`, raw)
	assert.Zero(t, server.TTL("live"), "ChangeSet replaces the expiry")

	// Written by an mppx client without psetex, so only the record expires.
	require.NoError(t, server.Set("lapsed", mppxRecord(time.Now().Add(-time.Second), `"v"`)))
	_, ok, err = st.Get(ctx, "lapsed")
	require.NoError(t, err)
	assert.False(t, ok, "an expired record reads as missing")
	require.NoError(t, update(ctx, st, "lapsed", func(_ string, ok bool) (store.Change, error) {
		assert.False(t, ok, "an expired record is missing to Update")
		return store.Change{Op: store.ChangeSet, Value: `"fresh"`}, nil
	}))
	value, ok, err = st.Get(ctx, "lapsed")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, `"fresh"`, value, "ChangeSet replaces an expired record")
	require.NoError(t, server.Set("lapsed-claim", mppxRecord(time.Now().Add(-time.Second), `"v"`)))
	claimed, err := store.TryClaim(ctx, st, "lapsed-claim", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, claimed, "an expired record does not block a claim")

	// mppx's escape of a value of the record's shape.
	const shaped = `{"expires":1,"type":"mppx:expiring","value":"inner"}`
	require.NoError(t, server.Set("shaped", `{"expires":8640000000000000,"type":"mppx:expiring","value":`+shaped+"}"))
	value, ok, err = st.Get(ctx, "shaped")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, shaped, value)

	// Values written before records existed read unchanged.
	for _, old := range []string{`{"amount":"1"}`, "v", `{"expires":9000000000000,"type":"mppx:replay"}`} {
		require.NoError(t, server.Set("old", old))
		value, ok, err = st.Get(ctx, "old")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, old, value)
	}
}

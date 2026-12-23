package redisstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/redisstore"
)

// Store must satisfy the stores the Tempo charge verifier accepts.
var _ tempo.AtomicStore = (*redisstore.Store)(nil)

func TestStoreOperations(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  func(*testing.T, *redisstore.Store, *miniredis.Miniredis)
	}{
		{
			name: "missing key",
			run: func(t *testing.T, store *redisstore.Store, _ *miniredis.Miniredis) {
				t.Helper()
				{
					value, ok, err := store.Get(context.Background(), "missing")
					if !assert.Falsef(t, err != nil || ok || value != "",
						"Get() = (%q, %t, %v), want (\"\", false, nil)", value, ok, err) {
						return
					}
				}

			},
		},
		{
			name: "put and get",
			run: func(t *testing.T, store *redisstore.Store, _ *miniredis.Miniredis) {
				t.Helper()
				{
					err := store.Put(context.Background(), "k", "v")
					if !assert.NoErrorf(t, err,
						"Put() error = %v", err) {
						return
					}
				}

				value, ok, err := store.Get(context.Background(), "k")
				if !assert.NoErrorf(t, err,
					"Get() error = %v", err) {
					return
				}
				if !assert.Falsef(t, !ok || value != "v",
					"Get() = (%q, %t), want (\"v\", true)", value, ok) {
					return
				}

			},
		},
		{
			name: "delete removes key",
			run: func(t *testing.T, store *redisstore.Store, _ *miniredis.Miniredis) {
				t.Helper()
				{
					err := store.Put(context.Background(), "k", "v")
					if !assert.NoErrorf(t, err,
						"Put() error = %v", err) {
						return
					}
				}
				{

					err := store.Delete(context.Background(), "k")
					if !assert.NoErrorf(t, err,
						"Delete() error = %v", err) {
						return
					}
				}
				{

					value, ok, err := store.Get(context.Background(), "k")
					if !assert.Falsef(t, err != nil || ok || value != "",
						"Get() after delete = (%q, %t, %v), want (\"\", false, nil)", value, ok, err) {
						return
					}
				}

			},
		},
		{
			name: "put without a ttl never expires",
			run: func(t *testing.T, store *redisstore.Store, server *miniredis.Miniredis) {
				t.Helper()
				require.NoError(t, store.Put(context.Background(), "k", "v"))
				server.FastForward(time.Minute + time.Second)
				value, ok, err := store.Get(context.Background(), "k")
				require.NoError(t, err)
				assert.True(t, ok, "a Put without a TTL never expires, as in mppx")
				assert.Equal(t, "v", value)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, err := miniredis.Run()
			if !assert.NoErrorf(t, err,
				"miniredis.Run() error = %v", err) {
				return
			}

			defer server.Close()

			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			defer client.Close()

			tt.run(t, redisstore.New(client), server)
		})
	}
}

func TestStoreTryClaimUsesAbsoluteDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server, err := miniredis.Run()
	require.NoError(t, err)
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	st := redisstore.New(client)

	// The Redis server's clock is an hour behind the verifier's. A TTL
	// derived from the verifier's clock would expire the key an hour before
	// expires by the server's clock; an absolute deadline does not.
	now := time.Now()
	server.SetTime(now.Add(-time.Hour))
	claimed, err := store.TryClaim(ctx, st, "k", now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Greater(t, server.TTL("k"), time.Hour)

	server.FastForward(time.Hour)
	_, found, err := st.Get(ctx, "k")
	require.NoError(t, err)
	assert.True(t, found, "the key must outlive the verifier's TTL estimate")
}

func TestStoreTryClaimWithoutEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	st := redisstore.New(client)

	// The Tempo charge verifier claims keys it keeps forever until mppx's
	// largest expiry, the largest JavaScript Date.
	never := time.UnixMilli(8_640_000_000_000_000)
	claimed, err := store.TryClaim(ctx, st, "k", never)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Zero(t, server.TTL("k"), "a claim kept forever has no Redis expiry, so volatile-* policies never evict it")
	server.FastForward(100 * 365 * 24 * time.Hour)
	claimed, err = store.TryClaim(ctx, st, "k", never)
	require.NoError(t, err)
	assert.False(t, claimed)
}

// noScripts is a go-redis hook that refuses EVAL and EVALSHA, as a Redis ACL
// without @scripting or a proxy that blocks scripts does.
type noScripts struct{}

func (noScripts) DialHook(next redis.DialHook) redis.DialHook { return next }

func (noScripts) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.HasPrefix(strings.ToLower(cmd.Name()), "eval") {
			err := errors.New("NOPERM scripting is not allowed")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}

func (noScripts) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestStoreTryClaimUnusedKeyRunsNoScript(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	client.AddHook(noScripts{})
	st := redisstore.New(client)
	// A key that holds a value goes through the compare-and-swap fallback,
	// which needs scripts.
	scripted := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { scripted.Close() })
	withScripts := redisstore.New(scripted)

	never := time.UnixMilli(8_640_000_000_000_000)
	for key, expires := range map[string]time.Time{
		"expiring":         time.Now().Add(time.Hour),
		"whole-second":     time.Unix(time.Now().Add(time.Hour).Unix(), 0),
		"never":            never,
		"after-mppx-limit": never.Add(time.Hour),
	} {
		claimed, err := store.TryClaim(ctx, st, key, expires)
		require.NoError(t, err, key)
		assert.True(t, claimed, key)
		claimed, err = store.TryClaim(ctx, withScripts, key, expires)
		require.NoError(t, err, key)
		assert.False(t, claimed, "a live claim refuses another, %s", key)
	}
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("expiring").Seconds(), 1.1)
	assert.InDelta(t, time.Hour.Seconds(), server.TTL("whole-second").Seconds(), 1.1)
	assert.Zero(t, server.TTL("never"))
	assert.Zero(t, server.TTL("after-mppx-limit"))
}

func TestStoreTryClaimNeverExpiresEarly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	st := redisstore.New(client)

	// A deadline 900 ms into a second: a whole-second EXAT truncated down
	// would drop the claim 900 ms early.
	now := time.Now()
	server.SetTime(now)
	expires := time.Unix(now.Unix()+60, 900*int64(time.Millisecond))
	claimed, err := store.TryClaim(ctx, st, "k", expires)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.GreaterOrEqual(t, server.TTL("k"), expires.Sub(now), "Redis keeps the claim at least until expires")
	assert.Less(t, server.TTL("k"), expires.Sub(now)+time.Second)
}

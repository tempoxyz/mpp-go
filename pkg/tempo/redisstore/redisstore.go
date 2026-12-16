// Package redisstore provides a Redis-backed store.Store (the key-value store
// every payment method shares, and the Tempo charge verifier's replay store),
// with every optional interface of package store: store.ExpiringStore,
// store.ExpiringPutStore and store.AtomicStore. It lives in its own package so
// that importing pkg/store or pkg/tempo does not link go-redis.
package redisstore

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/tempoxyz/mpp-go/pkg/internal/storecas"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Store implements store.Store, store.ExpiringStore, store.ExpiringPutStore
// and store.AtomicStore (and so tempo.Store) with Redis commands.
// It replaces tempo.RedisStore, which moved here.
type Store struct {
	client redis.Cmdable
	ttl    time.Duration
}

// New constructs a Redis-backed replay-protection store. It replaces
// tempo.NewRedisStore.
//
// When ttl is zero, stored values do not expire automatically. PutIfAbsent
// always keeps replay-protection keys persistent so used payment proofs and
// hashes cannot become valid again after a TTL window. Only PutIfAbsentUntil,
// which the Tempo charge verifier calls when configured with ExpireReplayKeys,
// stores keys that expire.
func New(client redis.Cmdable, ttl time.Duration) *Store {
	return &Store{client: client, ttl: ttl}
}

// Get loads a replay-protection value.
func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	value, err := s.client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// Put stores a replay-protection value, replacing any existing entry.
func (s *Store) Put(ctx context.Context, key, value string) error {
	return s.client.Set(ctx, key, value, s.ttl).Err()
}

// PutUntil stores a value, replacing any existing entry and its expiry, with
// SET EXAT, so Redis expires it at the absolute deadline expiresAt (rounded up
// to whole seconds) rather than after the store's ttl. It returns an error,
// storing nothing, when expiresAt is not in the future. It is mppx's put with
// ttlMs; call it through store.Put with store.PutOptions.TTL. EXAT requires
// Redis 6.2 or later.
func (s *Store) PutUntil(ctx context.Context, key, value string, expiresAt time.Time) error {
	if !expiresAt.After(time.Now()) {
		return errors.New("redisstore: PutUntil expiry must be in the future")
	}
	return s.client.SetArgs(ctx, key, value, redis.SetArgs{ExpireAt: roundUpToSecond(expiresAt)}).Err()
}

// roundUpToSecond rounds t up to EXAT's whole seconds, so a key never expires
// before t.
func roundUpToSecond(t time.Time) time.Time {
	deadline := t.Truncate(time.Second)
	if deadline.Before(t) {
		deadline = deadline.Add(time.Second)
	}
	return deadline
}

// PutIfAbsent stores a replay-protection value only when the key is unused.
func (s *Store) PutIfAbsent(ctx context.Context, key, value string) (bool, error) {
	return s.client.SetNX(ctx, key, value, 0).Result()
}

// PutIfAbsentUntil stores a replay-protection value only when the key is
// unused, with SET NX EXAT, so Redis expires it at the absolute deadline
// expiresAt rather than after a TTL measured with this process's clock. It
// stores nothing and returns false when expiresAt is not in the future.
// EXAT requires Redis 6.2 or later.
func (s *Store) PutIfAbsentUntil(ctx context.Context, key, value string, expiresAt time.Time) (bool, error) {
	if !expiresAt.After(time.Now()) {
		return false, nil
	}
	err := s.client.SetArgs(ctx, key, value, redis.SetArgs{Mode: "NX", ExpireAt: roundUpToSecond(expiresAt)}).Err()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// compareAndSwap applies a change to KEYS[1] only if it still holds the value
// Update read: ARGV[1] is "1" when it held ARGV[2] and "0" when it was
// missing (Redis drops expired keys, so they read as missing). ARGV[3] is
// "set" or "delete"; "set" writes ARGV[4], with a PX expiry of ARGV[5]
// milliseconds when it is positive. It returns 1 when it applied the change.
var compareAndSwap = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if ARGV[1] == '1' then
  if current ~= ARGV[2] then return 0 end
elseif current then
  return 0
end
if ARGV[3] == 'set' then
  if tonumber(ARGV[5]) > 0 then
    redis.call('SET', KEYS[1], ARGV[4], 'PX', ARGV[5])
  else
    redis.call('SET', KEYS[1], ARGV[4])
  end
else
  redis.call('DEL', KEYS[1])
end
return 1
`)

// readPrimary reads KEYS[1] with GET inside a script, so Update reads on the
// node that runs its compare-and-swap: a client that routes plain GETs to
// replicas (ReadOnly, RouteByLatency, RouteRandomly) could otherwise read a
// lagging replica on every attempt and conflict until it gives up.
var readPrimary = redis.NewScript(`return redis.call('GET', KEYS[1])`)

// Update atomically applies the Change fn computes from key's current value,
// mppx's AtomicStore.update. It reads key with a one-line GET script and
// commits with a Lua compare-and-swap, so both run on the key's primary, on
// one Redis node or a cluster (one key per script). When another writer changed key in between, it calls fn
// again on the new value, up to store.DefaultUpdateMaxAttempts times, and
// then fails with an error wrapping store.ErrUpdateConflict. ChangeSet writes
// the value as Put does, with the store's ttl and replacing any expiry. The
// client must allow EVAL and EVALSHA.
func (s *Store) Update(ctx context.Context, key string, fn store.UpdateFunc) error {
	ttl := "0"
	if s.ttl > 0 {
		ttl = strconv.FormatInt(max(s.ttl.Milliseconds(), 1), 10)
	}
	return storecas.Update(ctx, "redisstore", key, store.DefaultUpdateMaxAttempts,
		func(ctx context.Context) (string, bool, error) { return s.readPrimary(ctx, key) },
		func(ctx context.Context, current string, ok bool, change store.Change) (bool, error) {
			held, op := "0", "delete"
			if ok {
				held = "1"
			}
			if change.Op == store.ChangeSet {
				op = "set"
			}
			applied, err := compareAndSwap.Run(ctx, s.client, []string{key}, held, current, op, change.Value, ttl).Int()
			if err != nil {
				return false, err
			}
			return applied == 1, nil
		},
		fn)
}

// readPrimary loads key as Get does, through the readPrimary script.
func (s *Store) readPrimary(ctx context.Context, key string) (string, bool, error) {
	value, err := readPrimary.Run(ctx, s.client, []string{key}).Text()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// Delete removes a replay-protection value.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.client.Del(ctx, key).Err()
}

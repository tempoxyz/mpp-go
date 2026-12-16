// Package redisstore provides a Redis-backed store.Store (the key-value store
// every payment method shares, and the Tempo charge verifier's replay store),
// with every optional interface of package store: store.ExpiringStore,
// store.AtomicStore, store.Claimer and store.ClaimReleaser. It lives in its own
// package so that importing pkg/store or pkg/tempo does not link go-redis.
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

// updateLabel names the store in an *store.UpdateConflictError.
const updateLabel = "Redis store"

// Store implements store.Store, store.ExpiringStore, store.AtomicStore,
// store.Claimer and store.ClaimReleaser (and so tempo.Store) with Redis
// commands. It replaces tempo.RedisStore, which moved here.
type Store struct {
	client redis.Cmdable
	ttl    time.Duration
}

var (
	_ store.ExpiringStore = (*Store)(nil)
	_ store.AtomicStore   = (*Store)(nil)
	_ store.Claimer       = (*Store)(nil)
	_ store.ClaimReleaser = (*Store)(nil)
)

// New constructs a Redis-backed replay-protection store. It replaces
// tempo.NewRedisStore.
//
// ttl is the expiry of values Put without a TTL and of values Update writes;
// when it is zero they never expire. A Put with store.PutOptions.TTL uses that
// TTL instead. PutIfAbsent always keeps replay-protection keys persistent so
// used payment proofs and hashes cannot become valid again after a TTL window;
// PutIfAbsentUntil, which the Tempo charge verifier calls when configured with
// ExpireReplayKeys, and TryClaim store keys that expire at their deadline.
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

// Put stores a value, replacing any existing entry and its expiry, mppx's
// put. With store.PutOptions.TTL it is one SET with PX (the TTL rounded up to
// whole milliseconds), as mppx's PSETEX, so Redis drops the value when it
// expires; without one the value takes the store's ttl. It stores nothing
// for a negative TTL.
func (s *Store) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	now := time.Now()
	expiresAt, expires, err := store.PutExpiry(now, options)
	if err != nil {
		return err
	}
	ttl := s.ttl
	if expires {
		ttl = ceilMillis(expiresAt.Sub(now))
	}
	return s.client.Set(ctx, key, value, ttl).Err()
}

// ceilMillis rounds d up to whole milliseconds, PX's unit, so a value never
// expires early.
func ceilMillis(d time.Duration) time.Duration {
	if rounded := d.Truncate(time.Millisecond); rounded < d {
		return rounded + time.Millisecond
	}
	return d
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

// TryClaim records the store.ReplayMarker for expires and owner at key,
// mppx's tryClaim; call it through store.TryClaim. A key that is unused is
// claimed with one SET NX PXAT (in a script), so Redis drops the claim at expires (rounded
// up to the millisecond). When the key holds a value, it falls back to the
// compare-and-swap Update mppx's tryClaim uses, which replaces only a marker
// whose expires has passed (one an mppx server or Update left without a Redis
// expiry) and keeps the new claim until expires. PXAT requires Redis 6.2 or
// later.
func (s *Store) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	if !expires.After(time.Now()) {
		return false, nil
	}
	marker, err := store.NewReplayMarker(expires, owner...)
	if err != nil {
		return false, err
	}
	at := strconv.FormatInt(pxat(expires), 10)
	err = claimIfAbsent.Run(ctx, s.client, []string{key}, marker, at).Err()
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, redis.Nil) {
		return false, err
	}
	result, err := s.update(ctx, key, at, store.ClaimUpdate(expires, owner...))
	if err != nil {
		return false, err
	}
	claimed, _ := result.(bool)
	return claimed, nil
}

// ReleaseClaim deletes key only while it holds a store.ReplayMarker whose
// owner is owner, in one compare-and-swap Update, mppx's releaseClaim; call
// it through store.ReleaseClaim.
func (s *Store) ReleaseClaim(ctx context.Context, key, owner string) error {
	_, err := s.Update(ctx, key, store.ReleaseUpdate(owner))
	return err
}

// claimIfAbsent sets KEYS[1] to ARGV[1] with SET NX PXAT ARGV[2], returning
// nil when the key holds a value. It is a script because redis.Cmdable's
// SetArgs only sets whole-second EXAT deadlines.
var claimIfAbsent = redis.NewScript(`return redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PXAT', ARGV[2])`)

// pxat returns t in Unix milliseconds rounded up, PXAT's unit, so a key never
// expires before t.
func pxat(t time.Time) int64 {
	ms := t.UnixMilli()
	if time.UnixMilli(ms).Before(t) {
		ms++
	}
	return ms
}

// compareAndSwap applies a change to KEYS[1] only if it still holds the value
// Update read: ARGV[1] is "1" when it held ARGV[2] and "0" when it was
// missing (Redis drops expired keys, so they read as missing). ARGV[3] is
// "set" or "delete"; "set" writes ARGV[4], with a PX expiry of ARGV[5]
// milliseconds when it is positive, or else a PXAT expiry of ARGV[6] Unix
// milliseconds when that is positive. It returns 1 when it applied the
// change.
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
  elseif tonumber(ARGV[6]) > 0 then
    redis.call('SET', KEYS[1], ARGV[4], 'PXAT', ARGV[6])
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

// Update atomically applies the Change fn computes from key's current value
// and returns its Result, mppx's AtomicStore.update. It reads key with a
// one-line GET script and commits with a Lua compare-and-swap, so both run on
// the key's primary, on one Redis node or a cluster (one key per script).
// When another writer changed key in between, it calls fn again on the new
// value after a jittered backoff, up to store.DefaultUpdateMaxAttempts times,
// and then fails with a *store.UpdateConflictError. ChangeSet writes the value
// as Put without a TTL does, with the store's ttl and replacing any expiry.
// The client must allow EVAL and EVALSHA.
func (s *Store) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	return s.update(ctx, key, "0", fn)
}

// update runs Update, writing ChangeSet values with a PXAT expiry of at
// (Unix milliseconds) instead of the store's ttl when at is not "0".
func (s *Store) update(ctx context.Context, key, at string, fn store.UpdateFunc) (any, error) {
	ttl := "0"
	if s.ttl > 0 && at == "0" {
		ttl = strconv.FormatInt(max(s.ttl.Milliseconds(), 1), 10)
	}
	return storecas.Update(ctx, updateLabel, key, store.DefaultUpdateMaxAttempts,
		func(ctx context.Context) (string, bool, error) { return s.readPrimary(ctx, key) },
		func(ctx context.Context, current string, ok bool, change store.Change) (bool, error) {
			held, op := "0", "delete"
			if ok {
				held = "1"
			}
			if change.Op == store.ChangeSet {
				op = "set"
			}
			applied, err := compareAndSwap.Run(ctx, s.client, []string{key}, held, current, op, change.Value, ttl, at).Int()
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

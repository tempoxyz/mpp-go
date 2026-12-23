// Package redisstore provides a Redis-backed store.Store (the key-value store
// every payment method shares, and the Tempo charge verifier's replay store),
// with every optional interface of package store: store.AtomicStore,
// store.Claimer and store.ClaimReleaser. It lives in its own
// package so that importing pkg/store or pkg/tempo does not link go-redis.
package redisstore

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/tempoxyz/mpp-go/internal/expiring"
	"github.com/tempoxyz/mpp-go/pkg/internal/storecas"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

// updateLabel names the store in an *store.UpdateConflictError.
const updateLabel = "Redis store"

// Store implements store.Store, store.AtomicStore, store.Claimer and
// store.ClaimReleaser (and so tempo.AtomicStore) with Redis commands. It
// replaces tempo.RedisStore, which moved here.
type Store struct {
	client redis.Cmdable
}

var (
	_ store.AtomicStore   = (*Store)(nil)
	_ store.Claimer       = (*Store)(nil)
	_ store.ClaimReleaser = (*Store)(nil)
)

// New constructs a Redis-backed store, mppx's Store.redis.
//
// As in mppx, a value never expires unless it is Put with
// store.PutOptions.TTL; claims made with store.TryClaim expire at their
// deadline. Replay keys written by earlier releases (with SET NX, kept
// forever or until a SET EXAT deadline) still block claims.
func New(client redis.Cmdable) *Store {
	return &Store{client: client}
}

// Get loads a value, mppx's get on Store.redis: an "mppx:expiring" record
// (written by a Put with a TTL, here or by mppx) reads as its value, and as
// missing once it has expired; a store.ReplayMarker reads as missing once its
// expires has passed; any other value, including one written before records
// existed, reads as stored.
func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	stored, err := s.client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value, ok := unwrap(stored, time.Now())
	return value, ok, nil
}

// unwrap reads a stored value as Get returns it. A ReplayMarker whose
// expires has passed is missing, as in MemoryStore and sqlstore: TryClaim's
// EXAT deadline is rounded up to the second, so Redis may still hold it.
func unwrap(stored string, now time.Time) (string, bool) {
	value, ok := expiring.Unwrap(stored, now)
	if !ok {
		return "", false
	}
	if expiresAt, isMarker := store.MarkerExpiry(value); isMarker && !expiresAt.After(now) {
		return "", false
	}
	return value, true
}

// Put stores a value, replacing any existing entry and its expiry, mppx's
// put on Store.redis. With store.PutOptions.TTL it stores mppx's
// "mppx:expiring" record, {"expires":<Unix ms>,"type":"mppx:expiring","value":<value>}
// (value embedded as JSON; a value that is not JSON is stored as is), with
// one SET PX (the TTL rounded up to whole milliseconds), as mppx's PSETEX, so
// Redis drops it when it expires and mppx servers sharing the database read
// it. A Put whose context carries the Tempo charge's own-expiry marker (mppx's
// ownExpiry, for a value that records its own expiry) sets only the PX expiry
// and stores the value as written. Without a TTL the value never expires; a
// value of that record's own shape is stored inside a record that never
// expires, so it reads back as written. It stores nothing for a negative TTL.
func (s *Store) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	now := time.Now()
	expiresAt, expires, err := store.PutExpiry(now, options)
	if err != nil {
		return err
	}
	if !expires {
		return s.client.Set(ctx, key, expiring.Escape(value), 0).Err()
	}
	stored := expiring.Escape(value)
	if !expiring.OwnExpiry(ctx) {
		stored, _ = expiring.Record(value, pxat(expiresAt))
	}
	return s.client.Set(ctx, key, stored, ceilMillis(expiresAt.Sub(now))).Err()
}

// ceilMillis rounds d up to whole milliseconds, PX's unit, so a value never
// expires early.
func ceilMillis(d time.Duration) time.Duration {
	if rounded := d.Truncate(time.Millisecond); rounded < d {
		return rounded + time.Millisecond
	}
	return d
}

// TryClaim records the store.ReplayMarker for expires and owner at key,
// mppx's tryClaim; call it through store.TryClaim. A key that is unused is
// claimed with one plain SET NX command, no script. A claim that expires gets
// an EXAT deadline (rounded up to the second; Redis 6.2 or later), so
// Redis never drops it before expires. A claim kept forever (expires at or after mppx's
// largest expiry, the Tempo charge's deadline for keys it never releases) gets
// no Redis expiry, as a value Put without a TTL: volatile-* eviction policies
// never evict it, and it works on any Redis version. When the key holds a
// value, it falls back to the compare-and-swap Update mppx's tryClaim uses,
// which replaces only a marker or an "mppx:expiring" record whose expires has
// passed (one an mppx server or Update left without a Redis expiry) and keeps
// the new claim until expires; that fallback needs EVAL, as Update does.
func (s *Store) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	if !expires.After(time.Now()) {
		return false, nil
	}
	marker, err := store.NewReplayMarker(expires, owner...)
	if err != nil {
		return false, err
	}
	ms, at := pxat(expires), "0"
	if ms >= expiring.Never {
		claimed, err := s.client.SetNX(ctx, key, marker, 0).Result()
		if err != nil || claimed {
			return claimed, err
		}
	} else {
		at = strconv.FormatInt(ms, 10)
		// go-redis's SetArgs ExpireAt sends EXAT in whole seconds, so the
		// deadline is rounded up to the next second: Redis never drops the
		// claim before expires, and a marker that lapsed but is still held
		// for the rest of that second is replaced by the fallback below.
		err = s.client.SetArgs(ctx, key, marker, redis.SetArgs{Mode: "NX", ExpireAt: exat(ms)}).Err()
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, redis.Nil) {
			return false, err
		}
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

// pxat returns t in Unix milliseconds rounded up, PXAT's unit, so a key never
// expires before t.
func pxat(t time.Time) int64 {
	ms := t.UnixMilli()
	if time.UnixMilli(ms).Before(t) {
		ms++
	}
	return ms
}

// exat returns ms (Unix milliseconds) rounded up to a whole second, EXAT's
// unit, so a key never expires before ms.
func exat(ms int64) time.Time {
	sec := ms / 1000
	if ms%1000 != 0 {
		sec++
	}
	return time.Unix(sec, 0)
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
// and returns its Result, mppx's AtomicStore.update. fn sees values as Get
// returns them (an expired "mppx:expiring" record or a lapsed
// store.ReplayMarker is missing). It reads key with a
// one-line GET script and commits with a Lua compare-and-swap, so both run on
// the key's primary, on one Redis node or a cluster (one key per script).
// When another writer changed key in between, it calls fn again on the new
// value after a jittered backoff, up to store.DefaultUpdateMaxAttempts times,
// and then fails with a *store.UpdateConflictError. ChangeSet writes the value
// as Put without a TTL does: it never expires, replacing any expiry. The
// client must allow EVAL and EVALSHA.
func (s *Store) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	return s.update(ctx, key, "0", fn)
}

// update runs Update, writing ChangeSet values with a PXAT expiry of at
// (Unix milliseconds) when at is not "0".
func (s *Store) update(ctx context.Context, key, at string, fn store.UpdateFunc) (any, error) {
	// The stored value the last read returned, which the compare-and-swap
	// matches; fn sees it unwrapped. storecas calls read and swap in turn.
	var (
		raw   string
		found bool
	)
	return storecas.Update(ctx, updateLabel, key, store.DefaultUpdateMaxAttempts,
		func(ctx context.Context) (string, bool, error) {
			var err error
			raw, found, err = s.readPrimary(ctx, key)
			if err != nil || !found {
				return "", false, err
			}
			value, ok := unwrap(raw, time.Now())
			return value, ok, nil
		},
		func(ctx context.Context, _ string, _ bool, change store.Change) (bool, error) {
			held, op := "0", "delete"
			if found {
				held = "1"
			}
			if change.Op == store.ChangeSet {
				op = "set"
			}
			applied, err := compareAndSwap.Run(ctx, s.client, []string{key}, held, raw, op, expiring.Escape(change.Value), "0", at).Int()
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

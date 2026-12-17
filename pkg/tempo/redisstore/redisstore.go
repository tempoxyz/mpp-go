// Package redisstore provides a Redis-backed replay-protection store for the
// Tempo charge verifier (tempo.Store and tempo.ExpiringStore). It lives in its
// own package so that importing pkg/tempo does not link go-redis.
package redisstore

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store implements tempo.Store, tempo.ExpiringStore and tempo.ExpiringPutStore
// with Redis commands.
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
// storing nothing, when expiresAt is not in the future. EXAT requires Redis
// 6.2 or later.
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

// Delete removes a replay-protection value.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.client.Del(ctx, key).Err()
}

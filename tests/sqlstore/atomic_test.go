package sqlstore_test

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/internal/expiring"
	"github.com/tempoxyz/mpp-go/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo/sqlstore"
)

var _ storetest.Store = (*sqlstore.Store)(nil)

func TestStoreContract(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			storetest.Run(t, func(t *testing.T) (storetest.Store, storetest.Elapse) {
				db, table := b.open(t)
				st, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table})
				require.NoError(t, err)
				return st, storetest.Sleep
			})
		})
	}
}

func TestStoreLegacyClaims(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			storetest.RunLegacyClaims(t, func(t *testing.T) (store.AtomicStore, storetest.Seed, storetest.Elapse) {
				db, table := b.open(t)
				st, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table})
				require.NoError(t, err)
				// Earlier releases' PutIfAbsent inserted the value with a NULL
				// expires, and PutIfAbsentUntil with its deadline.
				seed := func(t *testing.T, key, value string, expiresAt time.Time) {
					var expires any
					if !expiresAt.IsZero() {
						expires = millis(expiresAt)
					}
					createTable(t, st)
					_, err := db.ExecContext(context.Background(),
						"INSERT INTO "+table+" (key, value, expires) VALUES ($1, $2, $3)", key, value, expires)
					require.NoError(t, err)
				}
				return st, seed, storetest.Sleep
			})
		})
	}
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		insertExpired(t, st, db, table, "k", "lapsed")
		var present bool
		require.NoError(t, update(ctx, st, "k", func(_ string, ok bool) (store.Change, error) {
			present = ok
			return store.Change{Op: store.ChangeSet, Value: "fresh"}, nil
		}))
		assert.False(t, present, "an expired entry is missing to the callback")
		value, ok, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "fresh", value, "ChangeSet replaces an expired entry")

		// ChangeSet replaces a live claim's expiry, as Put does.
		insertExpiredAt(t, st, db, table, "live", "claim", time.Now().Add(time.Hour))
		require.NoError(t, update(ctx, st, "live", func(current string, ok bool) (store.Change, error) {
			assert.True(t, ok)
			assert.Equal(t, "claim", current)
			return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
		}))
		var expires sql.NullFloat64
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT expires FROM "+table+" WHERE key = $1", "live").Scan(&expires))
		assert.False(t, expires.Valid)

		// A delete of an expired entry deletes nothing live.
		insertExpired(t, st, db, table, "gone", "lapsed")
		require.NoError(t, update(ctx, st, "gone", func(_ string, ok bool) (store.Change, error) {
			assert.False(t, ok)
			return store.Change{Op: store.ChangeDelete}, nil
		}))
		_, ok, err = st.Get(ctx, "gone")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		require.NoError(t, st.Put(ctx, "k", "0"))
		calls := 0
		_, err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
			calls++
			// Another writer changes the key before every commit.
			require.NoError(t, st.Put(ctx, "k", strconv.Itoa(calls)))
			return store.Change{Op: store.ChangeDelete}, nil
		})
		var conflict *store.UpdateConflictError
		require.ErrorAs(t, err, &conflict)
		assert.EqualError(t, err, `SQL store update of "k" conflicted 32 times.`, "mppx's message")
		assert.Equal(t, store.DefaultUpdateMaxAttempts, calls)
		value, ok, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, strconv.Itoa(calls), value)
	})
}

func TestStoreUpdateMatchesTheExpiryItRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		insertExpiredAt(t, st, db, table, "k", "claim", time.Now().Add(time.Hour))
		calls := 0
		require.NoError(t, update(ctx, st, "k", func(current string, ok bool) (store.Change, error) {
			calls++
			if calls == 1 {
				// Another writer replaces the entry with the same value and a
				// new expiry, as a claim made after the entry expired would.
				_, err := db.ExecContext(ctx, "UPDATE "+table+" SET expires = $1 WHERE key = $2",
					millis(time.Now().Add(2*time.Hour)), "k")
				require.NoError(t, err)
			}
			return store.Change{Op: store.ChangeSet, Value: "next"}, nil
		}))
		assert.Equal(t, 2, calls, "a row whose expiry changed since the read is a conflict")
		value, _, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "next", value)
	})
}

// update runs s.Update, dropping its result.
func update(ctx context.Context, s store.AtomicStore, key string, fn store.UpdateFunc) error {
	_, err := s.Update(ctx, key, fn)
	return err
}

// expiresColumn reads key's expires column.
func expiresColumn(t *testing.T, st *sqlstore.Store, db *sql.DB, table string, key string) sql.NullFloat64 {
	t.Helper()
	var expires sql.NullFloat64
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT expires FROM "+table+" WHERE key = $1", key).Scan(&expires))
	return expires
}

func TestStorePutWithTTLWritesExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		expiresAt := time.Now().Add(time.Hour)
		require.NoError(t, st.Put(ctx, "k", "v", store.PutOptions{TTL: time.Hour}))
		expires := expiresColumn(t, st, db, table, "k")
		require.True(t, expires.Valid)
		assert.InDelta(t, millis(expiresAt), expires.Float64, float64(time.Minute.Milliseconds()))
	})
}

func TestStoreExpiresMirrorsReplayMarkers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		const marker = `{"expires":9000000000000,"type":"mppx:replay"}`
		require.NoError(t, st.Put(ctx, "put", marker))
		assert.Equal(t, sql.NullFloat64{Float64: 9e12, Valid: true}, expiresColumn(t, st, db, table, "put"), "Put mirrors a marker's expiry, as mppx's expiresOf")
		require.NoError(t, update(ctx, st, "update", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: marker}, nil
		}))
		assert.Equal(t, sql.NullFloat64{Float64: 9e12, Valid: true}, expiresColumn(t, st, db, table, "update"), "so does Update")
		require.NoError(t, st.Put(ctx, "ttl", marker, store.PutOptions{TTL: time.Hour}))
		assert.Less(t, expiresColumn(t, st, db, table, "ttl").Float64, 9e12, "a TTL wins over the marker's expiry")
		require.NoError(t, st.Put(ctx, "put", "plain"))
		assert.False(t, expiresColumn(t, st, db, table, "put").Valid, "any other value never expires")
	})
}

func TestStoreMaxAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			db, table := b.open(t)
			st, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table, MaxAttempts: 3})
			require.NoError(t, err)
			calls := 0
			_, err = st.Update(ctx, "k", func(string, bool) (store.Change, error) {
				calls++
				require.NoError(t, st.Put(ctx, "k", strconv.Itoa(calls)))
				return store.Change{Op: store.ChangeSet, Value: "mine"}, nil
			})
			assert.EqualError(t, err, `SQL store update of "k" conflicted 3 times.`)
			assert.Equal(t, 3, calls)
		})
	}
}

func TestStorePutWithOwnExpiryStoresValueAsIs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		value := "{\"expires\":1,\"type\":\"mppx:settled\"}"
		require.NoError(t, st.Put(expiring.WithOwnExpiry(ctx), "k", value, store.PutOptions{TTL: time.Hour}))
		var stored string
		var expires sql.NullFloat64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT value, expires FROM "+table+" WHERE key = $1", "k").Scan(&stored, &expires))
		assert.Equal(t, value, stored, "a value that records its own expiry is stored unwrapped")
		assert.True(t, expires.Valid, "the expires column still holds its TTL")
	})
}

func TestStoreTryClaimReplacesExpiredRecordWithoutExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		expired := "{\"expires\":1,\"type\":\"mppx:expiring\",\"value\":\"old\"}"
		live, _ := expiring.Record("\"live\"", time.Now().Add(time.Hour).UnixMilli())
		createTable(t, st)
		for key, value := range map[string]string{"expired": expired, "live": live} {
			_, err := db.ExecContext(ctx, "INSERT INTO "+table+" (key, value, expires) VALUES ($1, $2, NULL)", key, value)
			require.NoError(t, err)
		}

		claimed, err := store.TryClaim(ctx, st, "expired", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed, "an expired record reads as missing, so the key is unused")
		value, found, err := st.Get(ctx, "expired")
		require.NoError(t, err)
		assert.True(t, found)
		_, isMarker := store.MarkerExpiry(value)
		assert.True(t, isMarker, "the claim replaced the record")
		var expires sql.NullFloat64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT expires FROM "+table+" WHERE key = $1", "expired").Scan(&expires))
		assert.True(t, expires.Valid, "the replacement keeps the claim's expiry")

		claimed, err = store.TryClaim(ctx, st, "live", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed, "a live record keeps the key")
		value, found, err = st.Get(ctx, "live")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "\"live\"", value)
	})
}

func TestStoreTryClaimJudgesTheStoredValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		lapsedMarker, err := store.NewReplayMarker(time.Now().Add(20 * time.Millisecond))
		require.NoError(t, err)
		lapsedRecord, _ := expiring.Record("\"old\"", time.Now().Add(-time.Minute).UnixMilli())
		liveMarker, err := store.NewReplayMarker(time.Now().Add(time.Hour))
		require.NoError(t, err)
		createTable(t, st)
		later := millis(time.Now().Add(time.Hour))
		for key, value := range map[string]string{"marker": lapsedMarker, "record": lapsedRecord, "live": liveMarker} {
			_, err := db.ExecContext(ctx, "INSERT INTO "+table+" (key, value, expires) VALUES ($1, $2, $3)", key, value, later)
			require.NoError(t, err)
		}
		time.Sleep(50 * time.Millisecond)

		for _, key := range []string{"marker", "record"} {
			claimed, err := store.TryClaim(ctx, st, key, time.Now().Add(time.Hour))
			require.NoError(t, err)
			assert.True(t, claimed, "%s: a value past its own expiry frees the key although the column is later", key)
		}
		claimed, err := store.TryClaim(ctx, st, "live", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed, "a live claim keeps the key")
	})
}

package sqlstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/tempoxyz/mpp-go/pkg/tempo/sqlstore"
)

// postgresDSNEnv names the environment variable with a Postgres DSN to also
// run the tests against, such as postgres://postgres:pg@localhost:5432/mpp_go.
// Without it, the tests run on SQLite only.
const postgresDSNEnv = "MPP_TEST_POSTGRES_DSN"

var tableCounter atomic.Int64

type backend struct {
	name    string
	dialect sqlstore.Dialect
	// open returns a database and a table name no other test uses.
	open func(t *testing.T) (*sql.DB, string)
}

func backends(t *testing.T) []backend {
	t.Helper()
	list := []backend{{
		name:    "sqlite",
		dialect: sqlstore.SQLite,
		open: func(t *testing.T) (*sql.DB, string) {
			t.Helper()
			path := filepath.Join(t.TempDir(), "store.db")
			db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })
			// WAL mode persists for the file. Set it once before concurrent
			// connections race to claim keys, not on every connection open.
			var mode string
			require.NoError(t, db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode))
			require.Equal(t, "wal", mode)
			return db, sqlstore.DefaultTable
		},
	}}
	if dsn := os.Getenv(postgresDSNEnv); dsn != "" {
		list = append(list, backend{
			name:    "postgres",
			dialect: sqlstore.Postgres,
			open: func(t *testing.T) (*sql.DB, string) {
				t.Helper()
				db, err := sql.Open("pgx", dsn)
				require.NoError(t, err)
				table := fmt.Sprintf("mpp_go_sqlstore_test_%d_%d", os.Getpid(), tableCounter.Add(1))
				t.Cleanup(func() {
					db.Exec("DROP TABLE IF EXISTS " + table)
					db.Close()
				})
				return db, table
			},
		})
	}
	return list
}

// forEachBackend runs fn once per backend, with a fresh store.
func forEachBackend(t *testing.T, fn func(t *testing.T, store *sqlstore.Store, db *sql.DB, table string)) {
	t.Helper()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			db, table := b.open(t)
			store, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table})
			require.NoError(t, err)
			fn(t, store, db, table)
		})
	}
}

// insertExpired writes key with an expiry in the past, as a claim that has
// lapsed.
func insertExpired(t *testing.T, store *sqlstore.Store, db *sql.DB, table, key, value string) {
	t.Helper()
	insertExpiredAt(t, store, db, table, key, value, time.Now().Add(-time.Second))
}

// insertExpiredAt writes key with the expiry expiresAt, in milliseconds since
// the Unix epoch as the store writes it. The SQLite and Postgres drivers both
// bind $1, $2, ... positionally.
func insertExpiredAt(t *testing.T, store *sqlstore.Store, db *sql.DB, table, key, value string, expiresAt time.Time) {
	t.Helper()
	// Get creates the table.
	_, _, err := store.Get(context.Background(), key)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(),
		"INSERT INTO "+table+" (key, value, expires) VALUES ($1, $2, $3)",
		key, value, float64(expiresAt.UnixMicro())/1000)
	require.NoError(t, err)
}

func TestNew(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	for _, table := range []string{"", "mppx_store", "_x1", "main.mppx_store"} {
		_, err := sqlstore.New(db, sqlstore.SQLite, sqlstore.Options{Table: table})
		assert.NoErrorf(t, err, "table %q", table)
	}
	for _, table := range []string{"1x", "a-b", "a.b.c", "x; DROP TABLE y", "x y", ".x", "x."} {
		_, err := sqlstore.New(db, sqlstore.SQLite, sqlstore.Options{Table: table})
		assert.ErrorContainsf(t, err, "invalid table name", "table %q", table)
	}
	_, err = sqlstore.New(db, sqlstore.SQLite, sqlstore.Options{PurgeGrace: -time.Second})
	assert.ErrorContains(t, err, "negative PurgeGrace")
	_, err = sqlstore.New(db, sqlstore.Dialect(0), sqlstore.Options{})
	assert.ErrorContains(t, err, "unknown dialect")
	_, err = sqlstore.New(nil, sqlstore.SQLite, sqlstore.Options{})
	assert.Error(t, err)
	for _, typedNil := range []sqlstore.DB{(*sql.DB)(nil), (*sql.Conn)(nil), (*sql.Tx)(nil)} {
		_, err = sqlstore.New(typedNil, sqlstore.SQLite, sqlstore.Options{})
		assert.ErrorContainsf(t, err, "nil DB", "%T", typedNil)
	}
}

func TestStoreOperations(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, _ *sql.DB, _ string) {
		ctx := context.Background()

		value, ok, err := store.Get(ctx, "missing")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, value)

		require.NoError(t, store.Put(ctx, "k", `{"a":1}`))
		value, ok, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, `{"a":1}`, value)

		require.NoError(t, store.Put(ctx, "k", "replaced"))
		value, _, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "replaced", value)

		inserted, err := store.PutIfAbsent(ctx, "once", "first")
		require.NoError(t, err)
		assert.True(t, inserted)
		inserted, err = store.PutIfAbsent(ctx, "once", "second")
		require.NoError(t, err)
		assert.False(t, inserted)
		value, _, err = store.Get(ctx, "once")
		require.NoError(t, err)
		assert.Equal(t, "first", value)

		require.NoError(t, store.Delete(ctx, "k"))
		_, ok, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
		require.NoError(t, store.Delete(ctx, "k"), "deleting a missing key is not an error")
	})
}

func TestStorePutIfAbsentUntil(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, _ *sql.DB, _ string) {
		ctx := context.Background()

		ok, err := store.PutIfAbsentUntil(ctx, "k", "v", time.Now().Add(-time.Second))
		require.NoError(t, err)
		assert.False(t, ok, "an expiry in the past must not claim")
		_, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, found)

		// The window leaves room for a slow backend under -race: a claim
		// whose expiry passed before the insert ran would not be made.
		until := time.Now().Add(time.Second)
		ok, err = store.PutIfAbsentUntil(ctx, "k", "v", until)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = store.PutIfAbsentUntil(ctx, "k", "other", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, ok, "an unexpired claim must not be replaced")
		ok, err = store.PutIfAbsent(ctx, "k", "other")
		require.NoError(t, err)
		assert.False(t, ok, "PutIfAbsent must respect an unexpired claim")
		value, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "v", value)

		time.Sleep(time.Until(until) + 50*time.Millisecond)
		_, found, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, found, "Get must report an expired claim as missing")
		ok, err = store.PutIfAbsentUntil(ctx, "k", "again", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, ok, "an expired claim can be claimed again")
		value, _, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "again", value)
	})
}

func TestStorePutIfAbsentReplacesExpiredClaim(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, db *sql.DB, table string) {
		ctx := context.Background()
		insertExpired(t, store, db, table, "k", "stale")

		ok, err := store.PutIfAbsent(ctx, "k", "persistent")
		require.NoError(t, err)
		assert.True(t, ok)

		// The new entry never expires.
		ok, err = store.PutIfAbsentUntil(ctx, "k", "other", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, ok)
		value, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "persistent", value)
	})
}

func TestStorePutClearsExpiry(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, db *sql.DB, table string) {
		ctx := context.Background()
		insertExpired(t, store, db, table, "k", "stale")
		require.NoError(t, store.Put(ctx, "k", "kept"))
		value, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "kept", value)
		ok, err := store.PutIfAbsentUntil(ctx, "k", "v", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, ok, "Put's entry never expires")
	})
}

func TestStorePurgeExpired(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, db *sql.DB, table string) {
		ctx := context.Background()
		require.NoError(t, store.Put(ctx, "permanent", "1"))
		ok, err := store.PutIfAbsentUntil(ctx, "live", "2", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		insertExpiredAt(t, store, db, table, "stale", "3", time.Now().Add(-sqlstore.DefaultPurgeGrace-time.Minute))
		// Expired, but within the grace period that covers clock skew between
		// processes: PurgeExpired keeps it, Get reports it missing.
		insertExpired(t, store, db, table, "recent", "4")

		n, err := store.PurgeExpired(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(1), n)
		_, found, err := store.Get(ctx, "recent")
		require.NoError(t, err)
		assert.False(t, found)
		var count int
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE key = $1", "recent").Scan(&count))
		assert.Equal(t, 1, count, "an entry within the grace period is kept")
		for key, want := range map[string]string{"permanent": "1", "live": "2"} {
			value, found, err := store.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, found, key)
			assert.Equal(t, want, value)
		}
		n, err = store.PurgeExpired(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(0), n)
	})
}

func TestStoreConcurrentClaims(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db, table := b.open(t)

			// Several stores, as in several processes, share the table and
			// create it concurrently.
			const workers = 16
			stores := make([]*sqlstore.Store, workers)
			for i := range stores {
				store, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table})
				require.NoError(t, err)
				stores[i] = store
			}

			for round, expired := range []bool{false, true} {
				key := fmt.Sprintf("claim-%d", round)
				if expired {
					insertExpired(t, stores[0], db, table, key, "stale")
				}
				var wins atomic.Int64
				var wg sync.WaitGroup
				errs := make(chan error, workers)
				for i, store := range stores {
					wg.Add(1)
					go func() {
						defer wg.Done()
						var ok bool
						var err error
						if i%2 == 0 {
							ok, err = store.PutIfAbsentUntil(ctx, key, fmt.Sprint(i), time.Now().Add(time.Hour))
						} else {
							ok, err = store.PutIfAbsent(ctx, key, fmt.Sprint(i))
						}
						if err != nil {
							errs <- err
						}
						if ok {
							wins.Add(1)
						}
					}()
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err)
				}
				assert.Equalf(t, int64(1), wins.Load(), "round %d: exactly one claim must win", round)
			}
		})
	}
}

func TestStoreCustomTable(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db, table := b.open(t)
			schema := "main"
			if b.dialect == sqlstore.Postgres {
				schema = "public"
			}
			table = schema + "." + table + "_custom"
			t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })

			store, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table})
			require.NoError(t, err)
			require.NoError(t, store.Put(ctx, "k", "v"))

			var value string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT value FROM "+table+" WHERE key = $1", "k").Scan(&value))
			assert.Equal(t, "v", value)
		})
	}
}

func TestStoreSkipCreateTable(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db, table := b.open(t)
			table += "_migrated"
			t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })

			store, err := sqlstore.New(db, b.dialect, sqlstore.Options{Table: table, SkipCreateTable: true})
			require.NoError(t, err)
			_, _, err = store.Get(ctx, "k")
			require.Error(t, err, "the table must not be created")
			assert.True(t, strings.Contains(strings.ToLower(err.Error()), "no such table") ||
				strings.Contains(err.Error(), "does not exist"), err.Error())

			_, err = db.ExecContext(ctx, "CREATE TABLE "+table+
				" (key TEXT PRIMARY KEY, value TEXT NOT NULL, expires DOUBLE PRECISION)")
			require.NoError(t, err)
			ok, err := store.PutIfAbsent(ctx, "k", "v")
			require.NoError(t, err)
			assert.True(t, ok)
		})
	}
}

func TestStorePutUntil(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, store *sqlstore.Store, db *sql.DB, table string) {
		ctx := context.Background()

		require.Error(t, store.PutUntil(ctx, "k", "v", time.Now().Add(-time.Second)))
		_, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, found)

		require.NoError(t, store.Put(ctx, "k", "old"))
		until := time.Now().Add(time.Second)
		require.NoError(t, store.PutUntil(ctx, "k", "v", until))
		value, found, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "v", value)
		var expires sql.NullFloat64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT expires FROM "+table+" WHERE key = $1", "k").Scan(&expires))
		assert.True(t, expires.Valid, "the expiry is written to the expires column")
		ok, err := store.PutIfAbsent(ctx, "k", "other")
		require.NoError(t, err)
		assert.False(t, ok, "PutIfAbsent must respect a live value")

		time.Sleep(time.Until(until) + 50*time.Millisecond)
		_, found, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, found, "Get must report an expired value as missing")
		ok, err = store.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, ok, "a key whose value expired can be claimed")

		// A later Put replaces the expiry.
		require.NoError(t, store.PutUntil(ctx, "p", "first", time.Now().Add(time.Hour)))
		require.NoError(t, store.Put(ctx, "p", "second"))
		require.NoError(t, db.QueryRowContext(ctx, "SELECT expires FROM "+table+" WHERE key = $1", "p").Scan(&expires))
		assert.False(t, expires.Valid)
	})
}

// Package sqlstore provides a SQL-backed store.Store (the key-value store every
// payment method shares, and the Tempo charge verifier's replay store) with
// every optional interface of package store (store.ExpiringStore,
// store.ExpiringPutStore and store.AtomicStore) on database/sql, for
// Postgres and SQLite 3.35 or later. It lives in its own package and imports no
// driver: pass a database opened with the driver of your choice.
//
// Values live in one table (mppx_store by default, as in mppx's Store.sql) with
// the columns key TEXT PRIMARY KEY, value TEXT NOT NULL and expires DOUBLE
// PRECISION (milliseconds since the Unix epoch, or NULL for entries that never
// expire). Every write is a single statement, so the store needs no
// transactions and stays atomic across processes sharing the database; Update
// commits with a compare-and-swap statement, as mppx's Store.sql does.
package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/storecas"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

// DefaultTable is the table New uses when Options.Table is empty.
const DefaultTable = "mppx_store"

// DefaultPurgeGrace is how long PurgeExpired keeps an entry after its expiry
// when Options.PurgeGrace is zero.
const DefaultPurgeGrace = time.Hour

// Dialect selects the SQL placeholder style.
type Dialect int

const (
	// Postgres numbers placeholders ($1, $2, ...).
	Postgres Dialect = iota + 1
	// SQLite uses ? placeholders. It needs SQLite 3.35 or later (RETURNING).
	SQLite
)

// DB is the subset of *sql.DB the store uses; *sql.Conn and *sql.Tx satisfy
// it too.
type DB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Options configures New.
type Options struct {
	// Table holds the values, optionally schema-qualified (schema.table).
	// DefaultTable when empty.
	Table string
	// SkipCreateTable stops the store from running CREATE TABLE IF NOT EXISTS
	// on first use, for databases whose migrations create the table.
	SkipCreateTable bool
	// PurgeGrace is how long after its expiry PurgeExpired keeps an entry, so
	// a purge on a process whose clock runs ahead never deletes a claim
	// another verifier still relies on. Set it above the largest clock skew
	// between processes sharing the table. DefaultPurgeGrace when zero; New
	// rejects a negative value.
	PurgeGrace time.Duration
}

// tableName matches a table name, optionally schema-qualified, that is safe
// to interpolate into SQL.
var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// Store implements store.Store, store.ExpiringStore, store.ExpiringPutStore
// and store.AtomicStore (and so tempo.Store) with SQL statements.
type Store struct {
	db      DB
	dialect Dialect
	table   string
	create  bool
	grace   time.Duration

	// sem guards table creation: a one-slot semaphore rather than a mutex, so a
	// caller whose context ends stops waiting for another caller's CREATE TABLE.
	sem   chan struct{}
	ready atomic.Bool
}

// New constructs a SQL-backed replay-protection store. It returns an error for
// a nil db, an unknown dialect, or a table name that is not an identifier,
// optionally schema-qualified. Unless Options.SkipCreateTable is set, the
// table is created on first use.
//
// PutIfAbsent keeps replay-protection keys until they are deleted. Only
// PutIfAbsentUntil, which the Tempo charge verifier calls when configured with
// ExpireReplayKeys, stores keys that expire.
func New(db DB, dialect Dialect, options Options) (*Store, error) {
	if isNil(db) {
		return nil, errors.New("sqlstore: nil DB")
	}
	if dialect != Postgres && dialect != SQLite {
		return nil, fmt.Errorf("sqlstore: unknown dialect %d", dialect)
	}
	table := options.Table
	if table == "" {
		table = DefaultTable
	}
	if !tableName.MatchString(table) {
		return nil, fmt.Errorf("sqlstore: invalid table name %q", table)
	}
	grace := options.PurgeGrace
	if grace < 0 {
		return nil, fmt.Errorf("sqlstore: negative PurgeGrace %s", grace)
	}
	if grace == 0 {
		grace = DefaultPurgeGrace
	}
	return &Store{db: db, dialect: dialect, table: table, create: !options.SkipCreateTable, grace: grace, sem: make(chan struct{}, 1)}, nil
}

// Get loads a replay-protection value. An entry whose expiry has passed is
// reported as missing.
func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	var value string
	found, err := s.queryRow(ctx, &value,
		"SELECT value FROM "+s.table+" WHERE key = ? AND (expires IS NULL OR expires > ?)",
		key, millis(time.Now()))
	if err != nil || !found {
		return "", false, err
	}
	return value, true, nil
}

// Put stores a replay-protection value, replacing any existing entry and its
// expiry.
func (s *Store) Put(ctx context.Context, key, value string) error {
	if err := s.ensureTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.prepare("INSERT INTO "+s.table+" (key, value, expires) VALUES (?, ?, NULL) "+
		"ON CONFLICT (key) DO UPDATE SET value = excluded.value, expires = NULL"), key, value)
	return err
}

// PutUntil stores a value, replacing any existing entry and its expiry, and
// keeps it until expiresAt in the expires column, so Get reports it missing
// and PurgeExpired removes it once it has expired. It returns an error,
// storing nothing, when expiresAt is not in the future. It is mppx's put with
// ttlMs; call it through store.Put with store.PutOptions.TTL. Expiry is
// measured with this process's clock.
func (s *Store) PutUntil(ctx context.Context, key, value string, expiresAt time.Time) error {
	if !expiresAt.After(time.Now()) {
		return errors.New("sqlstore: PutUntil expiry must be in the future")
	}
	if err := s.ensureTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.prepare("INSERT INTO "+s.table+" (key, value, expires) VALUES (?, ?, ?) "+
		"ON CONFLICT (key) DO UPDATE SET value = excluded.value, expires = excluded.expires"), key, value, millis(expiresAt))
	return err
}

// PutIfAbsent stores a replay-protection value only when the key is unused or
// its previous entry has expired. The entry never expires.
func (s *Store) PutIfAbsent(ctx context.Context, key, value string) (bool, error) {
	return s.claim(ctx, key, value, nil)
}

// PutIfAbsentUntil stores a replay-protection value only when the key is
// unused or its previous entry has expired, and keeps it until expiresAt. One
// INSERT ... ON CONFLICT DO UPDATE ... WHERE statement inserts the entry or
// replaces an expired one, so an unexpired entry is never replaced. It stores
// nothing and returns false when expiresAt is not in the future. Expiry is
// measured with this process's clock.
func (s *Store) PutIfAbsentUntil(ctx context.Context, key, value string, expiresAt time.Time) (bool, error) {
	if !expiresAt.After(time.Now()) {
		return false, nil
	}
	expires := millis(expiresAt)
	claimed, err := s.claim(ctx, key, value, &expires)
	// The claim's own expiry may have passed while the statement ran.
	return claimed && expiresAt.After(time.Now()), err
}

// Update atomically applies the Change fn computes from key's current value,
// mppx's AtomicStore.update on Store.sql. It reads key's value and expiry as
// Get does and commits with one compare-and-swap statement: an UPDATE or
// DELETE that matches only the row it read (the same value and the same
// expires), or, for a key that was missing or expired, the same INSERT ...
// ON CONFLICT statement as PutIfAbsent. Matching the expiry means a
// statement delayed past the entry's expiry still applies only if no other
// writer touched the row since the read, so it never overwrites a claim made
// after the entry expired. When another writer changed key in between, it
// calls fn again on the new value, up to store.DefaultUpdateMaxAttempts
// times, and then fails with an error wrapping store.ErrUpdateConflict.
// ChangeSet writes a value that never expires, as Put does. It needs no
// transaction and works on Postgres and SQLite alike.
func (s *Store) Update(ctx context.Context, key string, fn store.UpdateFunc) error {
	// The expiry the last read returned; storecas calls read and swap in turn.
	var expires sql.NullFloat64
	return storecas.Update(ctx, "sqlstore", key, store.DefaultUpdateMaxAttempts,
		func(ctx context.Context) (string, bool, error) {
			value, found, readExpires, err := s.read(ctx, key)
			expires = readExpires
			return value, found, err
		},
		func(ctx context.Context, current string, ok bool, change store.Change) (bool, error) {
			return s.swap(ctx, key, current, expires, ok, change)
		},
		fn)
}

// read loads key's live value and its expiry, as Get does.
func (s *Store) read(ctx context.Context, key string) (string, bool, sql.NullFloat64, error) {
	var (
		value   string
		expires sql.NullFloat64
	)
	if err := s.ensureTable(ctx); err != nil {
		return "", false, expires, err
	}
	err := s.db.QueryRowContext(ctx, s.prepare("SELECT value, expires FROM "+s.table+
		" WHERE key = ? AND (expires IS NULL OR expires > ?)"), key, millis(time.Now())).Scan(&value, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, expires, nil
	}
	if err != nil {
		return "", false, expires, err
	}
	return value, true, expires, nil
}

// swap applies change to key only if it still holds the row read returned
// (current with expires), or, when ok is false, has no live entry, and
// reports whether it did.
func (s *Store) swap(ctx context.Context, key, current string, expires sql.NullFloat64, ok bool, change store.Change) (bool, error) {
	if !ok {
		if change.Op == store.ChangeDelete {
			// Nothing live to delete; an expired entry stays until it is
			// purged or replaced.
			return true, nil
		}
		return s.claim(ctx, key, change.Value, nil)
	}
	if err := s.ensureTable(ctx); err != nil {
		return false, err
	}
	match := " WHERE key = ? AND value = ? AND expires IS NULL"
	args := []any{key, current}
	if expires.Valid {
		match = " WHERE key = ? AND value = ? AND expires = ? AND expires > ?"
		args = append(args, expires.Float64, millis(time.Now()))
	}
	var (
		res sql.Result
		err error
	)
	if change.Op == store.ChangeDelete {
		res, err = s.db.ExecContext(ctx, s.prepare("DELETE FROM "+s.table+match), args...)
	} else {
		res, err = s.db.ExecContext(ctx, s.prepare("UPDATE "+s.table+" SET value = ?, expires = NULL"+match),
			append([]any{change.Value}, args...)...)
	}
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// Delete removes a replay-protection value.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.ensureTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.prepare("DELETE FROM "+s.table+" WHERE key = ?"), key)
	return err
}

// PurgeExpired deletes entries whose expiry passed more than
// Options.PurgeGrace ago (DefaultPurgeGrace by default) and reports how many it
// removed. Get already reports expired entries missing and the next claim of
// the same key replaces them, but replay keys are rarely claimed twice, so call
// it periodically (for example from a ticker) to keep the table from growing.
// Entries that never expire and live claims are never removed. The grace
// period keeps a purge on a process whose clock runs ahead of another
// verifier's from deleting a claim that verifier still treats as live. mppx's
// Store.sql has no equivalent.
func (s *Store) PurgeExpired(ctx context.Context) (int64, error) {
	if err := s.ensureTable(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		s.prepare("DELETE FROM "+s.table+" WHERE expires IS NOT NULL AND expires <= ?"),
		millis(time.Now().Add(-s.grace)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// claim inserts key, or replaces an entry whose expiry has passed, in one
// statement, and reports whether it wrote. A nil expires never expires.
func (s *Store) claim(ctx context.Context, key, value string, expires *float64) (bool, error) {
	var expiresArg any
	if expires != nil {
		expiresArg = *expires
	}
	var returned string
	return s.queryRow(ctx, &returned,
		"INSERT INTO "+s.table+" AS existing (key, value, expires) VALUES (?, ?, ?) "+
			"ON CONFLICT (key) DO UPDATE SET value = excluded.value, expires = excluded.expires "+
			"WHERE existing.expires IS NOT NULL AND existing.expires <= ? RETURNING key",
		key, value, expiresArg, millis(time.Now()))
}

// queryRow runs a statement returning at most one single-column row into dest
// and reports whether it returned one.
func (s *Store) queryRow(ctx context.Context, dest *string, query string, args ...any) (bool, error) {
	if err := s.ensureTable(ctx); err != nil {
		return false, err
	}
	err := s.db.QueryRowContext(ctx, s.prepare(query), args...).Scan(dest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ensureTable runs CREATE TABLE IF NOT EXISTS once. Concurrent creation from
// other processes can fail on Postgres (duplicate catalog row) although the
// table now exists, so a failure is followed by a probe of the table; a
// failure is retried on the next call.
func (s *Store) ensureTable(ctx context.Context) error {
	if !s.create {
		return nil
	}
	if s.ready.Load() {
		return nil
	}
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.sem }()
	if s.ready.Load() {
		return nil
	}
	_, err := s.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+s.table+
		" (key TEXT PRIMARY KEY, value TEXT NOT NULL, expires DOUBLE PRECISION)")
	if err != nil {
		if _, probeErr := s.db.ExecContext(ctx, "SELECT 1 FROM "+s.table+" WHERE 1 = 0"); probeErr != nil {
			return fmt.Errorf("sqlstore: create table %s: %w", s.table, err)
		}
	}
	s.ready.Store(true)
	return nil
}

// prepare rewrites the ? placeholders as $1, $2, ... for Postgres. The
// statements contain no other question marks.
func (s *Store) prepare(query string) string {
	if s.dialect != Postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r != '?' {
			b.WriteRune(r)
			continue
		}
		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}

// millis converts t to milliseconds since the Unix epoch, the unit of the
// expires column (as in mppx), keeping sub-millisecond precision.
func millis(t time.Time) float64 {
	return float64(t.UnixMicro()) / 1000
}

// isNil reports a nil DB, including a typed nil such as (*sql.DB)(nil), which
// would otherwise pass New and fail or panic on the first statement.
func isNil(db DB) bool {
	if db == nil {
		return true
	}
	value := reflect.ValueOf(db)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

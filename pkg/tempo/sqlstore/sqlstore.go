// Package sqlstore provides a SQL-backed store.Store (the key-value store every
// payment method shares, and the Tempo charge verifier's replay store) with
// every optional interface of package store (store.ExpiringStore,
// store.AtomicStore, store.Claimer and store.ClaimReleaser) on database/sql, for
// Postgres and SQLite 3.35 or later. It lives in its own package and imports no
// driver: pass a database opened with the driver of your choice.
//
// Values live in one table (mppx_store by default, as in mppx's Store.sql) with
// the columns key TEXT PRIMARY KEY, value TEXT NOT NULL and expires DOUBLE
// PRECISION (milliseconds since the Unix epoch, or NULL for entries that never
// expire). As in mppx, expires mirrors a store.ReplayMarker's own expiry, so a
// claim needs no JSON in SQL. Every write is a single statement, so the store needs no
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

	"github.com/tempoxyz/mpp-go/pkg/internal/expiring"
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
	// MaxAttempts is how many compare-and-swap attempts Update makes before
	// it fails with a *store.UpdateConflictError, mppx's sql maxAttempts.
	// store.DefaultUpdateMaxAttempts (32) when zero; New rejects a negative
	// value.
	MaxAttempts int
}

// updateLabel names the store in an *store.UpdateConflictError, as mppx's
// Store.sql does.
const updateLabel = "SQL store"

// tableName matches a table name, optionally schema-qualified, that is safe
// to interpolate into SQL.
var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// Store implements store.Store, store.ExpiringStore, store.AtomicStore,
// store.Claimer and store.ClaimReleaser (and so tempo.Store) with SQL
// statements.
type Store struct {
	db       DB
	dialect  Dialect
	table    string
	create   bool
	grace    time.Duration
	attempts int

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
	attempts := options.MaxAttempts
	if attempts < 0 {
		return nil, fmt.Errorf("sqlstore: negative MaxAttempts %d", attempts)
	}
	if attempts == 0 {
		attempts = store.DefaultUpdateMaxAttempts
	}
	return &Store{
		db: db, dialect: dialect, table: table, create: !options.SkipCreateTable, grace: grace, attempts: attempts,
		sem: make(chan struct{}, 1),
	}, nil
}

var (
	_ store.ExpiringStore = (*Store)(nil)
	_ store.AtomicStore   = (*Store)(nil)
	_ store.Claimer       = (*Store)(nil)
	_ store.ClaimReleaser = (*Store)(nil)
)

// Get loads a value, mppx's get on Store.sql. An entry whose expiry has
// passed is reported as missing. An "mppx:expiring" record (written by a Put
// with a TTL, here or by mppx) reads as its value, and as missing once it has
// expired; any other value, including one written before records existed,
// reads as stored.
func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	var stored string
	now := time.Now()
	found, err := s.queryRow(ctx, &stored,
		"SELECT value FROM "+s.table+" WHERE key = ? AND (expires IS NULL OR expires > ?)",
		key, millis(now))
	if err != nil || !found {
		return "", false, err
	}
	value, ok := expiring.Unwrap(stored, now)
	return value, ok, nil
}

// Put stores a value, replacing any existing entry and its expiry, mppx's
// put on Store.sql: one INSERT ... ON CONFLICT DO UPDATE that writes the
// expires column, so Get reports the value missing and PurgeExpired removes
// it once it has expired. With store.PutOptions.TTL it stores mppx's
// "mppx:expiring" record, {"expires":<Unix ms>,"type":"mppx:expiring","value":<value>}
// (value embedded as JSON; a value that is not JSON is stored as is), and
// writes the same expiry (the TTL from now, rounded up to whole
// milliseconds) to the expires column, so mppx servers sharing the table read
// it. Without a TTL the expires column mirrors a store.ReplayMarker's expiry
// (NULL, never, for any other value), as in mppx, and a value of that
// record's own shape is stored inside a record that never expires, so it
// reads back as written. A Put whose context carries the Tempo charge's
// own-expiry marker (mppx's ownExpiry, for a value that records its own
// expiry) writes only the expires column. It stores nothing for a negative
// TTL. Expiry is measured with this process's clock.
func (s *Store) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	expiresAt, expires, err := store.PutExpiry(time.Now(), options)
	if err != nil {
		return err
	}
	stored := expiring.Escape(value)
	expiresArg := expiresOf(stored)
	if expires {
		at := ceilMillis(expiresAt)
		if !expiring.OwnExpiry(ctx) {
			stored, _ = expiring.Record(value, at)
		}
		expiresArg = float64(at)
	}
	if err := s.ensureTable(ctx); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, s.prepare("INSERT INTO "+s.table+" (key, value, expires) VALUES (?, ?, ?) "+
		"ON CONFLICT (key) DO UPDATE SET value = excluded.value, expires = excluded.expires"), key, stored, expiresArg)
	return err
}

// expiresOf is the expires column of a stored value written without a TTL,
// mppx's expiresOf: a store.ReplayMarker's expiry, an "mppx:expiring"
// record's expiry unless it never expires, or NULL.
func expiresOf(stored string) any {
	if expiresAt, ok := store.MarkerExpiry(stored); ok {
		return millis(expiresAt)
	}
	if expires, ok := expiring.Expiry(stored); ok {
		return expires
	}
	return nil
}

// ceilMillis returns t in Unix milliseconds, rounded up, so a value never
// expires before t.
func ceilMillis(t time.Time) int64 {
	ms := t.UnixMilli()
	if time.UnixMilli(ms).Before(t) {
		ms++
	}
	return ms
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
	claimed, err := s.claim(ctx, key, value, millis(expiresAt))
	// The claim's own expiry may have passed while the statement ran.
	return claimed && expiresAt.After(time.Now()), err
}

// TryClaim records the store.ReplayMarker for expires and owner at key in one
// statement, mppx's tryClaim on Store.sql; call it through store.TryClaim. The
// INSERT ... ON CONFLICT DO UPDATE ... WHERE inserts the marker, or replaces
// an entry whose expires has passed (an expired value or a lapsed marker,
// whose expiry the expires column mirrors), so concurrent claims have exactly
// one winner. It returns false, storing nothing, when expires is not in the
// future.
func (s *Store) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	if !expires.After(time.Now()) {
		return false, nil
	}
	marker, err := store.NewReplayMarker(expires, owner...)
	if err != nil {
		return false, err
	}
	return s.PutIfAbsentUntil(ctx, key, marker, expires)
}

// ReleaseClaim deletes key only while it holds a store.ReplayMarker whose
// owner is owner, mppx's releaseClaim on Store.sql (a read, then a DELETE
// matching the value it read); call it through store.ReleaseClaim.
func (s *Store) ReleaseClaim(ctx context.Context, key, owner string) error {
	_, err := s.Update(ctx, key, store.ReleaseUpdate(owner))
	return err
}

// Update atomically applies the Change fn computes from key's current value
// and returns its Result, mppx's AtomicStore.update on Store.sql. fn sees
// values as Get returns them (an expired "mppx:expiring" record is missing).
// It reads key's stored value and expiry and commits with one compare-and-swap statement: an UPDATE or
// DELETE that matches only the row it read (the same value and the same
// expires), or, for a key that was missing or expired, the same INSERT ...
// ON CONFLICT statement as PutIfAbsent. Matching the expiry means a
// statement delayed past the entry's expiry still applies only if no other
// writer touched the row since the read, so it never overwrites a claim made
// after the entry expired. When another writer changed key in between, it
// calls fn again on the new value after a jittered backoff, up to
// Options.MaxAttempts times (store.DefaultUpdateMaxAttempts by default), and
// then fails with a *store.UpdateConflictError. ChangeSet writes the value as
// Put without a TTL does: it never expires, unless it is a
// store.ReplayMarker, whose expiry the expires column mirrors. It needs no
// transaction and works on Postgres and SQLite alike.
func (s *Store) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	// The stored row the last read returned, which the compare-and-swap
	// matches; fn sees its value unwrapped. storecas calls read and swap in
	// turn.
	var (
		raw     string
		found   bool
		expires sql.NullFloat64
	)
	return storecas.Update(ctx, updateLabel, key, s.attempts,
		func(ctx context.Context) (string, bool, error) {
			var err error
			now := time.Now()
			raw, found, expires, err = s.read(ctx, key, now)
			if err != nil || !found {
				return "", false, err
			}
			value, ok := expiring.Unwrap(raw, now)
			return value, ok, nil
		},
		func(ctx context.Context, _ string, _ bool, change store.Change) (bool, error) {
			change.Value = expiring.Escape(change.Value)
			return s.swap(ctx, key, raw, expires, found, change)
		},
		fn)
}

// read loads key's live stored value and its expiry at now.
func (s *Store) read(ctx context.Context, key string, now time.Time) (string, bool, sql.NullFloat64, error) {
	var (
		value   string
		expires sql.NullFloat64
	)
	if err := s.ensureTable(ctx); err != nil {
		return "", false, expires, err
	}
	err := s.db.QueryRowContext(ctx, s.prepare("SELECT value, expires FROM "+s.table+
		" WHERE key = ? AND (expires IS NULL OR expires > ?)"), key, millis(now)).Scan(&value, &expires)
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
		return s.claim(ctx, key, change.Value, expiresOf(change.Value))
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
		res, err = s.db.ExecContext(ctx, s.prepare("UPDATE "+s.table+" SET value = ?, expires = ?"+match),
			append([]any{change.Value, expiresOf(change.Value)}, args...)...)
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
// statement, and reports whether it wrote. expires is the expires column: a
// float64 of Unix milliseconds, or nil for an entry that never expires.
func (s *Store) claim(ctx context.Context, key, value string, expires any) (bool, error) {
	var returned string
	claimed, err := s.queryRow(ctx, &returned,
		"INSERT INTO "+s.table+" AS existing (key, value, expires) VALUES (?, ?, ?) "+
			"ON CONFLICT (key) DO UPDATE SET value = excluded.value, expires = excluded.expires "+
			"WHERE existing.expires IS NOT NULL AND existing.expires <= ? RETURNING key",
		key, value, expires, millis(time.Now()))
	if err != nil || claimed {
		return claimed, err
	}
	// An "mppx:expiring" record past its expires reads as missing even with
	// a NULL expires column (written by something other than Put), so it is
	// replaced too, while the row still holds it.
	var stored string
	found, err := s.queryRow(ctx, &stored,
		"SELECT value FROM "+s.table+" WHERE key = ? AND expires IS NULL", key)
	if err != nil || !found {
		return false, err
	}
	if _, ok := expiring.Unwrap(stored, time.Now()); ok {
		return false, nil
	}
	return s.queryRow(ctx, &returned,
		"UPDATE "+s.table+" SET value = ?, expires = ? WHERE key = ? AND value = ? AND expires IS NULL RETURNING key",
		value, expires, key, stored)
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

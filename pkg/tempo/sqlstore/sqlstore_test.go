package sqlstore

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// Store must satisfy the stores the Tempo charge verifier accepts.
var _ tempo.ExpiringStore = (*Store)(nil)

// The tests that need a SQLite or Postgres driver are in the tests module
// (tests/sqlstore), so this module does not require the drivers.

func TestPreparePostgresPlaceholders(t *testing.T) {
	t.Parallel()
	pg := &Store{dialect: Postgres}
	lite := &Store{dialect: SQLite}
	query := "UPDATE t SET value = ? WHERE key = ? AND value = ?"
	assert.Equal(t, "UPDATE t SET value = $1 WHERE key = $2 AND value = $3", pg.prepare(query))
	assert.Equal(t, query, lite.prepare(query))
}

// blockingDB holds every statement until release is closed.
type blockingDB struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingDB) ExecContext(ctx context.Context, _ string, _ ...any) (sql.Result, error) {
	d.once.Do(func() { close(d.started) })
	<-d.release
	return nil, nil
}

func (d *blockingDB) QueryRowContext(ctx context.Context, _ string, _ ...any) *sql.Row {
	panic("unexpected query")
}

func TestStoreTableCreationWaitHonorsContext(t *testing.T) {
	t.Parallel()
	db := &blockingDB{started: make(chan struct{}), release: make(chan struct{})}
	store, err := New(db, SQLite, Options{})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- store.ensureTable(context.Background()) }()
	<-db.started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, store.ensureTable(ctx), context.DeadlineExceeded,
		"a waiter must stop when its own context ends")

	close(db.release)
	require.NoError(t, <-done)
	require.NoError(t, store.ensureTable(ctx), "a created table needs no lock")
}

var _ tempo.ExpiringPutStore = (*Store)(nil)

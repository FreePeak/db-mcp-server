package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/FreePeak/db-mcp-server/internal/domain"
	"github.com/FreePeak/db-mcp-server/pkg/db"
)

func TestDatabaseAdapter_RealSQLiteTransactionSurvivesRequestCancellation(t *testing.T) {
	raw, err := db.NewDatabase(db.Config{
		Type:             "sqlite",
		DatabasePath:     filepath.Join(t.TempDir(), "transactions.db"),
		UseModerncDriver: true,
		QueryTimeout:     2,
	})
	if err != nil {
		t.Fatalf("create sqlite database: %v", err)
	}
	if err := raw.Connect(); err != nil {
		t.Fatalf("connect sqlite database: %v", err)
	}
	defer func() { _ = raw.Close() }()

	adapter := &DatabaseAdapter{db: raw}
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	tx, err := adapter.Begin(requestCtx, &domain.TxOptions{})
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	cancelRequest()

	if _, err := tx.Exec(context.Background(), "CREATE TABLE committed (id INTEGER)"); err != nil {
		t.Fatalf("execute after request cancellation: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit transaction: %v", err)
	}

	rows, err := raw.Query(context.Background(), "SELECT COUNT(*) FROM committed")
	if err != nil {
		t.Fatalf("query committed table: %v", err)
	}
	if !rows.Next() {
		t.Fatal("committed table returned no rows")
	}
	var count int
	if err := rows.Scan(&count); err != nil {
		t.Fatalf("scan committed count: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close committed query: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected empty committed table, got %d rows", count)
	}

	rollbackTx, err := adapter.Begin(context.Background(), &domain.TxOptions{})
	if err != nil {
		t.Fatalf("begin rollback transaction: %v", err)
	}
	if _, err := rollbackTx.Exec(context.Background(), "INSERT INTO committed VALUES (1)"); err != nil {
		t.Fatalf("execute rollback transaction: %v", err)
	}
	if err := rollbackTx.Rollback(); err != nil {
		t.Fatalf("rollback transaction: %v", err)
	}

	rows2, err := raw.Query(context.Background(), "SELECT COUNT(*) FROM committed")
	if err != nil {
		t.Fatalf("query after rollback: %v", err)
	}
	defer func() { _ = rows2.Close() }()
	if !rows2.Next() {
		t.Fatal("committed table disappeared after rollback")
	}
	if err := rows2.Scan(&count); err != nil {
		t.Fatalf("scan count after rollback: %v", err)
	}
	if count != 0 {
		t.Fatalf("rollback did not discard the insert; got %d rows", count)
	}
}

// stmtLog records how the fake driver receives statements in these tests.
type stmtLog struct {
	prepared []string // statements that arrived through Prepare
	direct   []string // statements that arrived as a plain query
	open     int      // prepared statements not yet closed
	failOn   string   // statement whose execution returns an error
}

func (l *stmtLog) check(query string) error {
	if query == l.failOn {
		return errors.New("statement rejected")
	}
	return nil
}

// newStmtLogAdapter wraps a database/sql pool over the recording driver.
// sql.OpenDB needs no driver registration, so no global state is added.
func newStmtLogAdapter(t *testing.T) (*DatabaseAdapter, *stmtLog) {
	t.Helper()
	log := &stmtLog{}
	pool := sql.OpenDB(stmtLogConnector{log: log})
	t.Cleanup(func() { _ = pool.Close() })
	return &DatabaseAdapter{db: stmtLogDatabase{pool: pool}}, log
}

type stmtLogDatabase struct{ pool *sql.DB }

func (d stmtLogDatabase) Query(ctx context.Context, q string, args ...interface{}) (*sql.Rows, error) {
	return d.pool.QueryContext(ctx, q, args...)
}
func (d stmtLogDatabase) Exec(ctx context.Context, q string, args ...interface{}) (sql.Result, error) {
	return d.pool.ExecContext(ctx, q, args...)
}
func (d stmtLogDatabase) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return d.pool.BeginTx(ctx, opts)
}
func (d stmtLogDatabase) IsReadOnly() bool               { return false }
func (d stmtLogDatabase) Ping(ctx context.Context) error { return d.pool.PingContext(ctx) }
func (d stmtLogDatabase) DB() *sql.DB                    { return d.pool }

type stmtLogConnector struct{ log *stmtLog }

func (c stmtLogConnector) Connect(context.Context) (driver.Conn, error) {
	return stmtLogConn(c), nil
}
func (c stmtLogConnector) Driver() driver.Driver { return nil }

type stmtLogConn struct{ log *stmtLog }

func (c stmtLogConn) Prepare(query string) (driver.Stmt, error) {
	c.log.prepared = append(c.log.prepared, query)
	c.log.open++
	return stmtLogStmt{log: c.log, query: query}, nil
}
func (stmtLogConn) Close() error              { return nil }
func (stmtLogConn) Begin() (driver.Tx, error) { return stmtLogTx{}, nil }
func (stmtLogConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stmtLogTx{}, nil
}
func (c stmtLogConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.log.direct = append(c.log.direct, query)
	if err := c.log.check(query); err != nil {
		return nil, err
	}
	return driver.ResultNoRows, nil
}
func (c stmtLogConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.log.direct = append(c.log.direct, query)
	if err := c.log.check(query); err != nil {
		return nil, err
	}
	return stmtLogRows{}, nil
}

type stmtLogStmt struct {
	log   *stmtLog
	query string
}

func (s stmtLogStmt) Close() error { s.log.open--; return nil }
func (stmtLogStmt) NumInput() int  { return -1 }
func (s stmtLogStmt) Exec([]driver.Value) (driver.Result, error) {
	if err := s.log.check(s.query); err != nil {
		return nil, err
	}
	return driver.ResultNoRows, nil
}
func (s stmtLogStmt) Query([]driver.Value) (driver.Rows, error) {
	if err := s.log.check(s.query); err != nil {
		return nil, err
	}
	return stmtLogRows{}, nil
}

type stmtLogRows struct{}

func (stmtLogRows) Columns() []string         { return []string{"result"} }
func (stmtLogRows) Close() error              { return nil }
func (stmtLogRows) Next([]driver.Value) error { return io.EOF }

type stmtLogTx struct{}

func (stmtLogTx) Commit() error   { return nil }
func (stmtLogTx) Rollback() error { return nil }

func TestTxAdapter_ReadOnlyQueryUsesOnePreparedStatement(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read-only transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, "SELECT 1")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(log.prepared) != 1 || len(log.direct) != 0 {
		t.Fatalf("read-only query: prepared=%v direct=%v, want exactly one prepared statement", log.prepared, log.direct)
	}
	if log.open != 1 {
		t.Fatalf("statement closed before rows were closed: open=%d", log.open)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close rows: %v", err)
	}
	if log.open != 0 {
		t.Fatalf("statement still open after rows were closed: open=%d", log.open)
	}
}

func TestTxAdapter_WritableQueryIsNotPrepared(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{})
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, "SELECT 1")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	_ = rows.Close()
	if len(log.prepared) != 0 || len(log.direct) != 1 {
		t.Fatalf("writable query: prepared=%v direct=%v, want the plain query path", log.prepared, log.direct)
	}
}

func TestTxAdapter_ReadOnlyQueryErrorClosesStatement(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	log.failOn = "SELECT boom"
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read-only transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Query(ctx, "SELECT boom"); err == nil {
		t.Fatal("expected the failing query to return an error")
	}
	if log.open != 0 {
		t.Fatalf("statement leaked after a failed query: open=%d", log.open)
	}
}

func TestTxAdapter_ReadOnlyExecUsesOnePreparedStatement(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read-only transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if len(log.prepared) != 1 || len(log.direct) != 0 {
		t.Fatalf("read-only exec: prepared=%v direct=%v, want exactly one prepared statement", log.prepared, log.direct)
	}
	if log.open != 0 {
		t.Fatalf("statement not closed after exec: open=%d", log.open)
	}
}

func TestTxAdapter_WritableExecIsNotPrepared(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{})
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if len(log.prepared) != 0 || len(log.direct) != 1 {
		t.Fatalf("writable exec: prepared=%v direct=%v, want the plain exec path", log.prepared, log.direct)
	}
}

func TestTxAdapter_ReadOnlyExecErrorClosesStatement(t *testing.T) {
	adapter, log := newStmtLogAdapter(t)
	log.failOn = "SELECT boom"
	ctx := context.Background()
	tx, err := adapter.Begin(ctx, &domain.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read-only transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(ctx, "SELECT boom"); err == nil {
		t.Fatal("expected the failing exec to return an error")
	}
	if log.open != 0 {
		t.Fatalf("statement leaked after a failed exec: open=%d", log.open)
	}
}

// releaseCountingDB records how a read-only transaction was opened and how
// often its release ran, delegating to a real database.
type releaseCountingDB struct {
	db.Database
	readOnlyBegins int
	releases       int
}

func (d *releaseCountingDB) BeginReadOnly(ctx context.Context) (*sql.Tx, func() error, error) {
	tx, release, err := d.Database.BeginReadOnly(ctx)
	if err != nil {
		return nil, nil, err
	}
	d.readOnlyBegins++
	return tx, func() error { d.releases++; return release() }, nil
}

func newReleaseCountingAdapter(t *testing.T) (*DatabaseAdapter, *releaseCountingDB) {
	t.Helper()
	raw, err := db.NewDatabase(db.Config{
		Type:             "sqlite",
		DatabasePath:     filepath.Join(t.TempDir(), "release.db"),
		UseModerncDriver: true,
	})
	if err != nil {
		t.Fatalf("create sqlite database: %v", err)
	}
	if err := raw.Connect(); err != nil {
		t.Fatalf("connect sqlite database: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(context.Background(), "CREATE TABLE t (id INTEGER)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	counting := &releaseCountingDB{Database: raw}
	return &DatabaseAdapter{db: counting}, counting
}

func TestDatabaseAdapter_ReadOnlyBeginUsesIsolatedSessionAndReleasesOnce(t *testing.T) {
	ctx := context.Background()
	for name, finish := range map[string]func(domain.Tx) error{
		"commit":   func(tx domain.Tx) error { return tx.Commit() },
		"rollback": func(tx domain.Tx) error { return tx.Rollback() },
		"rollback twice": func(tx domain.Tx) error {
			err := tx.Rollback()
			_ = tx.Rollback() // a repeated call must not release again
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			adapter, counting := newReleaseCountingAdapter(t)
			tx, err := adapter.Begin(ctx, &domain.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			if counting.readOnlyBegins != 1 {
				t.Fatalf("BeginReadOnly calls = %d, want 1", counting.readOnlyBegins)
			}
			if _, err := tx.Exec(ctx, "DELETE FROM t"); err == nil {
				t.Error("write succeeded in a read-only transaction")
			}
			if counting.releases != 0 {
				t.Fatalf("released before the transaction ended")
			}
			if err := finish(tx); err != nil {
				t.Fatalf("finish: %v", err)
			}
			if counting.releases != 1 {
				t.Fatalf("release calls = %d, want exactly 1", counting.releases)
			}
		})
	}
}

func TestDatabaseAdapter_WritableBeginDoesNotUseReadOnlySession(t *testing.T) {
	adapter, counting := newReleaseCountingAdapter(t)
	tx, err := adapter.Begin(context.Background(), &domain.TxOptions{})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if counting.readOnlyBegins != 0 || counting.releases != 0 {
		t.Fatalf("writable begin used the read-only session: begins=%d releases=%d", counting.readOnlyBegins, counting.releases)
	}
}

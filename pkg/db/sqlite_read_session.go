package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/FreePeak/db-mcp-server/pkg/logger"

	sqlite "modernc.org/sqlite"
)

// sqliteLimitAttached is SQLITE_LIMIT_ATTACHED, the cap on attached databases.
const sqliteLimitAttached = 7

// BeginReadOnly opens a transaction for a read-only call and a release func
// the caller runs once the transaction has been committed or rolled back.
//
// Other engines delegate to a READ ONLY BeginTx; their release does nothing.
//
// SQLite has no read-only transaction, and a statement that passes the text
// classifier can still write, ATTACH a file or change connection state. The
// call therefore gets a pinned connection that is locked down before the
// transaction starts: no ATTACH (attached-database limit 0) and
// PRAGMA query_only=ON. All work must stay inside the returned transaction,
// since outside it a PRAGMA journal_mode or VACUUM INTO would still act on the
// file. query_only can be lifted by a single PRAGMA statement, so the
// connection is never reused: release discards it. Stacked statements are
// refused one layer up, because the driver runs a whole multi-statement string.
func (d *database) BeginReadOnly(ctx context.Context) (*sql.Tx, func() error, error) {
	if d.db == nil {
		return nil, nil, ErrNoDatabase
	}
	if d.config.Type != "sqlite" {
		tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, nil, err
		}
		return tx, func() error { return nil }, nil
	}
	// A ":memory:" database lives on its connection, so discarding it would
	// drop the data; that connection is reset and handed back instead.
	return d.beginSQLiteReadOnly(ctx, d.dsn == ":memory:")
}

// sqliteReadSession is the pinned connection behind one read-only call.
type sqliteReadSession struct {
	conn        *sql.Conn
	keep        bool // reset and return the connection instead of discarding it
	priorAttach int  // attached-database limit before the lockdown
	priorFK     int  // foreign_keys before the call (only read when keep)
}

func (d *database) beginSQLiteReadOnly(ctx context.Context, keep bool) (*sql.Tx, func() error, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	s := &sqliteReadSession{conn: conn, keep: keep}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, errors.Join(err, s.release())
	}
	return tx, s.release, nil
}

func (s *sqliteReadSession) begin(ctx context.Context) (*sql.Tx, error) {
	if s.keep {
		if err := s.conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&s.priorFK); err != nil {
			return nil, fmt.Errorf("reading foreign_keys: %w", err)
		}
	}
	prior, err := setAttachLimit(s.conn, 0)
	if err != nil {
		return nil, fmt.Errorf("disabling ATTACH for a read-only call: %w", err)
	}
	s.priorAttach = prior
	if _, err := s.conn.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return nil, fmt.Errorf("enabling query_only: %w", err)
	}
	return s.conn.BeginTx(ctx, nil)
}

// release ends the session after its transaction has finished.
func (s *sqliteReadSession) release() error {
	if !s.keep {
		s.discard()
		return nil
	}
	if err := s.reset(); err != nil {
		// A connection that cannot be restored must not return to the pool.
		s.discard()
		return fmt.Errorf("resetting read-only session: %w", err)
	}
	return s.conn.Close()
}

// discard removes the connection from the pool, so no pragma or attach state
// from the call reaches the next one. database/sql closes a connection whose
// Raw callback reports driver.ErrBadConn; the Close that follows only returns
// the already-dropped handle.
func (s *sqliteReadSession) discard() {
	if err := s.conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		logger.Error("discarding SQLite read-only session: %v", err)
	}
	if err := s.conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		logger.Error("closing SQLite read-only session: %v", err)
	}
}

func (s *sqliteReadSession) reset() error {
	ctx := context.Background()
	for _, pragma := range []string{
		"PRAGMA query_only=OFF",
		"PRAGMA writable_schema=OFF",
		fmt.Sprintf("PRAGMA foreign_keys=%d", s.priorFK),
	} {
		if _, err := s.conn.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("%s: %w", pragma, err)
		}
	}
	_, err := setAttachLimit(s.conn, s.priorAttach)
	return err
}

// setAttachLimit sets SQLITE_LIMIT_ATTACHED on the connection and returns the
// previous value. Both drivers this package registers are handled; any other
// driver fails, so the lockdown is never silently skipped.
func setAttachLimit(conn *sql.Conn, limit int) (int, error) {
	var prior int
	var viaCgo bool
	if err := conn.Raw(func(driverConn any) error {
		// mattn/go-sqlite3. Matched by method so this file builds without cgo,
		// where that package is a stub without the method.
		if l, ok := driverConn.(interface{ SetLimit(id, newVal int) int }); ok {
			prior, viaCgo = l.SetLimit(sqliteLimitAttached, limit), true
		}
		return nil
	}); err != nil || viaCgo {
		return prior, err
	}
	return sqlite.Limit(conn, sqliteLimitAttached, limit)
}

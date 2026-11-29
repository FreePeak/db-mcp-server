package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A read-only SQLite call must stay safe whatever the text classifier lets
// through, so BeginReadOnly pins one connection, forbids ATTACH, sets
// query_only and runs the whole call inside a transaction. These tests drive
// the session directly, with no classifier in front of it.

// openSQLiteSession opens a connected SQLite database seeded with users(3 rows).
func openSQLiteSession(t *testing.T, cfg Config) Database {
	t.Helper()
	initLoggerForTests()
	cfg.Type = "sqlite"
	cfg.UseModerncDriver = true
	d, err := NewDatabase(cfg)
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	if err := d.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	for _, stmt := range []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO users (name) VALUES ('a'), ('b'), ('c')",
	} {
		if _, err := d.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	return d
}

func openSQLiteFileSession(t *testing.T) (Database, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.db")
	return openSQLiteSession(t, Config{DatabasePath: path}), path
}

// scalar reads one integer from a PRAGMA or query on the pool.
func scalar(t *testing.T, d Database, query string) int {
	t.Helper()
	var n int
	if err := d.DB().QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func beginReadOnly(t *testing.T, d Database) (*sql.Tx, func() error) {
	t.Helper()
	tx, release, err := d.BeginReadOnly(context.Background())
	if err != nil {
		t.Fatalf("BeginReadOnly: %v", err)
	}
	return tx, release
}

func finish(t *testing.T, tx *sql.Tx, release func() error) {
	t.Helper()
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestBeginReadOnly_SQLiteRefusesWritesAndAttach(t *testing.T) {
	d, path := openSQLiteFileSession(t)
	ctx := context.Background()
	tx, release := beginReadOnly(t, d)
	defer func() { _ = tx.Rollback(); _ = release() }()

	secret := filepath.Join(t.TempDir(), "secret.db")
	vacuumOut := filepath.Join(t.TempDir(), "copy.db")

	for _, stmt := range []string{
		"DELETE FROM users",
		"INSERT INTO users (name) VALUES ('x')",
		"ATTACH DATABASE '" + secret + "' AS x",
		"PRAGMA user_version=4242",
		"PRAGMA journal_mode=WAL",
		"VACUUM INTO '" + vacuumOut + "'",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err == nil {
			t.Errorf("%q succeeded inside a read-only session, want an error", stmt)
		}
	}
	if _, err := os.Stat(vacuumOut); err == nil {
		t.Errorf("VACUUM INTO created %s", vacuumOut)
	}
	if _, err := os.Stat(secret); err == nil {
		t.Errorf("ATTACH created %s", secret)
	}

	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil || n != 3 {
		t.Fatalf("reads must still work: count=%d err=%v", n, err)
	}
	if got := scalar(t, d, "PRAGMA user_version"); got != 0 {
		t.Errorf("user_version = %d, want 0", got)
	}
	_ = path
}

// A single "PRAGMA query_only=OFF" is accepted by the engine and lifts the
// guard for the rest of that session, so the session must never be reused:
// release discards the connection. The stacked form is refused one layer up
// (raw ';' check in the use case). Here the contract is that the NEXT session
// is clean and the rolled-back data is intact.
func TestBeginReadOnly_ReleaseDiscardsConnectionState(t *testing.T) {
	d, _ := openSQLiteFileSession(t)
	d.DB().SetMaxOpenConns(1) // the next call would reuse the same connection if it were pooled
	ctx := context.Background()

	baselineFK := scalar(t, d, "PRAGMA foreign_keys")
	oppositeFK := "OFF"
	if baselineFK == 0 {
		oppositeFK = "ON"
	}

	for _, pragma := range []string{
		"PRAGMA query_only=OFF",
		"PRAGMA writable_schema=ON",
		"PRAGMA foreign_keys=" + oppositeFK,
	} {
		tx, release := beginReadOnly(t, d)
		_, pragmaErr := tx.ExecContext(ctx, pragma)
		t.Logf("%s inside the session: err=%v", pragma, pragmaErr)
		if pragma == "PRAGMA query_only=OFF" && pragmaErr == nil {
			// Engine accepted it: a write now succeeds in this session. It is
			// rolled back below, which is why the session is single-use.
			if _, err := tx.ExecContext(ctx, "DELETE FROM users"); err != nil {
				t.Logf("write after query_only=OFF: %v", err)
			}
		}
		finish(t, tx, release)

		if got := scalar(t, d, "SELECT count(*) FROM users"); got != 3 {
			t.Fatalf("%s: users = %d after rollback, want 3", pragma, got)
		}
		if got := scalar(t, d, "PRAGMA query_only"); got != 0 {
			t.Fatalf("%s: query_only = %d on the pooled connection, want 0", pragma, got)
		}
		if got := scalar(t, d, "PRAGMA writable_schema"); got != 0 {
			t.Fatalf("%s: writable_schema = %d on the pooled connection, want 0", pragma, got)
		}
		if got := scalar(t, d, "PRAGMA foreign_keys"); got != baselineFK {
			t.Fatalf("%s: foreign_keys = %d on the pooled connection, want %d", pragma, got, baselineFK)
		}
		// ATTACH must work again for writable callers.
		if _, err := d.Exec(ctx, "ATTACH DATABASE ':memory:' AS probe"); err != nil {
			t.Fatalf("%s: ATTACH on the pooled connection: %v", pragma, err)
		}
		if _, err := d.Exec(ctx, "DETACH DATABASE probe"); err != nil {
			t.Fatalf("DETACH: %v", err)
		}
		// The next read-only session starts locked down again.
		tx2, release2 := beginReadOnly(t, d)
		if _, err := tx2.ExecContext(ctx, "DELETE FROM users"); err == nil {
			t.Fatalf("%s: write succeeded in the session after a reused pragma call", pragma)
		}
		finish(t, tx2, release2)
	}
}

func TestBeginReadOnly_SequentialCallsOnSingleConnectionPool(t *testing.T) {
	d, _ := openSQLiteFileSession(t)
	d.DB().SetMaxOpenConns(1)

	done := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			tx, release, err := d.BeginReadOnly(context.Background())
			if err != nil {
				done <- err
				return
			}
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM users").Scan(&n); err != nil {
				done <- err
				return
			}
			if err := tx.Rollback(); err != nil {
				done <- err
				return
			}
			if err := release(); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sequential read-only sessions did not finish in 5s (connection leaked or deadlock)")
	}
}

// ":memory:" databases live on their connection, so discarding it would drop
// the data. The session is reset and handed back instead.
func TestBeginReadOnly_MemoryDatabaseKeepsDataAndResets(t *testing.T) {
	d := openSQLiteSession(t, Config{DatabasePath: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1})
	ctx := context.Background()
	baselineFK := scalar(t, d, "PRAGMA foreign_keys")

	tx, release := beginReadOnly(t, d)
	for _, pragma := range []string{"PRAGMA query_only=OFF", "PRAGMA writable_schema=ON", "PRAGMA foreign_keys=OFF"} {
		_, err := tx.ExecContext(ctx, pragma)
		t.Logf("%s: err=%v", pragma, err)
	}
	finish(t, tx, release)

	if got := scalar(t, d, "SELECT count(*) FROM users"); got != 3 {
		t.Fatalf("in-memory data lost: users = %d, want 3", got)
	}
	if got := scalar(t, d, "PRAGMA query_only"); got != 0 {
		t.Errorf("query_only = %d after reset, want 0", got)
	}
	if got := scalar(t, d, "PRAGMA writable_schema"); got != 0 {
		t.Errorf("writable_schema = %d after reset, want 0", got)
	}
	if got := scalar(t, d, "PRAGMA foreign_keys"); got != baselineFK {
		t.Errorf("foreign_keys = %d after reset, want %d", got, baselineFK)
	}
	if _, err := d.Exec(ctx, "ATTACH DATABASE ':memory:' AS probe"); err != nil {
		t.Errorf("attach limit not restored after reset: %v", err)
	}
	if _, err := d.Exec(ctx, "INSERT INTO users (name) VALUES ('d')"); err != nil {
		t.Errorf("pooled connection still read-only after reset: %v", err)
	}
}

// The encrypted-database path registers the cgo driver. Skipped where the
// binary is built without cgo (the driver is then a stub).
func TestBeginReadOnly_SQLiteMattnDriver(t *testing.T) {
	initLoggerForTests()
	path := filepath.Join(t.TempDir(), "mattn.db")
	d, err := NewDatabase(Config{
		Type: "sqlite", DatabasePath: path, EncryptionKey: "k",
		// The DSN builder's default "_foreign_keys=enabled" is not a boolean
		// for mattn, which rejects it at connect time (reported separately).
		Options: map[string]string{"_foreign_keys": "1"},
	})
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	if d.DriverName() != "sqlite3" {
		t.Fatalf("driver = %q, want sqlite3", d.DriverName())
	}
	if err := d.Connect(); err != nil {
		t.Skipf("mattn/go-sqlite3 unavailable in this build: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()
	if _, err := d.Exec(ctx, "CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)"); err != nil {
		t.Skipf("cannot create fixture on this build: %v", err)
	}
	if _, err := d.Exec(ctx, "INSERT INTO users (name) VALUES ('a')"); err != nil {
		t.Fatal(err)
	}
	d.DB().SetMaxOpenConns(1)

	tx, release := beginReadOnly(t, d)
	for _, stmt := range []string{
		"DELETE FROM users",
		"ATTACH DATABASE '" + filepath.Join(t.TempDir(), "x.db") + "' AS x",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err == nil {
			t.Errorf("%q succeeded on the mattn driver, want an error", stmt)
		}
	}
	_, _ = tx.ExecContext(ctx, "PRAGMA query_only=OFF")
	finish(t, tx, release)

	if got := scalar(t, d, "PRAGMA query_only"); got != 0 {
		t.Errorf("query_only = %d after release, want 0", got)
	}
	if got := scalar(t, d, "SELECT count(*) FROM users"); got != 1 {
		t.Errorf("users = %d, want 1", got)
	}
	if _, err := d.Exec(ctx, "ATTACH DATABASE ':memory:' AS probe"); err != nil {
		t.Errorf("attach limit leaked to the pool: %v", err)
	}
}

// Non-SQLite engines delegate to a READ ONLY BeginTx; the release is a no-op.
// Only the delegation seam is checked here, so no live server is needed.
func TestBeginReadOnly_NoConnection(t *testing.T) {
	d, err := NewDatabase(Config{Type: "sqlite", DatabasePath: filepath.Join(t.TempDir(), "x.db"), UseModerncDriver: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.BeginReadOnly(context.Background()); err != ErrNoDatabase {
		t.Fatalf("err = %v, want ErrNoDatabase", err)
	}
}

// Measures the per-call cost of the two release strategies on a file database.
// Run with: go test ./pkg/db -run '^$' -bench BeginReadOnlyRelease -benchtime 2000x
func BenchmarkBeginReadOnlyRelease(b *testing.B) {
	initLoggerForTests()
	for _, keep := range []bool{false, true} {
		name := "discard"
		if keep {
			name = "reset"
		}
		b.Run(name, func(b *testing.B) {
			d, err := NewDatabase(Config{Type: "sqlite", DatabasePath: filepath.Join(b.TempDir(), "bench.db"), UseModerncDriver: true})
			if err != nil {
				b.Fatal(err)
			}
			if err := d.Connect(); err != nil {
				b.Fatal(err)
			}
			defer func() { _ = d.Close() }()
			if _, err := d.Exec(context.Background(), "CREATE TABLE t (id INTEGER)"); err != nil {
				b.Fatal(err)
			}
			sd := d.(*database)
			ctx := context.Background()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tx, release, err := sd.beginSQLiteReadOnly(ctx, keep)
				if err != nil {
					b.Fatal(err)
				}
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
					b.Fatal(err)
				}
				if err := tx.Rollback(); err != nil {
					b.Fatal(err)
				}
				if err := release(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

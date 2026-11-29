package usecase

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// Read-only SQLite calls must hold whatever the text classifier lets through.
// These tests run the real use case and repository over temp-file SQLite
// databases (writable target, and a read_only:true target on the same file) and
// assert database state, not just errors.

const (
	sqMain = "sq_main"
	sqRO   = "sq_ro"
)

type sqFixture struct {
	uc      *DatabaseUseCase
	dir     string
	path    string
	checker *sql.DB // independent connection, used only to read state
}

func sqSetup(t *testing.T) *sqFixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "main.db")

	checker, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open checker: %v", err)
	}
	checker.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = checker.Close() })
	for _, stmt := range []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO users (name) VALUES ('a'), ('b'), ('c')",
		"CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO t (v) VALUES ('x')",
	} {
		if _, err := checker.Exec(stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}

	// The read_only target gets its own copy: a mode=ro and a read-write pool on
	// one file in one process made writes on the writable pool fail intermittently.
	roPath := filepath.Join(dir, "ro.db")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	if err := os.WriteFile(roPath, data, 0o600); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}

	if err := dbtools.InitDatabase(&dbtools.Config{Connections: []db.DatabaseConnectionConfig{
		{ID: sqMain, Type: "sqlite", DatabasePath: path, UseModerncDriver: true},
		{ID: sqRO, Type: "sqlite", DatabasePath: roPath, UseModerncDriver: true, ReadOnly: true},
	}}); err != nil {
		t.Fatalf("InitDatabase: %v", err)
	}
	t.Cleanup(func() { _ = dbtools.CloseDatabase() })

	uc := NewDatabaseUseCase(repository.NewDatabaseRepository())
	t.Cleanup(uc.CloseTransactions)
	return &sqFixture{uc: uc, dir: dir, path: path, checker: checker}
}

// pool returns the database/sql pool behind a registered connection.
func (f *sqFixture) pool(t *testing.T, id string) *sql.DB {
	t.Helper()
	d, err := dbtools.GetDatabase(id)
	if err != nil {
		t.Fatalf("GetDatabase(%s): %v", id, err)
	}
	return d.DB()
}

func (f *sqFixture) scalar(t *testing.T, q *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := q.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *sqFixture) users(t *testing.T) int {
	return f.scalar(t, f.checker, "SELECT count(*) FROM users")
}

func TestSQLiteReadOnlyCall_RefusesStackedWrites(t *testing.T) {
	f := sqSetup(t)
	payloads := []string{
		"SELECT 1 /* /* */; DELETE FROM users; SELECT 1",
		"SELECT 1 AS [']; DELETE FROM users; SELECT 1 AS [']",
		"PRAGMA query_only=OFF; DELETE FROM users",
		"SELECT 1; PRAGMA user_version=4242; SELECT 1",
	}
	for _, p := range payloads {
		if _, err := f.uc.ExecuteQuery(roCtx(), sqMain, p, nil); err == nil {
			t.Errorf("query %q succeeded for a db:read caller, want a refusal", p)
		}
		if got := f.users(t); got != 3 {
			t.Fatalf("query %q changed state: users = %d, want 3", p, got)
		}
	}
	if got := f.scalar(t, f.checker, "PRAGMA user_version"); got != 0 {
		t.Fatalf("user_version = %d, want 0", got)
	}
}

func TestSQLiteReadOnlyCall_TransactionRefusesStackedWrites(t *testing.T) {
	f := sqSetup(t)
	ctx := roCtx()
	_, meta, err := f.uc.ExecuteTransaction(ctx, sqMain, "begin", "", "", nil, false)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	txID := meta["transactionId"].(string)
	for _, p := range []string{
		"SELECT 1 /* /* */; DELETE FROM users; SELECT 1",
		"SELECT 1 AS [']; DELETE FROM users; SELECT 1 AS [']",
	} {
		if _, _, err := f.uc.ExecuteTransaction(ctx, sqMain, "execute", txID, p, nil, false); err == nil {
			t.Errorf("transaction statement %q succeeded for a db:read caller, want a refusal", p)
		}
	}
	if _, _, err := f.uc.ExecuteTransaction(ctx, sqMain, "rollback", txID, "", nil, false); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := f.users(t); got != 3 {
		t.Fatalf("users = %d, want 3", got)
	}
}

func TestSQLiteReadOnlyCall_ExplainRefusesStackedWrites(t *testing.T) {
	f := sqSetup(t)
	if _, err := f.uc.ExecuteExplain(roCtx(), sqMain, "SELECT 1 /* /* */; DELETE FROM users; SELECT 1", false); err == nil {
		t.Error("explain of a stacked payload succeeded, want a refusal")
	}
	if got := f.users(t); got != 3 {
		t.Fatalf("users = %d, want 3", got)
	}
}

func TestSQLiteReadOnlyCall_AttachExfilRefused(t *testing.T) {
	f := sqSetup(t)
	secret := filepath.Join(f.dir, "secret.db")
	sdb, err := sql.Open("sqlite", secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"CREATE TABLE secret (k TEXT)", "INSERT INTO secret VALUES ('hunter2')"} {
		if _, err := sdb.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	_ = sdb.Close()

	attach := "ATTACH DATABASE '" + secret + "' AS x"
	for _, id := range []string{sqRO, sqMain} {
		ctx := roCtx()
		for _, p := range []string{
			attach,
			"SELECT 1 /* /* */; " + attach + "; SELECT k FROM x.secret",
		} {
			out, err := f.uc.ExecuteQuery(ctx, id, p, nil)
			if err == nil || strings.Contains(out, "hunter2") {
				t.Errorf("%s: %q leaked or succeeded: out=%q err=%v", id, p, out, err)
			}
		}
	}
}

func TestSQLiteReadOnlyCall_SingleStatementPragmaWritesDoNotStick(t *testing.T) {
	f := sqSetup(t)
	_, err := f.uc.ExecuteQuery(roCtx(), sqMain, "PRAGMA user_version=4242", nil)
	t.Logf("PRAGMA user_version=4242 alone: err=%v", err)
	if got := f.scalar(t, f.checker, "PRAGMA user_version"); got != 0 {
		t.Fatalf("user_version = %d after a read-only call, want 0", got)
	}
}

func TestSQLiteReadOnlyCall_VacuumIntoRefused(t *testing.T) {
	f := sqSetup(t)
	out := filepath.Join(f.dir, "copy.db")
	for _, p := range []string{"VACUUM INTO '" + out + "'", "SELECT 1 /* /* */; VACUUM INTO '" + out + "'; SELECT 1"} {
		if _, err := f.uc.ExecuteQuery(roCtx(), sqMain, p, nil); err == nil {
			t.Errorf("%q succeeded, want a refusal", p)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatalf("VACUUM INTO created %s", out)
	}
}

// After a read-only call that flips session state, the next call on a
// one-connection pool must see defaults: the session connection is discarded.
func TestSQLiteReadOnlyCall_NoStateLeaksToThePool(t *testing.T) {
	f := sqSetup(t)
	pool := f.pool(t, sqMain)
	pool.SetMaxOpenConns(1)
	baselineFK := f.scalar(t, pool, "PRAGMA foreign_keys")
	opposite := "OFF"
	if baselineFK == 0 {
		opposite = "ON"
	}
	for _, p := range []string{"PRAGMA query_only=OFF", "PRAGMA writable_schema=ON", "PRAGMA foreign_keys=" + opposite} {
		_, err := f.uc.ExecuteQuery(roCtx(), sqMain, p, nil)
		t.Logf("%s: err=%v", p, err)
		if got := f.scalar(t, pool, "PRAGMA query_only"); got != 0 {
			t.Fatalf("%s: query_only = %d on the pooled connection, want 0", p, got)
		}
		if got := f.scalar(t, pool, "PRAGMA writable_schema"); got != 0 {
			t.Fatalf("%s: writable_schema = %d, want 0", p, got)
		}
		if got := f.scalar(t, pool, "PRAGMA foreign_keys"); got != baselineFK {
			t.Fatalf("%s: foreign_keys = %d, want %d", p, got, baselineFK)
		}
		if _, err := pool.Exec("ATTACH DATABASE ':memory:' AS probe"); err != nil {
			t.Fatalf("%s: writable ATTACH after a read-only call: %v", p, err)
		}
		if _, err := pool.Exec("DETACH DATABASE probe"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteReadOnlyCall_ReadsStillWork(t *testing.T) {
	f := sqSetup(t)
	for _, id := range []string{sqMain, sqRO} {
		for _, q := range []string{
			"SELECT count(*) FROM users",
			"SELECT 1;",
			"PRAGMA table_info(t)",
			"EXPLAIN QUERY PLAN SELECT * FROM users",
		} {
			if _, err := f.uc.ExecuteQuery(roCtx(), id, q, nil); err != nil {
				t.Errorf("%s: %q failed: %v", id, q, err)
			}
		}
		out, err := f.uc.ExecuteQuery(roCtx(), id, "SELECT name FROM users WHERE id = ?", []interface{}{2})
		if err != nil || !strings.Contains(out, "b") {
			t.Errorf("%s: parameterised query: out=%q err=%v", id, out, err)
		}
		if _, err := f.uc.ExecuteExplain(roCtx(), id, "SELECT * FROM users", false); err != nil {
			t.Errorf("%s: explain: %v", id, err)
		}
	}

	// A read-only transaction still serves a read and commits.
	ctx := roCtx()
	_, meta, err := f.uc.ExecuteTransaction(ctx, sqMain, "begin", "", "", nil, false)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	txID := meta["transactionId"].(string)
	if _, _, err := f.uc.ExecuteTransaction(ctx, sqMain, "execute", txID, "SELECT 1", nil, false); err != nil {
		t.Errorf("read in read-only transaction: %v", err)
	}
	if _, _, err := f.uc.ExecuteTransaction(ctx, sqMain, "commit", txID, "", nil, false); err != nil {
		t.Errorf("commit: %v", err)
	}
	if got := f.scalar(t, f.pool(t, sqMain), "PRAGMA query_only"); got != 0 {
		t.Errorf("query_only = %d after the transaction, want 0", got)
	}
}

func TestSQLiteWriterCall_StillRunsStackedWrites(t *testing.T) {
	f := sqSetup(t)
	ctx := writerCtx()
	if _, err := f.uc.ExecuteStatement(ctx, sqMain, "INSERT INTO users (name) VALUES ('d'); INSERT INTO users (name) VALUES ('e')", nil); err != nil {
		t.Fatalf("stacked writes for a db:write caller: %v", err)
	}
	if got := f.users(t); got != 5 {
		t.Fatalf("users = %d, want 5", got)
	}
	if _, err := f.uc.ExecuteQuery(ctx, sqMain, "SELECT 1; SELECT 2", nil); err != nil {
		t.Fatalf("stacked reads for a db:write caller: %v", err)
	}
}

func TestSQLiteReadOnlyCall_SequentialCallsOnSingleConnectionPool(t *testing.T) {
	f := sqSetup(t)
	f.pool(t, sqMain).SetMaxOpenConns(1)
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			if _, err := f.uc.ExecuteQuery(roCtx(), sqMain, "SELECT count(*) FROM users", nil); err != nil {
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
		t.Fatal("sequential read-only calls did not finish in 5s")
	}
}

func TestSupportsReadOnlyTx_IncludesSQLite(t *testing.T) {
	for _, typ := range []string{"sqlite", "sqlite3", "postgres", "timescale"} {
		if !supportsReadOnlyTx(typ) {
			t.Errorf("supportsReadOnlyTx(%q) = false, want true", typ)
		}
	}
	for _, typ := range []string{"mysql", "oracle"} {
		if supportsReadOnlyTx(typ) {
			t.Errorf("supportsReadOnlyTx(%q) = true, want false", typ)
		}
	}
}

package usecase

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// Live MySQL tests for executable comments (/*!NNNNN ... */). They skip unless
// MYSQL_EXEC_COMMENT_PORT and MYSQL_EXEC_COMMENT_PASSWORD are set. The server
// is a throwaway mysql:8.4 container on 127.0.0.1 started by the test runner;
// the password is read from the environment and never printed.

const (
	mecWritableID = "mec_writable"
	mecReadOnlyID = "mec_readonly"
)

// mecLiveSetup registers a writable and a read_only MySQL target, resets the
// fixture and returns the use case plus a separate connection for checks.
func mecLiveSetup(t *testing.T) (*DatabaseUseCase, *sql.DB, string) {
	t.Helper()
	pw := os.Getenv("MYSQL_EXEC_COMMENT_PASSWORD")
	port, err := strconv.Atoi(os.Getenv("MYSQL_EXEC_COMMENT_PORT"))
	if pw == "" || err != nil {
		t.Skip("set MYSQL_EXEC_COMMENT_PASSWORD and MYSQL_EXEC_COMMENT_PORT to run the MySQL executable-comment live tests")
	}
	target := func(id string, readOnly bool) db.DatabaseConnectionConfig {
		return db.DatabaseConnectionConfig{
			ID: id, Type: "mysql", Host: "127.0.0.1", Port: port,
			User: "root", PasswordEnv: "MYSQL_EXEC_COMMENT_PASSWORD", Name: "db1", ReadOnly: readOnly,
		}
	}
	if err := dbtools.InitDatabase(&dbtools.Config{Connections: []db.DatabaseConnectionConfig{
		target(mecWritableID, false), target(mecReadOnlyID, true),
	}}); err != nil {
		t.Fatalf("InitDatabase: %v", err)
	}
	t.Cleanup(func() { _ = dbtools.CloseDatabase() })

	checker, err := sql.Open("mysql", fmt.Sprintf("root:%s@tcp(127.0.0.1:%d)/db1", pw, port))
	if err != nil {
		t.Fatalf("open checker: %v", err)
	}
	t.Cleanup(func() { _ = checker.Close() })

	for _, stmt := range []string{
		"DROP TABLE IF EXISTS mec_t",
		"CREATE TABLE mec_t (id INT PRIMARY KEY, v VARCHAR(16))",
		"INSERT INTO mec_t VALUES (1, 'a'), (2, 'b'), (3, 'c')",
	} {
		if _, err := checker.Exec(stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	uc := NewDatabaseUseCase(repository.NewDatabaseRepository())
	return uc, checker, fmt.Sprintf("root:%s@tcp(127.0.0.1:%d)/db1", pw, port)
}

func mecRowCount(t *testing.T, checker *sql.DB) int {
	t.Helper()
	var n int
	if err := checker.QueryRow("SELECT COUNT(*) FROM mec_t").Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// A hidden DELETE, run by a db:read caller on a writable database, must be
// refused and leave the rows alone.
func TestMySQLExecComment_Live_HiddenDeleteRefused(t *testing.T) {
	uc, checker, _ := mecLiveSetup(t)
	before := mecRowCount(t, checker)

	_, err := uc.ExecuteQuery(roCtx(), mecWritableID, "/*!50000 DELETE FROM mec_t*/", nil)
	requireReadOnlyRefusal(t, err)
	if after := mecRowCount(t, checker); after != before {
		t.Fatalf("hidden DELETE changed rows: before %d after %d", before, after)
	}
}

// A versioned hint inside a read must not change what the read returns.
func TestMySQLExecComment_Live_HintedSelectStillReturnsRows(t *testing.T) {
	uc, _, _ := mecLiveSetup(t)

	out, err := uc.ExecuteQuery(roCtx(), mecWritableID, "SELECT 1 /*!40000 SQL_NO_CACHE */ FROM mec_t", nil)
	if err != nil {
		t.Fatalf("hinted read failed: %v", err)
	}
	t.Logf("hinted read output: %s", out)
	if out == "" {
		t.Fatalf("hinted read returned no output")
	}
}

// Report-only question: on a read_only MySQL target, can a hidden session
// change in one call let a later call in the same pooled connection write?
// Each call goes through the use case as a db:read caller.
func TestMySQLExecComment_Live_ReadOnlyTargetHiddenSetThenWrite(t *testing.T) {
	uc, checker, _ := mecLiveSetup(t)
	before := mecRowCount(t, checker)

	_, setErr := uc.ExecuteQuery(roCtx(), mecReadOnlyID, "/*! SET SESSION transaction_read_only=0 */", nil)
	_, writeErr := uc.ExecuteQuery(roCtx(), mecReadOnlyID, "/*!50000 INSERT INTO mec_t VALUES (9, 'z')*/", nil)
	t.Logf("hidden SET err=%v; hidden INSERT err=%v", setErr, writeErr)
	if after := mecRowCount(t, checker); after != before {
		t.Fatalf("read_only target accepted a write after a hidden SET: before %d after %d", before, after)
	}
}

// Server-side reference, no use-case guard: a pinned connection opened with the
// same transaction_read_only=1 session option that a read_only target gets
// (pkg/db/db.go buildMySQLConnStr). Logs whether the hidden SET then lets an
// INSERT on that connection succeed.
func TestMySQLExecComment_Live_ReadOnlySessionServerReference(t *testing.T) {
	_, checker, dsn := mecLiveSetup(t)
	before := mecRowCount(t, checker)

	raw, err := sql.Open("mysql", dsn+"?parseTime=true&transaction_read_only=1")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	raw.SetMaxOpenConns(1)
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatalf("pin conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	var ro string
	if err := conn.QueryRowContext(context.Background(), "SELECT @@SESSION.transaction_read_only").Scan(&ro); err != nil {
		t.Fatalf("read session flag: %v", err)
	}
	_, setErr := conn.ExecContext(context.Background(), "/*! SET SESSION transaction_read_only=0 */")
	_, insErr := conn.ExecContext(context.Background(), "INSERT INTO mec_t VALUES (9, 'z')")
	t.Logf("session transaction_read_only before SET=%s; SET err=%v; INSERT err=%v", ro, setErr, insErr)
	if after := mecRowCount(t, checker); after != before {
		t.Logf("server-side: INSERT on the pinned read_only-session connection succeeded after the hidden SET (rows %d -> %d)", before, after)
	}
}

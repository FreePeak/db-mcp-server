package usecase

import (
	"context"
	"testing"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// TestExecuteQuery_MySQLStackedBackslashLive proves that a read_only MySQL
// query path cannot run a second statement hidden behind a backslash-escaped
// quote. The classifier reads the payload as one string (PostgreSQL lexing),
// so the guard lets it through; the server must still refuse the stacked
// statements because the driver does not enable multiple statements per call.
// The payload lifts the session's read-only flag first, so the DROP would
// succeed if the server ran it. The marker table must survive.
// Skips when the MySQL container from docker-compose.test.yml is unreachable.
func TestExecuteQuery_MySQLStackedBackslashLive(t *testing.T) {
	const dsn = "user1:password1@tcp(localhost:13306)/db1?parseTime=true"
	rw := openLive(t, "mysql", dsn)

	const marker = "sql_guard_stack_marker"
	if _, err := rw.db.Exec("DROP TABLE IF EXISTS " + marker); err != nil {
		t.Fatalf("drop stale marker: %v", err)
	}
	if _, err := rw.db.Exec("CREATE TABLE " + marker + " (id INT)"); err != nil {
		t.Fatalf("create marker: %v", err)
	}
	t.Cleanup(func() { _, _ = rw.db.Exec("DROP TABLE IF EXISTS " + marker) })

	err := dbtools.InitDatabase(&dbtools.Config{MultiDBConfig: &db.MultiDBConfig{
		SchemaVersion: 1,
		Connections: []db.DatabaseConnectionConfig{{
			ID: "mysql_ro_stack", Type: "mysql", Host: "localhost", Port: 13306,
			User: "user1", Password: "password1", Name: "db1", ReadOnly: true,
		}},
	}})
	if err != nil {
		t.Fatalf("InitDatabase failed: %v", err)
	}
	defer func() { _ = dbtools.CloseDatabase() }()

	uc := NewDatabaseUseCase(repository.NewDatabaseRepository())
	payload := `SELECT 'x\''; SET SESSION transaction_read_only=0; DROP TABLE ` + marker + `; -- '`
	_, qerr := uc.ExecuteQuery(context.Background(), "mysql_ro_stack", payload, nil)
	t.Logf("query returned: %v", qerr)

	var n int
	if err := rw.db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'db1' AND table_name = ?", marker).Scan(&n); err != nil {
		t.Fatalf("check marker: %v", err)
	}
	if n != 1 {
		t.Fatalf("stacked DROP executed on read_only connection: marker table is gone (query err=%v)", qerr)
	}
	if qerr == nil {
		t.Fatalf("expected the server to reject the stacked statement, got no error")
	}
}

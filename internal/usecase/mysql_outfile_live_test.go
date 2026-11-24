package usecase

import (
	"context"
	"strings"
	"testing"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// TestExecuteQuery_MySQLFileWriteLive proves that the query path refuses
// MySQL file-writing SELECTs on a read_only connection before the engine runs
// them. The output path sits in a directory that does not exist, so if the
// guard regresses the engine fails with a file error and nothing is written.
// Skips when the MySQL container from docker-compose.test.yml is unreachable.
func TestExecuteQuery_MySQLFileWriteLive(t *testing.T) {
	const dsn = "user1:password1@tcp(localhost:13306)/db1?parseTime=true"
	openLive(t, "mysql", dsn)

	err := dbtools.InitDatabase(&dbtools.Config{MultiDBConfig: &db.MultiDBConfig{
		SchemaVersion: 1,
		Connections: []db.DatabaseConnectionConfig{{
			ID: "mysql_ro_live", Type: "mysql", Host: "localhost", Port: 13306,
			User: "user1", Password: "password1", Name: "db1", ReadOnly: true,
		}},
	}})
	if err != nil {
		t.Fatalf("InitDatabase failed: %v", err)
	}
	defer func() { _ = dbtools.CloseDatabase() }()

	const target = "/dbmcp-regression-missing-dir/out"
	cases := []struct {
		name  string
		query string
	}{
		{"plain outfile", "SELECT 1 INTO OUTFILE '" + target + ".txt'"},
		{"comment split outfile", "SELECT 1 INTO/**/OUTFILE '" + target + ".txt'"},
		{"executable comment outfile", "SELECT 1 /*!INTO OUTFILE '" + target + ".txt'*/"},
		{"comment split dumpfile", "SELECT 1 INTO/**/DUMPFILE '" + target + ".bin'"},
	}

	uc := NewDatabaseUseCase(repository.NewDatabaseRepository())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := uc.ExecuteQuery(context.Background(), "mysql_ro_live", tc.query, nil)
			if err == nil || !strings.Contains(err.Error(), "read-only") {
				t.Fatalf("expected the read-only guard to refuse %q, got err=%v", tc.query, err)
			}
		})
	}
}

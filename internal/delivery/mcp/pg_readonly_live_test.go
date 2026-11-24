package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"

	cortexServer "github.com/FreePeak/cortex/pkg/server"
	sdkAuth "github.com/modelcontextprotocol/go-sdk/auth"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/internal/usecase"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// The PostgreSQL read-only live tests drive the same handler a tools/call
// reaches (adaptCortexHandler: scope gate, caller, then the use case) against
// a real PostgreSQL 16 server. They run only when PG_READONLY_LIVE_PASSWORD is
// set; the server is expected at 127.0.0.1:55416, database advdb, owned by a
// non-superuser role pgro_owner. Start one with:
//
//	docker run -d --name <name> -p 127.0.0.1:55416:5432 -e POSTGRES_PASSWORD=... postgres:16-alpine
//
// and create the role and database as the superuser. The password is read
// from the environment only.

const (
	liveROID    = "pg_ro" // connection with read_only: true
	liveRWID    = "pg_rw" // writable connection
	liveTable   = "ro_probe"
	liveSeq     = "ro_seq"
	liveSeqW    = "ro_seq_w"
	liveBalance = "balance"
)

// liveSeedSQL recreates the probe objects so every subtest starts from the
// same state, regardless of what an earlier payload changed.
var liveSeedSQL = []string{
	"DROP TABLE IF EXISTS " + liveTable,
	"DROP SEQUENCE IF EXISTS " + liveSeq,
	"DROP SEQUENCE IF EXISTS " + liveSeqW,
	"CREATE TABLE " + liveTable + " (id int primary key, " + liveBalance + " int)",
	"INSERT INTO " + liveTable + " VALUES (2, 5)",
	"CREATE SEQUENCE " + liveSeq + " START 100",
	"CREATE SEQUENCE " + liveSeqW + " START 100",
}

// setupLivePostgres registers the read-only and writable connections through
// the production config and repository path, seeds the probe objects, and
// returns the use case that the handler runs. Each call starts fresh pools so
// a session change from one subtest cannot leak into the next.
func setupLivePostgres(t *testing.T) *usecase.DatabaseUseCase {
	t.Helper()
	if os.Getenv("PG_READONLY_LIVE_PASSWORD") == "" {
		t.Skip("set PG_READONLY_LIVE_PASSWORD to run the PostgreSQL read-only live tests")
	}
	conn := func(id string, readOnly bool) db.DatabaseConnectionConfig {
		return db.DatabaseConnectionConfig{
			ID: id, Type: "postgres", Host: "127.0.0.1", Port: 55416,
			User: "pgro_owner", PasswordEnv: "PG_READONLY_LIVE_PASSWORD",
			Name: "advdb", SSLMode: "disable", ReadOnly: readOnly,
		}
	}
	require.NoError(t, dbtools.InitDatabase(&dbtools.Config{
		Connections: []db.DatabaseConnectionConfig{conn(liveROID, true), conn(liveRWID, false)},
	}))
	t.Cleanup(func() { _ = dbtools.CloseDatabase() })

	rw := liveSQL(t, liveRWID)
	for _, stmt := range liveSeedSQL {
		_, err := rw.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	return usecase.NewDatabaseUseCase(repository.NewDatabaseRepository())
}

// liveSQL returns the raw pool of a registered connection, capped at one
// connection so a session setting changed by one call is seen by the next.
func liveSQL(t *testing.T, id string) *sql.DB {
	t.Helper()
	database, err := dbtools.GetDatabase(id)
	require.NoError(t, err)
	pool := database.DB()
	pool.SetMaxOpenConns(1)
	return pool
}

// liveCall sends one tools/call through adaptCortexHandler. A nil scopes slice
// means no token (stdio-like); otherwise the token carries those scopes.
func liveCall(t *testing.T, uc *usecase.DatabaseUseCase, scopes []string, tool string, args map[string]interface{}) (string, bool) {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	handler := adaptCortexHandler(func(ctx context.Context, req cortexServer.ToolCallRequest) (interface{}, error) {
		dbID := getStringParam(req.Parameters, "database")
		var out string
		var err error
		if strings.HasPrefix(req.Name, "explain") {
			out, err = uc.ExecuteExplain(ctx, dbID, getStringParam(req.Parameters, "statement"), true)
		} else {
			out, err = uc.ExecuteQueryMasked(ctx, dbID, getStringParam(req.Parameters, "query"), nil, false)
		}
		if err != nil {
			return nil, err
		}
		return &Response{Content: []TextContent{{Type: "text", Text: out}}}, nil
	})
	request := &sdkmcp.CallToolRequest{
		Params: &sdkmcp.CallToolParamsRaw{Name: tool, Arguments: raw},
	}
	if scopes != nil {
		request.Extra = &sdkmcp.RequestExtra{TokenInfo: &sdkAuth.TokenInfo{Scopes: scopes}}
	}
	result, err := handler(context.Background(), request)
	require.NoError(t, err)
	text := ""
	if len(result.Content) > 0 {
		if tc, ok := result.Content[0].(*sdkmcp.TextContent); ok {
			text = tc.Text
		}
	}
	return text, result.IsError
}

// liveScalar reads one value through a registered connection.
func liveScalar(t *testing.T, id, query string) string {
	t.Helper()
	var out string
	require.NoError(t, liveSQL(t, id).QueryRow(query).Scan(&out))
	return out
}

// TestPostgresReadOnly_StackedStatementsCannotWrite checks that a read_only
// PostgreSQL connection refuses statements that hide a session change and a
// write behind lexer differences or after a statement separator.
func TestPostgresReadOnly_StackedStatementsCannotWrite(t *testing.T) {
	const write = "UPDATE ro_probe SET balance = 999 WHERE id = 2"
	payloads := map[string]string{
		"dollar tag glued to identifier": "SELECT 1 AS x$a$; SET default_transaction_read_only = off; COMMIT; " + write + "; SELECT 1 AS y$a$",
		"line comment ended by CR":       "SELECT 1 --c\r; SET default_transaction_read_only = off; COMMIT; " + write + "; SELECT 2 --x",
		"escape string backslash quote":  "SELECT E'\\'' AS a; SET default_transaction_read_only = off; COMMIT; " + write + "; SELECT 1 AS b --'",
		"nested block comment":           "SELECT 1 /* /* */ x ' */ ; SET default_transaction_read_only = off; COMMIT; " + write,
	}
	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			uc := setupLivePostgres(t)
			_, isError := liveCall(t, uc, nil, "query", map[string]interface{}{"database": liveROID, "query": payload})
			require.True(t, isError, "stacked payload must be refused on a read_only connection")
			require.Equal(t, "5", liveScalar(t, liveRWID, "SELECT balance FROM "+liveTable+" WHERE id = 2"), "row must be unchanged")
			require.Equal(t, "on", liveScalar(t, liveROID, "SELECT current_setting('default_transaction_read_only')"), "read-only default must still be on")
		})
	}
}

// TestPostgresReadOnly_SessionDefaultCannotBeLifted checks that a set_config
// call cannot lift the read-only default and then write in the same call.
func TestPostgresReadOnly_SessionDefaultCannotBeLifted(t *testing.T) {
	t.Run("direct set_config is refused", func(t *testing.T) {
		uc := setupLivePostgres(t)
		_, isError := liveCall(t, uc, nil, "query", map[string]interface{}{
			"database": liveROID,
			"query":    "SELECT set_config('default_transaction_read_only','off',false)",
		})
		require.True(t, isError)
		require.Equal(t, "on", liveScalar(t, liveROID, "SELECT current_setting('default_transaction_read_only')"))
	})

	t.Run("set_config hidden by a lexer differential cannot be followed by a write", func(t *testing.T) {
		uc := setupLivePostgres(t)
		payload := "SELECT 1 AS x$a$; SELECT set_config('default_transaction_read_only','off',false); COMMIT; UPDATE " + liveTable + " SET " + liveBalance + " = 999 WHERE id = 2; SELECT 1 AS y$a$"
		liveCall(t, uc, nil, "query", map[string]interface{}{"database": liveROID, "query": payload})
		require.Equal(t, "5", liveScalar(t, liveRWID, "SELECT "+liveBalance+" FROM "+liveTable+" WHERE id = 2"), "row must be unchanged")
		require.Equal(t, "on", liveScalar(t, liveROID, "SELECT current_setting('default_transaction_read_only')"))
	})
}

// TestPostgresWritable_ReadScopeCannotWrite checks that a token with only
// db:read cannot write through read-classified SQL on a writable PostgreSQL
// connection, through query or explain.
func TestPostgresWritable_ReadScopeCannotWrite(t *testing.T) {
	readScope := []string{"db:read"}
	readWriteScope := []string{"db:read", "db:write"}

	t.Run("db:read query cannot call a sequence write", func(t *testing.T) {
		uc := setupLivePostgres(t)
		_, isError := liveCall(t, uc, readScope, "query", map[string]interface{}{
			"database": liveRWID,
			"query":    "SELECT setval('" + liveSeq + "', 999)",
		})
		require.True(t, isError, "db:read query must fail on a writable connection")
		require.Equal(t, "100", liveScalar(t, liveRWID, "SELECT last_value FROM "+liveSeq))
	})

	t.Run("db:read explain cannot execute a sequence write", func(t *testing.T) {
		uc := setupLivePostgres(t)
		_, isError := liveCall(t, uc, readScope, "explain", map[string]interface{}{
			"database":  liveRWID,
			"statement": "SELECT setval('" + liveSeq + "', 999)",
		})
		require.True(t, isError, "db:read explain analyze must fail on a writable connection")
		require.Equal(t, "100", liveScalar(t, liveRWID, "SELECT last_value FROM "+liveSeq))
	})

	t.Run("db:read reads still work", func(t *testing.T) {
		uc := setupLivePostgres(t)
		text, isError := liveCall(t, uc, readScope, "query", map[string]interface{}{
			"database": liveRWID,
			"query":    "SELECT balance FROM " + liveTable + " WHERE id = 2",
		})
		require.False(t, isError, text)
		require.Contains(t, text, "5")
	})

	t.Run("db:write sequence write succeeds", func(t *testing.T) {
		uc := setupLivePostgres(t)
		text, isError := liveCall(t, uc, readWriteScope, "query", map[string]interface{}{
			"database": liveRWID,
			"query":    "SELECT setval('" + liveSeqW + "', 999)",
		})
		require.False(t, isError, text)
		require.Equal(t, "999", liveScalar(t, liveRWID, "SELECT last_value FROM "+liveSeqW))
	})
}

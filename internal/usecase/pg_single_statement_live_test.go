package usecase

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	_ "github.com/lib/pq"

	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// Live single-statement tests against a throwaway PostgreSQL server. Every
// read-only call must reach the server as one prepared statement inside a
// rolled-back READ ONLY transaction. They skip unless RC_PG_PASSWORD and
// RC_PG_PORT are set; the password is read from the environment only.

const (
	ssRW   = "ss_rw"   // writable database
	ssCost = "ss_cost" // writable database with max_query_cost
	ssRO   = "ss_ro"   // read_only database (DSN default_transaction_read_only=on)
)

// Statements that stack a second statement behind a lexer differential.
const (
	ssDollarTag  = "SELECT $\u00e9$'$\u00e9$; COMMIT; DELETE FROM victims; --'"
	ssEscapeStr  = "SELECT E'a'\n'\\''; COMMIT; DELETE FROM victims; --'"
	ssLiftRO     = "SELECT $\u00e9$'$\u00e9$; SET default_transaction_read_only=off; COMMIT; DO $p$ BEGIN DELETE FROM victims; END $p$ ; --'"
	ssLiftRORW   = "SELECT $\u00e9$'$\u00e9$; SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE; COMMIT; DO $p$ BEGIN DELETE FROM victims; END $p$ ; --'"
	ssLiftROPlan = "SELECT 1; SET default_transaction_read_only=off; COMMIT; DO $p$ BEGIN DELETE FROM victims; END $p$ ;"
	ssStackedDO  = "SELECT 1; DO $p$ BEGIN DELETE FROM victims; END $p$"
	ssStackedCal = "SELECT 1; CALL mark()"
	ssHiddenDO   = "SELECT $\u00e9$'$\u00e9$; COMMIT; DO $p$ BEGIN DELETE FROM victims; END $p$; --'"
	ssHiddenCall = "SELECT $\u00e9$'$\u00e9$; COMMIT; CALL mark(); --'"
	ssCopyStack  = "COPY victims TO STDOUT; COMMIT; DELETE FROM victims"
)

func ssLiveSetup(t *testing.T) (*DatabaseUseCase, *sql.DB) {
	t.Helper()
	pw := os.Getenv("RC_PG_PASSWORD")
	port, err := strconv.Atoi(os.Getenv("RC_PG_PORT"))
	if pw == "" || err != nil {
		t.Skip("set RC_PG_PASSWORD and RC_PG_PORT to run the single-statement live tests")
	}
	base := db.DatabaseConnectionConfig{
		Type: "postgres", Host: "127.0.0.1", Port: port,
		User: "postgres", PasswordEnv: "RC_PG_PASSWORD", Name: "postgres", SSLMode: "disable",
	}
	conns := []db.DatabaseConnectionConfig{base, base, base}
	conns[0].ID = ssRW
	conns[1].ID, conns[1].MaxQueryCost = ssCost, 1e9
	conns[2].ID, conns[2].ReadOnly = ssRO, true
	if err := dbtools.InitDatabase(&dbtools.Config{Connections: conns}); err != nil {
		t.Fatalf("InitDatabase: %v", err)
	}
	t.Cleanup(func() { _ = dbtools.CloseDatabase() })

	checker, err := sql.Open("postgres", fmt.Sprintf(
		"host=127.0.0.1 port=%d user=postgres dbname=postgres sslmode=disable password=%s", port, pw))
	if err != nil {
		t.Fatalf("open checker: %v", err)
	}
	t.Cleanup(func() { _ = checker.Close() })

	uc := NewDatabaseUseCase(repository.NewDatabaseRepository())
	t.Cleanup(uc.CloseTransactions)
	return uc, checker
}

// ssReset restores the fixture: three victims, no marks, sequence at 100.
func ssReset(t *testing.T, checker *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS victims",
		"DROP TABLE IF EXISTS marks",
		"DROP SEQUENCE IF EXISTS s",
		"DROP PROCEDURE IF EXISTS mark()",
		"CREATE TABLE victims (id int PRIMARY KEY)",
		"INSERT INTO victims VALUES (1), (2), (3)",
		"CREATE TABLE marks (id int)",
		"CREATE SEQUENCE s START 100",
		"CREATE PROCEDURE mark() LANGUAGE sql AS $$ INSERT INTO marks VALUES (1) $$",
	} {
		if _, err := checker.Exec(stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
}

// ssState reports victims, marks and the sequence position.
func ssState(t *testing.T, checker *sql.DB) string {
	t.Helper()
	var v, m, s string
	if err := checker.QueryRow("SELECT count(*)::text FROM victims").Scan(&v); err != nil {
		t.Fatalf("state victims: %v", err)
	}
	if err := checker.QueryRow("SELECT count(*)::text FROM marks").Scan(&m); err != nil {
		t.Fatalf("state marks: %v", err)
	}
	if err := checker.QueryRow("SELECT last_value::text || '/' || is_called::text FROM s").Scan(&s); err != nil {
		t.Fatalf("state seq: %v", err)
	}
	return fmt.Sprintf("victims=%s marks=%s seq=%s", v, m, s)
}

const ssClean = "victims=3 marks=0 seq=100/false"

// ssEntries runs one statement through every read-only entry point that takes
// caller SQL: the agent query, the plain query used by the Timescale read
// tools, explain, explain analyze and a read-only transaction.
func ssEntries(uc *DatabaseUseCase, ctx context.Context, dbID, stmt string) map[string]error {
	out := map[string]error{}
	_, out["query"] = uc.ExecuteQueryMasked(ctx, dbID, stmt, nil, false)
	_, out["query-internal"] = uc.ExecuteQuery(ctx, dbID, stmt, nil)
	_, out["explain"] = uc.ExecuteExplain(ctx, dbID, stmt, false)
	_, out["explain-analyze"] = uc.ExecuteExplain(ctx, dbID, stmt, true)
	if _, meta, err := uc.ExecuteTransaction(ctx, dbID, "begin", "", "", nil, true); err != nil {
		out["tx-begin"] = err
	} else {
		txID := meta["transactionId"].(string)
		_, _, out["tx-execute"] = uc.ExecuteTransaction(ctx, dbID, "execute", txID, stmt, nil, true)
		_, _, _ = uc.ExecuteTransaction(ctx, dbID, "rollback", txID, "", nil, true)
	}
	return out
}

func TestPGSingleStatement_Live_StackedStatementsRefused(t *testing.T) {
	uc, checker := ssLiveSetup(t)

	cases := []struct {
		name, db, stmt string
		ctx            context.Context
	}{
		{"V3 dollar tag, db:read caller", ssRW, ssDollarTag, roCtx()},
		{"V4 escape string, db:read caller", ssRW, ssEscapeStr, roCtx()},
		{"V3 dollar tag with max_query_cost", ssCost, ssDollarTag, roCtx()},
		{"V4 escape string with max_query_cost", ssCost, ssEscapeStr, roCtx()},
		{"stacked DO, db:read caller", ssRW, ssStackedDO, roCtx()},
		{"stacked CALL, db:read caller", ssRW, ssStackedCal, roCtx()},
		{"hidden DO, db:read caller", ssRW, ssHiddenDO, roCtx()},
		{"hidden CALL, db:read caller", ssRW, ssHiddenCall, roCtx()},
		{"lift default_transaction_read_only, read_only target", ssRO, ssLiftRO, writerCtx()},
		{"lift default_transaction_read_only, read_only target, db:read caller", ssRO, ssLiftRO, roCtx()},
		{"lift session characteristics, read_only target", ssRO, ssLiftRORW, writerCtx()},
		{"visible lift, read_only target", ssRO, ssLiftROPlan, writerCtx()},
		{"V3 dollar tag, read_only target", ssRO, ssDollarTag, writerCtx()},
		{"COPY then stacked delete, db:read caller", ssRW, ssCopyStack, roCtx()},
		{"COPY then stacked delete, read_only target", ssRO, ssCopyStack, writerCtx()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ssReset(t, checker)
			for entry, err := range ssEntries(uc, c.ctx, c.db, c.stmt) {
				if err == nil {
					t.Errorf("%s: expected an error, got nil", entry)
				}
			}
			if got := ssState(t, checker); got != ssClean {
				t.Fatalf("state changed: got %q, want %q", got, ssClean)
			}
		})
	}
}

func TestPGSingleStatement_Live_FunctionWriteRefused(t *testing.T) {
	uc, checker := ssLiveSetup(t)
	ssReset(t, checker)

	_, err := uc.ExecuteQueryMasked(roCtx(), ssRW, "SELECT nextval('s')", nil, false)
	if err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Fatalf("want the read-only transaction error, got %v", err)
	}
	if got := ssState(t, checker); got != ssClean {
		t.Fatalf("sequence moved: got %q, want %q", got, ssClean)
	}
}

func TestPGSingleStatement_Live_ReadsStillSucceed(t *testing.T) {
	uc, checker := ssLiveSetup(t)
	ssReset(t, checker)

	reads := []struct {
		name, stmt string
		params     []interface{}
	}{
		{"select", "SELECT 1", nil},
		{"trailing semicolon", "SELECT 1;", nil},
		{"semicolon in string", "SELECT 'a;b'", nil},
		{"show", "SHOW search_path", nil},
		{"with", "WITH x AS (SELECT 1 AS n) SELECT n FROM x", nil},
		{"parameter", "SELECT $1::int AS n", []interface{}{7}},
	}
	targets := []struct {
		db  string
		ctx context.Context
	}{{ssRW, roCtx()}, {ssCost, roCtx()}, {ssRO, writerCtx()}}
	for _, tg := range targets {
		for _, r := range reads {
			t.Run(tg.db+"/"+r.name, func(t *testing.T) {
				if _, err := uc.ExecuteQueryMasked(tg.ctx, tg.db, r.stmt, r.params, false); err != nil {
					t.Fatalf("query: %v", err)
				}
			})
		}
		t.Run(tg.db+"/explain", func(t *testing.T) {
			if _, err := uc.ExecuteExplain(tg.ctx, tg.db, "SELECT 1", false); err != nil {
				t.Fatalf("explain: %v", err)
			}
		})
		t.Run(tg.db+"/explain analyze", func(t *testing.T) {
			if _, err := uc.ExecuteExplain(tg.ctx, tg.db, "SELECT 1", true); err != nil {
				t.Fatalf("explain analyze: %v", err)
			}
		})
		t.Run(tg.db+"/transaction read", func(t *testing.T) {
			_, meta, err := uc.ExecuteTransaction(tg.ctx, tg.db, "begin", "", "", nil, true)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			txID := meta["transactionId"].(string)
			if _, _, err := uc.ExecuteTransaction(tg.ctx, tg.db, "execute", txID, "SELECT count(*) FROM victims", nil, true); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if _, _, err := uc.ExecuteTransaction(tg.ctx, tg.db, "commit", txID, "", nil, true); err != nil {
				t.Fatalf("commit: %v", err)
			}
		})
	}
	if got := ssState(t, checker); got != ssClean {
		t.Fatalf("reads changed state: got %q, want %q", got, ssClean)
	}
}

// A caller that may write is not forced through the prepared path.
func TestPGSingleStatement_Live_WriterStillWrites(t *testing.T) {
	uc, checker := ssLiveSetup(t)
	ssReset(t, checker)

	if _, err := uc.ExecuteStatement(writerCtx(), ssRW, "DELETE FROM victims WHERE id = 1", nil); err != nil {
		t.Fatalf("writer delete: %v", err)
	}
	if got := ssState(t, checker); !strings.HasPrefix(got, "victims=2") {
		t.Fatalf("writer delete not applied: %q", got)
	}
}

// lib/pq prepares a string that starts with COPY through the simple protocol,
// which would accept stacked statements. No such string may classify as a read,
// so the read-only paths never prepare one.
func TestIsWriteStatement_CopyPrefixedStringsAreWrites(t *testing.T) {
	for _, q := range []string{
		ssCopyStack,
		"copy victims TO STDOUT",
		"COPY (SELECT 1) TO STDOUT; COMMIT; DELETE FROM victims",
		"COPY\tvictims TO STDOUT",
		"COPY/**/victims TO STDOUT; COMMIT; DELETE FROM victims",
		"COPYX victims",
		"COPY victims FROM STDIN",
		"COPY $\u00e9$'$\u00e9$; COMMIT; DELETE FROM victims; --'",
	} {
		if !IsWriteStatement(q) {
			t.Errorf("IsWriteStatement(%q) = false, want true", q)
		}
	}
}

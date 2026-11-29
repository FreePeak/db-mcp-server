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

// Live read-only caller tests against a writable PostgreSQL server, through the
// real repository adapter. They skip unless RC_PG_PASSWORD and RC_PG_PORT are
// set; the password is read from the environment and never printed. The
// server is a throwaway container on 127.0.0.1 started by the test runner.

const rcConnID = "rc_pg"

// rcLiveSetup registers the server, resets the fixture and returns the use
// case plus a separate connection used only to read state.
func rcLiveSetup(t *testing.T) (*DatabaseUseCase, *sql.DB) {
	t.Helper()
	pw := os.Getenv("RC_PG_PASSWORD")
	port, err := strconv.Atoi(os.Getenv("RC_PG_PORT"))
	if pw == "" || err != nil {
		t.Skip("set RC_PG_PASSWORD and RC_PG_PORT to run the read-only caller live tests")
	}
	if err := dbtools.InitDatabase(&dbtools.Config{Connections: []db.DatabaseConnectionConfig{{
		ID: rcConnID, Type: "postgres", Host: "127.0.0.1", Port: port,
		User: "postgres", PasswordEnv: "RC_PG_PASSWORD", Name: "postgres", SSLMode: "disable",
	}}}); err != nil {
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

	for _, stmt := range []string{
		"DROP TABLE IF EXISTS rc_t",
		"DROP SEQUENCE IF EXISTS rc_seq",
		"CREATE TABLE rc_t (id int PRIMARY KEY, v text)",
		"INSERT INTO rc_t VALUES (1, 'a'), (2, 'b')",
		"CREATE SEQUENCE rc_seq START 100",
	} {
		if _, err := checker.Exec(stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	return uc, checker
}

// rcState summarises the rows and the sequence position for before/after checks.
func rcState(t *testing.T, checker *sql.DB) string {
	t.Helper()
	var rows, seq string
	if err := checker.QueryRow(
		`SELECT count(*)::text || ' ' || coalesce(string_agg(v, ',' ORDER BY id), '') FROM rc_t`,
	).Scan(&rows); err != nil {
		t.Fatalf("state rows: %v", err)
	}
	if err := checker.QueryRow(`SELECT last_value::text || '/' || is_called::text FROM rc_seq`).Scan(&seq); err != nil {
		t.Fatalf("state seq: %v", err)
	}
	return rows + " seq=" + seq
}

func rcBegin(t *testing.T, uc *DatabaseUseCase, ctx context.Context) string {
	t.Helper()
	_, meta, err := uc.ExecuteTransaction(ctx, rcConnID, "begin", "", "", nil, false)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	return meta["transactionId"].(string)
}

func TestReadOnlyCaller_Live_ExecuteRefusesWrites(t *testing.T) {
	uc, checker := rcLiveSetup(t)
	before := rcState(t, checker)

	for _, stmt := range []string{"INSERT INTO rc_t VALUES (3, 'c')", "DELETE FROM rc_t WHERE id = 1"} {
		_, err := uc.ExecuteStatement(roCtx(), rcConnID, stmt, nil)
		requireReadOnlyRefusal(t, err)
	}
	if after := rcState(t, checker); after != before {
		t.Fatalf("read-only caller changed state: before %q after %q", before, after)
	}
}

func TestReadOnlyCaller_Live_TransactionRefusesWrites(t *testing.T) {
	uc, checker := rcLiveSetup(t)
	before := rcState(t, checker)
	ctx := roCtx()

	// Each write is refused, then the transaction is rolled back. The nextval
	// case passes the use-case classifier, so the PostgreSQL read-only
	// transaction is what must stop it.
	for _, stmt := range []string{"INSERT INTO rc_t VALUES (3, 'c')", "SELECT nextval('rc_seq')"} {
		txID := rcBegin(t, uc, ctx)
		_, _, err := uc.ExecuteTransaction(ctx, rcConnID, "execute", txID, stmt, nil, false)
		requireReadOnlyRefusal(t, err)
		if _, _, err := uc.ExecuteTransaction(ctx, rcConnID, "rollback", txID, "", nil, false); err != nil {
			t.Fatalf("rollback after refused %q: %v", stmt, err)
		}
	}

	// A read inside the same kind of transaction commits normally.
	txID := rcBegin(t, uc, ctx)
	if _, _, err := uc.ExecuteTransaction(ctx, rcConnID, "execute", txID, "SELECT count(*) FROM rc_t", nil, false); err != nil {
		t.Fatalf("read inside read-only transaction failed: %v", err)
	}
	if _, _, err := uc.ExecuteTransaction(ctx, rcConnID, "commit", txID, "", nil, false); err != nil {
		t.Fatalf("commit of read-only transaction failed: %v", err)
	}

	if after := rcState(t, checker); after != before {
		t.Fatalf("read-only caller changed state: before %q after %q", before, after)
	}
}

func TestWritableCaller_Live_StillWrites(t *testing.T) {
	uc, checker := rcLiveSetup(t)
	ctx := writerCtx()

	if _, err := uc.ExecuteStatement(ctx, rcConnID, "INSERT INTO rc_t VALUES (3, 'c')", nil); err != nil {
		t.Fatalf("writer insert failed: %v", err)
	}
	txID := rcBegin(t, uc, ctx)
	if _, _, err := uc.ExecuteTransaction(ctx, rcConnID, "execute", txID, "SELECT nextval('rc_seq')", nil, false); err != nil {
		t.Fatalf("writer nextval failed: %v", err)
	}
	if _, _, err := uc.ExecuteTransaction(ctx, rcConnID, "commit", txID, "", nil, false); err != nil {
		t.Fatalf("writer commit failed: %v", err)
	}

	got := rcState(t, checker)
	if !strings.HasPrefix(got, "3 a,b,c") || !strings.HasSuffix(got, "seq=100/true") {
		t.Fatalf("writer changes not applied; state %q", got)
	}
}

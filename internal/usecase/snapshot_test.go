package usecase

import (
	"context"
	"strings"
	"testing"
)

func seedUsers(t *testing.T) (*DatabaseUseCase, context.Context) {
	t.Helper()
	raw := openSQLiteForTest(t)
	if _, err := raw.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO users (id, name) VALUES (1, 'alice'), (2, 'bob')`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	return NewDatabaseUseCase(&fakeRepo{db: &sqliteDB{db: raw}, dbType: "sqlite"}), context.Background()
}

func countRows(t *testing.T, uc *DatabaseUseCase, query string) string {
	t.Helper()
	out, err := uc.ExecuteQuery(context.Background(), "db1", query, nil)
	if err != nil {
		t.Fatalf("verification query failed: %v", err)
	}
	return out
}

// TestDeleteSnapshotAndRollback: a DELETE captures the removed rows and a
// rollback puts them back exactly.
func TestDeleteSnapshotAndRollback(t *testing.T) {
	uc, ctx := seedUsers(t)

	out, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM users WHERE id = 1", nil)
	if err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(out), "snapshot") {
		t.Fatalf("expected a snapshot reference in the result:\n%s", out)
	}

	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if snaps[0].Kind != "delete" || snaps[0].Table != "users" {
		t.Fatalf("unexpected snapshot metadata: %+v", snaps[0])
	}
	if got := countRows(t, uc, "SELECT name FROM users WHERE id = 1"); strings.Contains(got, "alice") {
		t.Fatalf("row should be gone before rollback:\n%s", got)
	}

	restore, err := uc.RollbackSnapshot(ctx, "db1", snaps[0].ID)
	if err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(restore), "restored") {
		t.Fatalf("unexpected rollback output:\n%s", restore)
	}
	if got := countRows(t, uc, "SELECT name FROM users WHERE id = 1"); !strings.Contains(got, "alice") {
		t.Fatalf("row not restored:\n%s", got)
	}
}

// TestUpdateSnapshotRollback: an UPDATE is reversible when the table has an
// id column to target the restore with.
func TestUpdateSnapshotRollback(t *testing.T) {
	uc, ctx := seedUsers(t)

	if _, err := uc.ExecuteStatement(ctx, "db1", "UPDATE users SET name = 'hacked' WHERE id = 2", nil); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 || snaps[0].Kind != "update" {
		t.Fatalf("expected an update snapshot, got %+v", snaps)
	}

	if _, err := uc.RollbackSnapshot(ctx, "db1", snaps[0].ID); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	got := countRows(t, uc, "SELECT name FROM users WHERE id = 2")
	if strings.Contains(got, "hacked") || !strings.Contains(got, "bob") {
		t.Fatalf("update not reversed:\n%s", got)
	}
}

// TestSnapshotOnlyForMutations: reads and INSERTs consume no snapshot slots
// (there is nothing reversible to capture).
func TestSnapshotOnlyForMutations(t *testing.T) {
	uc, ctx := seedUsers(t)

	if _, err := uc.ExecuteQuery(ctx, "db1", "SELECT * FROM users", nil); err != nil {
		t.Fatalf("select failed: %v", err)
	}
	if _, err := uc.ExecuteStatement(ctx, "db1", "INSERT INTO users (id, name) VALUES (9, 'z')", nil); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if got := len(uc.ListSnapshots("db1")); got != 0 {
		t.Fatalf("reads and INSERTs must not snapshot; got %d", got)
	}
}

// TestSnapshotMissingWhereCapturesEverything: an unbounded DELETE must
// snapshot the whole table, because that is what it will remove.
func TestSnapshotMissingWhereCapturesEverything(t *testing.T) {
	uc, ctx := seedUsers(t)

	if _, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM users", nil); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if len(snaps[0].Rows) != 2 {
		t.Fatalf("expected both rows captured, got %d", len(snaps[0].Rows))
	}

	if _, err := uc.RollbackSnapshot(ctx, "db1", snaps[0].ID); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if got := countRows(t, uc, "SELECT name FROM users"); !strings.Contains(got, "alice") || !strings.Contains(got, "bob") {
		t.Fatalf("both rows should be back:\n%s", got)
	}
}

// TestSnapshotSubqueryWhereIsNotTheFilter: a WHERE inside a subquery is not
// the statement's filter, so capturing on it would snapshot the wrong rows.
func TestSnapshotSubqueryWhereIsNotTheFilter(t *testing.T) {
	raw := openSQLiteForTest(t)
	for _, s := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`,
		`CREATE TABLE keep (id INTEGER PRIMARY KEY)`,
		`INSERT INTO users (id, name) VALUES (1, 'alice'), (2, 'bob')`,
		`INSERT INTO keep (id) VALUES (1)`,
	} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("seed failed: %v", err)
		}
	}
	uc := NewDatabaseUseCase(&fakeRepo{db: &sqliteDB{db: raw}, dbType: "sqlite"})

	// Deletes every user (no top-level WHERE); the subquery's WHERE must not
	// narrow the capture to just id = 1.
	if _, err := uc.ExecuteStatement(context.Background(), "db1",
		"DELETE FROM users WHERE id IN (SELECT id FROM keep WHERE id = 1)", nil); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if !strings.Contains(strings.ToUpper(snaps[0].Where), "WHERE") {
		t.Fatalf("a top-level WHERE exists and should be recorded: %q", snaps[0].Where)
	}
	if len(snaps[0].Rows) != 1 {
		t.Fatalf("the top-level filter selects one row; captured %d", len(snaps[0].Rows))
	}
}

// TestRollbackUnknownSnapshotErrors locks in clear failure semantics.
func TestRollbackUnknownSnapshotErrors(t *testing.T) {
	uc, ctx := seedUsers(t)
	if _, err := uc.RollbackSnapshot(ctx, "db1", "snap_999"); err == nil {
		t.Fatal("an unknown snapshot id must error")
	}
}

// TestSnapshotRingCap proves bounded retention per database.
func TestSnapshotRingCap(t *testing.T) {
	uc, ctx := seedUsers(t)
	for i := 0; i < snapshotCapacityPerDB+10; i++ {
		if _, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM users WHERE id = 1", nil); err != nil {
			t.Fatalf("delete %d failed: %v", i, err)
		}
		// Re-add so the next delete keeps capturing a row.
		if _, err := uc.ExecuteStatement(ctx, "db1", "INSERT OR IGNORE INTO users (id, name) VALUES (1, 'alice')", nil); err != nil {
			t.Fatalf("reseed failed: %v", err)
		}
	}
	if got := len(uc.ListSnapshots("db1")); got != snapshotCapacityPerDB {
		t.Fatalf("ring cap must bound retention at %d; got %d", snapshotCapacityPerDB, got)
	}
}

// TestSnapshotCarriesOriginatingStatement: a snapshot without provenance is a
// weak audit artifact, so it records the statement that caused it.
func TestSnapshotCarriesOriginatingStatement(t *testing.T) {
	uc, ctx := seedUsers(t)

	if _, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM users WHERE id = 1", nil); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if !strings.Contains(snaps[0].Statement, "DELETE FROM users") {
		t.Fatalf("snapshot missing its originating statement: %q", snaps[0].Statement)
	}
}

// TestSnapshotFailureDoesNotBlockExecution: the safety net must never become a
// new failure mode for the mutation the operator asked for.
func TestSnapshotFailureDoesNotBlockExecution(t *testing.T) {
	uc, ctx := seedUsers(t)

	// A table that does not exist: the capture query fails, the statement
	// still runs (and fails on its own terms, not on the snapshot's).
	_, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM does_not_exist", nil)
	if err == nil {
		t.Fatal("expected the DELETE itself to fail")
	}
	if strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("the error must come from the statement, not the snapshot: %v", err)
	}
	if got := len(uc.ListSnapshots("db1")); got != 0 {
		t.Fatalf("a failed capture must not register a snapshot; got %d", got)
	}
}

// TestReverseSQLPerEngine: PostgreSQL needs numbered placeholders and MySQL
// reads double-quoted names as strings.
func TestReverseSQLPerEngine(t *testing.T) {
	row := map[string]any{"id": 1, "amount": 5}
	del := MutationSnapshot{Kind: "delete", Table: "orders", Columns: []string{"id", "amount"}}
	upd := MutationSnapshot{Kind: "update", Table: "orders", Columns: []string{"id", "amount"}}

	for _, tc := range []struct {
		snap   MutationSnapshot
		dbType string
		want   string
	}{
		{del, "postgres", `INSERT INTO "orders" ("id", "amount") VALUES ($1, $2)`},
		{upd, "postgres", `UPDATE "orders" SET "amount" = $1 WHERE "id" = $2`},
		{del, "mysql", "INSERT INTO `orders` (`id`, `amount`) VALUES (?, ?)"},
		{upd, "mysql", "UPDATE `orders` SET `amount` = ? WHERE `id` = ?"},
	} {
		got, _, _, err := reverseSQL(tc.snap, tc.dbType, row)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.dbType, tc.snap.Kind, err)
		}
		if got != tc.want {
			t.Errorf("%s %s:\n got %s\nwant %s", tc.dbType, tc.snap.Kind, got, tc.want)
		}
	}
}

// TestSnapshotCapturesAndRestoresSchemaQualifiedTable: a DELETE against
// billing.orders must snapshot and restore billing.orders, not the
// same-named main.orders table.
func TestSnapshotCapturesAndRestoresSchemaQualifiedTable(t *testing.T) {
	raw := openSQLiteForTest(t)
	// ATTACH is per connection; one connection keeps billing visible to every query.
	raw.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`ATTACH DATABASE ':memory:' AS billing`,
		`CREATE TABLE main.orders (id INTEGER, name TEXT)`,
		`CREATE TABLE billing.orders (id INTEGER, name TEXT)`,
		`INSERT INTO main.orders (id, name) VALUES (1, 'wrong')`,
		`INSERT INTO billing.orders (id, name) VALUES (1, 'right')`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("setup %q failed: %v", stmt, err)
		}
	}
	uc := NewDatabaseUseCase(&fakeRepo{db: &sqliteDB{db: raw}, dbType: "sqlite"})
	ctx := context.Background()

	if _, err := uc.ExecuteStatement(ctx, "db1", "DELETE FROM billing.orders WHERE id = 1", nil); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	snaps := uc.ListSnapshots("db1")
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if snaps[0].Table != "billing.orders" {
		t.Fatalf("snapshot table = %q, want %q", snaps[0].Table, "billing.orders")
	}

	if _, err := uc.RollbackSnapshot(ctx, "db1", snaps[0].ID); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	var names []string
	rows, err := raw.Query(`SELECT name FROM billing.orders WHERE id = 1`)
	if err != nil {
		t.Fatalf("query billing failed: %v", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		names = append(names, n)
	}
	_ = rows.Close()
	if len(names) != 1 || names[0] != "right" {
		t.Fatalf("billing.orders after rollback = %v, want [right]", names)
	}
	var mainCount int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM main.orders`).Scan(&mainCount); err != nil {
		t.Fatalf("count main failed: %v", err)
	}
	if mainCount != 1 {
		t.Fatalf("main.orders was touched by the rollback; row count = %d, want 1", mainCount)
	}
	var mainID int
	var mainName string
	if err := raw.QueryRow(`SELECT id, name FROM main.orders`).Scan(&mainID, &mainName); err != nil {
		t.Fatalf("read main row failed: %v", err)
	}
	if mainID != 1 || mainName != "wrong" {
		t.Fatalf("main.orders row = (%d,%q), want (1,\"wrong\")", mainID, mainName)
	}
}

func TestReverseSQLSchemaQualified(t *testing.T) {
	row := map[string]any{"id": 1, "amount": 5}
	del := MutationSnapshot{Kind: "delete", Table: "billing.orders", Columns: []string{"id", "amount"}}
	upd := MutationSnapshot{Kind: "update", Table: "billing.orders", Columns: []string{"id", "amount"}}

	mixedDel := MutationSnapshot{Kind: "delete", Table: "Billing.Orders", Columns: []string{"id", "amount"}}
	mixedUpd := MutationSnapshot{Kind: "update", Table: "Billing.Orders", Columns: []string{"id", "amount"}}

	for _, tc := range []struct {
		snap   MutationSnapshot
		dbType string
		want   string
	}{
		{del, "postgres", `INSERT INTO "billing"."orders" ("id", "amount") VALUES ($1, $2)`},
		{upd, "postgres", `UPDATE "billing"."orders" SET "amount" = $1 WHERE "id" = $2`},
		{del, "timescaledb", `INSERT INTO "billing"."orders" ("id", "amount") VALUES ($1, $2)`},
		{upd, "timescaledb", `UPDATE "billing"."orders" SET "amount" = $1 WHERE "id" = $2`},
		{del, "sqlite", `INSERT INTO "billing"."orders" ("id", "amount") VALUES (?, ?)`},
		{upd, "sqlite", `UPDATE "billing"."orders" SET "amount" = ? WHERE "id" = ?`},
		{del, "mysql", "INSERT INTO `billing`.`orders` (`id`, `amount`) VALUES (?, ?)"},
		{upd, "mysql", "UPDATE `billing`.`orders` SET `amount` = ? WHERE `id` = ?"},
		{mixedDel, "postgres", `INSERT INTO "billing"."orders" ("id", "amount") VALUES ($1, $2)`},
		{mixedUpd, "postgres", `UPDATE "billing"."orders" SET "amount" = $1 WHERE "id" = $2`},
		{mixedDel, "timescale", `INSERT INTO "billing"."orders" ("id", "amount") VALUES ($1, $2)`},
		{mixedUpd, "timescale", `UPDATE "billing"."orders" SET "amount" = $1 WHERE "id" = $2`},
		{mixedDel, "timescaledb", `INSERT INTO "billing"."orders" ("id", "amount") VALUES ($1, $2)`},
		{mixedUpd, "timescaledb", `UPDATE "billing"."orders" SET "amount" = $1 WHERE "id" = $2`},
		{mixedDel, "mysql", "INSERT INTO `Billing`.`Orders` (`id`, `amount`) VALUES (?, ?)"},
		{mixedUpd, "mysql", "UPDATE `Billing`.`Orders` SET `amount` = ? WHERE `id` = ?"},
		{mixedDel, "sqlite", `INSERT INTO "Billing"."Orders" ("id", "amount") VALUES (?, ?)`},
		{mixedUpd, "sqlite", `UPDATE "Billing"."Orders" SET "amount" = ? WHERE "id" = ?`},
	} {
		got, _, _, err := reverseSQL(tc.snap, tc.dbType, row)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.dbType, tc.snap.Kind, err)
		}
		if got != tc.want {
			t.Errorf("%s %s:\n got %s\nwant %s", tc.dbType, tc.snap.Kind, got, tc.want)
		}
	}
}

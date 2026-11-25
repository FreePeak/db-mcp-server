package usecase

import (
	"context"
	"strings"
	"testing"
)

// roCtx carries a caller whose grant holds neither db:write nor db:admin.
func roCtx() context.Context {
	return WithCaller(context.Background(), Caller{ReadOnly: true})
}

// writerCtx carries a caller that may write; control cases use it.
func writerCtx() context.Context {
	return WithCaller(context.Background(), Caller{Principal: "writer"})
}

func requireReadOnlyRefusal(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected read-only refusal, got nil")
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only refusal, got: %v", err)
	}
}

// A read-only caller on a writable database must not reach the driver for
// any write path, even though the database itself accepts writes.

func TestReadOnlyCaller_ExecuteStatementRefusedOnWritableDB(t *testing.T) {
	db := &fakeDB{}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	_, err := uc.ExecuteStatement(roCtx(), "pg_dev", "INSERT INTO t VALUES (1)", nil)
	requireReadOnlyRefusal(t, err)
	if db.execCalls != 0 {
		t.Fatalf("Exec must not be reached for a read-only caller; got %d calls", db.execCalls)
	}
}

func TestReadOnlyCaller_ExecuteStatementControlWriterStillWrites(t *testing.T) {
	db := &fakeDB{}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	if _, err := uc.ExecuteStatement(writerCtx(), "pg_dev", "INSERT INTO t VALUES (1)", nil); err != nil {
		t.Fatalf("writer execute failed: %v", err)
	}
	if db.execCalls != 1 {
		t.Fatalf("writer Exec should run once; got %d", db.execCalls)
	}
}

func TestReadOnlyCaller_ExecuteQueryRefusesWriteOnWritableDB(t *testing.T) {
	db := &fakeDB{beginTx: &fakeTx{}}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	_, err := uc.ExecuteQuery(roCtx(), "pg_dev", "DELETE FROM users", nil)
	requireReadOnlyRefusal(t, err)
	if db.queryCalls != 0 || db.execCalls != 0 {
		t.Fatalf("driver must not be reached; query=%d exec=%d", db.queryCalls, db.execCalls)
	}
}

func TestReadOnlyCaller_ExecuteExplainRefusesWriteOnWritableDB(t *testing.T) {
	db := &fakeDB{beginTx: &fakeTx{}}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	_, err := uc.ExecuteExplain(roCtx(), "pg_dev", "DELETE FROM users", true)
	requireReadOnlyRefusal(t, err)
	if db.queryCalls != 0 || db.execCalls != 0 {
		t.Fatalf("driver must not be reached; query=%d exec=%d", db.queryCalls, db.execCalls)
	}
}

func TestReadOnlyCaller_TransactionBeginOpensReadOnlyTx(t *testing.T) {
	db := &fakeDB{beginTx: &fakeTx{}}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	// The caller asks for a write transaction; the use case must still open
	// a read-only one for a read-only caller.
	if _, _, err := uc.ExecuteTransaction(roCtx(), "pg_dev", "begin", "", "", nil, false); err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if db.beginOpts == nil || !db.beginOpts.ReadOnly {
		t.Fatalf("expected a read-only transaction, got opts %+v", db.beginOpts)
	}
}

func TestReadOnlyCaller_TransactionBeginRefusedWhenEngineHasNoReadOnlyTx(t *testing.T) {
	db := &fakeDB{beginTx: &fakeTx{}}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "mysql"})

	_, _, err := uc.ExecuteTransaction(roCtx(), "my_dev", "begin", "", "", nil, false)
	if err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Fatalf("expected refusal naming the read-only transaction, got: %v", err)
	}
	if db.beginCalls != 0 {
		t.Fatalf("Begin must not be reached when a read-only transaction cannot be requested; got %d", db.beginCalls)
	}
}

func TestReadOnlyCaller_TransactionExecuteRefusesWriteInTx(t *testing.T) {
	tx := &fakeTx{}
	db := &fakeDB{beginTx: tx}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	_, meta, err := uc.ExecuteTransaction(roCtx(), "pg_dev", "begin", "", "", nil, false)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	txID := meta["transactionId"].(string)

	_, _, err = uc.ExecuteTransaction(roCtx(), "pg_dev", "execute", txID, "INSERT INTO t VALUES (1)", nil, false)
	requireReadOnlyRefusal(t, err)
	if tx.execCalls != 0 {
		t.Fatalf("statement must not reach the transaction; got %d exec calls", tx.execCalls)
	}
}

func TestReadOnlyCaller_TransactionControlWriterKeepsWriteTx(t *testing.T) {
	tx := &fakeTx{}
	db := &fakeDB{beginTx: tx}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})

	_, meta, err := uc.ExecuteTransaction(writerCtx(), "pg_dev", "begin", "", "", nil, false)
	if err != nil {
		t.Fatalf("writer begin failed: %v", err)
	}
	if db.beginOpts == nil || db.beginOpts.ReadOnly {
		t.Fatalf("writer must get a write transaction, got opts %+v", db.beginOpts)
	}
	txID := meta["transactionId"].(string)
	if _, _, err := uc.ExecuteTransaction(writerCtx(), "pg_dev", "execute", txID, "INSERT INTO t VALUES (1)", nil, false); err != nil {
		t.Fatalf("writer execute failed: %v", err)
	}
	if tx.execCalls != 1 {
		t.Fatalf("writer statement should run once; got %d", tx.execCalls)
	}
}

func TestReadOnlyCaller_RollbackSnapshotRefused(t *testing.T) {
	db := &fakeDB{}
	uc := NewDatabaseUseCase(&fakeRepo{db: db, dbType: "postgres"})
	id := uc.snapshots.add("pg_dev", MutationSnapshot{
		Kind: "delete", Table: "t", Columns: []string{"id"}, Rows: []map[string]any{{"id": 1}},
	})

	_, err := uc.RollbackSnapshot(roCtx(), "pg_dev", id)
	requireReadOnlyRefusal(t, err)
	if db.execCalls != 0 {
		t.Fatalf("restore must not run for a read-only caller; got %d exec calls", db.execCalls)
	}
}

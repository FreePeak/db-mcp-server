package db

import (
	"context"
	"path/filepath"
	"testing"
)

// The default (modernc) driver ignores mattn's _foreign_keys DSN key, so
// foreign keys have to reach it as a _pragma value.
func TestSQLiteModernc_ForeignKeysEnforced(t *testing.T) {
	initLoggerForTests()
	path := filepath.Join(t.TempDir(), "fk.db")
	d, err := NewDatabase(Config{
		Type: "sqlite", DatabasePath: path,
		// A user _pragma must not replace foreign_keys.
		Options: map[string]string{"_pragma": "busy_timeout(5000)"},
	})
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	if err := d.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	for _, q := range []string{
		"CREATE TABLE customers (id INTEGER PRIMARY KEY)",
		"CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL REFERENCES customers(id) ON DELETE CASCADE)",
		"INSERT INTO customers VALUES (1)",
		"INSERT INTO orders VALUES (10, 1)",
	} {
		if _, err := d.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if _, err := d.Exec(ctx, "INSERT INTO orders VALUES (11, 999)"); err == nil {
		t.Error("insert with a missing customer succeeded, want a FOREIGN KEY error")
	}
	if _, err := d.Exec(ctx, "DELETE FROM customers WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	var orders int
	if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM orders").Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Errorf("orders left after deleting the customer = %d, want 0 (ON DELETE CASCADE)", orders)
	}

	var timeout int
	if err := d.QueryRow(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000 from Options", timeout)
	}
}

// mattn/go-sqlite3 (used for an encrypted database) only accepts a boolean
// for _foreign_keys and refused the connection on "enabled".
func TestSQLiteMattn_ConnectsWithForeignKeys(t *testing.T) {
	initLoggerForTests()
	d, err := NewDatabase(Config{Type: "sqlite", DatabasePath: filepath.Join(t.TempDir(), "mattn.db"), EncryptionKey: "k"})
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	if d.DriverName() != "sqlite3" {
		t.Fatalf("driver = %q, want sqlite3", d.DriverName())
	}
	if err := d.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	var fk int
	if err := d.QueryRow(context.Background(), "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}
}

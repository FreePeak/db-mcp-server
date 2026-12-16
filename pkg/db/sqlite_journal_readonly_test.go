package db

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A journaling pragma on a mode=ro open is a write attempt: modernc.org/sqlite
// (v1.64) really sends journal_mode(WAL) and the open fails with "attempt to
// write a readonly database". A default writable open must also leave the
// user's journal mode alone instead of converting the file to WAL.

// seedRollbackJournalFile creates a database in the default rollback-journal
// (DELETE) mode with one table of three rows.
func seedRollbackJournalFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, stmt := range []string{
		"PRAGMA journal_mode=DELETE",
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO users (name) VALUES ('a'), ('b'), ('c')",
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close seed handle: %v", err)
	}
	assertJournalHeader(t, path, 1)
	return path
}

// assertJournalHeader checks file-format read and write versions (header bytes
// 18 and 19): 1 is a rollback journal, 2 is WAL.
func assertJournalHeader(t *testing.T, path string, want byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(b) < 20 {
		t.Fatalf("%s is %d bytes, want at least a 20 byte header", path, len(b))
	}
	if b[18] != want || b[19] != want {
		t.Fatalf("header bytes 18-19 = %d/%d, want %d/%d (1 = rollback journal, 2 = WAL)", b[18], b[19], want, want)
	}
}

func assertNoWALSidecars(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); err == nil {
			t.Errorf("%s%s exists, want none", path, suffix)
		}
	}
}

func connectSQLite(t *testing.T, cfg Config) Database {
	t.Helper()
	initLoggerForTests()
	cfg.Type = "sqlite"
	cfg.UseModerncDriver = true
	d, err := NewDatabase(cfg)
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	if err := d.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestSQLiteReadOnlyOpen_KeepsRollbackJournalFile(t *testing.T) {
	for name, mode := range map[string]SQLiteJournalMode{
		"default":           "",
		"explicit WAL":      JournalWAL,
		"explicit truncate": JournalTruncate,
	} {
		t.Run(name, func(t *testing.T) {
			path := seedRollbackJournalFile(t)
			d := connectSQLite(t, Config{DatabasePath: path, ReadOnly: true, JournalMode: mode})
			ctx := context.Background()

			if got := scalar(t, d, "SELECT COUNT(*) FROM users"); got != 3 {
				t.Fatalf("SELECT COUNT(*) = %d, want 3", got)
			}
			_, err := d.Exec(ctx, "INSERT INTO users (name) VALUES ('d')")
			if err == nil {
				t.Fatal("write on a read-only connection succeeded, want a refusal")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
				t.Fatalf("write refusal = %v, want a SQLITE_READONLY error (\"readonly\")", err)
			}
			if err := d.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			assertJournalHeader(t, path, 1)
			assertNoWALSidecars(t, path)
		})
	}
}

func TestSQLiteWritableOpen_DoesNotForceWAL(t *testing.T) {
	path := seedRollbackJournalFile(t)
	d := connectSQLite(t, Config{DatabasePath: path})
	if _, err := d.Exec(context.Background(), "INSERT INTO users (name) VALUES ('d')"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertJournalHeader(t, path, 1)
	assertNoWALSidecars(t, path)
}

func TestSQLiteWritableOpen_ExplicitWALStillWorks(t *testing.T) {
	path := seedRollbackJournalFile(t)
	d := connectSQLite(t, Config{DatabasePath: path, JournalMode: JournalWAL})
	if _, err := d.Exec(context.Background(), "INSERT INTO users (name) VALUES ('d')"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertJournalHeader(t, path, 2)
}

func TestSetDefaults_SQLiteLeavesJournalModeUnset(t *testing.T) {
	c := Config{Type: "sqlite", DatabasePath: "x.db"}
	c.SetDefaults()
	if c.JournalMode != "" {
		t.Fatalf("JournalMode default = %q, want empty (the file keeps its own mode)", c.JournalMode)
	}
}

func sqliteQuery(t *testing.T, cfg Config) url.Values {
	t.Helper()
	cfg.Type = "sqlite"
	cfg.DatabasePath = "/data/user.db"
	dsn := buildSQLiteConnStr(cfg)
	_, raw, ok := strings.Cut(dsn, "?")
	if !ok {
		t.Fatalf("DSN %q has no query string", dsn)
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", raw, err)
	}
	return q
}

func hasJournalParam(q url.Values) bool {
	if q.Has("_journal_mode") || q.Has("_journal") {
		return true
	}
	for _, p := range q["_pragma"] {
		if strings.HasPrefix(p, "journal_mode") {
			return true
		}
	}
	return false
}

func TestBuildSQLiteConnStr_ReadOnlyHasNoJournalPragma(t *testing.T) {
	drivers := map[string]Config{
		"modernc": {UseModerncDriver: true},
		"mattn":   {EncryptionKey: "k"},
	}
	for name, base := range drivers {
		for _, mode := range []SQLiteJournalMode{"", JournalWAL, JournalDelete} {
			cfg := base
			cfg.ReadOnly = true
			cfg.JournalMode = mode
			if q := sqliteQuery(t, cfg); hasJournalParam(q) {
				t.Errorf("%s read-only DSN with JournalMode=%q carries a journal pragma: %v", name, mode, q)
			}
		}
	}
}

func TestBuildSQLiteConnStr_WritableJournalMode(t *testing.T) {
	t.Run("modernc explicit WAL uses _pragma", func(t *testing.T) {
		q := sqliteQuery(t, Config{UseModerncDriver: true, JournalMode: JournalWAL, Options: map[string]string{"_pragma": "busy_timeout(5000)"}})
		pragmas := strings.Join(q["_pragma"], "|")
		for _, want := range []string{"journal_mode(WAL)", "foreign_keys(1)", "busy_timeout(5000)"} {
			if !strings.Contains(pragmas, want) {
				t.Errorf("_pragma values %q missing %q", pragmas, want)
			}
		}
		if q.Has("_journal_mode") {
			t.Errorf("modernc DSN carries mattn-only _journal_mode: %v", q)
		}
	})
	t.Run("mattn explicit WAL uses _journal_mode", func(t *testing.T) {
		q := sqliteQuery(t, Config{EncryptionKey: "k", JournalMode: JournalWAL})
		if got := q.Get("_journal_mode"); got != "WAL" {
			t.Errorf("_journal_mode = %q, want WAL (%v)", got, q)
		}
	})
	t.Run("default sends nothing", func(t *testing.T) {
		for _, cfg := range []Config{{UseModerncDriver: true}, {EncryptionKey: "k"}} {
			cfg.Type = "sqlite"
			cfg.SetDefaults()
			if q := sqliteQuery(t, cfg); hasJournalParam(q) {
				t.Errorf("default DSN carries a journal pragma: %v", q)
			}
		}
	})
}

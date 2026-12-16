package db

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

// specialCharPasswords is the fixture covering the character classes that
// broke DSN building for issue #106 (Oracle '#' password): hash, URL
// separators, percent-escape start, space, single quote, leading quote,
// backslash and colon.
var specialCharPasswords = []string{
	"pa#ss",       // issue #106 character
	"p@ss/w%rd?x", // URL-separator heavy
	"pa ss",       // space
	"pa'ss",       // single quote (mid value)
	"'pass",       // leading single quote
	`pa\ss`,       // backslash
	"#onlyhash",   // hash at start
	"p:ass",       // colon
}

// TestPQValue locks in the lib/pq key=value rendering rules: bare values
// when safe, single-quoted with backslash escapes when the value contains a
// space, single quote or backslash.
func TestPQValue(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"localhost", "localhost"},
		{"testpass", "testpass"},
		{"pa#ss", "pa#ss"},
		{"p@ss/w%rd?x", "p@ss/w%rd?x"},
		{"p:ass", "p:ass"},
		{"pa ss", "'pa ss'"},
		{"pa'ss", `'pa\'ss'`},
		{"'pass", `'\'pass'`},
		{`pa\ss`, `'pa\\ss'`},
		{`a \ b'c`, `'a \\ b\'c'`},
		{"", ""},
	}
	for _, tc := range cases {
		if got := pqValue(tc.in); got != tc.want {
			t.Errorf("pqValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestBuildPostgresConnStr_SpecialCharPassword asserts the exact DSN segment
// for each problematic password, proves lib/pq accepts the DSN, and reads
// back the parsed password from the driver's startup handshake to prove a
// true round-trip (not just string shape).
func TestBuildPostgresConnStr_SpecialCharPassword(t *testing.T) {
	cases := []struct {
		password string
		segment  string // exact "password=..." segment expected in the DSN
	}{
		{"pa#ss", "password=pa#ss"},
		{"p@ss/w%rd?x", "password=p@ss/w%rd?x"},
		{"pa ss", "password='pa ss'"},
		{"pa'ss", `password='pa\'ss'`},
		{"'pass", `password='\'pass'`},
		{`pa\ss`, `password='pa\\ss'`},
		{"#onlyhash", "password=#onlyhash"},
		{"p:ass", "password=p:ass"},
	}
	for _, tc := range cases {
		cfg := Config{Type: "postgres", Host: "localhost", Port: 5432, User: "user", Password: tc.password, Name: "db1", SSLMode: "disable"}
		dsn := buildPostgresConnStr(cfg)

		if !strings.Contains(dsn, tc.segment) {
			t.Errorf("password %q: DSN %q does not contain segment %q", tc.password, dsn, tc.segment)
			continue
		}

		opts := pqParsedOpts(t, dsn)
		if got := opts["password"]; got != tc.password {
			t.Errorf("password %q: driver parsed password %q (dsn=%q)", tc.password, got, dsn)
		}
		if got := opts["user"]; got != "user" {
			t.Errorf("password %q: driver parsed user %q (dsn=%q)", tc.password, got, dsn)
		}
		if got := opts["database"]; got != "db1" {
			t.Errorf("password %q: driver parsed database %q (dsn=%q)", tc.password, got, dsn)
		}
	}
}

// TestBuildPostgresConnStr_PlainPasswordUnchanged guards existing users: a
// password without special characters must produce the byte-identical DSN it
// produced before the quoting fix.
func TestBuildPostgresConnStr_PlainPasswordUnchanged(t *testing.T) {
	cfg := Config{Type: "postgres", Host: "localhost", Port: 5432, User: "testuser", Password: "testpass", Name: "testdb", SSLMode: "disable"}
	want := "host=localhost port=5432 user=testuser password=testpass dbname=testdb sslmode=disable"
	got := buildPostgresConnStr(cfg)
	if got != want {
		t.Fatalf("plain-password DSN changed:\n got %q\nwant %q", got, want)
	}
}

// TestMySQLSpecialCharPasswordRegression locks in the probe finding that the
// MySQL DSN builder already handles every password in the fixture: the
// driver parses user, password, database and address back exactly.
func TestMySQLSpecialCharPasswordRegression(t *testing.T) {
	for _, pw := range specialCharPasswords {
		dsn := buildMySQLConnStr(Config{Type: "mysql", Host: "localhost", Port: 3306, User: "user", Password: pw, Name: "db1"})
		parsed, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Errorf("mysql password %q: ParseDSN(%q) failed: %v", pw, dsn, err)
			continue
		}
		if parsed.Passwd != pw {
			t.Errorf("mysql password %q: parsed %q (dsn=%q)", pw, parsed.Passwd, dsn)
		}
		if parsed.User != "user" || parsed.DBName != "db1" || parsed.Addr != "localhost:3306" {
			t.Errorf("mysql password %q: fields user=%q db=%q addr=%q (dsn=%q)", pw, parsed.User, parsed.DBName, parsed.Addr, dsn)
		}
	}
}

// pqParsedOpts proves what lib/pq parsed out of a DSN without touching its
// internals, which differ between releases: it connects with a Dialer that
// hands back an in-memory pipe and plays the server side of the startup
// handshake. The startup packet carries user, database and options; the
// password arrives in reply to a cleartext authentication request. The
// result maps those keys to the values the driver would send to a server.
func pqParsedOpts(t *testing.T, dsn string) map[string]string {
	t.Helper()
	conn, err := pq.NewConnector(dsn)
	if err != nil {
		t.Fatalf("pq.NewConnector(%q) failed: %v", dsn, err)
	}
	clientSide, serverSide := net.Pipe()
	conn.Dialer(pipeDialer{clientSide})

	opts := map[string]string{}
	served := make(chan error, 1)
	go func() {
		defer func() { _ = serverSide.Close() }()
		_ = serverSide.SetDeadline(time.Now().Add(10 * time.Second))
		var size [4]byte
		if _, err := io.ReadFull(serverSide, size[:]); err != nil {
			served <- err
			return
		}
		// The length counts its own 4 bytes; the body needs the 4-byte version word.
		length := binary.BigEndian.Uint32(size[:])
		if length < 8 {
			served <- fmt.Errorf("startup packet length %d, want at least 8", length)
			return
		}
		startup := make([]byte, length-4)
		if _, err := io.ReadFull(serverSide, startup); err != nil {
			served <- err
			return
		}
		if version := binary.BigEndian.Uint32(startup[:4]); version != 196608 {
			served <- fmt.Errorf("startup protocol version %d, want 196608 (3.0)", version)
			return
		}
		// 4 bytes of protocol version, then key\0value\0 pairs ending in \0.
		fields := strings.Split(string(startup[4:]), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			opts[fields[i]] = fields[i+1]
		}
		// AuthenticationCleartextPassword.
		if _, err := serverSide.Write([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 3}); err != nil {
			served <- err
			return
		}
		var head [5]byte // 'p' and the message length
		if _, err := io.ReadFull(serverSide, head[:]); err != nil {
			served <- err
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
		if _, err := io.ReadFull(serverSide, body); err != nil {
			served <- err
			return
		}
		opts["password"] = strings.TrimSuffix(string(body), "\x00")
		served <- nil
	}()

	// The handshake ends when the server side closes; that error is expected.
	if c, err := conn.Connect(context.Background()); err == nil {
		_ = c.Close()
	}
	if err := <-served; err != nil {
		t.Fatalf("fake postgres handshake for %q: %v", dsn, err)
	}
	return opts
}

type pipeDialer struct{ conn net.Conn }

func (d pipeDialer) Dial(string, string) (net.Conn, error) { return d.conn, nil }
func (d pipeDialer) DialTimeout(string, string, time.Duration) (net.Conn, error) {
	return d.conn, nil
}

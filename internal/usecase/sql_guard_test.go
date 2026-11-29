package usecase

import "testing"

// TestIsWriteStatement locks in the behavior of the SQL guard used to close
// the read-only bypass: the query_* tool historically executed any statement,
// so an agent could run INSERT/UPDATE/DELETE/DDL through it even when the
// database was configured with read_only: true.
func TestIsWriteStatement(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		// Plain reads must pass.
		{"plain select", "SELECT * FROM users", false},
		{"lowercase select", "select 1", false},
		{"leading whitespace", "\n\t  SELECT id FROM t WHERE x = 1", false},
		{"show tables", "SHOW TABLES", false},
		{"describe", "DESCRIBE users", false},
		{"desc", "DESC users", false},
		{"explain", "EXPLAIN ANALYZE SELECT * FROM t", false},
		{"pragma", "PRAGMA table_info(users)", false},
		{"parenthesized select", "(SELECT 1)", false},
		{"plain with cte", "WITH x AS (SELECT 1) SELECT * FROM x", false},
		{"plain explain select", "EXPLAIN SELECT 1", false},

		// Comments must be ignored before classification.
		{"line comment then read", "-- fetch rows\nSELECT * FROM t", false},
		{"block comment then write", "/* maintenance */ DELETE FROM t", true},
		{"comment hiding write", "/* SELECT */ UPDATE t SET a = 1", true},

		// Obvious writes.
		{"insert", "INSERT INTO t VALUES (1)", true},
		{"update", "UPDATE t SET a = 1", true},
		{"delete", "DELETE FROM t", true},
		{"merge", "MERGE INTO t USING s ON (t.id = s.id) WHEN MATCHED THEN UPDATE SET a = 1", true},
		{"truncate", "TRUNCATE TABLE t", true},
		{"drop", "DROP TABLE users", true},
		{"alter", "ALTER TABLE t ADD COLUMN c INT", true},
		{"create", "CREATE TABLE t (id INT)", true},
		{"grant", "GRANT SELECT ON t TO app", true},
		{"revoke", "REVOKE ALL ON t FROM app", true},
		{"call", "CALL do_maintenance()", true},
		{"oracle exec", "EXEC purge_logs", true},

		// String literals must not leak keywords into the classifier.
		{"write verb inside string literal", "SELECT * FROM t WHERE msg = 'please DELETE me'", false},
		{"escaped quote string", "SELECT * FROM t WHERE msg = 'it''s a DROP day'", false},
		{"double-quoted identifier", `SELECT "delete" FROM t`, false},
		{"backtick identifier", "SELECT `update` FROM t", false},
		{"dollar-quoted string", "SELECT $$DELETE FROM secret$$ AS payload", false},
		{"tagged dollar-quoted string", "SELECT $fn$DELETE FROM secret$fn$ AS payload", false},

		// Data-modifying CTEs and multi-statement payloads are writes.
		{"data-modifying cte", "WITH moved AS (DELETE FROM t RETURNING *) INSERT INTO archive SELECT * FROM moved", true},
		{"multi statement trailing drop", "SELECT 1; DROP TABLE users", true},
		{"multi statement leading insert", "INSERT INTO t VALUES (1); SELECT 1", true},

		// Session-state changes issued through a SELECT flip the read-only
		// default on the pooled connection, so they are writes for this guard.
		{"set_config flips read-only default", "SELECT set_config('default_transaction_read_only','off',false)", true},
		{"set_config flips transaction_read_only", "SELECT set_config('transaction_read_only', 'off', false)", true},
		{"quoted set_config call", `SELECT "set_config"('default_transaction_read_only','off',false)`, true},
		{"quoted set_config call uppercase", `SELECT "SET_CONFIG"('transaction_read_only','off',false)`, true},
		{"quoted set_config call with space", `SELECT "set_config" ('transaction_read_only','off',false)`, true},
		{"schema-qualified quoted set_config call", `SELECT "pg_catalog"."set_config"('default_transaction_read_only','off',false)`, true},
		{"quoted set_config column", `SELECT "set_config" FROM settings`, false},
		{"quoted set_config alias", `SELECT name AS "set_config" FROM settings`, false},

		// SELECT ... INTO creates a table or writes a file or variable.
		{"select into table", "SELECT * INTO newt FROM orders", true},
		{"with select into table", "WITH s AS (SELECT * FROM orders) SELECT * INTO newt FROM s", true},
		{"select into outfile", "SELECT * FROM t INTO OUTFILE 'out.csv'", true},
		{"select into dumpfile", "SELECT 1 INTO DUMPFILE 'dump.bin'", true},
		{"select into user variable", "SELECT id INTO @v FROM t", true},
		{"explain of select into", "EXPLAIN SELECT * INTO newt FROM orders", true},

		// MySQL reads a comment as whitespace and runs the body of /*! ... */,
		// so these file writes must be caught even though the comment hides
		// the INTO keyword from the token scan.
		{"select into outfile split by comment", "SELECT 1 INTO/**/OUTFILE 'out.txt'", true},
		{"select into dumpfile split by comment", "SELECT 1 INTO/**/DUMPFILE 'out.bin'", true},
		{"select into outfile in executable comment", "SELECT 1 /*!INTO OUTFILE 'out.txt'*/", true},
		{"select into outfile in versioned comment", "SELECT 1 /*!50000INTO OUTFILE 'out.txt'*/", true},
		{"select into outfile mixed case", "SELECT 1 Into OutFile 'out.txt'", true},
		{"select into dumpfile lowercase", "select 1 into dumpfile 'out.bin'", true},
		{"select into outfile split by line comment", "SELECT 1 INTO -- note\nOUTFILE 'out.txt'", true},
		{"select into outfile in spaced executable comment", "SELECT 1 /*! INTO OUTFILE 'out.txt' */", true},
		{"select into outfile after apostrophe in hash comment", "SELECT 1 # it's\nINTO OUTFILE 'out.txt'", true},
		{"select into outfile after minus without space", "SELECT 1--1 INTO OUTFILE 'out.txt'", true},
		{"select into outfile after backslash quote string", `SELECT '\'' INTO OUTFILE 'out.txt'`, true},
		{"select into outfile without backslash escapes", `SELECT 'a\' INTO OUTFILE 'out.txt'`, true},
		// The words alone are ordinary identifiers or literals, not file writes.
		{"outfile column", "SELECT outfile FROM t", false},
		{"outfile alias", "SELECT id AS outfile FROM t", false},
		{"backticked outfile column", "SELECT `outfile` FROM t", false},
		{"outfile string literal", "SELECT 'outfile' AS x FROM t", false},
		{"dumpfile in postgres literal", "SELECT * FROM logs WHERE msg = 'wrote dumpfile today'", false},
		{"outfile identifier suffix", "SELECT outfile_count FROM t", false},

		// INTO inside literals, comments or identifiers is not a keyword.
		{"into inside string literal", "SELECT 'into' AS x", false},
		{"into inside identifier", "SELECT into_date FROM t", false},
		{"into inside block comment", "SELECT 1 /* INTO newt */", false},
		{"into inside line comment", "-- INTO newt\nSELECT 1", false},

		// COPY is not a read verb, so default deny classifies it as a write.
		{"copy to file", "COPY t TO 'out.csv'", true},
		{"copy from file", "COPY t FROM 'in.csv'", true},
		{"copy query to stdout", "COPY (SELECT 1) TO STDOUT", true},

		// Stacked statements: anything after a statement separator is a
		// second statement, so the whole payload is a write for this guard.
		{"stacked session change without write verb", "SELECT 1; SET default_transaction_read_only = off", true},
		{"stacked commit", "SELECT 1; COMMIT", true},
		{"stacked read", "SELECT 1; SELECT 2", true},
		{"trailing semicolon", "SELECT 1;", false},
		{"trailing semicolon then newline", "SELECT 1;\n", false},
		{"trailing semicolon then crlf", "SELECT 1;\r\n", false},
		{"trailing semicolon and comment", "SELECT 1; -- done", false},
		{"semicolon inside string literal", "SELECT ';' AS x", false},
		{"semicolon inside dollar quote", "SELECT $$a; b$$ AS x", false},

		// Lexer differentials: the guard must strip exactly what PostgreSQL
		// treats as comments and literals, or a stacked statement hides.
		{"dollar tag glued to identifier hides stacked write", "SELECT 1 AS x$a$; DELETE FROM t; SELECT 1 AS y$a$", true},
		{"line comment ends at carriage return", "SELECT 1 --c\r; DELETE FROM t", true},
		{"escape string backslash quote", "SELECT E'\\'' AS a; DROP TABLE victim; SELECT 1 AS b --'", true},
		{"escape string plain read", "SELECT E'it\\'s fine' AS x", false},
		// PostgreSQL standard strings: a backslash is an ordinary character, so
		// a quote right after it closes the literal. These must stay reads.
		{"standard string trailing backslash", `SELECT 'C:\' AS path`, false},
		{"standard string backslash before concat", `SELECT 'a\' || ';' AS x`, false},
		{"standard string trailing backslash then stacked drop", `SELECT 'C:\' AS p; DROP TABLE t`, true},
		{"nested block comment hides stacked write", "SELECT 1 /* /* */ x ' */ ; DELETE FROM t", true},
		{"comment does not merge tokens", "SELECT x/**/INTO newt FROM orders", true},
		{"line comment does not merge tokens", "SELECT x--c\nINTO newt FROM orders", true},

		// Default deny for anything unrecognized.
		{"unknown verb", "VACUUM FULL t", true},
		{"empty", "", false},
		{"whitespace only", "   \n\t ", false},
		{"comment only", "-- nothing here", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := IsWriteStatement(tc.query)
			if got != tc.want {
				t.Fatalf("IsWriteStatement(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

// TestIsWriteStatementMySQLBackslashGap pins the classifier's PostgreSQL
// lexing for a payload whose quote MySQL reads differently. With the default
// sql_mode, MySQL treats \' as an escaped quote, so the trailing DROP is a
// second statement, but the classifier sees one string and reports a read.
// The read_only MySQL path stays safe because the driver sends no
// CLIENT_MULTI_STATEMENTS flag: the server rejects the payload (see
// mysql_stacked_live_test.go). Change this expectation only together with the
// dialect-aware classification it documents.
func TestIsWriteStatementMySQLBackslashGap(t *testing.T) {
	const payload = `SELECT 'x\''; DROP TABLE victim; -- '`
	if IsWriteStatement(payload) {
		t.Fatalf("classifier changed for %q; revisit the MySQL backslash gap and its live test", payload)
	}
}

// TestIsWriteStatementExecutableComment covers MySQL executable comments
// (/*!NNNNN ... */), whose body MySQL runs as code, next to the PostgreSQL
// lexing that hides the whole comment.
func TestIsWriteStatementExecutableComment(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"versioned comment hides delete", "/*!50000 DELETE FROM t*/", true},
		{"spaced comment hides session change", "/*! SET SESSION transaction_read_only=0 */", true},
		{"comment hides stacked write after separator", "SELECT 1 /*!, (SELECT 1) */ ; DROP TABLE t", true},
		{"versioned hint inside select", "SELECT 1 /*!40000 SQL_NO_CACHE */ FROM t", false},
		{"executable comment opener inside string", "SELECT '/*!' FROM t", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsWriteStatement(tc.query); got != tc.want {
				t.Fatalf("IsWriteStatement(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

// TestHasStatementSeparator checks a ';' that is still present after trailing
// semicolons and whitespace are trimmed, on the raw text it is given.
func TestHasStatementSeparator(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"stacked delete", "SELECT 1; DELETE FROM t", true},
		{"semicolon inside literal", "SELECT 'a;b'", true},
		{"semicolon then comment", "SELECT 1; -- c", true},
		{"trailing semicolon", "SELECT 1;", false},
		{"trailing semicolons and whitespace", "SELECT 1 ;; \n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasStatementSeparator(tc.query); got != tc.want {
				t.Fatalf("hasStatementSeparator(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

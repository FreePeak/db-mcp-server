package usecase

import (
	"regexp"
	"strings"
)

// readOnlyLeadingKeywords are statement-leading verbs that never mutate data
// or schema on their own. Anything else is default-denied by the read-only
// guard so unrecognized statements fail closed.
var readOnlyLeadingKeywords = map[string]bool{
	"SELECT":   true,
	"SHOW":     true,
	"DESCRIBE": true,
	"DESC":     true,
	"EXPLAIN":  true,
	"PRAGMA":   true,
	"WITH":     true, // data-modifying CTEs are still caught by the scan below
}

// scanWriteKeywords are data/schema-mutating verbs. Any occurrence outside of
// string literals classifies the whole statement as a write, which catches
// data-modifying CTEs ("WITH x AS (DELETE ...) SELECT ...") and stacked
// statements ("SELECT 1; DROP TABLE users"). INTO is included because
// "SELECT ... INTO" creates a table (Postgres, SQL Server) or writes a file
// or variable (MySQL); a plain INSERT INTO is already a write by its verb.
var scanWriteKeywords = map[string]bool{
	"INSERT":   true,
	"UPDATE":   true,
	"DELETE":   true,
	"MERGE":    true,
	"UPSERT":   true,
	"TRUNCATE": true,
	"DROP":     true,
	"ALTER":    true,
	"CREATE":   true,
	"GRANT":    true,
	"REVOKE":   true,
	"VACUUM":   true,
	"REINDEX":  true,
	// PostgreSQL session-state change reachable from a SELECT; it can lift the
	// read-only default for the pooled connection. Defense in depth only: the
	// query path also runs read-only databases in a rolled-back READ ONLY tx.
	"SET_CONFIG": true,
	"INTO":       true,
}

// leadingOnlyWriteKeywords mutate data but double as ordinary function names
// inside reads (e.g. REPLACE(name,'a','b') in SQLite/MySQL), so they are only
// treated as writes when they appear as the first keyword of a statement.
var leadingOnlyWriteKeywords = map[string]bool{
	"REPLACE": true,
	"CALL":    true,
	"EXEC":    true,
	"EXECUTE": true,
}

var sqlWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
var dollarTagRe = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*\$`)

// mysqlFileWriteRe matches MySQL's server-side file write, INTO OUTFILE or
// INTO DUMPFILE, in code text only (see mysqlCodeText).
var mysqlFileWriteRe = regexp.MustCompile(`(?i)\bINTO\s+(OUTFILE|DUMPFILE)\b`)

// writesMySQLFile reports whether MySQL would run an INTO OUTFILE/DUMPFILE
// clause. The server's sql_mode decides whether backslash escapes strings, so
// the statement is read both ways and refused if either reading shows the write.
func writesMySQLFile(query string) bool {
	return mysqlFileWriteRe.MatchString(mysqlCodeText(query, true)) ||
		mysqlFileWriteRe.MatchString(mysqlCodeText(query, false))
}

// mysqlCodeText returns the statement with comments and quoted spans replaced
// by one space each, so only code remains. Comments follow MySQL: "--" needs a
// following space or control character, "#" runs to end of line, and "/* */"
// does not nest. The body of an executable comment /*!NNNNN ... */ is code, so
// its version digits are dropped and its contents are kept.
func mysqlCodeText(query string, backslashEscapes bool) string {
	var b strings.Builder
	b.Grow(len(query))
	n := len(query)
	for i := 0; i < n; {
		c := query[i]
		switch {
		case c == '-' && i+2 < n && query[i+1] == '-' && query[i+2] <= ' ',
			c == '#':
			for i < n && query[i] != '\n' && query[i] != '\r' {
				i++
			}
			b.WriteByte(' ')
		case strings.HasPrefix(query[i:], "/*!"):
			i += 3
			for k := 0; k < 5 && i < n && query[i] >= '0' && query[i] <= '9'; k++ {
				i++
			}
			b.WriteByte(' ')
		case strings.HasPrefix(query[i:], "/*"):
			if end := strings.Index(query[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = n
			}
			b.WriteByte(' ')
		case c == '*' && i+1 < n && query[i+1] == '/':
			i += 2
			b.WriteByte(' ')
		case c == '\'' || c == '"':
			if backslashEscapes {
				i = skipEscapeString(query, i, c)
			} else {
				i = skipQuoted(query, i, c, c)
			}
			b.WriteByte(' ')
		case c == '`':
			i = skipQuoted(query, i, '`', '`')
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// IsWriteStatement reports whether a SQL statement mutates data or schema.
// It strips comments and string literals before classification so keywords
// inside them cannot evade or trigger the check, then applies an allowlist of
// read-only leading verbs plus a conservative scan for mutating keywords.
//
// Any text after the first statement separator is a second statement, so the
// whole payload is a write. Statements are never read as a batch: a stacked
// COMMIT or SET would end the read-only transaction or lift its default.
//
// This is a best-effort textual guardrail, not a sandbox: pair it with the
// engine's own enforcement and always connect with a least-privilege user.
func IsWriteStatement(query string) bool {
	if writesMySQLFile(query) {
		return true
	}
	if classifyTokens(stripSQLLiterals(query)) {
		return true
	}
	if strings.Contains(query, "/*!") {
		// MySQL runs the body of an executable comment as code, which the
		// PostgreSQL lexing above hides. Classify both quoting readings.
		return classifyTokens(mysqlCodeText(query, true)) || classifyTokens(mysqlCodeText(query, false))
	}
	return false
}

// hasStatementSeparator reports whether a ';' remains once trailing semicolons
// and whitespace are trimmed, so some text after it is a second statement.
func hasStatementSeparator(query string) bool {
	return strings.Contains(strings.TrimRight(strings.TrimSpace(query), "; \t\r\n"), ";")
}

// classifyTokens reports whether SQL text, already stripped of comments and
// literals in one of the lexer views, is a write.
func classifyTokens(stripped string) bool {
	if hasStatementSeparator(stripped) {
		return true
	}
	tokens := sqlWordTokens(stripped)
	if len(tokens) == 0 {
		return false
	}

	first := strings.ToUpper(tokens[0])
	if scanWriteKeywords[first] || leadingOnlyWriteKeywords[first] {
		return true
	}
	if !readOnlyLeadingKeywords[first] {
		// Default deny: SET, USE, LOCK, LISTEN, unknown verbs, ... are all
		// treated as potential writes on a read-only database.
		return true
	}
	for _, tok := range tokens[1:] {
		if scanWriteKeywords[strings.ToUpper(tok)] {
			return true
		}
	}
	return false
}

func sqlWordTokens(s string) []string { return sqlWordRe.FindAllString(s, -1) }

// stripSQLLiterals removes comments and quoted literals/identifiers from a
// SQL string so keyword classification sees only structural tokens. Where the
// dialects differ it follows PostgreSQL's lexer, because a span the guard hides
// but the server executes is a bypass:
//   - line comments: -- ... up to a newline or a carriage return
//   - block comments: /* ... */, nested as PostgreSQL nests them
//   - single-quoted strings with ” escaping
//   - escape strings: E'...' where a backslash escapes the next character
//   - double-quoted identifiers with "" escaping
//   - backtick identifiers with “ escaping
//   - dollar-quoted strings: $$...$$ and $tag$...$tag$, except a "$" that
//     continues an identifier, as in x$a$ (PostgreSQL)
//
// Each comment and literal becomes one space, so the words either side of it
// stay separate tokens.
func stripSQLLiterals(query string) string {
	var b strings.Builder
	b.Grow(len(query))

	i := 0
	n := len(query)
	run := identRun{query: query}
	for i < n {
		c := query[i]
		switch {
		case c == '-' && i+1 < n && query[i+1] == '-':
			for i < n && query[i] != '\n' && query[i] != '\r' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < n && query[i+1] == '*':
			i = skipBlockComment(query, i)
			b.WriteByte(' ')
		case c == '\'' && startsEscapeString(query, i):
			i = skipEscapeString(query, i, '\'')
			b.WriteByte(' ')
		case c == '\'':
			i = skipQuoted(query, i, '\'', '\'')
			b.WriteByte(' ')
		case c == '"':
			end := skipQuoted(query, i, '"', '"')
			if isQuotedSetConfigCall(query, i, end) {
				b.WriteString(" set_config ")
			} else {
				b.WriteByte(' ')
			}
			i = end
		case c == '`':
			i = skipQuoted(query, i, '`', '`')
			b.WriteByte(' ')
		case c == '$' && !run.continuesAt(i):
			if tag := dollarTagRe.FindString(query[i:]); tag != "" {
				i = skipDollarQuoted(query, i, tag)
				b.WriteByte(' ')
			} else if i+1 < n && query[i+1] == '$' {
				i = skipDollarQuoted(query, i, "$$")
				b.WriteByte(' ')
			} else {
				b.WriteByte(c)
				i++
			}
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// skipQuoted returns the index just past a quoted run starting at pos
// (query[pos] == open). Doubled delimiters are treated as escapes.
func skipQuoted(query string, pos int, open, close byte) int {
	i := pos + 1
	n := len(query)
	for i < n {
		if query[i] == close {
			if i+1 < n && query[i+1] == close {
				i += 2 // escaped delimiter ('' or "" or ``)
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

// skipBlockComment returns the index just past the block comment at pos.
// PostgreSQL nests block comments, so /* a /* b */ c */ is a single comment.
func skipBlockComment(query string, pos int) int {
	depth := 0
	n := len(query)
	for i := pos; i < n; {
		switch {
		case query[i] == '/' && i+1 < n && query[i+1] == '*':
			depth++
			i += 2
		case query[i] == '*' && i+1 < n && query[i+1] == '/':
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return n
}

// startsEscapeString reports whether the quote at query[i] opens a PostgreSQL
// escape string: an E or e that begins a token, directly before the quote.
func startsEscapeString(query string, i int) bool {
	if i == 0 || (query[i-1] != 'E' && query[i-1] != 'e') {
		return false
	}
	return i == 1 || !isIdentChar(query[i-2])
}

// skipEscapeString returns the index just past the string whose opening quote
// is at pos. Inside it a backslash escapes the next byte, so \' does not close
// the string; a doubled quote is still an escaped quote. PostgreSQL E'...'
// strings and MySQL strings with backslash escapes both use this rule.
func skipEscapeString(query string, pos int, quote byte) int {
	n := len(query)
	for i := pos + 1; i < n; {
		switch query[i] {
		case '\\':
			i += 2
		case quote:
			if i+1 < n && query[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		default:
			i++
		}
	}
	return n
}

// identRun tracks the identifier run that ends just before the scan position.
// It reads the raw query, so bytes inside a skipped literal or comment still
// count toward the run, and it moves forward only, so the whole scan is linear.
type identRun struct {
	query string
	pos   int // bytes before pos have been classified
	start int // first byte of the run ending at pos-1, or pos when there is none
}

// continuesAt reports whether the "$" at query[i] is part of the name before
// it. PostgreSQL reads x$a$ as one identifier, so no dollar quote starts there.
// A run that begins with a digit is a number, and a "$" after it starts a
// dollar quote. Calls must use non-decreasing i.
func (r *identRun) continuesAt(i int) bool {
	for ; r.pos < i; r.pos++ {
		if !isIdentChar(r.query[r.pos]) {
			r.start = r.pos + 1
		}
	}
	return r.start < i && (r.query[r.start] < '0' || r.query[r.start] > '9')
}

// isIdentChar reports whether c can appear inside a PostgreSQL identifier.
func isIdentChar(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// isQuotedSetConfigCall reports whether the double-quoted identifier at
// query[start:end] names set_config and is followed by "(", so it is a call.
// A quoted set_config that is not called stays an ordinary identifier.
func isQuotedSetConfigCall(query string, start, end int) bool {
	if end-start < 2 || query[end-1] != '"' || !strings.EqualFold(query[start+1:end-1], "set_config") {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(query[end:], " \t\r\n"), "(")
}

// skipDollarQuoted returns the index just past a PostgreSQL dollar-quoted
// string starting at pos, where tag is the opening delimiter ($$ or $tag$).
func skipDollarQuoted(query string, pos int, tag string) int {
	rest := strings.Index(query[pos+len(tag):], tag)
	if rest < 0 {
		return len(query)
	}
	return pos + len(tag) + rest + len(tag)
}

package usecase

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

// stripSQLLiteralsRef and continuesIdentifierRef are the pre-change
// implementations, copied verbatim. They are the oracle that the incremental
// identifier-run state must match; do not edit them to follow the new code.

func stripSQLLiteralsRef(query string) string {
	var b strings.Builder
	b.Grow(len(query))

	i := 0
	n := len(query)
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
		case c == '$' && !continuesIdentifierRef(query, i):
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

func continuesIdentifierRef(query string, i int) bool {
	j := i
	for j > 0 && isIdentChar(query[j-1]) {
		j--
	}
	return j < i && (query[j] < '0' || query[j] > '9')
}

// stripEquivTokens is the alphabet for the random equivalence statements. It
// covers the identifier bytes, dollar forms, quotes and comment openers that
// the identifier-run decision and the literal skippers react to.
var stripEquivTokens = []string{
	"a", "Z", "_", "0", "1", "9", "E", "e", "é",
	"$", "$$", "$a$", "$1", "$ab$",
	"'", "\"", "`", "\\",
	"/*", "*/", "/", "*", "--", "-", "#", ";",
	" ", "\n", "\r", "(", ")",
}

func randomStripInput(r *rand.Rand) string {
	target := r.Intn(301)
	var b strings.Builder
	for b.Len() < target {
		b.WriteString(stripEquivTokens[r.Intn(len(stripEquivTokens))])
	}
	return b.String()[:target]
}

// TestStripSQLLiteralsMatchesReference checks the incremental identifier state
// against the pre-change stripper on 50,000 fixed-seed statements.
func TestStripSQLLiteralsMatchesReference(t *testing.T) {
	r := rand.New(rand.NewSource(20261124))
	start := time.Now()
	for i := 0; i < 50000; i++ {
		in := randomStripInput(r)
		if got, want := stripSQLLiterals(in), stripSQLLiteralsRef(in); got != want {
			t.Fatalf("stripSQLLiterals(%q) = %q, reference = %q", in, got, want)
		}
	}
	t.Logf("50,000 statements compared in %v", time.Since(start))
}

// FuzzStripSQLLiteralsEquivalence extends the property test with coverage
// guided inputs. The seeds are the quadratic shapes plus identifier and
// dollar-quote boundaries.
func FuzzStripSQLLiteralsEquivalence(f *testing.F) {
	for _, seed := range []string{
		"", "a$", "$a$", "1$", "x$a$ y", "1$a$", "$$a$$ $b$", "$$a$$$b$",
		`E'\''`, "/* /* */ */ $", "--\n$1", `"set_config"($)`, "`a`$b$",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := stripSQLLiterals(s), stripSQLLiteralsRef(s); got != want {
			t.Fatalf("stripSQLLiterals(%q) = %q, reference = %q", s, got, want)
		}
	})
}

const (
	linearSmallSize = 64 << 10
	linearLargeSize = 256 << 10
	mebibyte        = 1 << 20
	// megabyteBudget bounds one 1 MiB call: 2s normally, scaled under -race.
	megabyteBudget = 2 * time.Second * timingSlowdown
)

// quadraticPatterns are the repeats that made the backward identifier walk
// quadratic: an identifier byte before each dollar sign.
var quadraticPatterns = []string{"a$", "$a$", "1$"}

func repeatTo(pattern string, size int) string {
	return strings.Repeat(pattern, size/len(pattern))
}

// finishesWithin runs fn and reports how long it took and whether it finished
// within limit. An overrunning call keeps running in its goroutine; the caller
// fails the test at once instead of waiting for it.
func finishesWithin(limit time.Duration, fn func()) (time.Duration, bool) {
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		fn()
		done <- time.Since(start)
	}()
	select {
	case d := <-done:
		return d, true
	case <-time.After(limit):
		return 0, false
	}
}

// TestStripSQLLiteralsLinearTime fails when the stripper grows faster than
// linearly on the quadratic patterns. Linear growth gives a 256 KiB/64 KiB
// ratio near 4; quadratic growth gives near 16.
func TestStripSQLLiteralsLinearTime(t *testing.T) {
	for _, p := range quadraticPatterns {
		t.Run(p, func(t *testing.T) {
			small := repeatTo(p, linearSmallSize)
			large := repeatTo(p, linearLargeSize)
			mib := repeatTo(p, mebibyte)

			var smallBest time.Duration
			for k := 0; k < 3; k++ {
				d, ok := finishesWithin(time.Minute, func() { stripSQLLiterals(small) })
				if !ok {
					t.Fatalf("64 KiB of %q did not finish within 1m", p)
				}
				if k == 0 || d < smallBest {
					smallBest = d
				}
			}
			largeTime, ok := finishesWithin(time.Minute, func() { stripSQLLiterals(large) })
			if !ok {
				t.Fatalf("256 KiB of %q did not finish within 1m", p)
			}
			t.Logf("64 KiB best %v, 256 KiB %v", smallBest, largeTime)

			if smallBest < 5*time.Millisecond {
				if largeTime >= 250*time.Millisecond {
					t.Errorf("256 KiB of %q took %v, want < 250ms", p, largeTime)
				}
			} else if ratio := float64(largeTime) / float64(smallBest); ratio >= 8 {
				t.Errorf("256 KiB/64 KiB ratio for %q = %.1f, want < 8 (linear is about 4)", p, ratio)
			}

			d, ok := finishesWithin(megabyteBudget, func() { stripSQLLiterals(mib) })
			if !ok {
				t.Errorf("stripSQLLiterals on 1 MiB of %q did not finish within %v", p, megabyteBudget)
			}
			t.Logf("stripSQLLiterals 1 MiB %v (finished=%v)", d, ok)
		})
	}
}

// TestIsWriteStatementLinearTime bounds the classifier on a 1 MiB statement,
// the streamable HTTP body cap, for the same quadratic patterns.
func TestIsWriteStatementLinearTime(t *testing.T) {
	for _, p := range quadraticPatterns {
		t.Run(p, func(t *testing.T) {
			mib := repeatTo(p, mebibyte)
			d, ok := finishesWithin(megabyteBudget, func() { IsWriteStatement(mib) })
			if !ok {
				t.Errorf("IsWriteStatement on 1 MiB of %q did not finish within %v", p, megabyteBudget)
			}
			t.Logf("IsWriteStatement 1 MiB %v (finished=%v)", d, ok)
		})
	}
}

package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SQLValueFunctionPrecision: CURRENT_TIMESTAMP(p) and
// LOCALTIMESTAMP(p) round the transaction time to p fractional digits, as
// the timestamp(p) casts of now() do (GetSQLCurrentTimestamp /
// GetSQLLocalTimestamp → AdjustTimestampForTypmod), also in a column
// default; pg_get_viewdef and pg_get_expr print the four SVFOP_*_N forms in
// upper case with their precision, a precision above 6 as 6. M0150-0050 found
// both ignoring p and the views printing their captured text. The expected
// values are PostgreSQL 18.3's.
func TestPort_SQLValueFunctionPrecision(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "svf")
	n.Start()

	for _, c := range []struct{ q, want string }{
		{"SELECT localtimestamp(0) = now()::timestamp(0) AND localtimestamp(2) = now()::timestamp(2) AND localtimestamp(6) = localtimestamp", "t"},
		{"SELECT current_timestamp(0) = now()::timestamptz(0) AND current_timestamp(3) = now()::timestamptz(3) AND current_timestamp(7) = now()", "t"},
		{"SELECT localtime(1) = now()::time(1) AND current_time(2) = now()::timetz(2)", "t"},
		{"SELECT pg_typeof(localtimestamp(1))::text || ' ' || pg_typeof(current_timestamp(1))::text", "timestamp without time zone timestamp with time zone"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s: %q, want %q", c.q, got, c.want)
		}
	}
	n.SafePSQL("postgres", "CREATE TABLE d (a timestamp DEFAULT localtimestamp(0), b int); INSERT INTO d (b) VALUES (1)")
	if got := n.SafePSQL("postgres", "SELECT a = date_trunc('second', a) FROM d"); got != "t" {
		t.Errorf("default localtimestamp(0) kept fractional seconds")
	}
	if got := n.SafePSQL("postgres", "SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = 'd'::regclass"); got != "LOCALTIMESTAMP(0)" {
		t.Errorf("default prints %q", got)
	}
	n.SafePSQL("postgres", "CREATE VIEW v AS SELECT localtimestamp(0) AS a, current_timestamp(2) AS b, localtime(1) AS c, current_time(3) AS d, localtimestamp(7) AS e, localtimestamp AS f")
	want := " SELECT LOCALTIMESTAMP(0) AS a,\n    CURRENT_TIMESTAMP(2) AS b,\n    LOCALTIME(1) AS c,\n    CURRENT_TIME(3) AS d,\n    LOCALTIMESTAMP(6) AS e,\n    LOCALTIMESTAMP AS f;"
	if got := n.SafePSQL("postgres", "SELECT pg_get_viewdef('v')"); got != want {
		t.Errorf("pg_get_viewdef:\n%s\nwant:\n%s", got, want)
	}
}

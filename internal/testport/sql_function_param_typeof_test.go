package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SQLFunctionParamTypeof: inside a SQL function a parameter has its
// declared type (named, positional $n, a quoted "char", an array, and a
// BEGIN ATOMIC body), so pg_typeof prints it as PG does. M0150-0068 found
// pg_typeof(x) returning unknown.
func TestPort_SQLFunctionParamTypeof(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "sqlparamtype")
	n.Start()

	n.SafePSQL("postgres", `CREATE FUNCTION f3(x int) RETURNS text LANGUAGE sql AS 'select pg_typeof(x)::text';
CREATE FUNCTION f4(int) RETURNS text LANGUAGE sql AS 'select pg_typeof($1)::text';
CREATE FUNCTION f5(c "char") RETURNS text LANGUAGE sql AS 'select pg_typeof(c)::text';
CREATE FUNCTION f6(a numeric, b text[]) RETURNS text LANGUAGE sql AS 'select pg_typeof(a)::text || '' '' || pg_typeof(b)::text';
CREATE FUNCTION f7(x int) RETURNS text LANGUAGE sql BEGIN ATOMIC; SELECT pg_typeof(x)::text; END;`)
	if got, want := n.SafePSQL("postgres", "SELECT f3(1), f4(2), f5('a'), f6(1.5, '{a}'), f7(3)"), `integer|integer|"char"|numeric text[]|integer`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

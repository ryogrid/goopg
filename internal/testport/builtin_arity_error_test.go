package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BuiltinCallArgumentsError: a built-in function called with
// arguments none of its pg_proc overloads takes fails with 42883, the
// function named as written — pg_catalog.btrim for an explicitly qualified
// call and for the SQL syntax TRIM(...), whose grammar calls pg_catalog's
// function (SystemFuncName) — while the valid forms still work.
// M0150-0136; messages are PG 18.3's.
func TestPort_BuiltinCallArgumentsError(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "builtinarity")
	n.Start()

	for _, tc := range []struct{ sql, msg string }{
		{"select btrim('a', 'b', 'c')", "function btrim(unknown, unknown, unknown) does not exist"},
		{"select ltrim('xa', 'x', 'y')", "function ltrim(unknown, unknown, unknown) does not exist"},
		{"select rtrim('ax', 'x', 'y')", "function rtrim(unknown, unknown, unknown) does not exist"},
		{"select btrim()", "function btrim() does not exist"},
		{"select trim('a', 'b', 'c')", "function pg_catalog.btrim(unknown, unknown, unknown) does not exist"},
		{"select trim(both 'x' from 'xax', 'y')", "function pg_catalog.btrim(unknown, unknown, unknown) does not exist"},
		{"select pg_catalog.btrim('a', 'b', 'c')", "function pg_catalog.btrim(unknown, unknown, unknown) does not exist"},
		{"select pg_catalog.lower(1, 2)", "function pg_catalog.lower(integer, integer) does not exist"},
		{"select lower(1, 2)", "function lower(integer, integer) does not exist"},
	} {
		out, err := n.PSQL("postgres", tc.sql)
		if err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: %q, %v; want %s", tc.sql, out, err, tc.msg)
		}
	}
	const ok = "select btrim('  a  '), ltrim('xxa', 'x'), rtrim('axx', 'x'), trim(both 'x' from 'xax'), pg_catalog.btrim('xax', 'x')"
	if got, want := n.SafePSQL("postgres", ok), "a|a|a|a|a"; got != want {
		t.Errorf("%s: got %q, want %q", ok, got, want)
	}
}

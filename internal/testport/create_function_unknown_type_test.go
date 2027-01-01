package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateFunctionUnknownType: CREATE FUNCTION and CREATE PROCEDURE
// refuse an argument, OUT, TABLE or result type that does not exist, with
// PG 18.3's 42704 messages (interpret_function_parameter_list,
// compute_return_type in functioncmds.c). M0150-0115 found them accepted;
// owner work fixed it.
func TestPort_CreateFunctionUnknownType(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "fnunknowntype")
	n.Start()

	for _, c := range []struct{ sql, want string }{
		{"CREATE FUNCTION f9(x nosuch) RETURNS int LANGUAGE sql AS 'select 1'", "type nosuch does not exist"},
		{"CREATE FUNCTION f9() RETURNS nosuch LANGUAGE sql AS 'select 1'", `type "nosuch" does not exist`},
		{"CREATE FUNCTION f9b() RETURNS SETOF nosuch LANGUAGE sql AS 'select 1'", `type "nosuch" does not exist`},
		{"CREATE FUNCTION f9c(x int, y public.nosuch) RETURNS int LANGUAGE sql AS 'select 1'", "type public.nosuch does not exist"},
		{"CREATE FUNCTION f9d(OUT a nosuch) LANGUAGE sql AS 'select 1'", "type nosuch does not exist"},
		{"CREATE FUNCTION f9e() RETURNS TABLE(a nosuch) LANGUAGE sql AS 'select 1'", "type nosuch does not exist"},
		{"CREATE PROCEDURE p9(x nosuch) LANGUAGE sql AS 'select 1'", "type nosuch does not exist"},
		{"CREATE FUNCTION f9f(x nosuch[]) RETURNS int LANGUAGE sql AS 'select 1'", "type nosuch[] does not exist"},
	} {
		out, err := n.PSQL("postgres", c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, %v; want the error %q", c.sql, out, err, c.want)
		}
	}
	n.SafePSQL("postgres", "CREATE FUNCTION ok(x anyelement) RETURNS anyelement LANGUAGE sql AS 'select $1'")
}

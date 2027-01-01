package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PolymorphicPgTypeof: inside a polymorphic SQL function, pg_typeof
// of a parameter is the call's actual argument type, as PG plans the body
// with the resolved types (sql_fn_parser_setup). M0150-0119 found `text`;
// owner work fixed it. Values are PG 18.3's.
func TestPort_PolymorphicPgTypeof(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "polypgtypeof")
	n.Start()

	n.SafePSQL("postgres", `create function f1(x anyelement) returns text language sql as 'select pg_typeof(x)::text';
create function f2(x anyarray) returns text language sql as 'select pg_typeof(x)::text';
create function f3(x anycompatible, y anycompatible) returns text language sql as 'select pg_typeof(x)::text';
create function f4(x anycompatiblearray) returns text language sql as 'select pg_typeof(x)::text';
create function f5(x anyelement) returns text language sql as $$ select pg_typeof($1)::text $$`)
	const q = "select f1(1), f1('a'::text), f1(1.5), f2(array[1,2]), f2(array[1.5]), f3(1, 2.5), f4(array[1]), f5(now())"
	const want = "integer|text|numeric|integer[]|numeric[]|numeric|integer[]|timestamp with time zone"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("pg_typeof in polymorphic functions:\n got  %s\n want %s", got, want)
	}
}

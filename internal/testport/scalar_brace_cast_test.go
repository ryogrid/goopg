package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ScalarBraceCast: a string that starts with '{' goes through the
// scalar input function when the target is int2 / int4 / int8 / float4 /
// float8, not passed through as if it were an array literal — an explicit
// cast (`'{}'::int`, `j::text::int` over a json '{}'), a PL/pgSQL
// assignment, SELECT INTO and EXECUTE INTO, and a record field. Array
// targets keep working. M0150-0129; errors are PG 18.3's.
func TestPort_ScalarBraceCast(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "scalarbracecast")
	n.Start()

	n.SafePSQL("postgres", `create table gp(j json, b jsonb); insert into gp values ('{}', '{}');
create type rr as (i int, f float8)`)
	for _, tc := range []struct{ sql, want string }{
		{"select j::text::int from gp", `invalid input syntax for type integer: "{}"`},
		{"select b::text::int8 from gp", `invalid input syntax for type bigint: "{}"`},
		{"select '{}'::json::varchar::int2", `invalid input syntax for type smallint: "{}"`},
		{"select '{1}'::int", `invalid input syntax for type integer: "{1}"`},
		{"select '{}'::jsonb::text::float4", `invalid input syntax for type real: "{}"`},
		{"select '{}'::float8", `invalid input syntax for type double precision: "{}"`},
		{"do $$ declare i int; begin i := '{}'; end $$", `invalid input syntax for type integer: "{}"`},
		{"do $$ declare f float8; begin f := '{}'; end $$", `invalid input syntax for type double precision: "{}"`},
		{"do $$ declare f int; begin select '{}'::text into f; end $$", `invalid input syntax for type integer: "{}"`},
		{"do $$ declare f int; begin execute 'select ''{}''::text' into f; end $$", `invalid input syntax for type integer: "{}"`},
		{"select '(1,{})'::rr", `invalid input syntax for type double precision: "{}"`},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %s", tc.sql, out, err, tc.want)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"select '{1,2}'::int[], '{1.5}'::float8[], '{}'::int8[], '{{1},{2}}'::float4[]", "{1,2}|{1.5}|{}|{{1},{2}}"},
		{"select ('{3}'::text)::int[]", "{3}"},
		{"create table ar(a int[]); insert into ar values ('{1,2}'); insert into ar select '{3}'; select string_agg(a::text, ' ' order by a) from ar", "{1,2} {3}"},
		{"do $$ declare f int[]; begin select '{3}'::text into f; raise notice '%', f; end $$; select 1", "1"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
}

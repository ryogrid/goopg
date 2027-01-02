package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FunctiondefSQLBody: pg_get_functiondef deparses a SQL-standard
// body (print_function_sqlbody) — typed literals and casts, parameters by
// name (qualified with the function's name next to a FROM item) or $n, Vars
// with their relation, a flat RETURN subquery, a pretty-indented BEGIN
// ATOMIC statement with AS "case". M0150-0140; texts are PG 18.3's.
func TestPort_FunctiondefSQLBody(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "functiondefsqlbody")
	n.Start()

	n.SafePSQL("postgres", `CREATE FUNCTION functest_S_1(a text, b date) RETURNS boolean LANGUAGE SQL RETURN a = 'abcd' AND b > '2001-01-01';
CREATE FUNCTION functest_S_2(a text[]) RETURNS int RETURN a[1]::int;
CREATE FUNCTION functest_S_15(x int) RETURNS boolean LANGUAGE SQL BEGIN ATOMIC select case when x % 2 = 0 then true else false end; END;
create table ft(i int);
CREATE FUNCTION functest_S_17(a int) RETURNS int LANGUAGE SQL BEGIN ATOMIC select i + a from ft where i > a; END;
CREATE FUNCTION functest_S_19(a int) RETURNS int RETURN (select max(i) from ft where i < a);
CREATE FUNCTION functest_S_20(int) RETURNS int RETURN $1 + 1`)
	cases := []struct{ fn, want string }{
		{"functest_s_1", "CREATE OR REPLACE FUNCTION public.functest_s_1(a text, b date)\n RETURNS boolean\n LANGUAGE sql\nRETURN ((a = 'abcd'::text) AND (b > '2001-01-01'::date))"},
		{"functest_s_2", "CREATE OR REPLACE FUNCTION public.functest_s_2(a text[])\n RETURNS integer\n LANGUAGE sql\nRETURN ((a)[1])::integer"},
		{"functest_s_15", "CREATE OR REPLACE FUNCTION public.functest_s_15(x integer)\n RETURNS boolean\n LANGUAGE sql\nBEGIN ATOMIC\n SELECT\n         CASE\n             WHEN ((x % 2) = 0) THEN true\n             ELSE false\n         END AS \"case\";\nEND"},
		{"functest_s_17", "CREATE OR REPLACE FUNCTION public.functest_s_17(a integer)\n RETURNS integer\n LANGUAGE sql\nBEGIN ATOMIC\n SELECT (ft.i + functest_s_17.a)\n    FROM ft\n   WHERE (ft.i > functest_s_17.a);\nEND"},
		{"functest_s_19", "CREATE OR REPLACE FUNCTION public.functest_s_19(a integer)\n RETURNS integer\n LANGUAGE sql\nRETURN (SELECT max(ft.i) AS max FROM ft WHERE (ft.i < functest_s_19.a))"},
		{"functest_s_20", "CREATE OR REPLACE FUNCTION public.functest_s_20(integer)\n RETURNS integer\n LANGUAGE sql\nRETURN ($1 + 1)"},
	}
	run := func(when string) {
		for _, tc := range cases {
			if got := n.SafePSQL("postgres", "select pg_get_functiondef('"+tc.fn+"'::regproc)"); got != tc.want {
				t.Errorf("%s: %s:\ngot  %q\nwant %q", when, tc.fn, got, tc.want)
			}
		}
	}
	run("before restart")
	n.Restart()
	run("after restart")
}

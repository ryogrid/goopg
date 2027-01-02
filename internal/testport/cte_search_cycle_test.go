package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CTESearchCycle: WITH RECURSIVE ... SEARCH DEPTH|BREADTH FIRST BY
// ... SET and CYCLE ... SET [TO ... DEFAULT ...] USING add the sequence, mark
// and path columns as rewriteSearchCycle.c does, and parse_cte.c's checks
// refuse the malformed clauses. M0150-0165; output is PG 18.3's.
func TestPort_CTESearchCycle(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "ctesearchcycle")
	n.Start()

	n.SafePSQL("postgres", `create table graph(f int, t int, label text);
insert into graph values (1,2,'a'),(1,3,'b'),(2,3,'c'),(1,4,'d'),(4,5,'e'),(5,1,'f');
create table dag as select * from graph where f <> 5`)
	const dag = "with recursive sg(f, t, label) as (select * from dag g union all select g.* from dag g, sg where g.f = sg.t) "
	const cyc = "with recursive sg(f, t, label) as (select * from graph g union all select g.* from graph g, sg where g.f = sg.t) "
	for _, tc := range []struct{ sql, want string }{
		{dag + "search depth first by f, t set seq select f, t, seq from sg order by seq",
			"1|2|{\"(1,2)\"}\n2|3|{\"(1,2)\",\"(2,3)\"}\n1|3|{\"(1,3)\"}\n1|4|{\"(1,4)\"}\n4|5|{\"(1,4)\",\"(4,5)\"}\n2|3|{\"(2,3)\"}\n4|5|{\"(4,5)\"}"},
		{dag + "search breadth first by f, t set seq select f, t, seq from sg order by seq",
			"1|2|(0,1,2)\n1|3|(0,1,3)\n1|4|(0,1,4)\n2|3|(0,2,3)\n4|5|(0,4,5)\n2|3|(1,2,3)\n4|5|(1,4,5)"},
		{cyc + "cycle f, t set is_cycle using path select f, t, is_cycle, path from sg where is_cycle order by f",
			"1|4|t|{\"(1,4)\",\"(4,5)\",\"(5,1)\",\"(1,4)\"}\n4|5|t|{\"(4,5)\",\"(5,1)\",\"(1,4)\",\"(4,5)\"}\n5|1|t|{\"(5,1)\",\"(1,4)\",\"(4,5)\",\"(5,1)\"}"},
		{cyc + "cycle f, t set is_cycle to 'Y' default 'N' using path select count(*), min(is_cycle) from sg", "25|N"},
		// The recursive term's star covers the CTE's own columns only.
		{"with recursive a as (select 1 as b union all select * from a) cycle b set c using p select * from a", "1|f|{(1)}\n1|t|{(1),(1)}"},
		{"with recursive x(n) as (select 1 union all select n+1 from x where n < 3) search depth first by n set s cycle n set c using p select * from x",
			"1|{(1)}|f|{(1)}\n2|{(1),(2)}|f|{(1),(2)}\n3|{(1),(2),(3)}|f|{(1),(2),(3)}"},
		// A CTE named search is still a CTE name.
		{"with search as (select 1 as a) select a from search", "1"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"with x(n) as (select 1) search depth first by n set s select * from x", "WITH query is not recursive"},
		{cyc + "search depth first by foo, t set seq select * from sg", `search column "foo" not in WITH query column list`},
		{cyc + "search depth first by f, t, f set seq select * from sg", `search column "f" specified more than once`},
		{cyc + "search depth first by f set label select * from sg", `search sequence column name "label" already used in WITH query column list`},
		{cyc + "cycle f set label using path select * from sg", `cycle mark column name "label" already used in WITH query column list`},
		{cyc + "cycle f set c using c select * from sg", "cycle mark column name and cycle path column name are the same"},
		{cyc + "search depth first by f set c cycle f set c using p select * from sg", "search sequence column name and cycle mark column name are the same"},
		{cyc + "cycle f, t set is_cycle to true default 55 using path select * from sg", "CYCLE types boolean and integer cannot be matched"},
		{cyc + "cycle f, t set is_cycle to point '(1,1)' default point '(0,0)' using path select * from sg", "could not identify an equality operator for type point"},
		{"with recursive sg(f, t, label) as (select * from graph g union all select * from graph g union all select g.* from graph g, sg where g.f = sg.t) search depth first by f, t set seq select * from sg",
			"with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT"},
		{"with recursive sg(f, t, label) as (select * from graph g union all (select * from graph g union all select g.* from graph g, sg where g.f = sg.t)) search depth first by f, t set seq select * from sg",
			"with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT"},
		{"with recursive x(col) as (select 1 union (with x as (select * from x) select * from x)) search depth first by col set seq select * from x",
			`with a SEARCH or CYCLE clause, the recursive reference to WITH query "x" must be at the top level of its right-hand SELECT`},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.sql, out, err, tc.want)
		}
	}
}

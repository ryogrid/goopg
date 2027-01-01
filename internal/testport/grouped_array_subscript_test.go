package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GroupedArraySubscript: a subscript or slice of a grouped array
// column is evaluated above the aggregation from the grouped value (PG
// checks only that the base Var is grouped), in the target list, HAVING and
// ORDER BY, with a grouped subscript column too. M0150-0127 found
// "unsupported expression *parser.ArraySubscriptExpr"; owner work
// (eb0999633, P15-34) fixed it. Output is PG 18.3's.
func TestPort_GroupedArraySubscript(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "groupedarraysub")
	n.Start()

	n.SafePSQL("postgres", `create table it(c int[], d int[][], n int);
insert into it values ('{1,2,3}','{{1,2},{3,4}}',1),('{1,2,3}','{{1,2},{3,4}}',2),('{4,5}',null,3)`)
	for _, tc := range []struct{ sql, want string }{
		{"select c[1] from it group by c order by 1", "1\n4"},
		{"select c[1]+0, c[2:3], c[:1], c[n] from it group by c, n order by 1, 4",
			"1|{2,3}|{1}|1\n1|{2,3}|{1}|2\n4|{5}|{4}|"},
		{"select d[1][2], d[2:2][1:2] from it group by d order by 1", "2|{{3,4}}\n|"},
		{"select (c)[1], count(*) from it group by c order by 1", "1|2\n4|1"},
		{"select c[1] from it group by c having c[2] > 1 order by 1", "1\n4"},
		{"select c[1] from it group by c order by c[1] desc", "4\n1"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
}

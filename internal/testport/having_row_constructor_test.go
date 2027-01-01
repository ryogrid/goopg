package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_HavingRowConstructor: a row constructor in HAVING (or the target
// list after aggregation) is resolved over the grouped row: grouping columns
// and aggregates as elements, compared to a row, a sub-SELECT, or with an
// ordering operator (row-wise). M0150-0080 found `unsupported expression
// *parser.RowExpr`.
func TestPort_HavingRowConstructor(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "havingrow")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE mo (pad int)")
	n.SafePSQL("postgres", "INSERT INTO mo VALUES (1), (2), (2), (3)")
	for _, c := range []struct{ q, want string }{
		{"SELECT pad FROM mo GROUP BY pad HAVING (pad, 1) = (2, 1)", "2"},
		{"SELECT pad FROM mo GROUP BY pad HAVING (pad, count(*)) = (2, 2)", "2"},
		{"SELECT pad FROM mo GROUP BY pad HAVING (pad, count(*)) = (SELECT 2, 2::bigint)", "2"},
		{"SELECT pad FROM mo GROUP BY pad HAVING (pad, count(*)) < (3, 0) ORDER BY 1", "1\n2"},
		{"SELECT pad, (pad, count(*)) FROM mo GROUP BY pad ORDER BY 1", "1|(1,1)\n2|(2,2)\n3|(3,1)"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}

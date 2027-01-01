package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParenthesizedJoins: a parenthesized join tree can be nested, sit
// on the right side of a join and carry an alias with column names, with its
// inner range-table entries visible as in transformFromClauseItem; a join
// alias column that is ambiguous (j(a, b, c) over two columns named a) is
// refused. M0150-0063 found "column a does not exist", "missing FROM-clause
// entry for table t1" and the ambiguity accepted. Expected rows are PG
// 18.3's (checked on the reference).
func TestPort_ParenthesizedJoins(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "parenjoin")
	n.Start()

	const w = "WITH q1(a, b) AS (VALUES (1, 10), (2, 20)), q2(a, c) AS (VALUES (1, 100), (3, 300)), q3(a, d) AS (VALUES (1, 1000), (2, 2000)) "
	for _, c := range []struct{ q, want string }{
		{"SELECT * FROM ((q1 t1 LEFT JOIN q2 t2 ON t1.a = t2.a) LEFT JOIN q3 t3 ON t1.a = t3.a) ORDER BY 1", "1|10|1|100|1|1000\n2|20|||2|2000"},
		{"SELECT * FROM q3 t3 RIGHT JOIN (q1 t1 LEFT JOIN q2 t2 ON t1.a = t2.a) ON t3.a = t1.a ORDER BY t1.a", "1|1000|1|10|1|100\n2|2000|2|20||"},
		{"SELECT j.a FROM (q1 t1 JOIN q2 t2 USING (a)) AS j(a) ORDER BY 1", "1"},
		{"SELECT * FROM q1 t1 JOIN (q2 t2 JOIN q3 t3 ON t2.a = t3.a) ON t1.a = t2.a", "1|10|1|100|1|1000"},
		{"SELECT * FROM (q1 t1 JOIN q2 t2 ON t1.a = t2.a) JOIN (q3 t3 JOIN q1 t4 ON t3.a = t4.a) ON t1.a = t3.a", "1|10|1|100|1|1000|1|10"},
		{"SELECT coalesce(t2.c::text, 'null') FROM (((q1 t1 LEFT JOIN q2 t2 ON t1.a = t2.a))) ORDER BY t1.a", "100\nnull"},
		{"SELECT x.* FROM (q1 t1 FULL JOIN q2 t2 USING (a)) x ORDER BY 1", "1|10|100\n2|20|\n3||300"},
	} {
		if got := n.SafePSQL("postgres", w+c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	if _, err := n.PSQL("postgres", w+"SELECT j.c FROM (q1 t1 JOIN q2 t2 ON t1.a = t2.a) AS j(a, b, c) ORDER BY 1"); err == nil || !strings.Contains(err.Error(), `column reference "c" is ambiguous`) {
		t.Errorf("ambiguous join alias column: %v", err)
	}
}

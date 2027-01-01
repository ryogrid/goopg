package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CompositeValuesOrderFieldByField: a composite value sorts field by
// field with each field's own ordering, and a NULL field after a non-NULL one
// (record_cmp), in ORDER BY (both directions), row comparison, max/min and
// DISTINCT. M0150-0061 found ORDER BY on a row sorting its text, so (,)
// came before (1,z). The expected values are PostgreSQL 18.3's.
func TestPort_CompositeValuesOrderFieldByField(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "rowsort")
	n.Start()

	const v = "(VALUES (1, 'z'), (NULL, NULL), (1, 'a'), (10, 'b'), (2, NULL), (NULL, 'q')) wb(a, b)"
	for _, c := range []struct{ q, want string }{
		{"SELECT string_agg(wb::text, ' ' ORDER BY wb) FROM " + v, "(1,a) (1,z) (2,) (10,b) (,q) (,)"},
		{"SELECT string_agg(wb::text, ' ') FROM (SELECT wb FROM (VALUES (1, 'z'), (NULL, NULL), (1, 'a'), (10, 'b'), (2, NULL)) wb(a, b) ORDER BY wb DESC) s", "(,) (10,b) (2,) (1,z) (1,a)"},
		{"SELECT (ROW(1, NULL) < ROW(1, 2)) IS NULL, ROW(1,'a') < ROW(1,'b'), ROW(10,1) > ROW(9,1)", "t|t|t"},
		{"SELECT string_agg(wb::text, ' ' ORDER BY wb) FROM (VALUES (date '2020-01-10'), (date '2020-01-09')) wb(d)", "(2020-01-09) (2020-01-10)"},
		{"SELECT max(wb), min(wb) FROM (VALUES (1, 'z'), (10, 'a'), (2, 'b')) wb(a, b)", "(10,a)|(1,z)"},
		{"SELECT string_agg(DISTINCT wb::text, ' ') FROM (VALUES (10, 'a'), (9, 'b'), (10, 'a')) wb(a, b)", "(10,a) (9,b)"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}

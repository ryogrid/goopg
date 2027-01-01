package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ArrayDimsMultidim: array_dims / array_ndims / array_length /
// array_lower / array_upper read the dimensions of a multidimensional array
// (arrayfuncs.c reads ARR_NDIM / ARR_DIMS / ARR_LBOUND), for a literal, the
// ARRAY[[...]] constructor, explicit lower bounds, an empty array and a
// stored column — also after a restart, so the dimensions are on disk.
// M0150-0128 found one flat dimension; owner work (fc9308e10, P17-33) fixed
// it. Output is PG 18.3's.
func TestPort_ArrayDimsMultidim(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "arraydimsmulti")
	n.Start()

	queries := []struct{ sql, want string }{
		{"select array_dims('{{1,2},{3,4}}'::int[]), array_ndims('{{1,2},{3,4}}'::int[]), array_length('{{1,2},{3,4}}'::int[], 1), array_length('{{1,2},{3,4}}'::int[], 3)",
			"[1:2][1:2]|2|2|"},
		{"select array_dims(array[[1,2],[3,4]]), array_ndims(array[[1,2],[3,4]]), array_length(array[[1,2],[3,4]], 2), cardinality(array[[1,2],[3,4]])",
			"[1:2][1:2]|2|2|4"},
		{"select array_dims('[0:1][2:4]={{1,2,3},{4,5,6}}'::int[]), array_lower('[0:1][2:4]={{1,2,3},{4,5,6}}'::int[], 2), array_upper('[0:1][2:4]={{1,2,3},{4,5,6}}'::int[], 2)",
			"[0:1][2:4]|2|4"},
		{"select array_dims('{{{1},{2}},{{3},{4}}}'::text[]), array_ndims('{}'::int[]), array_dims('{}'::int[])",
			"[1:2][1:2][1:1]||"},
	}
	for _, tc := range queries {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	n.SafePSQL("postgres", "create table a(x int[]); insert into a values ('{{1,2,3},{4,5,6}}'), (array[[7],[8]])")
	const stored = "select array_dims(x), array_ndims(x), array_length(x, 1), array_length(x, 2) from a order by 2, 4 desc"
	const want = "[1:2][1:3]|2|2|3\n[1:2][1:1]|2|2|1"
	if got := n.SafePSQL("postgres", stored); got != want {
		t.Errorf("stored:\ngot  %q\nwant %q", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", stored); got != want {
		t.Errorf("after a restart:\ngot  %q\nwant %q", got, want)
	}
}

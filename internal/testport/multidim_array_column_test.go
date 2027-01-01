package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MultidimensionalArrayColumn: a 2-D array literal, a bounds-
// decorated literal and an ARRAY[[...]] constructor are stored in an array
// column with their dimensions and lower bounds (int, text with NULL,
// numeric, date), compare equal to the same literal, and read back the same
// after a restart. M0150-0072 found the insert refused with
// `invalid input syntax for type integer: "{1"` (the codec split only the
// top level and wrote ndim=1).
func TestPort_MultidimensionalArrayColumn(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "mdarraycol")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE t (id int, a int[], b text[])")
	n.SafePSQL("postgres", "INSERT INTO t VALUES (1, '{{1,2},{3,4}}', '{{a,b},{c,NULL}}'), "+
		"(2, '[0:1][1:2]={{5,6},{7,8}}', NULL), (3, array[[9,10],[11,12]], array[['x','y']])")
	n.SafePSQL("postgres", "CREATE TABLE u (n numeric[], d date[])")
	n.SafePSQL("postgres", "INSERT INTO u VALUES ('{{1.5,2},{3,4}}', '{{2020-01-01},{2020-01-02}}')")

	for _, c := range []struct{ q, want string }{
		{"SELECT a, b, array_dims(a), array_ndims(a), array_length(a, 2), a[2][1] FROM t ORDER BY id",
			"{{1,2},{3,4}}|{{a,b},{c,NULL}}|[1:2][1:2]|2|2|3\n" +
				"[0:1][1:2]={{5,6},{7,8}}||[0:1][1:2]|2|2|\n" +
				"{{9,10},{11,12}}|{{x,y}}|[1:2][1:2]|2|2|11"},
		{"SELECT id FROM t WHERE a = '{{1,2},{3,4}}'", "1"},
		{"SELECT n, d, array_dims(d) FROM u", "{{1.5,2},{3,4}}|{{2020-01-01},{2020-01-02}}|[1:2][1:1]"},
	} {
		check := func(when string) {
			if got := n.SafePSQL("postgres", c.q); got != c.want {
				t.Errorf("%s: %s:\n got %q\nwant %q", when, c.q, got, c.want)
			}
		}
		check("before restart")
		defer check("after restart")
	}
	n.Restart()
}

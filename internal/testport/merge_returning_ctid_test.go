package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MergeReturningCtid: MERGE … RETURNING mt.ctid gives the TID of
// the tuple each action wrote (the new version for UPDATE, the inserted
// tuple for INSERT, the deleted tuple for DELETE), and PG 18's old.ctid /
// new.ctid give the versions before and after. M0150-0076 found NULL ctids.
func TestPort_MergeReturningCtid(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "mergectid")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE mt (k int, v int)")
	n.SafePSQL("postgres", "INSERT INTO mt VALUES (1, 1)")
	for _, c := range []struct{ q, want string }{
		{"MERGE INTO mt USING (VALUES (1), (2)) s(k) ON mt.k = s.k WHEN MATCHED THEN UPDATE SET v = 9 " +
			"WHEN NOT MATCHED THEN INSERT VALUES (s.k, 0) RETURNING merge_action(), mt.ctid, mt.*",
			"UPDATE|(0,2)|1|9\nINSERT|(0,3)|2|0"},
		{"MERGE INTO mt USING (VALUES (2)) s(k) ON mt.k = s.k WHEN MATCHED THEN DELETE RETURNING merge_action(), mt.ctid, mt.*",
			"DELETE|(0,3)|2|0"},
		{"MERGE INTO mt USING (VALUES (1), (3)) s(k) ON mt.k = s.k WHEN MATCHED THEN UPDATE SET v = 8 " +
			"WHEN NOT MATCHED THEN INSERT VALUES (s.k, 0) RETURNING merge_action(), old.ctid, new.ctid",
			"UPDATE|(0,2)|(0,4)\nINSERT||(0,5)"},
		{"SELECT ctid, * FROM mt ORDER BY k", "(0,4)|1|8\n(0,5)|3|0"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}

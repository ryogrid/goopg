package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RollbackToDiscardsReleasedChild: ROLLBACK TO a savepoint discards
// the work of every savepoint released inside it — RELEASE merges the child
// into its parent (xact.c CommitSubTransaction), so aborting the parent aborts
// the child's subxid too. goopg once kept the released child's rows
// (`{1,3,4}` for PG's `{1,4}`, filed 2026-11-29); this pins the filed repro
// and its nested, UPDATE and DELETE variants, read back from a new session,
// against the PG 18.3 arm. M0149-0103.
func TestPort_RollbackToDiscardsReleasedChild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	txns := []string{
		`begin; insert into t values (1); savepoint s1; insert into t values (2); savepoint s2; insert into t values (3); release s2; rollback to s1; insert into t values (4); commit;`,
		`begin; insert into t values (10); savepoint s1; savepoint s2; savepoint s3; insert into t values (11); release s3; release s2; rollback to s1; commit;`,
		`begin; savepoint s1; insert into t values (20); savepoint s2; update t set a = 21 where a = 20; release s2; rollback to s1; commit;`,
		`insert into t values (30); begin; savepoint s1; savepoint s2; delete from t where a = 30; release s2; rollback to s1; commit;`,
		`begin; savepoint s1; savepoint s2; insert into t values (40); release s2; release s1; commit;`,
		`begin; insert into t values (50); savepoint s1; insert into t values (51); savepoint s2; insert into t values (52); release s2; rollback to s1; insert into t values (52); commit;`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", "create table t (a int primary key)")
			var got []string
			for _, tx := range txns {
				n.SafePSQL("postgres", tx)
				got = append(got, n.SafePSQL("postgres", "select array_agg(a order by a) from t"))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, tx := range txns {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg: %s\nPG 18.3: %s", tx, g[i], pg[i])
		}
	}
}

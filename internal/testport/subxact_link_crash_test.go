package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SubxactLinksAfterCrash: pg_subtrans kept the parents of
// subtransactions whose WAL was lost in a crash. Their xids were given out
// again, and the new transaction was taken for a part of the old parent: its
// committed row was not visible while the transaction that now has the parent's
// xid ran, and its uncommitted row was visible after another crash if that one
// had committed.
func TestPort_SubxactLinksAfterCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, f := range []struct {
		name string
		new  func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
	}{{"goopg", tapnode.NewGoopg}, {"pg18", tapnode.NewPG}} {
		t.Run(f.name, func(t *testing.T) {
			n := f.new(t, repo, "main")
			n.AppendConf("wal_writer_delay = 10s") // nothing but a commit flushes
			n.AppendConf("autovacuum = off")
			n.Start()
			q := func(sql string) string { return n.SafePSQL("postgres", sql) }
			// open runs sql in a session, which end closes after the crash.
			open := func(sql string) (end func()) {
				s := n.BackgroundPSQL("postgres", true)
				s.QuerySafe(sql)
				return func() { _ = s.Quit() }
			}
			crash := func(end func()) {
				n.Crash()
				end()
				n.Start()
			}
			q("create table t (k int, v text); insert into t values (1, 'first')")
			const lost = "begin; insert into t values (0, 'lost'); savepoint s; insert into t values (0, 'lost')"

			crash(open(lost))
			end := open("begin; insert into t values (2, 'open')")
			q("insert into t values (3, 'committed')")
			if got := q("select k from t order by k"); got != "1\n3" {
				t.Errorf("beside an open transaction: rows %q, want 1 and 3", got)
			}

			crash(end)
			crash(open(lost))
			q("insert into t values (4, 'committed')")
			end = open("begin; insert into t values (5, 'not committed')")
			q("insert into t values (6, 'committed')") // flushes the row 5 too
			crash(end)
			if got := q("select k from t order by k"); got != "1\n3\n4\n6" {
				t.Errorf("after a crash: rows %q, want 1, 3, 4 and 6", got)
			}
		})
	}
}

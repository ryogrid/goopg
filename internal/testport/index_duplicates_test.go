package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IndexDuplicates: an equality finds, and DELETE removes, all rows of a
// value that fills many index pages, for the types whose index keys have no heap
// TID (enum, inet, interval) and for int.
func TestPort_IndexDuplicates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "n")
	n.Start()
	n.SafePSQL("postgres", "create type mood as enum ('sad', 'ok', 'happy')")
	for _, c := range []struct{ typ, a, b string }{
		{"mood", "sad", "ok"}, {"inet", "1.2.3.4", "1.2.3.5"}, {"interval", "1 day", "2 days"}, {"int", "1", "2"},
	} {
		n.SafePSQL("postgres", "create table d (v "+c.typ+", i int); create index on d (v); insert into d select case when i % 2 = 0 then '"+c.a+"' else '"+c.b+"' end::"+c.typ+", i from generate_series(1, 6000) i; analyze d")
		for _, set := range []string{"set enable_seqscan = off; set enable_bitmapscan = off", "set enable_seqscan = off; set enable_indexscan = off; set enable_indexonlyscan = off"} {
			got := n.SafePSQL("postgres", set+"; select count(i) from d where v = '"+c.a+"'; select count(i) from d where v = '"+c.b+"'; select count(v) from d where v = '"+c.b+"'; select count(i) from d where v >= '"+c.b+"'")
			if want := "3000\n3000\n3000\n3000"; got != want {
				t.Errorf("%s, %s:\n%s", c.typ, set, got)
			}
		}
		if got := n.SafePSQL("postgres", "set enable_seqscan = off; delete from d where v = '"+c.b+"'; set enable_seqscan = on; select count(*), count(*) filter (where v = '"+c.b+"') from d"); got != "3000|0" {
			t.Errorf("%s: %s rows are left by DELETE", c.typ, got)
		}
		n.SafePSQL("postgres", "drop table d")
	}
}

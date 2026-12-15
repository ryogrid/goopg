package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CtidAboveJoinsAndWindows: `ctid` keeps the row's TID through a
// join, a semi join, an aggregate over a join and a window, and only a
// relation has one. goopg read ctid from a side channel the heap scan stamps
// into its own slot, so every node that merges or buffers rows lost it and the
// reference read NULL; it also bound ctid to FROM subqueries (values instead
// of 42703) and counted a LATERAL subquery as a second candidate (a false
// "ambiguous"). The PG 18.3 arm is the oracle. M0146-0238.
func TestPort_CtidAboveJoinsAndWindows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select a.ctid, b.ctid, a.id from a join b using (id) order by id",
		"select ctid, l.c from a, lateral (select 1 as c) l order by 1",
		"select ctid, lag(ctid) over (order by id) from a order by id",
		"select ctid, row_number() over (partition by ctid) from a order by 1",
		"select * from (select ctid as c, lag(ctid) over (order by id) l from a) s where c > '(0,1)' order by 1",
		"select ctid from a where id in (select id from b) order by 1",
		"select ctid from a where exists (select 1 from b where b.id = a.id) order by 1",
		"select a.id from a join b on a.ctid = b.ctid order by 1",
		"select t.ctid from a t where t.id in (select b.id from b where b.ctid <> t.ctid) order by 1",
		"select min(a.ctid), max(b.ctid) from a join b on a.id = b.id",
		"select y.ctid from a x left join b y on x.id = y.id + 1 order by 1",
		"select a.ctid, count(*) from a join b using (id) group by a.ctid order by 1",
		"select * from a, b where a.ctid = b.ctid order by 1",
	}
	errQueries := []string{
		"select ctid from (select * from a limit 5) s",
		"select ctid from va",
		"select ctid from generate_series(1, 2) g",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table a (id int, x text); create table b (id int, y text);
insert into a values (1, 'a1'), (2, 'a2'), (3, 'a3'); insert into b values (2, 'b2'), (3, 'b3'), (1, 'b1');
create view va as select * from a;`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q))
			}
			for _, q := range errQueries {
				_, stderr, rc := n.PSQLExit("postgres", q)
				msg := ""
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.SplitN(stderr[i:], "\n", 2)[0]
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range append(append([]string{}, queries...), errQueries...) {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}

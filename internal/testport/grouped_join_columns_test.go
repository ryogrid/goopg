package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParenthesizedJoinColumns: a column of the second table inside a
// parenthesized join — t2.a in `(t1 LEFT JOIN t2 ON …) FULL JOIN t3 ON …` —
// reads t2, not t1. goopg plans the parenthesized join as a synthetic
// subquery whose output columns carry no source tags, so every inner table
// was mapped at offset 0 and t2.a read t1.a (rows with no t2 match printed
// t1's values in t2's columns). The tables share column names on purpose.
// The PG 18.3 arm is the oracle. P0-E29.
func TestPort_ParenthesizedJoinColumns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select t1.a, t1.c, t2.a, t2.c, t3.a, t3.c from (q1 t1 left join q2 t2 on (t1.c = t2.c)) full join q3 t3 on (t1.c = t3.c) where coalesce(t1.a, 0) % 5 != 3 and coalesce(t1.a, 0) % 5 != 4 order by t1.a, t2.a, t3.a",
		"select t1.a, t2.a, t3.a from (q1 t1 left join q2 t2 on t1.c = t2.c) full join q3 t3 on t1.c = t3.c order by 1, 2, 3",
		"select t1.a, t2.a, t3.a from (q1 t1 join q2 t2 on t1.c = t2.c) full join q3 t3 on t1.c = t3.c order by 1, 2, 3",
		"select t1.a, t2.a, t3.a from (q1 t1 left join q2 t2 on t1.c = t2.c) left join q3 t3 on t1.c = t3.c order by 1, 2, 3",
		"select t2.*, t3.a from (q1 t1 left join q2 t2 on t1.c = t2.c) join q3 t3 on t3.c = t1.c order by 1, 4",
		"select * from (q1 t1 left join q2 t2 on t1.c = t2.c) join q3 t3 on t3.c = t1.c order by 1",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table q1 (a int, b int, c text); create table q2 (a int, b int, c text); create table q3 (a int, b int, c text);
insert into q1 select i, i, to_char(i, 'FM0000') from generate_series(0, 9) i;
insert into q2 select i + 100, i, to_char(i, 'FM0000') from generate_series(3, 9) i;
insert into q3 select i + 200, i, to_char(i, 'FM0000') from generate_series(0, 6) i;`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}

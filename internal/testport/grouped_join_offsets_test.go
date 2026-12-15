package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParenthesizedJoinAfterOtherItems: a parenthesized join keeps its
// tables' columns when another FROM item precedes it, a later join follows it,
// or its table is referenced as a whole row; and EXPLAIN names the later
// join's columns after their own table. goopg numbered the group's tables 1..n,
// so the next item shared t2's index (EXPLAIN printed t3's columns as t2's), and
// it placed the group's columns at their position inside the group, ignoring
// the group's own offset — with `r3 x, (t1 JOIN t2) …` every t2 column read
// the wrong cell. The PG 18.3 arm is the oracle. P0-E30.
func TestPort_ParenthesizedJoinAfterOtherItems(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select t1.a, t1.c, t2.b, t2.c from (r1 t1 join r2 t2 on t1.a = t2.b) left join r3 t3 on (t1.a = (t3.a + t3.b)/2) where t1.b = 0 order by 1",
		"select t2.a, t2.b, t3.a, t3.b from (r1 t1 join r2 t2 on t1.a = t2.b) left join r3 t3 on (t1.a = (t3.a + t3.b)/2) where t1.b = 0 order by 1, 2, 3",
		"select count(*), sum(t2.a), sum(t3.a), sum(t3.c) from (r1 t1 join r2 t2 on t1.a = t2.b) full join r3 t3 on t3.b = t2.b",
		"select x.a, t2.b, t3.a from r3 x, (r1 t1 join r2 t2 on t1.a = t2.b) left join r3 t3 on t3.a = t1.a where x.a = t2.b and t1.b = 0 order by 1, 2, 3",
		"select x.a, t2 from r3 x, (r1 t1 join r2 t2 on t1.a = t2.b) where x.a = t2.b and t1.b = 0 order by 1",
	}
	results := map[string][]string{}
	var plan string
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table r1 (a int, b int, c varchar); create table r2 (like r1); create table r3 (a int, b int, c int);
insert into r1 select i, i % 25, to_char(i, 'FM0000') from generate_series(0, 599) i where i % 2 = 0;
insert into r2 select i % 25, i, to_char(i, 'FM0000') from generate_series(0, 599) i where i % 3 = 0;
insert into r3 select i, i, i % 25 from generate_series(0, 599, 2) i;
analyze r1; analyze r2; analyze r3;`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q))
			}
			results[kind.name] = got
			if kind.name == "goopg" {
				plan = n.SafePSQL("postgres", "explain (costs off) "+queries[0])
			}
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
	if !strings.Contains(plan, "(t3.a + t3.b)") {
		t.Errorf("EXPLAIN names t3's columns after another table:\n%s", plan)
	}
}

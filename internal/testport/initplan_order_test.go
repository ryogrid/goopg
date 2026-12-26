package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_InitPlanConditionOrder: `column = (subquery)` is a member of an
// equivalence class like a constant, so it keeps its place among the equalities.
// It was evaluated before them, which shows when the subquery fails.
func TestPort_InitPlanConditionOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table ia(a int, b int, c int); insert into ia values (1, 1, 1), (2, 2, 2); create table ib(a int); insert into ib values (1), (2);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`select * from ia where a = 99 and b = (select a from ib);`,
		`select * from ia where b = (select a from ib) and a = 99;`,
		`select * from ia where b = (select a from ib) and a = 99 and c > 99;`,
		`select * from ia where a = 1 and b = (select a from ib);`,
		`explain (costs off) select * from ia where a = 99 and b = (select a from ib) and c > 3;`,
		`explain (costs off) select * from ia where b = (select a from ib) and c > 3 and a = 99;`,
		`explain (costs off) select * from ia where a = 99 and (select a from ib limit 1) = b;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}

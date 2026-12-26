package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_InsertAliasColumns: the list after the alias of an INSERT's target
// names the columns that get the values; it was read as a list of aliases, and
// the values went into the first columns.
func TestPort_InsertAliasColumns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table t(a int, b int, c int default 7, g int generated always as (b * 2) stored); create unique index on t(b);
create view v as select c, g, b, a from t; create table s(x int, y int); insert into s values (1, 10), (2, 20);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`insert into t as r (b, a) values (1, 2) returning *;`,
		`insert into t as r (b) values (3) returning r.*;`,
		`insert into t as r (c, b) select x, y from s returning *;`,
		`insert into t as r (b, a) values (1, 5) on conflict (b) do update set a = excluded.a + r.a returning *;`,
		`insert into t as r (nosuch) values (1);`,
		`insert into t as r (b, b) values (1, 2);`,
		`insert into t as r (g) values (1);`,
		`insert into v as r (b, a) values (4, 5) returning *;`,
		`insert into v as r (a, b) select x, y + 1 from s returning *;`,
		`with n as (insert into t as r (b, a) values (6, 7) returning a, b) select * from n;`,
		`select * from t order by b;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}

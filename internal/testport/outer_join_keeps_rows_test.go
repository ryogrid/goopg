package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OuterJoinKeepsRows: outer joins that lost rows. The relation of a
// `rel.*` in ON did not count for the order of the joins, and a RIGHT JOIN whose
// right side read the enclosing query ran once for each left row.
func TestPort_OuterJoinKeepsRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table wa(a int, b int); insert into wa values (1,1),(2,2),(null,2);
create table wb(a int, b int); insert into wb values (1,1),(2,2),(3,3);
create table wc(a int); create table wd(a int); insert into wd values (1);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`select x.a, y.a, z.a from wa x cross join wa y left join wb z on z.b = x.b and z.* = y.*;`,
		`select x.a, y.a, z.a from wa x cross join wa y left join wb z on z.b = x.b and z = y;`,
		`select x.a, y.a, wb.a from wa x cross join wa y left join wb on wb.b = x.b and public.wb.* = y.*;`,
		`select x.a, y.a, z.a from wa x cross join wa y left join wb z on z.b = x.b and y.* is not null;`,
		`select x.a, y.p, z.a from wa x cross join (select a as p, b as q from wa) y left join wb z on z.b = x.b and z.* = y.*;`,
		`select x.a, y.a, z.a from wa x cross join wa y full join wb z on z.b = x.b and z.a = y.a;`,
		`select x.a, y.a from wa x cross join wa y where not exists (select 1 from wb z where z.b = x.b and z.* = y.*);`,
		`select b, (select count(*) from wc right join (generate_series(1, 2) g join wb z on z.a = o.a) on true) from wa o;`,
		`select b, (select count(*) from wc right join (generate_series(1, o.b) g join wb z on true) on true) from wa o;`,
		`select b, (select count(*) from wd right join (generate_series(1, 2) g join wb z on z.a = o.a) on wd.a = g) from wa o;`,
		`select b, (select count(*) from wd full join (generate_series(1, 2) g join wb z on z.a = o.a) on wd.a = g) from wa o;`,
		`select b, (select count(*) from wd full join generate_series(1, o.b) g on wd.a = g) from wa o;`,
		`select b, (select count(*) from wc right join (select o.a offset 0) g on true) from wa o;`,
		`select a from wa o where exists (select 1 from wc right join (generate_series(1, 2) g join wb z on z.a = o.a) on true);`,
		`select x.a, r.a, k from wa x, (wd r full join generate_series(1, x.b) g(k) on r.a = k);`,
		`select x.a, (select count(*) from wb y, (wd r full join generate_series(y.a, x.b) g(k) on r.a = k)) from wa x;`,
		`select x.a, r.a, k from wa x left join (wd r right join lateral (select x.b + g as k from generate_series(1, x.b) g) s on r.a = k) on true;`,
		`select x.a, k from wa x right join generate_series(1, x.b) g(k) on true;`,
		`select x.a, k from wa x full join lateral (select x.b) g(k) on true;`,
		`select x.a, k from wb y, wa x right join generate_series(1, y.b) g(k) on true;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}

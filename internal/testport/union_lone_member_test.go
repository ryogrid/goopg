package testport

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestPort_UnionLoneMember: a UNION ALL of which one member is left (the others are
// WHERE false) gives the rows of PostgreSQL below joins, groupings and orders, over local
// and foreign tables and with the columns under other names. The names were of two kinds
// there: columns of a join that the foreign server does came back NULL, and joins of local
// tables did not plan.
func TestPort_UnionLoneMember(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")
	start := func(port string) *fdwPsql {
		p := openFdwPsql(t, bin, port)
		db := strings.TrimSpace(p.run("\\pset format unaligned\n\\pset tuples_only on\nselect current_database();"))
		if out := p.run(fmt.Sprintf(`create table l1 (a int, b int, c text);
			insert into l1 select i %% 23, nullif(i %% 7, 3), 'x' || i %% 5 from generate_series(1, 40) i;
			create table l2 (a int, b int, c text);
			insert into l2 select nullif(i, 9), i %% 11, nullif('x' || i %% 4, 'x1') from generate_series(1, 30) i;
			analyze l1, l2;
			create extension postgres_fdw;
			create server s foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%s', dbname '%s');
			create user mapping for postgres server s options (user 'postgres');
			create foreign table f1 (a int, b int, c text) server s options (table_name 'l1');
			create foreign table f2 (a int, b int, c text) server s options (table_name 'l2');
			create view vl (x, y) as select a, b from l1 union all select b, a from l2 where false;
			create view vf (x, y) as select a, b from f1 union all select b, a from f2 where false;`, port, db)); strings.Contains(out, "ERROR") {
			t.Fatal(out)
		}
		return p
	}
	pg, goopg := start(startUpstreamPG(t, bin, "pg")), start(startUpstreamGoopg(t, repo))

	queries := []string{
		"select y from vl join l2 on x = l2.a order by y limit 5",
		"select v.x, w.x from vf v join vf w using (x) order by 1, 2",
		"select count(x), max(y) from vf join f2 on x = f2.a",
		"select x, f2.a from vf left join f2 on x = f2.a order by 1, 2",
		"select x from vf where exists (select from f2 where f2.a = x) order by 1",
		"select f2.a, o.x from f2, lateral (select * from vf where x = f2.a) o order by o.x, f2.b limit 5",
		"select f2.a, o.x from f2, lateral (select * from vf where x = f2.a offset 0) o order by o.x, f2.b limit 5",
		"select f2.a, o.a from f2, lateral (select a, f2.b from f1 union all select a, 1 from l1 where false) o where o.a = f2.a order by o.a, f2.b limit 5",
	}
	r := rand.New(rand.NewSource(1))
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	union := func(alias string) string {
		kind, live, members := pick("l", "f", "f"), r.Intn(3), []string(nil)
		for i := range 3 {
			m := fmt.Sprintf("select %s, %s, %s from %s%d", pick("a", "b"), pick("a", "b", "a + 1"), pick("c", "c", "c || 'y'"), kind, 1+r.Intn(2))
			if i != live {
				m += " where false"
			} else {
				m += pick("", "", " where a > 3", " where c is not null")
			}
			members = append(members, m)
		}
		return fmt.Sprintf("(%s) %s(%[2]s0, %[2]s1, %[2]s2)", strings.Join(members, " union all "), alias)
	}
	for range 150 {
		from, cols := union("p"), []string{"p0", "p1", "p2"}
		if r.Intn(4) > 0 {
			other, key := union("q"), "q0"
			if r.Intn(2) == 0 {
				other, key = pick("l1 q", "l2 q", "f1 q", "f2 q"), "q.a"
				cols = append(cols, "q.a", "q.c")
			} else {
				cols = append(cols, "q0", "q1", "q2")
			}
			from += fmt.Sprintf(" %s join %s on %s = %s", pick("", "left", "right", "full"), other, pick("p0", "p1"), key)
		}
		if r.Intn(3) == 0 {
			from += pick(" where p0 > 5", " where p1 is null or p1 < 9", " where exists (select from f2 i where i.a = p0)")
		}
		c, d := cols[r.Intn(len(cols))], cols[r.Intn(len(cols))]
		switch r.Intn(3) {
		case 0:
			queries = append(queries, fmt.Sprintf("select %s, count(*), max(%s) from %s group by 1 order by 1", c, d, from))
		case 1:
			queries = append(queries, fmt.Sprintf("select distinct %s, %s from %s order by 1, 2", c, d, from))
		default:
			queries = append(queries, fmt.Sprintf("select %s, %s from %s order by 1%s, 2 limit %d", c, d, from, pick("", " desc", " nulls first"), 1+r.Intn(30)))
		}
	}
	for _, off := range []string{"", "hashjoin", "nestloop", "mergejoin"} {
		for _, p := range []*fdwPsql{pg, goopg} {
			p.run("reset all;")
			if off != "" {
				p.run("set enable_" + off + " = off; set enable_hashagg = off;")
			}
		}
		for _, q := range queries {
			want, got := pg.run(q+";"), goopg.run(q+";")
			if strings.Contains(want, "ERROR") {
				t.Fatalf("%s: %s", q, want)
			}
			if got != want {
				t.Errorf("%s off: %s\ngoopg\n%s\nPG 18.3\n%s", off, q, got, want)
			}
		}
	}
}

package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

var innerUniqueLine = regexp.MustCompile(`(?m)^ *(?:-> +)?((?:Hash|Merge|Nested Loop)[a-zA-Z ]*|Inner Unique: true|Rows Removed by Join Filter: \d+)$`)

// TestPort_InnerUnique: a join whose inner side has at most one row for an outer
// one says so, and reads no further after the match. Each query runs with every
// join method. The answers must be those of PostgreSQL, whichever side the join
// starts from, and so must the joins of the plans marked with same.
func TestPort_InnerUnique(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table u1(a int primary key, b int, c int);
create table u2(a int, b int, v int, primary key (a, b));
create table u3(k int, v int);
create table un(k int unique, v int);
create table ud(k int unique deferrable initially deferred, v int);
create table up(k int primary key, v int); create table uc() inherits (up);
create table upart(k int primary key, v int) partition by range (k);
create table upart1 partition of upart for values from (0) to (30); create table upart2 partition of upart for values from (30) to (100);
insert into u1 select g, g % 7, g % 3 from generate_series(1, 200) g;
insert into u2 select g / 5, g % 5, g from generate_series(0, 499) g;
insert into u3 select g % 60, g from generate_series(1, 300) g; insert into u3 values (null, 1000), (null, 1001);
insert into un select g, g from generate_series(1, 50) g; insert into un values (null, 1), (null, 2);
insert into ud select g, g from generate_series(1, 50) g;
insert into up select g, g from generate_series(1, 50) g; insert into uc select g, -g from generate_series(1, 50) g;
insert into upart select g, g from generate_series(1, 50) g;
analyze u1, u2, u3, un, ud, up, uc, upart;`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	const single = "set max_parallel_workers_per_gather = 0; "
	methods := []string{"",
		"set enable_mergejoin = off; set enable_nestloop = off; ",
		"set enable_hashjoin = off; set enable_nestloop = off; ",
		"set enable_hashjoin = off; set enable_mergejoin = off; ",
		"set enable_hashjoin = off; set enable_mergejoin = off; set enable_indexscan = off; set enable_bitmapscan = off; set enable_indexonlyscan = off; ",
		"set enable_hashjoin = off; set enable_mergejoin = off; set enable_memoize = off; "}
	for _, q := range []string{
		`select u3.v, u1.b from u3 join u1 on u3.k = u1.a`,
		`select u3.v, u1.b from u3 left join u1 on u3.k = u1.a and u1.b < u3.v % 5`,
		`select u3.v, u1.b from u1 left join u3 on u3.k = u1.a and u1.b < u3.v % 5`,
		`select u3.v, u1.b from u3 full join u1 on u3.k = u1.a`,
		`select u3.v, u1.b from u3 left join u1 on u3.k = u1.a where u1.b is distinct from 3 or u3.v < 100`,
		`select u3.v, u2.v from u3 join u2 on u3.k = u2.a and u2.b = 3`,
		`select u3.v, u2.v from u3 join u2 on u3.k = u2.a`,
		`select u3.v, u1.b from u3, u1 where u1.a = 5 and u3.v < u1.c + 9`,
		`select u3.v, s.a, s.n from u3 join (select a, count(*) as n from u2 group by a) s on u3.k = s.a`,
		`select u3.v, s.a from u3 join (select distinct a from u2) s on u3.k = s.a`,
		`select u3.v, s.a, s.b from u3 join (select distinct a, b from u2) s on u3.k = s.a`,
		`select u3.v, s.m from u3 join (select max(a) as m from u2) s on u3.k < s.m`,
		`select u3.v, un.v from u3 join un on u3.k = un.k`,
		`select u3.v, un.v from u3 join un on u3.k is not distinct from un.k`,
		`select u3.v, up.v from u3 join up on u3.k = up.k`,
		`select u3.v, up.v from u3 left join only up on u3.k = up.k`,
		`select u3.v, upart.v from u3 join upart on u3.k = upart.k`,
		`select u3.v, un.v from u3 join un on u3.k::bigint = un.k`,
		`select u1.b from u1 where a in (select k from u3)`,
		`select u3.v from u3 where k in (select a from u2)`,
		`select u1.b from u1 where not exists (select 1 from u3 where k = u1.a)`,
		`select u1.b, l.v from u1 left join lateral (select un.v from un where un.k = u1.a and un.v > u1.c) l on true`,
	} {
		for _, m := range methods {
			sql := single + m + "select * from (" + q + ") t order by t;"
			if got, want := joinSemanticsAnswer(g, sql), joinSemanticsAnswer(pg, sql); got != want {
				t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", sql, got, want)
			}
		}
	}
	// A constraint that is checked at the end proves nothing before.
	const deferred = `begin; insert into ud values (3, 33); select count(*) from u3 join ud on u3.k = ud.k; rollback;`
	for _, m := range methods {
		if got, want := joinSemanticsAnswer(g, single+m+deferred), joinSemanticsAnswer(pg, single+m+deferred); got != want {
			t.Errorf("%s%s\ngoopg: %s\nPG 18.3: %s", m, deferred, got, want)
		}
	}
	// The same joins, and the same number of rows that they looked at.
	const loop = `set enable_hashjoin = off; set enable_mergejoin = off; set enable_indexscan = off; set enable_bitmapscan = off; set enable_indexonlyscan = off; `
	for _, q := range []string{
		loop + `explain (analyze, verbose, costs off, timing off, summary off, buffers off) select u3.v, un.v from u3 join un on u3.k = un.k`,
		loop + `explain (analyze, verbose, costs off, timing off, summary off, buffers off) select u3.v, un.v from u3 left join un on u3.k = un.k`,
		loop + `explain (analyze, verbose, costs off, timing off, summary off, buffers off) select u3.v, ud.v from u3 join ud on u3.k = ud.k`,
		`explain (verbose, costs off) select u3.v, u1.b from u3 join u1 on u3.k = u1.a`,
		`explain (verbose, costs off) select u3.v, u2.v from u3 join u2 on u3.k = u2.a and u2.b = 3`,
		`explain (verbose, costs off) select u3.v, u2.v from u3 join u2 on u3.k = u2.a`,
		`explain (verbose, costs off) select u3.v, up.v from u3 join up on u3.k = up.k`,
		`explain (verbose, costs off) select u3.v, upart.v from u3 join upart on u3.k = upart.k`,
		`explain (verbose, costs off) select u3.v, s.m from u3 join (select max(a) as m from u2) s on u3.k < s.m`,
		`explain (costs off) select u3.v, u1.b from u3 join u1 on u3.k = u1.a`,
	} {
		joins := func(n interface{ SafePSQL(db, sql string) string }) string {
			var out []string
			for _, l := range innerUniqueLine.FindAllStringSubmatch(regexp.MustCompile(` \(actual[^)]*\)`).ReplaceAllString(n.SafePSQL("postgres", single+q), ""), -1) {
				if l[1] != "Hash" {
					out = append(out, l[1])
				}
			}
			return strings.Join(out, "\n")
		}
		if got, want := joins(g), joins(pg); got != want || want == "" {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}

package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MemoizeInnerSides: Memoize over a bitmap scan, an Append and a LATERAL
// subquery or function, against PostgreSQL. A cache that keeps too much returns the
// rows of another key, of an equal key that prints differently, or of a row further
// out.
func TestPort_MemoizeInnerSides(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table la(id int, k int);
insert into la select g, g % 10 from generate_series(1, 1000) g;
create table lb(id int primary key, k int, v int);
insert into lb select g, g % 500, 0 from generate_series(1, 20000) g;
create index lb_k on lb(k);
create table ln(id int, k int);
insert into ln select g, nullif(g % 4, 3) from generate_series(1, 200) g;
create table bk(a bytea, b bytea, v int);
insert into bk select decode('61', 'hex'), decode('00783a62', 'hex'), 1 from generate_series(1, 200);
insert into bk select decode('6100783a', 'hex'), decode('62', 'hex'), 2 from generate_series(1, 200);
create table bi(a bytea, b bytea, w int);
insert into bi select sha256(g::text::bytea), sha256(g::text::bytea), g from generate_series(1, 20000) g;
insert into bi values (decode('61', 'hex'), decode('00783a62', 'hex'), 1), (decode('6100783a', 'hex'), decode('62', 'hex'), 2);
create index bi_ab on bi(a, b);
create sequence sq;
create function vf(int) returns setof int language plpgsql as 'begin perform nextval(''sq''); return next $1; end';
create function sf(int) returns setof int language plpgsql stable as 'begin return next $1; return next $1 + 1; end';
create table ls(k int, s text);
insert into ls select g % 1000, repeat('y', 20) || lpad(g::text, 6, '0') || repeat('z', 60) from generate_series(1, 20000) g;
create index ls_k on ls(k);
analyze ls; analyze la; analyze lb; analyze ln; analyze bk; analyze bi;`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	const nl = `set enable_hashjoin = off; set enable_mergejoin = off; set max_parallel_workers_per_gather = 0; `
	for _, q := range []string{
		`explain (costs off) select count(*) from la a join lb b on b.k = a.k;`,
		`select count(*), sum(b.id) from la a join lb b on b.k = a.k;`,
		`explain (costs off) select count(*) from la a left join lb b on b.k = a.k and b.id > 15000;`,
		`select count(*), sum(b.id), count(b.id) from la a left join lb b on b.k = a.k and b.id > 15000;`,
		`select count(*), sum(u.id) from la a join (select id, k from lb union all select id, k from lb) u on u.id = a.k;`,
		`select count(*), sum(bid) from (select a.id, b.id as bid from la a join lb b on b.k = a.k where a.id < 400 for update of b) s;`,
		`begin; update lb set v = v + 1 from la a where lb.k = a.k and a.id < 400; select count(*), sum(v) from lb where v > 0; rollback;`,
		`select x.v, y.w, count(*) from bk x join bi y on x.a = y.a and x.b = y.b group by 1, 2 order by 1;`,
		`explain (costs off) select count(*) from la a, lateral (select b.id from lb b where b.id = a.k offset 0) l;`,
		`select count(*), sum(l.id) from la a, lateral (select b.id from lb b where b.id = a.k offset 0) l;`,
		`explain (costs off) select sum(l.c) from la a, lateral (select count(*) c from lb b where b.k = a.k) l;`,
		`select count(*), sum(l.c) from la a, lateral (select count(*) c from lb b where b.k = a.k) l;`,
		`select count(*), sum(l.id) from la a left join lateral (select b.id, a.k + 1 kk from lb b where b.k = a.k offset 0) l on l.kk = a.k + 1 and l.id > 9000;`,
		`select count(*), count(l.c), sum(l.c) from ln a left join lateral (select count(*) c from lb b where b.k = a.k or a.k is null) l on true;`,
		`select sum(length(l.ctid::text)), count(distinct l.ctid) from la a, lateral (select b.ctid, b.id from lb b where b.k = a.k offset 0) l;`,
		`set work_mem = '64kB'; select count(*), sum(l.id) from la a, ln c, lateral (select b.id, repeat('x', 300) from lb b where b.id = a.k * c.k offset 0) l;`,
		// What it keeps is computed from the page of a scan.
		`select count(*), count(distinct l.t), min(l.t), max(l.t) from la a, lateral (select substr(b.s, 15, 12) t from ls b where b.k = a.id offset 0) l;`,
		`select count(*), count(distinct l.t), min(l.t), max(l.t) from ls a, lateral (select substr(a.s, 15, 12) t from la b where b.id < 3 offset 0) l;`,
		// No scan stands on a cached row, which the join above asks for.
		`select count(*) from (select a.id from la a join lb p on p.id = a.k left join ln c on c.id < p.id for update of a) s;`,
		// The cache belongs to one value of what comes from further out.
		`select o.id, (select sum(l.x) from la a, lateral (select b.id + o.id x from lb b where b.id = a.k and b.id <> o.id offset 0) l where a.id < 200) from la o where o.id < 8 order by 1;`,
		`select o.id, m.s from la o, lateral (select sum(l.x) s from la a, lateral (select b.id * o.id x from lb b where b.id = a.k offset 0) l where a.id < 200) m where o.id < 8 order by 1;`,
		// Equal, but not the same.
		`select l.t, count(*) from (select 1.0::numeric n from la union all select 1.00 from la) a, lateral (select a.n::text t offset 0) l group by 1 order by 1;`,
		`select l.t, count(*) from (select array[1.0]::numeric[] r from la union all select array[1.00] from la) a, lateral (select a.r::text t offset 0) l group by 1 order by 1;`,
		`select l.t, count(*) from (values ('0'::float8), ('-0'), ('0'), ('-0'), ('nan'), ('nan')) a(f), lateral (select a.f::text t offset 0) l group by 1 order by 1;`,
		`select l.t, count(*) from (values ('1 mon'::interval), ('30 days'), ('1 mon'), ('30 days')) a(f), lateral (select a.f::text t offset 0) l group by 1 order by 1;`,
		// Functions: a volatile one runs for each row.
		`select count(*) from la a, vf(a.k) f; select last_value from sq;`,
		`select count(*), sum(f) from la a, sf(a.k) f;`,
		`explain (costs off) select count(*), sum(f) from la a, generate_series(1, a.k) f;`,
		`select count(*), sum(f), sum(o) from la a, generate_series(1, a.k) with ordinality f(f, o);`,
	} {
		if got, want := joinSemanticsAnswer(g, nl+q), joinSemanticsAnswer(pg, nl+q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}

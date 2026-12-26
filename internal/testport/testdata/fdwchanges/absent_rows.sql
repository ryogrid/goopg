-- Rows of a joined table that are absent or have only NULLs, one after the other.
-- shard 1
create table w.a (i int, t text);
create table w.b (i int, u text, v int);
insert into w.a select g, 'a' || g from generate_series(1, 6) g;
insert into w.b values (2, null, null), (4, 'x', 1), (6, null, null);
-- coordinator
set search_path = w;
set enable_mergejoin = off; set enable_hashjoin = off; set enable_nestloop = off;
create foreign table a (i int, t text) server s1;
create foreign table b (i int, u text, v int) server s1;
select a.i, b is null, b, b is distinct from null, row(b.*) is null from a left join b on a.i = b.i order by a.i;
select a.i, b from a left join b on a.i = b.i order by a.i;
select a.i, count(b), max(b.u) from a left join b on a.i = b.i group by a.i order by a.i;
select a.i, b.v, b is not distinct from null from a left join b on a.i = b.i order by a.i;
select count(b), count(*) from a left join b on a.i = b.i;
select a.i, coalesce(b.u, 'none'), b::text from a left join b on a.i = b.i order by a.i;
select a, b from a full join b on a.i = b.i + 1 order by a.i, b.i;
select a, b, a is null, b is null, a is not distinct from null from a full join b on a.i = b.i + 1 order by a.i, b.i;
explain (verbose, costs off) select a.i, b is null, b from a left join b on a.i = b.i order by a.i;

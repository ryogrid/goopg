-- A disabled join does not win because it has the order of a LIMIT query.
create table a(k int, v int); create table b(k int, w int); insert into a select i, 2000 - i from generate_series(1, 2000) i; insert into b select i, i from generate_series(1, 2000) i;
create index on a(v); create index on b(k); create index on a(k); analyze a; analyze b;
explain (costs off) select * from a left join b on a.k = b.k order by a.v limit 5;
set enable_nestloop = off;
explain (costs off) select * from a left join b on a.k = b.k order by a.v limit 5;
set enable_hashjoin = off;
explain (costs off) select * from a left join b on a.k = b.k order by a.v limit 5;
select * from a left join b on a.k = b.k order by a.v limit 5;
set enable_mergejoin = off;
explain (costs off) select * from a left join b on a.k = b.k order by a.v limit 5;

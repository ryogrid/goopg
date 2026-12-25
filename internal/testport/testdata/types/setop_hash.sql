-- INTERSECT and EXCEPT, hashed and sorted.
create table l as select (g * 7) % 50 as a, case when g % 9 > 0 then 'v' || g % 5 end as s from generate_series(1, 400) g;
create table r as select g % 60 as a, case when g % 4 > 0 then 'v' || g % 6 end as s from generate_series(1, 300) g;
create table e (a int, s text);
analyze l;
analyze r;
create function side(i int) returns int volatile language plpgsql as $$ begin raise notice 'side %', i; return i; end $$;
set max_parallel_workers_per_gather = 0;
create view hashes(op, n, sum, s, min) as
  select 'intersect' as op, count(*), sum(a), count(s), min(s) from (select * from l intersect select * from r) x union all
  select 'intersect all', count(*), sum(a), count(s), min(s) from (select * from l intersect all select * from r) x union all
  select 'except', count(*), sum(a), count(s), min(s) from (select * from l except select * from r) x union all
  select 'except all', count(*), sum(a), count(s), min(s) from (select * from l except all select * from r) x union all
  select 'except empty', count(*), sum(a), count(s), min(s) from (select * from l except all select * from e) x;
explain (costs off) select * from l intersect all select * from r;
select * from hashes;
set enable_hashagg = off;
explain (costs off) select * from l intersect all select * from r;
select * from hashes;
reset enable_hashagg;
-- the right input is not needed for an empty left one
select a from e except select side(1);
select a from e except all select side(1);
set enable_hashagg = off;
select a from e except select side(1);
reset enable_hashagg;
explain (analyze, costs off, timing off, summary off, buffers off) select a from e except select a from r where a > 5;
select a from l where a < 3 except all select a from r where a = 1 order by a;
select x.a, (select count(*) from (select a from l where l.a = x.a except all select a from r where r.a = x.a) y) from generate_series(45, 52) x(a);
select 'a '::char(5) intersect select 'a'::text;
select 'a '::char(5) as c intersect select 'a'::char(9);
select 1.0 as n intersect select 1.00;
select null::int intersect select null;
select count(*) from (select from l intersect select from r) x;
-- an estimate that does not fit in work_mem makes it sort
create table w as select g as a, repeat('x', g % 50) as s from generate_series(1, 20000) g;
analyze w;
set work_mem = '64kB';
explain (costs off) select * from w except select * from w where a > 100;
select count(*) from (select * from w except select * from w where a > 100) x;
select count(*), sum(a) from (select * from w intersect all select * from w where a % 7 = 0) x;
select sum(1 / (a - 700)) from (select * from w intersect all select * from w where a % 7 = 0) x;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);

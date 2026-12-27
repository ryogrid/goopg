-- Partitions are scanned by the workers of a Gather, and joined and aggregated there.
create table pap (id int, a int, pad text) partition by list (a);
create table pap0 partition of pap for values in (0, 1);
create table pap1 partition of pap for values in (2);
create table pap2 partition of pap default;
insert into pap select i, i % 5, repeat('x', 200) from generate_series(1, 20000) i;
create index on pap (id);
create table pas (id int, b int);
insert into pas select i, i % 7 from generate_series(1, 500) i;
vacuum analyze pap;
vacuum analyze pas;
set max_parallel_workers_per_gather = 2;
set parallel_setup_cost = 0;
set parallel_tuple_cost = 0;
set min_parallel_table_scan_size = 0;
set min_parallel_index_scan_size = 0;
set work_mem = '64MB';
explain (costs off) select count(*), sum(id) from pap where pad > 'a';
select count(*), sum(id) from pap where pad > 'a';
select a, count(*), sum(id) from pap group by a order by a;
select count(*), sum(p.id), sum(s.b) from pap p join pas s on p.id = s.id;
select count(*), sum(s.b) from pap p left join pas s on p.id = s.id;
select count(*) from pap p join pap q on p.id = q.id where q.a > 2;
select count(*) from pap p where exists (select from pas s where s.id = p.id and s.b = 3);
select count(*) from pap p where not exists (select from pas s where s.id = p.id);
select count(*), sum(id) from pap where id < 3000;
select id, a from pap where id between 10 and 15 order by id;
set enable_parallel_append = off;
explain (costs off) select count(*), sum(id) from pap where pad > 'a';
select count(*), sum(id) from pap where pad > 'a';
reset enable_parallel_append;
set parallel_leader_participation = off;
select count(*), sum(p.id), sum(s.b) from pap p join pas s on p.id = s.id;
drop table pap, pas;
-- The key of an inner index scan is an outer reference, but the branch still runs in workers.
create table paf1 (k int, d int, v int);
create table paf2 (k int, d int, v int);
create table pad (d int primary key, y int);
insert into paf1 select nullif(i % 7, 0), i % 5000, i from generate_series(1, 20000) i;
insert into paf2 select nullif(i % 7, 0), i % 5000, i from generate_series(1, 20000) i;
insert into pad select i, i % 5 from generate_series(0, 4999) i;
create function par(int) returns int language plpgsql parallel restricted as 'begin return $1; end';
vacuum analyze paf1;
vacuum analyze paf2;
vacuum analyze pad;
set parallel_leader_participation = on;
set parallel_setup_cost = 1;
set parallel_tuple_cost = 0.001;
set enable_hashjoin = off;
set enable_mergejoin = off;
set enable_memoize = off;
explain (costs off) select c, y, count(*), sum(v) from (
  select 'one' as c, y, v from paf1, pad where k is null and paf1.d = pad.d
  union all select 'two', y, v from paf2, pad where k is null and paf2.d = pad.d) x group by c, y;
select c, y, count(*), sum(v) from (
  select 'one' as c, y, v from paf1, pad where k is null and paf1.d = pad.d
  union all select 'two', y, v from paf2, pad where k is null and paf2.d = pad.d) x group by c, y order by c, y;
explain (costs off) select c, y, count(*) from (
  select 'one' as c, par(y) as y from paf1, pad where k is null and paf1.d = pad.d
  union all select 'two', y from paf2, pad where k is null and paf2.d = pad.d) x group by c, y;
drop table paf1, paf2, pad;
drop function par(int);

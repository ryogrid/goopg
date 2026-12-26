-- Paths of the input that are sorted already feed window functions and
-- aggregates with DISTINCT or ORDER BY, also when an unsorted path is cheaper.
create table oi (id int, grp int, val int, note text) partition by range (id);
create table oi_1 partition of oi for values from (0) to (10000);
create table oi_2 partition of oi for values from (10000) to (20000);
create table oi_3 partition of oi for values from (20000) to (30000);
insert into oi select i, i / 1000, i * 2, repeat('x', 200) || i from generate_series(0, 29999) i;
create index on oi (val);
create index on oi (grp, val);
vacuum analyze oi;
set max_parallel_workers_per_gather = 0;
set work_mem = '4MB';
explain (costs off) select count(distinct val), max(note) from oi;
select count(distinct val), max(note) from oi;
explain (costs off) select count(distinct val), max(note) from oi_1;
select count(distinct val), max(note) from oi_1;
explain (costs off) select sum(id order by val desc), max(note) from oi;
select sum(id order by val desc), max(note) from oi;
explain (costs off) select string_agg(id::text, ',' order by val, id), max(note) from oi_1;
select md5(string_agg(id::text, ',' order by val, id)), max(note) from oi_1;
explain (costs off) select note, row_number() over (order by val) from oi;
select max(n), count(*) from (select note, row_number() over (order by val) n from oi) s where n <= 5;
explain (costs off) select note, row_number() over (order by val desc) from oi_1;
explain (costs off) select note, rank() over (partition by grp order by val) from oi;
explain (costs off) select note, rank() over (partition by grp order by id) from oi_1;
select sum(r), count(note) from (select note, rank() over (partition by grp order by id) r from oi_1) s;
-- A disabled path is taken only when nothing else is left.
set enable_indexscan = off;
explain (costs off) select count(distinct val), max(note) from oi;
explain (costs off) select note, row_number() over (order by val) from oi_1;
reset enable_indexscan;
set enable_incremental_sort = off;
explain (costs off) select note, rank() over (partition by grp order by id) from oi_1;
drop table oi;

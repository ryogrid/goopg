-- The Materialize that a merge join adds takes the row of its scan as it is,
-- one of a nested loop takes the columns it needs.
create table emg_a (id int, v int, w text);
create table emg_b (id int, v int, w text);
insert into emg_a select i % 100, i % 7, 'a' || i from generate_series(1, 3000) i;
insert into emg_b select i % 50, i % 5, 'b' || i from generate_series(1, 3000) i;
create index on emg_a (id);
create index on emg_b (id);
analyze emg_a;
analyze emg_b;
set enable_hashjoin = off;
set enable_nestloop = off;
set enable_sort = off;
set enable_seqscan = off;
set enable_bitmapscan = off;
explain (verbose, costs off) select a.v, b.id from emg_a a join emg_b b on a.id = b.id;
explain (verbose, costs off) select a.v, b.id from emg_a a join emg_b b on a.id = b.id order by a.id;
explain (verbose, costs off) select a.v from emg_a a left join emg_b b on a.id = b.id and b.v = 2;
set enable_nestloop = on;
set enable_mergejoin = off;
set enable_seqscan = on;
set enable_indexscan = off;
set enable_indexonlyscan = off;
explain (verbose, costs off) select a.v, b.id from emg_a a join emg_b b on a.id < b.id;

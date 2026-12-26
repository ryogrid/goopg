-- EXPLAIN with costs tells how many files a hashed aggregation expects to need, before
-- the batches of ANALYZE; in the other formats also that it expects none.
create table t (b int);
insert into t select i % 5000 from generate_series(1, 20000) i;
analyze t;
set max_parallel_workers_per_gather = 0;
set enable_sort = off;
set work_mem = '64kB';
explain select b, count(*), sum(b) from t group by b;
explain select b, count(*) from t group by b having count(*) > 3;
explain select distinct b from t;
explain (costs off) select b, count(*) from t group by b;
explain select b % 10, count(*) from t group by 1;
explain (format json) select b, count(*) from t group by b;
explain (format json) select b % 10, count(*) from t group by 1;
set work_mem = '1MB';
explain select b, count(*) from t group by b;

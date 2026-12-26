-- EXPLAIN ANALYZE tells what a Subquery Scan returned, with and without a condition.
create table t (a int, b int);
insert into t select i, i % 3 from generate_series(1, 200) i;
analyze t;
set max_parallel_workers_per_gather = 0;
explain (analyze, costs off, timing off, summary off, buffers off) select * from (select a, random() r from t offset 0) s where r >= 0;
explain (analyze, costs off, timing off, summary off, buffers off) select a from t union all select b from (select b from t offset 5) x where b > 1;
explain (analyze, costs off, timing off, summary off, buffers off) select a + 1 from (select a, b from t limit 10) s;
explain (analyze, costs off, timing off, summary off, buffers off) select a + 1 from (select a, b from t where b = 7 limit 10) s;
explain (analyze, costs off, timing off, summary off, buffers off, format json) select a + 1 from (select a, b from t limit 10) s;

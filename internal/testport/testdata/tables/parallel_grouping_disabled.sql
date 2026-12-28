-- The arms of a parallel aggregation compare their disabled nodes first.
CREATE TABLE big (k int, g int, v text); INSERT INTO big SELECT i, i % 40000, md5(i::text) FROM generate_series(1, 400000) i; ANALYZE big;
SET min_parallel_table_scan_size = 0; SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SET max_parallel_workers_per_gather = 2; SET work_mem = '64kB';
SET enable_sort = off;
EXPLAIN (COSTS OFF) SELECT g, count(*) FROM big GROUP BY g;
EXPLAIN (COSTS OFF) SELECT g % 10, count(*) FROM big GROUP BY g % 10;
SELECT count(*), sum(c), sum(g) FROM (SELECT g, count(*) AS c FROM big GROUP BY g) s;
SET enable_gathermerge = off;
EXPLAIN (COSTS OFF) SELECT g, count(*) FROM big GROUP BY g;
SET enable_hashagg = off;
EXPLAIN (COSTS OFF) SELECT g, count(*) FROM big GROUP BY g;
SET enable_sort = on; SET enable_gathermerge = on;
EXPLAIN (COSTS OFF) SELECT g, count(*) FROM big GROUP BY g;
EXPLAIN (COSTS OFF) SELECT g, array_agg(DISTINCT k) FROM big GROUP BY g;
SELECT count(*), sum(c), sum(g) FROM (SELECT g, count(*) AS c FROM big GROUP BY g) s;
SET enable_hashagg = off;
EXPLAIN (COSTS OFF) SELECT count(*) FROM big;

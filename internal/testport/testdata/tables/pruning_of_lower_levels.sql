-- values of the execution leave out partitions of a partition, too
CREATE TABLE pl (k text, d date, v int) PARTITION BY LIST (k);
CREATE TABLE pl_a PARTITION OF pl FOR VALUES IN ('a') PARTITION BY RANGE (d);
CREATE TABLE pl_a1 PARTITION OF pl_a FOR VALUES FROM ('2020-01-01') TO ('2021-01-01');
CREATE TABLE pl_a2 PARTITION OF pl_a FOR VALUES FROM ('2021-01-01') TO ('2022-01-01');
CREATE TABLE pl_b PARTITION OF pl FOR VALUES IN ('b') PARTITION BY RANGE (d);
CREATE TABLE pl_b1 PARTITION OF pl_b FOR VALUES FROM ('2020-01-01') TO ('2021-01-01');
CREATE TABLE pl_b2 PARTITION OF pl_b FOR VALUES FROM ('2021-01-01') TO ('2022-01-01');
INSERT INTO pl SELECT CASE WHEN i % 2 = 0 THEN 'a' ELSE 'b' END, date '2020-01-01' + i, i FROM generate_series(0, 720) i;
ANALYZE pl;
SET enable_partitionwise_aggregate = on;
SET max_parallel_workers_per_gather = 0;
SET plan_cache_mode = force_generic_plan;
PREPARE q(date) AS SELECT k, sum(v) FROM pl WHERE d >= $1 GROUP BY k ORDER BY k;
EXPLAIN (COSTS OFF) EXECUTE q('2021-06-01');
EXECUTE q('2021-06-01');
EXECUTE q('2020-06-01');
RESET enable_partitionwise_aggregate;
-- CURRENT_DATE and the like are values of the execution
EXPLAIN (COSTS OFF) SELECT * FROM pl_a WHERE d > current_date;
EXPLAIN (COSTS OFF) SELECT * FROM pl_a WHERE d > current_timestamp;
EXPLAIN (COSTS OFF) SELECT * FROM pl_a WHERE d > localtimestamp(0);
SELECT count(*) FROM pl_a WHERE d < current_date;
EXPLAIN (VERBOSE, COSTS OFF) SELECT current_date, current_time, current_time(2), current_timestamp, current_timestamp(3), localtime, localtime(1), localtimestamp, localtimestamp(0), current_user, current_role, session_user, current_catalog FROM pl_a1;
DROP TABLE pl;

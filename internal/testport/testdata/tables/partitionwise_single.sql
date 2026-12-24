-- Joins by partitions where one of the tables has only one partition, and the
-- sizes that the joins of partitions are costed with.
SET enable_partitionwise_join = on;
SET max_parallel_workers_per_gather = 0;
CREATE TABLE a (v int, k int) PARTITION BY LIST (k);
CREATE TABLE a_1 PARTITION OF a FOR VALUES IN (1, 2);
CREATE TABLE a_2 PARTITION OF a FOR VALUES IN (3, 4);
CREATE TABLE b (k int, w int) PARTITION BY LIST (k);
CREATE TABLE b_1 PARTITION OF b FOR VALUES IN (1, 2);
CREATE TABLE c (k int, w int) PARTITION BY LIST (k);
CREATE TABLE c_1 PARTITION OF c FOR VALUES IN (1, 2);
CREATE TABLE c_2 PARTITION OF c FOR VALUES IN (3, 4);
INSERT INTO a SELECT i, i % 4 + 1 FROM generate_series(1, 60) i;
ANALYZE a;
EXPLAIN (COSTS OFF) SELECT * FROM a JOIN b USING (k);
EXPLAIN (COSTS OFF) SELECT * FROM a JOIN c USING (k);
INSERT INTO b VALUES (1, 1), (2, 2), (1, 3);
ANALYZE b;
EXPLAIN (COSTS OFF) SELECT * FROM a JOIN b USING (k);
SELECT count(*), sum(v), sum(w) FROM a JOIN b USING (k);
EXPLAIN (COSTS OFF) SELECT * FROM b LEFT JOIN a USING (k);
SELECT count(*), sum(v), sum(w) FROM b LEFT JOIN a USING (k);
EXPLAIN (COSTS OFF) SELECT * FROM a LEFT JOIN b USING (k);
SELECT count(*), sum(v), sum(w) FROM a LEFT JOIN b USING (k);
DROP TABLE a, b, c;

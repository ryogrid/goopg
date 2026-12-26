-- Joins by partitions of tables whose bounds differ (partition_bounds_merge).
SET enable_partitionwise_join = on;
SET max_parallel_workers_per_gather = 0;
CREATE TABLE r1 (a int, b int, t text) PARTITION BY RANGE (a);
CREATE TABLE r1_1 PARTITION OF r1 FOR VALUES FROM (0) TO (100);
CREATE TABLE r1_2 PARTITION OF r1 FOR VALUES FROM (100) TO (200);
CREATE TABLE r1_3 PARTITION OF r1 FOR VALUES FROM (300) TO (400);
CREATE TABLE r2 (t text, a int) PARTITION BY RANGE (a);
CREATE TABLE r2_1 PARTITION OF r2 FOR VALUES FROM (20) TO (90);
CREATE TABLE r2_2 PARTITION OF r2 FOR VALUES FROM (100) TO (250);
CREATE TABLE r3 (a int, c int) PARTITION BY RANGE (a);
CREATE TABLE r3_1 PARTITION OF r3 FOR VALUES FROM (0) TO (100);
CREATE TABLE r3_d PARTITION OF r3 DEFAULT;
CREATE TABLE r4 (a int, d int) PARTITION BY RANGE (a);
CREATE TABLE r4_1 PARTITION OF r4 FOR VALUES FROM (0) TO (150);
CREATE TABLE r4_2 PARTITION OF r4 FOR VALUES FROM (150) TO (400);
INSERT INTO r1 SELECT i, i % 7, 'a' || i % 13 FROM generate_series(0, 399) i WHERE i NOT BETWEEN 200 AND 299;
INSERT INTO r2 SELECT 'b' || i % 11, i FROM generate_series(20, 249) i WHERE i NOT BETWEEN 90 AND 99;
INSERT INTO r3 SELECT i, i % 5 FROM generate_series(0, 500, 2) i;
INSERT INTO r3 VALUES (NULL, 1);
INSERT INTO r4 SELECT i, i FROM generate_series(0, 399) i;
ANALYZE r1; ANALYZE r2; ANALYZE r3; ANALYZE r4;

EXPLAIN (COSTS OFF) SELECT * FROM r1 JOIN r2 ON r1.a = r2.a;
SELECT count(*), sum(b), min(r2.t) FROM r1 JOIN r2 ON r1.a = r2.a;
-- A partition of the outer side has no partner: no join by partitions.
EXPLAIN (COSTS OFF) SELECT * FROM r1 LEFT JOIN r2 ON r1.a = r2.a;
SELECT count(*), sum(b), count(r2.t) FROM r1 LEFT JOIN r2 ON r1.a = r2.a;
-- This one has one, and so has the rest.
EXPLAIN (COSTS OFF) SELECT * FROM r2 LEFT JOIN r1 ON r1.a = r2.a;
SELECT count(*), count(b), min(r2.t) FROM r2 LEFT JOIN r1 ON r1.a = r2.a;
SELECT count(*), count(b), count(r2.t) FROM r1 FULL JOIN r2 ON r1.a = r2.a;
EXPLAIN (COSTS OFF) SELECT * FROM r1 WHERE EXISTS (SELECT 1 FROM r2 WHERE r1.a = r2.a);
SELECT count(*), sum(b) FROM r1 WHERE EXISTS (SELECT 1 FROM r2 WHERE r1.a = r2.a);
SELECT count(*), sum(b) FROM r1 WHERE NOT EXISTS (SELECT 1 FROM r2 WHERE r1.a = r2.a);
-- The default partition is the partner of all partitions without one, but of one only.
EXPLAIN (COSTS OFF) SELECT * FROM r1 JOIN r3 ON r1.a = r3.a;
EXPLAIN (COSTS OFF) SELECT * FROM r1 JOIN r3 ON r1.a = r3.a WHERE r1.a < 300;
SELECT count(*), sum(b), sum(c) FROM r1 JOIN r3 ON r1.a = r3.a WHERE r1.a < 300;
SELECT count(*), sum(b), sum(c) FROM r1 JOIN r3 ON r1.a = r3.a;
SELECT count(*), sum(b), sum(c) FROM r3 LEFT JOIN r1 ON r1.a = r3.a AND r1.a < 200;
-- One partition overlaps two.
EXPLAIN (COSTS OFF) SELECT * FROM r1 JOIN r4 ON r1.a = r4.a;
SELECT count(*), sum(b), sum(d) FROM r1 JOIN r4 ON r1.a = r4.a;
-- Joins of joins find the pairs again, in any order.
EXPLAIN (COSTS OFF) SELECT * FROM r1 JOIN r2 ON r1.a = r2.a JOIN r3 ON r3.a = r2.a WHERE r1.b < 2;
SELECT count(*), sum(b), sum(c) FROM r1 JOIN r2 ON r1.a = r2.a JOIN r3 ON r3.a = r2.a;
SELECT count(*), sum(b), sum(c) FROM r2 JOIN r1 ON r1.a = r2.a LEFT JOIN r3 ON r3.a = r2.a;
SET enable_partitionwise_aggregate = on;
EXPLAIN (COSTS OFF) SELECT r1.a, count(*) FROM r1 JOIN r2 ON r1.a = r2.a GROUP BY r1.a;
SELECT r1.b, count(*), sum(r2.a) FROM r1 JOIN r2 ON r1.a = r2.a GROUP BY r1.b ORDER BY 1;

CREATE TABLE p1 (k text, v int) PARTITION BY LIST (k);
CREATE TABLE p1_1 PARTITION OF p1 FOR VALUES IN ('a', 'b', 'e');
CREATE TABLE p1_2 PARTITION OF p1 FOR VALUES IN ('c', NULL);
CREATE TABLE p1_3 PARTITION OF p1 FOR VALUES IN ('g');
CREATE TABLE p2 (w int, k text) PARTITION BY LIST (k);
CREATE TABLE p2_1 PARTITION OF p2 FOR VALUES IN ('c', 'd');
CREATE TABLE p2_2 PARTITION OF p2 FOR VALUES IN ('b');
CREATE TABLE p2_3 PARTITION OF p2 FOR VALUES IN (NULL, 'g');
INSERT INTO p1 SELECT (ARRAY['a', 'b', 'c', 'e', 'g', NULL])[i % 6 + 1], i FROM generate_series(1, 60) i;
INSERT INTO p2 SELECT i, (ARRAY['b', 'c', 'd', 'g', NULL])[i % 5 + 1] FROM generate_series(1, 20) i;
ANALYZE p1; ANALYZE p2;
EXPLAIN (COSTS OFF) SELECT * FROM p1 JOIN p2 USING (k);
SELECT k, count(*), sum(v), sum(w) FROM p1 JOIN p2 USING (k) GROUP BY k ORDER BY k;
EXPLAIN (COSTS OFF) SELECT * FROM p1 LEFT JOIN p2 USING (k);
SELECT k, count(*), sum(v), sum(w) FROM p1 LEFT JOIN p2 USING (k) GROUP BY k ORDER BY k;
EXPLAIN (COSTS OFF) SELECT * FROM p1 FULL JOIN p2 USING (k);
SELECT k, count(*), sum(v), sum(w) FROM p1 FULL JOIN p2 USING (k) GROUP BY k ORDER BY k;
SELECT k, count(*) FROM p1 WHERE NOT EXISTS (SELECT 1 FROM p2 WHERE p2.k = p1.k) GROUP BY k ORDER BY k;
CREATE TABLE p2_d PARTITION OF p2 DEFAULT;
INSERT INTO p2 VALUES (100, 'a'), (101, 'zz');
EXPLAIN (COSTS OFF) SELECT * FROM p1 JOIN p2 USING (k);
SELECT k, count(*), sum(v), sum(w) FROM p1 JOIN p2 USING (k) GROUP BY k ORDER BY k;
DROP TABLE r1, r2, r3, r4, p1, p2;

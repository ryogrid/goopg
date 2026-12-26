-- Partitions that are partitioned themselves are joined and grouped level by level.
SET enable_partitionwise_join = on;
SET enable_partitionwise_aggregate = on;
SET max_parallel_workers_per_gather = 0;
CREATE TABLE l1 (t text, d int, v int, w numeric) PARTITION BY LIST (t);
CREATE TABLE l1a PARTITION OF l1 FOR VALUES IN ('a') PARTITION BY RANGE (d);
CREATE TABLE l1a1 PARTITION OF l1a FOR VALUES FROM (0) TO (50);
CREATE TABLE l1a2 (w numeric, v int, t text, d int);
ALTER TABLE l1a ATTACH PARTITION l1a2 FOR VALUES FROM (50) TO (100);
CREATE TABLE l1b (d int, w numeric, t text, v int) PARTITION BY RANGE (d);
CREATE TABLE l1b1 PARTITION OF l1b FOR VALUES FROM (0) TO (50);
CREATE TABLE l1b2 PARTITION OF l1b FOR VALUES FROM (50) TO (100);
ALTER TABLE l1 ATTACH PARTITION l1b FOR VALUES IN ('b');
CREATE TABLE l1c PARTITION OF l1 FOR VALUES IN ('c');
CREATE TABLE l2 (d int, t text, x int) PARTITION BY LIST (t);
CREATE TABLE l2a PARTITION OF l2 FOR VALUES IN ('a') PARTITION BY RANGE (d);
CREATE TABLE l2a1 PARTITION OF l2a FOR VALUES FROM (0) TO (50);
CREATE TABLE l2a2 PARTITION OF l2a FOR VALUES FROM (50) TO (100);
CREATE TABLE l2b PARTITION OF l2 FOR VALUES IN ('b') PARTITION BY RANGE (d);
CREATE TABLE l2b1 PARTITION OF l2b FOR VALUES FROM (0) TO (50);
CREATE TABLE l2b2 PARTITION OF l2b FOR VALUES FROM (50) TO (100);
CREATE TABLE l2c PARTITION OF l2 FOR VALUES IN ('c');
INSERT INTO l1 SELECT substr('abc', i % 3 + 1, 1), i % 100, i, i / 4.0 FROM generate_series(0, 2999) i;
INSERT INTO l2 SELECT i % 100, substr('abc', i % 3 + 1, 1), i FROM generate_series(0, 299) i WHERE i % 5 > 0;
ANALYZE l1;
ANALYZE l2;

-- Both keys: down to the lowest partitions.
EXPLAIN (COSTS OFF) SELECT v, x FROM l1 JOIN l2 ON l1.t = l2.t AND l1.d = l2.d;
SELECT count(*), sum(v), sum(x), sum(w) FROM l1 JOIN l2 ON l1.t = l2.t AND l1.d = l2.d;
SELECT count(*), sum(v), sum(x), sum(w) FROM l1 JOIN l2 USING (t, d);
SELECT count(*), sum(v), count(x) FROM l1 LEFT JOIN l2 USING (t, d);
SELECT count(*), sum(v), count(x) FROM l1 FULL JOIN l2 ON l1.t = l2.t AND l1.d = l2.d AND v < 90;
SELECT count(*), sum(v) FROM l1 WHERE EXISTS (SELECT 1 FROM l2 WHERE l1.t = l2.t AND l1.d = l2.d);
SELECT count(*), sum(v) FROM l1 WHERE NOT EXISTS (SELECT 1 FROM l2 WHERE l1.t = l2.t AND l1.d = l2.d);
-- One key: the partitions of the first level.
SELECT count(*), sum(v), sum(x) FROM l1 JOIN l2 ON l1.t = l2.t AND l1.v = l2.x;
SELECT t, d, v, x FROM l1 JOIN l2 USING (t, d) WHERE v < 12 ORDER BY v, x;
SELECT l1.*, l2.* FROM l1 JOIN l2 USING (t, d) WHERE v BETWEEN 50 AND 56 ORDER BY v, x;

-- A constant for one of the keys: no clause compares the two columns then.
CREATE TABLE h1 (a int, b int, v int) PARTITION BY HASH (a, b);
CREATE TABLE h1_0 PARTITION OF h1 FOR VALUES WITH (MODULUS 2, REMAINDER 0);
CREATE TABLE h1_1 PARTITION OF h1 FOR VALUES WITH (MODULUS 2, REMAINDER 1);
CREATE TABLE h2 (b int, a int, w int) PARTITION BY HASH (a, b);
CREATE TABLE h2_0 PARTITION OF h2 FOR VALUES WITH (MODULUS 2, REMAINDER 0);
CREATE TABLE h2_1 PARTITION OF h2 FOR VALUES WITH (MODULUS 2, REMAINDER 1);
INSERT INTO h1 SELECT i % 5, i, i FROM generate_series(1, 400) i;
INSERT INTO h2 SELECT i, i % 5, -i FROM generate_series(1, 400) i;
ANALYZE h1;
ANALYZE h2;
EXPLAIN (COSTS OFF) SELECT h1.a, h1.b, v, w FROM h1 JOIN h2 ON h1.a = h2.a AND h1.b = h2.b WHERE h1.a = 3;
SELECT count(*), sum(v), sum(w) FROM h1 JOIN h2 ON h1.a = h2.a AND h1.b = h2.b WHERE h1.a = 3;
SELECT count(*), sum(v), sum(w) FROM h1 JOIN h2 ON h1.b = h2.b WHERE h1.a = 3 AND h2.a = 4;

-- Groups: whole where the key is there, partial below.
EXPLAIN (COSTS OFF) SELECT t, d, count(*), sum(v) FROM l1 GROUP BY t, d;
EXPLAIN (COSTS OFF) SELECT t, count(*), sum(v) FROM l1 GROUP BY t;
SELECT t, count(*), sum(v), sum(w), avg(w), min(v), max(d) FROM l1 GROUP BY t ORDER BY t;
SELECT t, d, count(*), sum(v), avg(w) FROM l1 GROUP BY t, d HAVING sum(v) > 29500 ORDER BY t, d;
SELECT d, count(*), sum(v), sum(w) FROM l1 GROUP BY d ORDER BY d DESC LIMIT 4;
SELECT count(*), sum(v), sum(w), max(t) FROM l1;
SELECT t, count(*), sum(x), sum(w) FROM l1 JOIN l2 USING (t, d) GROUP BY t ORDER BY t;
SELECT t, d, count(*), sum(x) FROM l1 JOIN l2 USING (t, d) GROUP BY t, d ORDER BY 4 DESC, 1, 2 LIMIT 5;
SELECT t, tableoid::regclass, count(*) FROM l1 GROUP BY 1, 2 ORDER BY 1, 2;
SELECT DISTINCT t FROM l1 ORDER BY 1;

-- One partition, or one of a level, is left.
SELECT t, count(*), sum(v) FROM l1 WHERE t = 'b' GROUP BY t;
SELECT t, d, count(*) FROM l1 WHERE t = 'b' AND d > 97 GROUP BY t, d ORDER BY d;
SELECT count(*), sum(x) FROM l1 JOIN l2 USING (t, d) WHERE t = 'a' AND d < 40;
SELECT count(*), sum(x) FROM l1 JOIN l2 USING (t, d) WHERE t = 'a' AND d = 60;
SELECT count(*), sum(x) FROM l1 JOIN l2 USING (t, d) WHERE t = 'zz';
UPDATE l1 SET v = v + 1000 FROM l2 WHERE l1.t = l2.t AND l1.d = l2.d AND x < 20;
SELECT count(*), sum(v) FROM l1;
DELETE FROM l1 USING l2 WHERE l1.t = l2.t AND l1.d = l2.d AND x > 150;
SELECT t, count(*), sum(v) FROM l1 GROUP BY t ORDER BY t;
DROP TABLE l1, l2, h1, h2;

-- Grouping partition by partition, with enable_partitionwise_aggregate.
SET enable_partitionwise_aggregate = on;
SET max_parallel_workers_per_gather = 0;
CREATE TABLE pa (a int, b int, c text, n numeric, f float8) PARTITION BY RANGE (a);
CREATE TABLE pa1 PARTITION OF pa FOR VALUES FROM (0) TO (10);
CREATE TABLE pa2 (f float8, n numeric, c text, b int, a int);
ALTER TABLE pa ATTACH PARTITION pa2 FOR VALUES FROM (10) TO (20);
CREATE TABLE pa3 PARTITION OF pa DEFAULT;
INSERT INTO pa SELECT i % 30, i % 7, 'c' || i % 5, (i % 11) / 10.0, i / 8.0 FROM generate_series(0, 2999) i;
INSERT INTO pa VALUES (NULL, 1, NULL, NULL, NULL), (NULL, NULL, 'x', 1.5, 'NaN'), (5, NULL, NULL, NULL, 1);
ANALYZE pa;

-- The key is in GROUP BY: each partition is grouped by itself.
EXPLAIN (COSTS OFF) SELECT a, count(*), sum(b), avg(n), min(c) FROM pa GROUP BY a;
CREATE TEMP TABLE r1 AS SELECT a, count(*), sum(b), avg(n), min(c), max(f) FROM pa GROUP BY a;
SELECT * FROM r1 ORDER BY a;
EXPLAIN (COSTS OFF) SELECT a, count(*) FROM pa GROUP BY a ORDER BY a;
SELECT a, count(*) FROM pa GROUP BY a ORDER BY a DESC LIMIT 4;
EXPLAIN (COSTS OFF) SELECT a, sum(b) s FROM pa GROUP BY a HAVING sum(b) > 300 ORDER BY s, a;
SELECT a, sum(b) s FROM pa GROUP BY a HAVING sum(b) > 300 ORDER BY s, a;
EXPLAIN (COSTS OFF) SELECT b, a, count(*) FROM pa WHERE a < 15 GROUP BY b, a HAVING count(*) > 14 ORDER BY 1, 2;
SELECT b, a, count(*) FROM pa WHERE a < 15 GROUP BY b, a HAVING count(*) > 14 ORDER BY 1, 2;
SELECT a, count(DISTINCT b), string_agg(c, ',' ORDER BY c DESC) FILTER (WHERE b = 3 AND f < 100), percentile_disc(0.5) WITHIN GROUP (ORDER BY b)
  FROM pa WHERE a IN (3, 13, 23) GROUP BY a ORDER BY a;
SELECT a + 1, a * 2 AS d, count(*) FROM pa WHERE a BETWEEN 8 AND 12 GROUP BY a ORDER BY 1;

-- It is not: partial groups are finished above the Append.
EXPLAIN (COSTS OFF) SELECT b, count(*), sum(n), avg(f) FROM pa GROUP BY b;
SELECT b, count(*), sum(n), avg(n), min(c), max(c), round(variance(n), 6), bool_or(a = 5), sum(b), avg(b) FROM pa GROUP BY b ORDER BY b;
EXPLAIN (COSTS OFF) SELECT b, count(*) FROM pa GROUP BY b HAVING count(*) > 428 ORDER BY b;
SELECT b, count(*) FROM pa GROUP BY b HAVING count(*) > 428 ORDER BY b;
EXPLAIN (COSTS OFF) SELECT count(*), sum(a), max(n) FROM pa;
SELECT count(*), sum(a), max(n), avg(b) FROM pa;
SELECT count(*), sum(a), max(n) FROM pa WHERE b = 77;
SELECT count(*), sum(a) FROM pa WHERE b = 77 GROUP BY b;
EXPLAIN (COSTS OFF) SELECT b FROM pa GROUP BY b;
SELECT b FROM pa GROUP BY b ORDER BY b;
EXPLAIN (COSTS OFF) SELECT c, b % 2 AS o, count(*) FROM pa GROUP BY c, b % 2;
SELECT c, b % 2 AS o, count(*) FROM pa GROUP BY c, b % 2 ORDER BY 1, 2;
-- An aggregate that has no partial form.
EXPLAIN (COSTS OFF) SELECT b, count(DISTINCT a) FROM pa GROUP BY b;
SELECT b, count(DISTINCT a), array_length(array_agg(a), 1) FROM pa GROUP BY b ORDER BY b;
EXPLAIN (COSTS OFF) SELECT a, b, count(*) FROM pa GROUP BY ROLLUP (a, b);

-- Other expressions of the key, one partition, a pruned key.
EXPLAIN (COSTS OFF) SELECT a + 0, count(*) FROM pa GROUP BY a + 0;
EXPLAIN (COSTS OFF) SELECT a, count(*) FROM pa WHERE a = 12 GROUP BY a;
SELECT a, count(*) FROM pa WHERE a = 12 GROUP BY a;
SELECT a, b, count(*) FROM pa WHERE a = 12 GROUP BY a, b ORDER BY b;

-- Subqueries and set operations over it.
SELECT max(s) FROM (SELECT a, sum(b) s FROM pa GROUP BY a) x;
SELECT x.a, x.s, p.c FROM (SELECT a, sum(b) s FROM pa GROUP BY a) x JOIN pa p ON p.a = x.a AND p.f < 1 ORDER BY 1, 3;
SELECT a, count(*), rank() OVER (ORDER BY count(*) DESC, a) FROM pa WHERE a < 12 GROUP BY a ORDER BY a;
SELECT DISTINCT count(*) FROM pa GROUP BY a ORDER BY 1;
SELECT a, (SELECT max(b) FROM pa1) + count(*) AS m FROM pa WHERE a < 3 GROUP BY a ORDER BY a;
SELECT a, (SELECT count(*) FROM pa2 q WHERE q.b = pa.a) FROM pa WHERE a < 4 GROUP BY a ORDER BY a;
SELECT a FROM pa GROUP BY a HAVING sum(b) > (SELECT avg(a) * 20 FROM pa) ORDER BY a;

-- A collation in which more values are equal than in that of the partitions.
CREATE TABLE pc (a text, b int) PARTITION BY LIST (a COLLATE "POSIX");
CREATE TABLE pc1 PARTITION OF pc FOR VALUES IN ('a', 'b');
CREATE TABLE pc2 PARTITION OF pc FOR VALUES IN ('c', 'd');
INSERT INTO pc SELECT substr('abcd', i % 4 + 1, 1), i FROM generate_series(1, 100) i;
ANALYZE pc;
EXPLAIN (COSTS OFF) SELECT a, count(*) FROM pc GROUP BY a;
SELECT a, count(*) FROM pc GROUP BY a ORDER BY a;

-- Joins of partitions below.
SET enable_partitionwise_join = on;
CREATE TABLE pb (x int, y int) PARTITION BY RANGE (x);
CREATE TABLE pb1 PARTITION OF pb FOR VALUES FROM (0) TO (10);
CREATE TABLE pb2 PARTITION OF pb FOR VALUES FROM (10) TO (20);
CREATE TABLE pb3 PARTITION OF pb DEFAULT;
INSERT INTO pb SELECT i % 25, i FROM generate_series(1, 200) i;
ANALYZE pb;
EXPLAIN (COSTS OFF) SELECT x, count(*), sum(b) FROM pa JOIN pb ON a = x GROUP BY x;
SELECT x, count(*), sum(b) FROM pa JOIN pb ON a = x GROUP BY x ORDER BY x;
EXPLAIN (COSTS OFF) SELECT b, sum(y) FROM pa JOIN pb ON a = x GROUP BY b;
SELECT b, sum(y), count(*) FROM pa JOIN pb ON a = x GROUP BY b ORDER BY b;
-- The key may be null in several partitions, if it is of the nullable side.
EXPLAIN (COSTS OFF) SELECT x, count(*) FROM pa LEFT JOIN pb ON a = x GROUP BY x;
SELECT x, count(*) FROM pa LEFT JOIN pb ON a = x GROUP BY x ORDER BY x;
SELECT a, count(y) FROM pa LEFT JOIN pb ON a = x GROUP BY a ORDER BY a;
SELECT a, count(*) FROM pa WHERE EXISTS (SELECT 1 FROM pb WHERE x = a AND y < 20) GROUP BY a ORDER BY a;
DROP TABLE pa, pb, pc;

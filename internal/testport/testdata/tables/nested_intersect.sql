-- The sorted form of a set operation reads the sorted form of one below it, not a Sort
-- over the hashed one, which would cost about as much as hashing both.
SET max_parallel_workers_per_gather = 0;
CREATE TABLE ni1 (a int, b int, x int) WITH (fillfactor = 10);
CREATE TABLE ni2 (a int, b int, x int) WITH (fillfactor = 10);
CREATE TABLE ni3 (a int, b int, x int) WITH (fillfactor = 10);
INSERT INTO ni1 SELECT i % 10, i % 15, i % 7 FROM generate_series(1, 30000) i;
INSERT INTO ni2 SELECT i % 10, i % 15, i % 7 FROM generate_series(1, 20000) i;
INSERT INTO ni3 SELECT i % 11, i % 15, i % 101 FROM generate_series(1, 10000) i;
ANALYZE ni1, ni2, ni3;
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 INTERSECT SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1;
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 INTERSECT SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1 ORDER BY 1, 2;
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 EXCEPT (SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1);
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 INTERSECT ALL SELECT a, b FROM ni2 WHERE x = 1 EXCEPT SELECT a, b FROM ni3 WHERE x = 1;
SELECT count(*), sum(a), sum(b) FROM (SELECT a, b FROM ni1 WHERE x = 1 INTERSECT SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1) s;
SET enable_hashagg = off;
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 INTERSECT SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1;
EXPLAIN (COSTS OFF) SELECT a, b FROM ni1 WHERE x = 1 EXCEPT (SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1);
SELECT * FROM (SELECT a, b FROM ni1 WHERE x = 1 INTERSECT SELECT a, b FROM ni2 WHERE x = 1 INTERSECT SELECT a, b FROM ni3 WHERE x = 1) s LIMIT 5;

-- Index-only scans of partial indexes: a column that only a condition reads which the
-- predicate implies need not be in the index.
CREATE TABLE t (id int PRIMARY KEY, a int, b int, c text, x int);
INSERT INTO t SELECT g, g%1000, g%7, 'c'||g, CASE WHEN g%50=0 THEN g END FROM generate_series(1,20000) g;
CREATE INDEX t_a ON t (a) WHERE x IS NOT NULL;
CREATE INDEX t_b ON t (a, id) WHERE b = 3;
CREATE TABLE u (a int, y int);
INSERT INTO u SELECT g, g FROM generate_series(1,20) g;
CREATE VIEW v AS SELECT t.a, t.id FROM t WHERE t.b = 3;
VACUUM ANALYZE t; VACUUM ANALYZE u;
EXPLAIN (COSTS OFF) SELECT a FROM t WHERE x IS NOT NULL;
EXPLAIN (COSTS OFF) SELECT a FROM t WHERE x IS NOT NULL AND a < 100;
EXPLAIN (COSTS OFF) SELECT a FROM t WHERE x IS NOT NULL ORDER BY a;
EXPLAIN (COSTS OFF) SELECT count(*) FROM t WHERE x IS NOT NULL;
EXPLAIN (COSTS OFF) SELECT min(a) FROM t WHERE x IS NOT NULL;
EXPLAIN (COSTS OFF) SELECT a, id FROM t WHERE b = 3 AND a = 10;
-- these read a column that the index does not have
EXPLAIN (COSTS OFF) SELECT a, id FROM t WHERE b = 3 AND a = 10 AND c = 'c10';
EXPLAIN (COSTS OFF) SELECT a, b FROM t WHERE b = 3 AND a = 10;
EXPLAIN (COSTS OFF) SELECT a, x FROM t WHERE x IS NOT NULL AND a < 100;
-- joins, subqueries and views
EXPLAIN (COSTS OFF) SELECT u.y, t.id FROM u JOIN t ON t.a = u.a WHERE t.b = 3 AND t.a < 5;
EXPLAIN (COSTS OFF) SELECT u.y, t.id FROM u, t WHERE t.a = u.a AND t.b = 3 AND u.y = 3;
EXPLAIN (COSTS OFF) SELECT u.a, t.a, t.id FROM u JOIN t ON t.a = u.a AND t.b = 3 WHERE t.a < 5;
EXPLAIN (COSTS OFF) SELECT y FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.a = u.a AND t.b = 3);
EXPLAIN (COSTS OFF) SELECT id FROM v WHERE a = 5;
EXPLAIN (COSTS OFF) SELECT x.id, y.id FROM v x, v y WHERE x.a = 5 AND y.a = 6;
WITH w AS (SELECT a, id FROM t WHERE b = 3) SELECT id FROM w WHERE a = 5 ORDER BY id LIMIT 2;
SELECT u.y, t.id FROM u, t WHERE t.a = u.a AND t.b = 3 AND u.y = 3 ORDER BY 2;
SELECT a, id FROM t WHERE b = 3 AND a = 10 ORDER BY 2;
SELECT count(*), sum(a) FROM t WHERE x IS NOT NULL;
SELECT count(*) FROM t WHERE x IS NOT NULL;
SELECT a, count(*) FROM t WHERE x IS NOT NULL AND a < 200 GROUP BY a ORDER BY a;
SELECT x.id, y.id FROM v x, v y WHERE x.a = 5 AND y.a = 6 ORDER BY 1, 2 LIMIT 2;
SELECT y FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.a = u.a AND t.b = 3) ORDER BY 1 LIMIT 3;
SELECT v FROM v WHERE a = 5 ORDER BY 1 LIMIT 2;
UPDATE t SET b = 4 WHERE id = 10;
SELECT a, id FROM t WHERE b = 3 AND a = 10 ORDER BY 2;

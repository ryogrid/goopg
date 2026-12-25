CREATE TABLE t (a int, b int, c int);
CREATE INDEX ON t (a);
CREATE INDEX ON t (b, c);
CREATE TABLE u (k int, x int, y int);
CREATE INDEX ON u (k);
INSERT INTO t VALUES (11, 4, 1), (7, 8, 4), (0, NULL, 3), (NULL, 3, 5), (NULL, 11, 3), (0, 8, 0), (5, NULL, 0), (0, 8, 3), (2, 7, 1), (NULL, 10, 5), (12, 11, NULL), (8, 3, 1), (6, 7, 2), (6, 1, 5), (7, NULL, NULL), (8, 9, 4), (NULL, 10, 2), (9, 3, NULL), (NULL, 12, 1), (10, 10, 3), (2, 9, NULL), (8, 3, 1), (1, 6, 3), (NULL, 4, 0), (2, 5, 1), (11, 0, 5), (11, 3, 2), (5, 6, 6), (2, 4, 5), (NULL, 11, NULL), (10, 9, 5), (12, 2, 3), (NULL, NULL, 1), (NULL, NULL, 2), (5, 3, 1), (6, 11, 0), (8, 12, NULL), (6, 1, 4), (11, 11, 5), (NULL, 4, 2), (12, 9, NULL), (8, 5, 2), (9, 8, 4), (3, 5, 3), (NULL, NULL, NULL), (12, 8, 0), (11, 8, 3), (NULL, NULL, 0), (11, 6, 3), (6, 7, 5), (NULL, 7, 4), (12, 10, 5), (9, 10, 3), (6, 6, 5), (0, 3, 3), (1, 1, 4), (11, 1, 1), (3, 5, 5), (1, 5, 6), (10, 3, 2);
INSERT INTO u VALUES (2, 7, 3), (4, 10, 2), (NULL, 3, NULL), (11, 1, 0), (7, 3, 4), (4, 5, 2), (9, 6, 0), (6, 8, 4), (9, 12, NULL), (1, 11, 5), (0, 8, 4), (10, 5, 1), (4, 0, 0), (2, 10, 2), (0, 9, 5), (6, 1, 2), (6, 3, 4), (5, 3, 5), (8, 10, 5), (7, 7, 2), (3, 10, 4), (1, 6, 3), (12, 5, 2), (12, 11, 4), (6, 8, 6), (12, 5, 1), (2, 10, 2), (0, 9, 5), (11, NULL, 4), (8, 2, 3), (7, 12, 1), (6, 3, 2), (NULL, 3, NULL), (9, 4, 5), (2, 6, NULL), (9, 7, 1), (8, 7, 0), (2, 7, 4), (9, 1, 6), (NULL, 11, 6);
UPDATE u SET x = k WHERE y > 3 AND x > 4;
ANALYZE t;
ANALYZE u;
SET enable_seqscan = off;
-- both columns of the subquery are equal to one of the outer row
SELECT t.a, t.b, t.c, o.k FROM t JOIN u o ON o.k = t.a WHERE (t.a, t.a) IN (SELECT s.k, s.x FROM u s) ORDER BY 1, 2, 3, 4;
-- the subquery makes two columns of the outer relations equal
SELECT count(*), sum(t.a), sum(o.k) FROM t JOIN u o ON o.x = t.b WHERE EXISTS (SELECT 1 FROM u s WHERE s.k = s.x AND t.c = s.k AND t.b = s.x AND o.y = s.x);
SELECT count(*), sum(t.a), sum(o.k) FROM t JOIN u o ON o.x = t.b WHERE (t.c, o.y) IN (SELECT s.x, s.x FROM u s);
SELECT count(*), sum(o.y), sum(t.b) FROM t FULL JOIN u o ON o.y = t.a WHERE (o.y, t.c, o.k) IN (SELECT s.k, s.k, s.x FROM u s WHERE s.k = s.x) AND t.b = o.k;
-- a condition that is there twice
SELECT count(*), sum(t.c), sum(t.a) FROM t WHERE EXISTS (SELECT 1 FROM u w WHERE t.c = w.k AND t.c = w.k AND t.a = w.y);
SELECT count(*), sum(t.c), sum(t.a) FROM t WHERE EXISTS (SELECT 1 FROM u s, u w WHERE t.c = w.k AND t.c = w.k AND t.a = w.y) AND (t.b, t.c) IN (SELECT s.x, s.k FROM u s WHERE s.k = s.x) AND t.b = t.c;
-- the columns of s are equal only after the join with o
SELECT count(*), sum(o.x), sum(t.b) FROM t FULL JOIN u o ON o.x = t.c WHERE (o.y, o.y, t.a) IN (SELECT s.k, s.x, s.y FROM u s JOIN u w ON w.k = s.k WHERE w.y = s.x);
SELECT count(*), sum(t.c), sum(o.y) FROM t JOIN u o ON o.x = t.c WHERE EXISTS (SELECT 1 FROM u s JOIN u w ON w.k = s.k WHERE w.y = s.x AND t.c = w.y AND t.c = s.y AND o.k = s.y);
-- the join in the subquery has two columns k
SELECT count(*), sum(p.c), sum(o.y) FROM t p JOIN u o ON o.x = p.c WHERE NOT EXISTS (SELECT 1 FROM u s LEFT JOIN u w ON w.x = s.k WHERE o.x = w.k AND p.a = s.k);
SELECT count(*), sum(p.c) FROM t p WHERE NOT EXISTS (SELECT 1 FROM u s LEFT JOIN u w ON w.x = s.k WHERE p.b = w.k AND p.a = s.k);
SET enable_hashjoin = off;
SELECT t.a, t.b, t.c, o.k FROM t JOIN u o ON o.k = t.a WHERE (t.a, t.a) IN (SELECT s.k, s.x FROM u s) ORDER BY 1, 2, 3, 4;
SELECT count(*), sum(t.a), sum(o.k) FROM t JOIN u o ON o.x = t.b WHERE EXISTS (SELECT 1 FROM u s WHERE s.k = s.x AND t.c = s.k AND t.b = s.x AND o.y = s.x);
SELECT count(*), sum(t.a), sum(o.k) FROM t JOIN u o ON o.x = t.b WHERE (t.c, o.y) IN (SELECT s.x, s.x FROM u s);
SELECT count(*), sum(o.y), sum(t.b) FROM t FULL JOIN u o ON o.y = t.a WHERE (o.y, t.c, o.k) IN (SELECT s.k, s.k, s.x FROM u s WHERE s.k = s.x) AND t.b = o.k;
SELECT count(*), sum(t.c), sum(t.a) FROM t WHERE EXISTS (SELECT 1 FROM u w WHERE t.c = w.k AND t.c = w.k AND t.a = w.y);
SELECT count(*), sum(t.c), sum(t.a) FROM t WHERE EXISTS (SELECT 1 FROM u s, u w WHERE t.c = w.k AND t.c = w.k AND t.a = w.y) AND (t.b, t.c) IN (SELECT s.x, s.k FROM u s WHERE s.k = s.x) AND t.b = t.c;
SELECT count(*), sum(o.x), sum(t.b) FROM t FULL JOIN u o ON o.x = t.c WHERE (o.y, o.y, t.a) IN (SELECT s.k, s.x, s.y FROM u s JOIN u w ON w.k = s.k WHERE w.y = s.x);
SELECT count(*), sum(t.c), sum(o.y) FROM t JOIN u o ON o.x = t.c WHERE EXISTS (SELECT 1 FROM u s JOIN u w ON w.k = s.k WHERE w.y = s.x AND t.c = w.y AND t.c = s.y AND o.k = s.y);
SELECT count(*), sum(p.c), sum(o.y) FROM t p JOIN u o ON o.x = p.c WHERE NOT EXISTS (SELECT 1 FROM u s LEFT JOIN u w ON w.x = s.k WHERE o.x = w.k AND p.a = s.k);
SELECT count(*), sum(p.c) FROM t p WHERE NOT EXISTS (SELECT 1 FROM u s LEFT JOIN u w ON w.x = s.k WHERE p.b = w.k AND p.a = s.k);
CREATE TABLE ord (k int PRIMARY KEY, d int, p text);
CREATE TABLE li (k int, a int, b int, pad text);
INSERT INTO ord SELECT i, i % 100, 'priority ' || i % 5 FROM generate_series(1, 6000) i;
INSERT INTO li SELECT i % 6000 + 1, i % 7, i % 5, repeat('x', 40) FROM generate_series(1, 24000) i;
ANALYZE ord;
ANALYZE li;
SET enable_seqscan = on;
SET enable_hashjoin = on;
SET max_parallel_workers_per_gather = 0;
-- the duplicates of li are not removed before the join: the semijoin finds most rows of ord a match
EXPLAIN (COSTS OFF) SELECT p FROM ord WHERE d < 4 AND EXISTS (SELECT 1 FROM li WHERE li.k = ord.k AND a < b);
SELECT count(*), min(p), max(p) FROM ord WHERE d < 4 AND EXISTS (SELECT 1 FROM li WHERE li.k = ord.k AND a < b);

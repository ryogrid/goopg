# setup
CREATE TABLE pt (a int, b text, k int) PARTITION BY LIST (a)
CREATE FOREIGN TABLE p1 PARTITION OF pt FOR VALUES IN (1) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE p2 (b text, a int, k int) SERVER s1 OPTIONS (schema_name 'r')
ALTER TABLE pt ATTACH PARTITION p2 FOR VALUES IN (2)
CREATE TABLE p3 PARTITION OF pt FOR VALUES IN (3)
INSERT INTO pt VALUES (3, 'p3a', 1), (3, 'p3b', 3)
CREATE FOREIGN TABLE o (a int, b text, w int) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE o2 (w int, d text) SERVER s1 OPTIONS (schema_name 'r')
CREATE TABLE root (id int, b text)
CREATE FOREIGN TABLE c1 (extra int) INHERITS (root) SERVER s1 OPTIONS (schema_name 'r')
INSERT INTO root VALUES (1, 'r1'), (2, 'r2')
CREATE TABLE loc (a int, b text)
INSERT INTO loc VALUES (1, 'l1'), (2, 'l2'), (3, 'l3')
CREATE FOREIGN TABLE v (a int, s text, v text GENERATED ALWAYS AS (coalesce(s, 'none') || '!') VIRTUAL, w bigint GENERATED ALWAYS AS (a + 10) VIRTUAL) SERVER s1 OPTIONS (schema_name 'r')
# partitioned target
BEGIN
UPDATE pt SET b = pt.b || o.b FROM o WHERE pt.a = o.a RETURNING pt.a, pt.b, o.b, o.w
UPDATE pt SET b = pt.b || o2.d FROM o, o2 WHERE pt.a = o.a AND o.w = o2.w RETURNING pt.*, o2.d
SELECT * FROM pt ORDER BY a, k
UPDATE pt SET b = x.b FROM pt x WHERE pt.k = x.k AND x.a = 1 RETURNING pt.a, pt.k, pt.b, x.b
SELECT * FROM pt ORDER BY a, k
ROLLBACK
BEGIN
UPDATE pt SET b = pt.b || x.b FROM pt x WHERE pt.k = x.k AND pt.a = x.a % 3 + 1 RETURNING pt.a, pt.k, pt.b, x.b
SELECT * FROM pt ORDER BY a, k
ROLLBACK
BEGIN
UPDATE pt SET b = o.b FROM o WHERE pt.a = 1 AND o.a = pt.k RETURNING pt.a, o.a, pt.b
UPDATE p1 SET b = o.b FROM o WHERE o.a = p1.k + 1 RETURNING p1.a, o.a, p1.b
UPDATE p2 SET b = o.b || loc.b FROM o, loc WHERE o.a = p2.a AND loc.a = o.a RETURNING p2, o.a, loc.b
SELECT * FROM pt ORDER BY a, k
ROLLBACK
BEGIN
UPDATE pt SET b = 'x' FROM (SELECT o.a, o2.d FROM o LEFT JOIN o2 ON o.w = o2.w + 1) s WHERE pt.a = s.a RETURNING pt.a, pt.b, s.d
UPDATE pt SET k = s.m FROM (SELECT a, max(w) AS m FROM o GROUP BY a) s WHERE s.a = pt.a RETURNING pt.a, pt.k
UPDATE pt SET a = 3 FROM o WHERE pt.a = o.a AND o.a = 2 RETURNING pt.a, pt.b
UPDATE pt SET a = 4 FROM o WHERE pt.a = o.a AND o.a = 1
ROLLBACK
BEGIN
DELETE FROM pt USING o WHERE pt.a = o.a AND o.w < pt.k RETURNING pt.a, pt.k, o.w
DELETE FROM pt USING pt x WHERE pt.k = x.k RETURNING pt.a, pt.k, x.a
SELECT * FROM pt ORDER BY a, k
ROLLBACK
DELETE FROM pt WHERE EXISTS (SELECT 1 FROM o WHERE o.a = pt.a AND o.w = pt.k) RETURNING pt
UPDATE pt SET b = loc.b FROM o, loc WHERE pt.a = o.a AND o.w = loc.a RETURNING pt.a, pt.b
WITH u AS (UPDATE pt SET b = o.b FROM o WHERE pt.a = o.a RETURNING pt.a, o.b) SELECT a, u.b, o2.d FROM u JOIN o2 ON o2.w = u.a ORDER BY 1
\remote DELETE FROM r.p1 WHERE k = 1
DELETE FROM pt USING o, o2 WHERE pt.a = o.a AND o.w = o2.w AND o2.d = 'd2'
SELECT * FROM pt ORDER BY a, k
# inherited target
UPDATE root SET b = root.b || o.b FROM o WHERE root.id = o.a RETURNING root.id, root.b, o.b
UPDATE ONLY root SET b = o.b FROM o WHERE root.id = o.a RETURNING root.id, root.b
UPDATE c1 SET b = o.b, extra = o.w FROM o WHERE c1.id = o.a RETURNING c1.*, o.b
DELETE FROM root USING o, o2 WHERE root.id = o.a AND o.w = o2.w AND o2.d < 'd3' RETURNING root.*, o2.d
SELECT * FROM root ORDER BY id
# virtual columns in joins
SELECT v.a, v.v, v.w, o.b FROM v JOIN o ON v.a = o.a ORDER BY 1
SELECT o.a, v.v, v.w FROM o LEFT JOIN v ON v.w = o.a + 11 ORDER BY 1
SELECT o.a, v.v, v.w FROM v RIGHT JOIN o ON v.w = o.a + 11 AND v.v <> 'two!' WHERE o.a > 0 ORDER BY 1
SELECT o.a, v.a, v.v FROM o FULL JOIN v ON v.a = o.a + 1 ORDER BY 1, 2
SELECT o.a, v FROM o LEFT JOIN v ON v.a = o.a + 1 ORDER BY 1
SELECT o.a FROM o WHERE EXISTS (SELECT 1 FROM v WHERE v.v = 'none!' AND v.a = o.a)
SELECT v.v, count(*), sum(o.w) FROM v JOIN o ON v.a = o.a GROUP BY v.v ORDER BY v.v
SELECT x.v, y.w, o.b FROM v x, v y, o WHERE x.w = y.w AND y.a = o.a AND x.v < 'p' ORDER BY y.w
SELECT max(v.v) FROM o LEFT JOIN v ON v.a = o.a + 2
ANALYZE o
ANALYZE v
SELECT v.a, v.v, v.w, o.b FROM v JOIN o ON v.a = o.a ORDER BY 1
SELECT o.a, v.v, v.w FROM o LEFT JOIN v ON v.w = o.a + 11 ORDER BY 1
SELECT o.a, v.v, v.w FROM v RIGHT JOIN o ON v.w = o.a + 11 AND v.v <> 'two!' WHERE o.a > 0 ORDER BY 1
SELECT o.a, v.a, v.v FROM o FULL JOIN v ON v.a = o.a + 1 ORDER BY 1, 2
SELECT o.a, v FROM o LEFT JOIN v ON v.a = o.a + 1 ORDER BY 1
SELECT o.a FROM o WHERE EXISTS (SELECT 1 FROM v WHERE v.v = 'none!' AND v.a = o.a)
SELECT v.v, count(*), sum(o.w) FROM v JOIN o ON v.a = o.a GROUP BY v.v ORDER BY v.v
SELECT x.v, y.w, o.b FROM v x, v y, o WHERE x.w = y.w AND y.a = o.a AND x.v < 'p' ORDER BY y.w
SELECT max(v.v) FROM o LEFT JOIN v ON v.a = o.a + 2
SELECT v.a, o.b FROM v JOIN o ON v.w = o.a + 10
\plan SELECT v.a, o.b FROM v JOIN o ON v.w = o.a + 10
\plan SELECT v.v, count(*), sum(o.w) FROM v JOIN o ON v.a = o.a GROUP BY v.v ORDER BY v.v
UPDATE v SET s = o.b FROM o WHERE v.a = o.a AND v.w = 11 RETURNING v.v, v.w, o.b
UPDATE v SET s = v.v || o.b FROM o WHERE v.a = o.a AND o.a = 2 RETURNING v.*, o.a
UPDATE p1 SET b = v.v FROM v WHERE p1.k = v.a RETURNING p1.*, v.v
DELETE FROM v USING o WHERE v.a = o.a AND v.v = 'none!' RETURNING v.v, o.b
DELETE FROM v USING v x WHERE v.w = x.w AND x.v LIKE 'o1%' RETURNING v, x.v
SELECT * FROM v ORDER BY a

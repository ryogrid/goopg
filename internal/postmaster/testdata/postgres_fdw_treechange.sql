# setup
CREATE TABLE p (id int, k int, v text, n numeric) PARTITION BY RANGE (k)
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10)
CREATE FOREIGN TABLE f2 (v text, id int, k int, n numeric) SERVER s1 OPTIONS (schema_name 'r')
ALTER TABLE p ATTACH PARTITION f2 FOR VALUES FROM (10) TO (20)
CREATE TABLE p3 (n numeric, k int, junk int, v text, id int)
ALTER TABLE p3 DROP COLUMN junk
ALTER TABLE p ATTACH PARTITION p3 FOR VALUES FROM (20) TO (30)
CREATE FOREIGN TABLE f4 PARTITION OF p FOR VALUES FROM (30) TO (40) SERVER s1 OPTIONS (schema_name 'r')
INSERT INTO p SELECT g, g % 40, 'v' || g, g * 1.5 FROM generate_series(0, 79) g WHERE g % 40 < 10 OR g % 40 BETWEEN 20 AND 29
CREATE TABLE d (k int, w text)
INSERT INTO d SELECT g, 'w' || g FROM generate_series(0, 50, 5) g
ANALYZE p
ANALYZE d
CREATE VIEW state AS SELECT tableoid::regclass::text t, count(*), sum(id) sid, sum(k) sk, sum(n) sn, md5(string_agg(id || '/' || k || '/' || v || '/' || n, ',' ORDER BY id)) FROM p GROUP BY 1
SELECT * FROM state ORDER BY t
# plans
\plan UPDATE p SET v = v || 'x' WHERE id < 20
\plan UPDATE p SET n = random()
\plan DELETE FROM p WHERE k = 15
\plan DELETE FROM p WHERE k = 35 AND n > random()::numeric
\plan UPDATE p SET v = d.w FROM d WHERE d.k = p.k
\plan UPDATE p SET v = d.w FROM d WHERE d.k = p.k AND d.k = 25
\plan DELETE FROM p USING d WHERE d.k = p.k AND d.w <> 'w5'
\plan DELETE FROM p USING p q WHERE q.k = p.k AND q.id < 5
\plan SELECT v, id FROM p WHERE k = 15 AND n > 1
# simple
BEGIN
UPDATE p SET v = v || 'x' WHERE id < 20 RETURNING tableoid::regclass, *
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET n = n + k, v = 'q'
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
DELETE FROM p WHERE id % 3 = 0
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET v = 'n' WHERE false RETURNING *
UPDATE p SET v = 'n' WHERE k = 77
DELETE FROM p WHERE k IS NULL
ROLLBACK
BEGIN
DELETE FROM p
SELECT * FROM state ORDER BY t
ROLLBACK
# joins
BEGIN
UPDATE p SET v = d.w FROM d WHERE d.k = p.k RETURNING p.tableoid::regclass, p.*, d.*
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
DELETE FROM p USING d WHERE d.k = p.k RETURNING p.id, d.w, d
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET v = d.w FROM d RIGHT JOIN generate_series(1, 3) g ON g * 5 = d.k WHERE p.k = d.k OR p.id = g RETURNING p.id, g, d.w
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET v = q.v FROM p q WHERE q.id = p.id + 40 RETURNING p.id, p.v, q.id
ROLLBACK
# sublinks
BEGIN
UPDATE p SET (v, n) = (SELECT w, k FROM d WHERE d.k = p.k) WHERE id > 30 RETURNING id, v, n
ROLLBACK
BEGIN
DELETE FROM p WHERE EXISTS (SELECT 1 FROM d WHERE d.k = p.k) RETURNING id
ROLLBACK
BEGIN
UPDATE p SET v = (SELECT max(w) FROM d) WHERE k IN (SELECT k + 1 FROM d) RETURNING id, v
ROLLBACK
# old and new
BEGIN
UPDATE p SET v = v || 'x' WHERE k IN (5, 15, 25, 35) RETURNING old.*, new.v, old.tableoid::regclass, new.tableoid::regclass, old, new
ROLLBACK
BEGIN
DELETE FROM p WHERE k IN (5, 15, 25, 35) RETURNING old.*, new.v, old, new
ROLLBACK
# moved rows
BEGIN
UPDATE p SET k = k - 20 WHERE k >= 20 AND k < 30 RETURNING tableoid::regclass, *
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET k = 35 WHERE k = 25 RETURNING old.tableoid::regclass, new.tableoid::regclass, tableoid::regclass, *
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET k = 12 FROM d WHERE d.k = p.k AND d.k = 25
SELECT * FROM state ORDER BY t
ROLLBACK
BEGIN
UPDATE p SET k = k + 10 WHERE k < 10
ROLLBACK
BEGIN
UPDATE p1 SET k = 15 WHERE k = 6
ROLLBACK
# triggers
CREATE FUNCTION tr() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % % % old=% new=%', tg_table_name, tg_when, tg_level, tg_op, CASE WHEN tg_op <> 'INSERT' AND tg_level = 'ROW' THEN old::text END, CASE WHEN tg_op <> 'DELETE' AND tg_level = 'ROW' THEN new::text END; IF tg_level = 'STATEMENT' OR tg_when = 'AFTER' THEN RETURN NULL; END IF; IF tg_op = 'DELETE' THEN RETURN old; END IF; new.v := new.v || 'T'; RETURN new; END $$
CREATE TRIGGER b BEFORE UPDATE OR DELETE OR INSERT ON f2 FOR EACH ROW EXECUTE FUNCTION tr()
CREATE TRIGGER a AFTER UPDATE OR DELETE OR INSERT ON f2 FOR EACH ROW EXECUTE FUNCTION tr()
CREATE TRIGGER b3 BEFORE UPDATE OR DELETE OR INSERT ON p3 FOR EACH ROW EXECUTE FUNCTION tr()
CREATE TRIGGER s BEFORE UPDATE OR DELETE ON p FOR EACH STATEMENT EXECUTE FUNCTION tr()
CREATE TRIGGER sa AFTER UPDATE OR DELETE ON p FOR EACH STATEMENT EXECUTE FUNCTION tr()
\plan UPDATE p SET v = 'z' WHERE k IN (4, 14, 24, 34)
BEGIN
UPDATE p SET v = 'z' WHERE k IN (4, 14, 24, 34) RETURNING *
ROLLBACK
BEGIN
DELETE FROM p WHERE k IN (4, 14, 24, 34) RETURNING *
ROLLBACK
BEGIN
UPDATE p SET k = k + 10 WHERE k = 24 RETURNING *
ROLLBACK
DROP TRIGGER s ON p
DROP TRIGGER sa ON p
DROP TRIGGER b ON f2
DROP TRIGGER a ON f2
DROP TRIGGER b3 ON p3
# views
CREATE VIEW vw AS SELECT id AS i, v AS vv, k FROM p WHERE k < 35 WITH CHECK OPTION
BEGIN
UPDATE vw SET vv = 'c' WHERE i < 40 AND i % 10 = 4 RETURNING *
ROLLBACK
BEGIN
UPDATE vw SET k = 36 WHERE k = 34
ROLLBACK
BEGIN
DELETE FROM vw WHERE i % 10 = 4 RETURNING *
ROLLBACK
BEGIN
UPDATE vw SET vv = d.w FROM d WHERE d.k = vw.k RETURNING vw.*, d.k
ROLLBACK
# inheritance
CREATE TABLE ip (a int, b int)
INSERT INTO ip VALUES (1, 1), (2, 2)
CREATE FOREIGN TABLE ic (c text, b int, a int) INHERITS (ip) SERVER s1 OPTIONS (schema_name 'r')
CREATE TABLE il (z int) INHERITS (ip)
INSERT INTO il VALUES (1, 5, 9), (4, 4, 4)
\plan UPDATE ip SET b = b + 100
\plan DELETE FROM ip USING d WHERE d.k = ip.a
BEGIN
UPDATE ip SET b = b + 100 RETURNING tableoid::regclass, *
SELECT * FROM ic ORDER BY a
ROLLBACK
BEGIN
UPDATE ONLY ip SET b = b + 100 RETURNING *
ROLLBACK
BEGIN
DELETE FROM ip WHERE a = 1 RETURNING tableoid::regclass, ctid, *
ROLLBACK
BEGIN
UPDATE ip SET b = ip.b + x.b FROM ip x WHERE x.a = ip.a + 1 RETURNING ip.*, x.*
ROLLBACK
# errors
UPDATE p SET v = 1 / (k - 15)
UPDATE p SET id = 'abc'
BEGIN
DECLARE c CURSOR FOR SELECT * FROM p
UPDATE p SET n = 1 WHERE CURRENT OF c
ROLLBACK
# prepared
PREPARE q (int) AS UPDATE p SET n = $1 WHERE k = $1 RETURNING *
EXECUTE q(5)
EXECUTE q(15)
EXECUTE q(5)
EXECUTE q(15)
EXECUTE q(5)
EXECUTE q(15)
EXECUTE q(35)
EXECUTE q(99)
SELECT * FROM state ORDER BY t
# WITH
WITH u AS (UPDATE p SET n = 0 WHERE k = 15 RETURNING id, tableoid::regclass), x AS (DELETE FROM p WHERE k = 25 RETURNING id) SELECT * FROM u UNION ALL SELECT id, NULL FROM x ORDER BY 1
SELECT * FROM state ORDER BY t
# rows are changed while an index is read
CREATE TABLE big (k int, a int) PARTITION BY LIST (k)
CREATE TABLE big1 PARTITION OF big FOR VALUES IN (1)
CREATE FOREIGN TABLE big2 PARTITION OF big FOR VALUES IN (2) SERVER s1 OPTIONS (schema_name 'r', table_name 'big2')
INSERT INTO big SELECT 1, g FROM generate_series(1, 5000) g
CREATE INDEX ON big1 (a)
ANALYZE big1
SET enable_seqscan = off
SET enable_bitmapscan = off
UPDATE big SET a = a + 3 WHERE a BETWEEN 10 AND 4000
SELECT count(*), sum(a), max(a) FROM big

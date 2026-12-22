# settings
SET datestyle = 'Postgres, MDY'
SET timezone = 'America/Los_Angeles'
# joins without parentheses
CREATE TABLE a (c1 int, c2 int)
CREATE TABLE b (c1 int, c2 int)
CREATE TABLE u (c1 int, c2 int, c3 text, d timestamptz)
INSERT INTO a VALUES (1, 1), (2, 2)
INSERT INTO b VALUES (1, 5), (2, 6)
INSERT INTO u VALUES (1, 1), (2, 2, 'y')
INSERT INTO u VALUES (1, 1, 'x', '2020-01-01 00:00:00+00'), (2, 2, 'y', NULL), (3, 3, 'z', NULL)
SELECT * FROM a JOIN b JOIN u ON b.c1 = u.c1 ON a.c1 = b.c1 ORDER BY a.c1
SELECT * FROM a LEFT JOIN b CROSS JOIN u ON a.c1 = b.c1 AND u.c1 = 3 ORDER BY a.c1
UPDATE u SET c3 = 'q' FROM a JOIN b ON a.c1 = b.c1 WHERE u.c1 > 0 AND u.c2 = a.c1 RETURNING u.c1, a.*, b.*
DELETE FROM u USING a LEFT JOIN b ON a.c1 = b.c1 WHERE u.c1 > 1 AND u.c2 = a.c1 RETURNING 100
SELECT substring('abcdef' FOR 3), substring('abcdef' FOR 3 FROM 2)
SELECT 1 2 3
FOO BAR
# RETURNING old, new
INSERT INTO u VALUES (5, 1, 'x', '2020-01-01') RETURNING old, new, old.*, new.*, old.ctid IS NULL, new.ctid = u.ctid
INSERT INTO u VALUES (6, 2, 'x') RETURNING old IS NULL, new.c1 + 1, coalesce(old.c1, -1), (SELECT new.c1 + max(c1) FROM a)
UPDATE u SET c3 = c3 || 'w' RETURNING old.*, new.*, old, new, old.ctid = new.ctid, u.ctid = new.ctid
UPDATE u SET c3 = c3 || 'w' FROM a WHERE a.c1 = u.c2 RETURNING old.c3, new.c3, a.*, u
UPDATE u SET c3 = c3 || 'w' FROM a old WHERE old.c1 = u.c2 RETURNING old.*, new.c3
UPDATE u SET c2 = 5 RETURNING 1 / (c1 - 5)
UPDATE u SET c2 = 5 RETURNING old.nope
DELETE FROM u WHERE c1 = 5 RETURNING old.c1, new.c2, old, new, c3, old.ctid = u.ctid
CREATE TABLE k (id int PRIMARY KEY, v text)
INSERT INTO k VALUES (1, 'a')
INSERT INTO k VALUES (1, 'b'), (2, 'c') ON CONFLICT (id) DO UPDATE SET v = excluded.v || k.v RETURNING old, new, old.v, new.v, v
CREATE VIEW kv AS SELECT v AS vv, id AS ii FROM k
INSERT INTO kv VALUES ('n', 9) RETURNING *, kv, old, new, new.ii
UPDATE kv SET vv = 'z' WHERE ii = 1 RETURNING *, kv, old, new, old.vv, new.*
DELETE FROM kv WHERE ii = 9 RETURNING *, kv, old, new, old.ii
CREATE TABLE oldcol (old int, z int)
INSERT INTO oldcol VALUES (4, 5) RETURNING old, new, old.z
CREATE TABLE old (x int)
INSERT INTO old VALUES (1) RETURNING old, new, old.x
# RETURNING of partitions and children in another column order
CREATE TABLE p (a int, b text) PARTITION BY LIST (a)
CREATE TABLE p1 (b text, a int)
ALTER TABLE p ATTACH PARTITION p1 FOR VALUES IN (1)
CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2)
INSERT INTO p VALUES (1, 'one'), (2, 'two') RETURNING new, old, new.b, tableoid::regclass
UPDATE p SET a = 3 - a RETURNING *, old, new, old.b, new.a, tableoid::regclass
UPDATE p SET b = b || '!' RETURNING *, old, new, tableoid::regclass
UPDATE p SET b = b || '!' FROM a WHERE a.c1 = p.a RETURNING old, new, old.b, new.a, a.*, p.tableoid::regclass
DELETE FROM p RETURNING *, old, new, old.b, tableoid::regclass
CREATE TABLE i0 (a int, b text)
CREATE TABLE i1 (z int) INHERITS (i0)
ALTER TABLE i0 ADD c int
INSERT INTO i1 VALUES (1, 'b', 3, 4)
INSERT INTO i0 VALUES (7, 'c', 9)
UPDATE i0 SET a = a + 1 RETURNING old, new, old.c, new.c, tableoid::regclass
UPDATE i0 SET a = a + 1 FROM a WHERE c1 = 1 RETURNING old, new, old.c, new.c, i0.tableoid::regclass
CREATE FUNCTION show_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.b := format('%s %s %s', OLD, OLD.z, TG_NARGS); RETURN NEW; END $$
CREATE TRIGGER t BEFORE UPDATE ON i1 FOR EACH ROW EXECUTE FUNCTION show_row('x', 'y')
UPDATE i0 SET a = a + 1 RETURNING old, new
DELETE FROM i0 RETURNING old, new, old.c, new.c, tableoid::regclass
# messages and output functions
CREATE TABLE mm (a int, b int)
CREATE TABLE mc (b int, a int) INHERITS (mm)
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % % % %', TG_RELID::regclass, TG_TABLE_SCHEMA, TG_TABLE_NAME, TG_NARGS, TG_ARGV[1]; RETURN NEW; END $$
CREATE TRIGGER t BEFORE INSERT ON mm FOR EACH ROW EXECUTE FUNCTION tg('x', 'y')
INSERT INTO mm VALUES (1, 2) RETURNING tableoid::regclass, mm, row(1.50, true, date '2020-02-03', timestamp '2020-02-03 04:05:06', 'a b')
CREATE TABLE rc (r regclass, t regtype)
INSERT INTO rc VALUES ('mm', 'int4'), ('no', 'int4')
INSERT INTO rc VALUES ('mm', 'int4') RETURNING *, rc
SELECT row(a), a::text, array_agg(a) FROM (VALUES (timestamp '2020-02-03 04:05:06')) v(a) GROUP BY a
# ctid beside a join in parentheses
CREATE TABLE j1 (a int, b int)
CREATE TABLE j2 (c int, d int)
CREATE TABLE j3 (e int, f int)
INSERT INTO j1 VALUES (1, 1), (2, 2)
INSERT INTO j2 VALUES (1, 1), (2, 2)
INSERT INTO j3 VALUES (1, 1), (2, 2)
SELECT j1.ctid, j2.ctid, j3.ctid, * FROM j1 JOIN (j2 JOIN j3 ON c = e) ON b = c ORDER BY a
SELECT j1.ctid, * FROM j1 JOIN (j2 JOIN j3 ON c = e) ON b = c ORDER BY a FOR UPDATE OF j1
SELECT a, j2.ctid, x.ctid FROM j1 LEFT JOIN (j2 CROSS JOIN (j3 JOIN j2 x ON true)) ON b = j2.c WHERE x.ctid = '(0,1)' ORDER BY a, e
SELECT x.ctid, y.ctid, * FROM j1 x, j1 y WHERE x.a = y.b ORDER BY x.a FOR UPDATE
UPDATE j1 SET b = 1 FROM j2 JOIN j3 ON c = e WHERE b = c AND a = 1 RETURNING j3.ctid, j2.ctid, j1.ctid
DELETE FROM j1 USING j2 JOIN j3 ON c = e WHERE b = c AND a = 2 RETURNING j3.ctid, j2.ctid, j1.ctid

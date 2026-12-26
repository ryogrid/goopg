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
# a locking clause over a subquery or a view
SELECT j3.e, s.a, s.b FROM j3 JOIN (SELECT x.e AS a, y.e AS b FROM (SELECT e FROM j3 WHERE e < 2) x FULL JOIN (SELECT e FROM j3 WHERE e > 0) y ON x.e = y.e) s ON true ORDER BY 1, 2, 3 FOR UPDATE OF j3
SELECT * FROM (SELECT a FROM j1 WHERE a < 9 FOR SHARE) s FOR UPDATE
# row triggers of a partition, for rows inserted into its parent
CREATE FUNCTION addb() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.b = 0 THEN RETURN NULL; END IF; NEW.b := NEW.b + 100; IF NEW.b = 109 THEN NEW.a := 'two'; END IF; RETURN NEW; END $$
CREATE TABLE seen (what text)
CREATE FUNCTION saw() RETURNS trigger LANGUAGE plpgsql AS $$ DECLARE r text := TG_RELID::regclass; BEGIN INSERT INTO seen VALUES (r || NEW); RETURN NULL; END $$
CREATE TABLE q (a text, b int) PARTITION BY LIST (a)
CREATE TABLE q1 PARTITION OF q FOR VALUES IN ('one')
CREATE TABLE q2 (b int, a text)
ALTER TABLE q ATTACH PARTITION q2 FOR VALUES IN ('two')
CREATE TRIGGER t BEFORE INSERT ON q1 FOR EACH ROW EXECUTE FUNCTION addb()
CREATE TRIGGER t BEFORE INSERT ON q2 FOR EACH ROW EXECUTE FUNCTION addb()
CREATE TRIGGER u AFTER INSERT ON q2 FOR EACH ROW EXECUTE FUNCTION saw()
INSERT INTO q VALUES ('one', 1), ('two', 2), ('two', 0) RETURNING tableoid::regclass, *
INSERT INTO q VALUES ('one', 9)
SELECT * FROM q ORDER BY b
SELECT * FROM seen
CREATE TRIGGER d BEFORE DELETE ON q1 FOR EACH ROW EXECUTE FUNCTION saw()
DELETE FROM q1 RETURNING *
CREATE SCHEMA other
CREATE TABLE other.tr (a int)
INSERT INTO other.tr VALUES (1)
SET search_path = other, public
TRUNCATE tr
SELECT count(*) FROM tr
RESET search_path
# names, positions and operators
CREATE TABLE nm ("C 1" int UNIQUE, b int)
INSERT INTO nm VALUES (1, 2), (2, 3)
INSERT INTO nm VALUES (1, 2)
SELECT count(b), b AS x, 5 AS y FROM nm GROUP BY 2, y ORDER BY 2
SELECT b, rank(b) WITHIN GROUP (ORDER BY b) FROM nm GROUP BY b HAVING b = 2
SELECT (SELECT max(b) FROM nm) FROM nm
SELECT (SELECT count(*) FILTER (WHERE o <> 0) FROM (VALUES (1)) t(i)) FROM (VALUES (2), (3)) u(o)
SELECT (SELECT sum(o) FROM (VALUES (1)) t(i)) FROM (VALUES (2), (3)) u(o)
SELECT (SELECT sum(i) FROM (VALUES (1), (o)) t(i)) FROM (VALUES (2), (3)) u(o)
SELECT (SELECT sum(u.o) FROM (SELECT 1 AS i) t) FROM (VALUES (2), (3)) u(o)
WITH w(i) AS (VALUES (1), (2)) SELECT (SELECT sum(i) FROM w) FROM (VALUES (2), (3)) u(i)
SELECT (SELECT sum(o) FROM generate_series(1, 1) g) FROM (VALUES (2), (3)) u(o)
SELECT nm.* FROM nm, nm x JOIN nm y ON (x.b = (SELECT b FROM nm z WHERE z.b = y.b)) WHERE nm.b = x.b ORDER BY 1 FOR UPDATE OF nm
UPDATE nm SET b = nm.b + 10 FROM nm x JOIN nm y ON (x.b = (SELECT b FROM nm z WHERE z.b = y.b)) WHERE nm.b = x.b RETURNING nm.*
DELETE FROM nm USING nm x JOIN nm y ON (x.b = (SELECT b FROM nm z WHERE z.b = y.b)) WHERE nm.b = x.b AND false
UPDATE nm SET b = b - 10
SELECT DISTINCT (SELECT count(*) FILTER (WHERE n.b = 2) FROM nm WHERE b = 3) FROM nm n ORDER BY 1
SELECT b FROM nm WHERE b LIKE '1'
SELECT pg_terminate_backend(0, -1)
# which rows a locking clause over a subquery locks; the server gives up waiting
ALTER SERVER s1 OPTIONS (ADD options '-c lock_timeout=200')
CREATE TABLE lk (a int, b int)
INSERT INTO lk VALUES (1, 1), (2, 2)
CREATE VIEW vlk AS SELECT * FROM lk WHERE b < 2
CREATE FOREIGN TABLE flk (a int, b int) SERVER s1 OPTIONS (table_name 'lk')
BEGIN
SELECT * FROM (SELECT * FROM (SELECT a FROM lk WHERE b < 2) x) s FOR UPDATE
SELECT * FROM flk WHERE a = 2 FOR UPDATE
SELECT * FROM flk WHERE a = 1 FOR UPDATE
ROLLBACK
BEGIN
SELECT * FROM vlk FOR SHARE
SELECT * FROM flk WHERE a = 1 FOR SHARE
SELECT * FROM flk WHERE a = 1 FOR UPDATE
ROLLBACK
BEGIN
SELECT j3.e, s.a FROM j3, (SELECT a FROM lk WHERE b < 2) s WHERE j3.e = 1 FOR UPDATE OF j3
SELECT * FROM flk WHERE a = 1 FOR UPDATE
ROLLBACK
# a trigger that keeps the row
CREATE FUNCTION keep() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.a = 1 THEN RETURN NULL; END IF; RETURN OLD; END $$
CREATE TRIGGER t BEFORE DELETE ON flk FOR EACH ROW EXECUTE FUNCTION keep()
DELETE FROM flk RETURNING a
SELECT * FROM lk
# rows moved into a foreign partition that the condition excludes
CREATE TABLE mr (a int, b text)
CREATE TABLE m (a int, b text) PARTITION BY LIST (a)
CREATE FOREIGN TABLE m1 PARTITION OF m FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'mr')
CREATE TABLE m2 PARTITION OF m FOR VALUES IN (2)
INSERT INTO m VALUES (2, 'x'), (2, 'y')
UPDATE m t SET a = 1 FROM (VALUES (1), (2)) s(a) WHERE t.a = s.a AND s.a = 2 RETURNING t.*
SELECT tableoid::regclass, * FROM m ORDER BY b
INSERT INTO m VALUES (2, 'z')
UPDATE m t SET a = 1 FROM (VALUES (1), (2)) s(a) WHERE t.a = s.a AND s.a > 1
# errors of COPY FROM
CREATE TABLE cp (a int2 NOT NULL, b bool, d date, n numeric, u int UNIQUE CHECK (u <> 9))
\copy cp FROM STDIN | 1	t	2020-01-01	1.5	1 | 70000	t	2020-01-01	1.5	2
\copy cp FROM STDIN | 1	t	2020-02-31	1.5	1
\copy cp (a, b) FROM STDIN | 1	of | 2	maybe
\copy cp (a, n) FROM STDIN | 0x1F	1 | 2	1,5
\copy cp (a, n) FROM STDIN | 1
\copy cp (a, n) FROM STDIN | 1	2	3
\copy cp (a, u) FROM STDIN | \N	2
\copy cp (a, u) FROM STDIN | 1	2 | 1	9
\copy cp (a, u) FROM STDIN | 1	2 | 1	2
SELECT count(*) FROM cp
# privileges and dependent objects
CREATE ROLE owned1
GRANT SELECT ON cp TO owned1
GRANT UPDATE (b) ON cp TO owned1
GRANT USAGE ON SCHEMA public TO owned1
DROP OWNED BY owned1
DROP ROLE owned1
SELECT relacl FROM pg_class WHERE relname = 'cp'
CREATE VIEW stars AS SELECT * FROM cp WHERE a < 3 AND (u + 1) * 2 > 5 OR b
ALTER TABLE cp ADD COLUMN z int
SELECT pg_get_viewdef('stars'::regclass), pg_get_viewdef('stars'::regclass, true)
CREATE FUNCTION least_accum(anyelement, VARIADIC anyarray) RETURNS anyelement LANGUAGE sql AS 'SELECT least($1, min($2[i])) FROM generate_subscripts($2, 1) g(i)'
CREATE AGGREGATE least_agg (VARIADIC items anyarray) (stype = anyelement, sfunc = least_accum)
DROP AGGREGATE least_agg (VARIADIC items anyarray)
CREATE TABLE "Q t" ("Up" int, "end" int)
EXPLAIN (VERBOSE, COSTS OFF) SELECT "Up" FROM "Q t" "A" WHERE "end" = 1
# errors in the arguments of a function
CREATE TABLE fa (a int, s text)
INSERT INTO fa VALUES (0, 'x')
SELECT length((1 / a)::text) FROM fa
SELECT a FROM fa WHERE upper((1 / a)::text) IS NULL
SELECT abs(1 / a), lower(s) FROM fa
SELECT substr(s, 1 / a) FROM fa
SELECT md5((1 / a)::text) FROM fa
SELECT left(s, 1 / a) FROM fa
SELECT initcap((s::int)::text) FROM fa
# expressions of columns
CREATE TABLE ge (a int, b int GENERATED ALWAYS AS ((a * 2)) STORED, c int DEFAULT (3 + 1) * 2, d int DEFAULT 7)
SELECT adnum, pg_get_expr(adbin, adrelid, true) FROM pg_attrdef WHERE adrelid = 'ge'::regclass ORDER BY 1
SELECT lpad(s, 5, (1 / a)::text) FROM fa
SELECT replace(s, 'x', (1 / a)::text) FROM fa
SELECT concat(s, 1 / a), concat_ws(',', s, 1 / a) FROM fa
SELECT round(1.5, 1 / a) FROM fa
SELECT array_append(ARRAY[1], 1 / a) FROM fa
SELECT array_agg(s ORDER BY 1 / a) FROM fa
SELECT position('x' in (1 / a)::text), trim(both (1 / a)::text from s) FROM fa
CREATE TYPE mood AS ENUM ('sad', 'ok')
CREATE TABLE ec ("Id" int PRIMARY KEY, m mood, f float8, v varchar(5))
INSERT INTO ec SELECT i FROM generate_series(1, 2000) i
ANALYZE ec
EXPLAIN (COSTS OFF) SELECT * FROM ec WHERE "Id" = 3
EXPLAIN (COSTS OFF) SELECT * FROM ec WHERE m > 'sad' AND f <= 1
EXPLAIN (COSTS OFF) SELECT * FROM ec WHERE v COLLATE "C" = 'x'
EXPLAIN (COSTS OFF) SELECT * FROM ec WHERE CASE "Id" WHEN 1 THEN true ELSE f < 2.5 END
EXPLAIN (COSTS OFF) SELECT * FROM ec ORDER BY v COLLATE "POSIX"
EXPLAIN (COSTS OFF) SELECT 1 FROM ec WHERE current_user = session_user

# setup
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')
CREATE FOREIGN TABLE t (a int NOT NULL, b text OPTIONS (column_name 'B col'), c numeric(10,2) CHECK (c > 0), d timestamptz) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE t2 (a int, b text, c int) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE types (id int, b bool, i8 bigint, f8 float8, n numeric, ch char(5), vc varchar(4), ba bytea, dd date, ts timestamp, iv interval, ia int[], ta text[], jb jsonb, u uuid, e mood) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE gen (a int, b int GENERATED ALWAYS AS (a * 2) STORED) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE trg (a int, b text) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE uq (a int, b text) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE batch (a int, b text) SERVER s1 OPTIONS (schema_name 'r', batch_size '3')
CREATE FOREIGN TABLE bad (a int, b int) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE fnone () SERVER s1 OPTIONS (schema_name 'r', table_name 'none')
CREATE TABLE loc (a int, b text)
INSERT INTO loc VALUES (1, 'one'), (2, 'two'), (3, 'three')
CREATE FUNCTION localf(int) RETURNS int LANGUAGE plpgsql AS 'BEGIN RETURN $1 + 1; END'
# insert
INSERT INTO t (a, b, c) VALUES (1, 'x', 1.234)
INSERT INTO t (a) VALUES (2)
INSERT INTO t (a, c, d) VALUES (3, 3, '2024-02-03 04:05:06+00'), (4, 4, NULL)
INSERT INTO t VALUES (5, 'five', 5) RETURNING a, b, c, d
INSERT INTO t VALUES (6, 'six', 6) RETURNING *, ctid, a + 1 AS n
INSERT INTO t VALUES (7, 'seven', 7) RETURNING 1
INSERT INTO t VALUES (8, 'eight', 8) RETURNING tableoid::regclass, upper(b)
INSERT INTO t AS x VALUES (9, 'nine', 9) RETURNING x.a, localf(x.a)
SELECT * FROM t ORDER BY a
\sql INSERT INTO t (a, b, c) VALUES (1, 'x', 1.234)
\sql INSERT INTO t VALUES (5, 'five', 5) RETURNING a, b
\sql INSERT INTO t AS x SELECT a FROM loc
\sql INSERT INTO t (a) VALUES (1) ON CONFLICT DO NOTHING
EXPLAIN INSERT INTO t (a) VALUES (1)
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO t (a, b) VALUES (1, 'x') RETURNING a
EXPLAIN (COSTS OFF) INSERT INTO t AS tt (a, b) VALUES (1, 'x') RETURNING a
# insert errors
INSERT INTO t (a) VALUES (1)
INSERT INTO t (a, c) VALUES (20, 1000)
INSERT INTO t (a, c) VALUES (21, -1)
INSERT INTO t (b) VALUES ('no key')
INSERT INTO t (a) VALUES (1) ON CONFLICT DO NOTHING
INSERT INTO t (a) VALUES (1), (30) ON CONFLICT DO NOTHING RETURNING a
INSERT INTO t (a) VALUES (1) ON CONFLICT (a) DO NOTHING
INSERT INTO t (a) VALUES (1) ON CONFLICT (a) DO UPDATE SET b = 'y'
INSERT INTO t (a) VALUES (99999999999)
INSERT INTO t (a, c) VALUES (22, 123456789012)
INSERT INTO t (nosuch) VALUES (1)
MERGE INTO t USING loc ON t.a = loc.a WHEN MATCHED THEN DELETE
# types
INSERT INTO types VALUES (1, true, 9007199254740993, 0.1, 1.50, 'ab', 'abcd', '\x00ff', '2024-02-29', '2024-02-29 12:34:56.789', '1 year 2 mons -3 days 04:05:06.7', '{1,NULL,3}', '{"a b",NULL,"c\"d"}', '{"k": [1, 2]}', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'ok')
INSERT INTO types (id, f8, n, dd, ts) VALUES (2, 'NaN', 'NaN', 'infinity', '-infinity') RETURNING *
INSERT INTO types (id) VALUES (3) RETURNING *
SELECT * FROM types ORDER BY id
SET datestyle = 'German'
SET extra_float_digits = 0
SET intervalstyle = 'postgres'
UPDATE types SET dd = '29.02.2020', f8 = 1.0 / 3 WHERE id = 1 RETURNING dd, f8
UPDATE types SET dd = '29.02.2020', f8 = localf(2) / 3.0 WHERE id = 1 RETURNING dd, f8
RESET datestyle
RESET extra_float_digits
UPDATE types SET ch = 'abcdef' WHERE id = 1
UPDATE types SET vc = 'abcdef' WHERE id = 1
UPDATE types SET vc = 'abcd  ' WHERE id = 1 RETURNING vc
UPDATE types SET e = 'sad', ia = ia || 4, jb = jb || '{"z": 1}' WHERE id = 1 RETURNING e, ia, jb
UPDATE types SET e = NULL, b = NULL, ta = '{}' WHERE id = 1 RETURNING e, b, ta
UPDATE types SET i8 = '12', n = i8 WHERE id = 1 RETURNING i8, n
DELETE FROM types RETURNING id
# generated
INSERT INTO gen (a) VALUES (1), (2) RETURNING *
INSERT INTO gen VALUES (3, DEFAULT)
INSERT INTO gen VALUES (3, 4)
UPDATE gen SET a = 10 WHERE a = 1 RETURNING *
UPDATE gen SET a = localf(a) WHERE a = 2
\sql UPDATE gen SET a = 10 WHERE a = 1
\sql INSERT INTO gen (a) VALUES (1)
SELECT * FROM gen ORDER BY a
# defaults
ALTER FOREIGN TABLE t2 ALTER b SET DEFAULT 'local default'
INSERT INTO t2 (a) VALUES (50) RETURNING *
INSERT INTO t2 DEFAULT VALUES RETURNING *
UPDATE t2 SET b = DEFAULT WHERE a = 1 RETURNING *
DELETE FROM t2 WHERE a IS NULL OR a = 50
ALTER FOREIGN TABLE t2 ALTER b DROP DEFAULT
INSERT INTO fnone DEFAULT VALUES
# direct modify
\sql UPDATE t2 SET b = b || 'u', c = c + 1 WHERE a < 3
UPDATE t2 SET b = b || 'u', c = c + 1 WHERE a < 3
UPDATE t2 SET c = 7 WHERE a = 3 RETURNING *
UPDATE t2 SET c = 8 WHERE a = 3 RETURNING 1
UPDATE t2 SET c = 8 WHERE a = 3 RETURNING localf(a), b
UPDATE t2 SET c = 0 WHERE a = 1000
\sql UPDATE t2 SET c = 7 WHERE a = 3 RETURNING *
\sql UPDATE t2 AS z SET c = z.c + 1 WHERE z.a = 3 RETURNING z.b
\sql DELETE FROM t2 WHERE a = 9 RETURNING a
DELETE FROM t2 WHERE a = 9 RETURNING a
DELETE FROM t2 WHERE a = 9
\sql DELETE FROM t2
\sql UPDATE t2 SET b = NULL
\sql UPDATE t2 SET c = c / 2.0 WHERE a = 1
UPDATE t2 SET c = c / 2.0 WHERE a = 1 RETURNING c
\sql UPDATE t2 SET b = c WHERE a = 1
\sql UPDATE t2 SET c = 1 WHERE a = 1 AND false
UPDATE t2 SET c = 1 WHERE a = 1 AND false
\sql UPDATE t2 SET (b, c) = ('q', 3) WHERE a = 1
UPDATE t2 SET (b, c) = ('q', 3) WHERE a = 1 RETURNING *
UPDATE t2 SET c = 1 / 0 WHERE a = 2
UPDATE t2 SET c = c / (a - 2) WHERE a = 2
UPDATE t2 SET b = current_user WHERE a = 2 RETURNING b = current_user
EXPLAIN (ANALYZE, VERBOSE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) UPDATE t2 SET c = 5 WHERE a IN (2, 3)
EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) DELETE FROM t2 WHERE a = 8 RETURNING a
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM t2 WHERE a = 8 RETURNING a
SELECT * FROM t2 ORDER BY a
# not direct
\sql UPDATE t2 SET c = localf(c) WHERE a = 2
UPDATE t2 SET c = localf(c) WHERE a = 2 RETURNING *
\sql UPDATE t2 SET c = 1 WHERE localf(a) = 3
UPDATE t2 SET c = 1 WHERE localf(a) = 3
\sql DELETE FROM t2 WHERE localf(a) = 8
DELETE FROM t2 WHERE localf(a) = 8 RETURNING *
\sql DELETE FROM t2 WHERE localf(a) = 100 RETURNING b
UPDATE t2 SET c = c + 1 WHERE localf(a) > 3
UPDATE t2 SET c = c + 1 WHERE localf(a) > 6 RETURNING a, c, ctid
UPDATE t2 SET c = localf(c) WHERE a = 100 RETURNING tableoid::regclass, *
EXPLAIN (VERBOSE, COSTS OFF) UPDATE t2 SET c = 1 WHERE localf(a) = 3 RETURNING a
SELECT * FROM t2 ORDER BY a
# joins
UPDATE t2 SET b = loc.b FROM loc WHERE t2.a = loc.a
UPDATE t2 SET b = loc.b || '2' FROM loc WHERE t2.a = loc.a AND loc.a < 3 RETURNING t2.*, loc.*
\sql UPDATE t2 SET b = loc.b FROM loc WHERE t2.a = loc.a
DELETE FROM t2 USING loc WHERE t2.a = loc.a AND loc.b = 'three' RETURNING t2.a, loc.b
UPDATE loc SET b = t2.b FROM t2 WHERE t2.a = loc.a RETURNING *
DELETE FROM loc USING t2 WHERE t2.a = loc.a AND t2.a = 2
UPDATE t2 SET c = (SELECT max(a) FROM loc) WHERE a = 1 RETURNING *
UPDATE t2 SET (b, c) = (SELECT b, a FROM loc WHERE loc.a = t2.a) WHERE a IN (1, 2) RETURNING *
UPDATE t2 SET c = 3 WHERE a IN (SELECT a FROM loc)
DELETE FROM t2 WHERE EXISTS (SELECT 1 FROM loc WHERE loc.a = t2.a) RETURNING *
WITH u AS (UPDATE t2 SET c = c + 10 WHERE a = 5 RETURNING a, c) SELECT * FROM u
WITH i AS (INSERT INTO t2 VALUES (60, 'cte', 1) RETURNING a) SELECT * FROM i
WITH s AS MATERIALIZED (SELECT 60 AS k) DELETE FROM t2 USING s WHERE a = s.k RETURNING a
SELECT * FROM t2 ORDER BY a
# same server
INSERT INTO t2 SELECT a + 200, b, c FROM t2 WHERE a < 100
INSERT INTO t2 SELECT a + 1000, b, c FROM t2 WHERE a > 200 RETURNING a
DELETE FROM t2 WHERE a > 200
\sql INSERT INTO t2 SELECT a + 200, b, c FROM t2 WHERE a < 100
# local triggers
CREATE FUNCTION trow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % % old % new %', TG_WHEN, TG_OP, TG_LEVEL, OLD, NEW; IF TG_OP = 'DELETE' THEN RETURN OLD; END IF; RETURN NEW; END $$
CREATE FUNCTION tmod() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.a = 13 THEN RETURN NULL; END IF; NEW.b := NEW.b || '!'; RETURN NEW; END $$
CREATE FUNCTION tst() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % %', TG_WHEN, TG_OP, TG_LEVEL; RETURN NULL; END $$
INSERT INTO trg VALUES (1, 'a'), (-1, 'skipped') RETURNING *
INSERT INTO trg VALUES (-1, 'skipped')
CREATE TRIGGER s1 BEFORE INSERT OR UPDATE OR DELETE ON trg FOR EACH STATEMENT EXECUTE FUNCTION tst()
CREATE TRIGGER s2 AFTER INSERT OR UPDATE OR DELETE ON trg FOR EACH STATEMENT EXECUTE FUNCTION tst()
\sql UPDATE trg SET b = 'z' WHERE a = 1
UPDATE trg SET b = 'z' WHERE a = 1
CREATE TRIGGER ar AFTER INSERT OR UPDATE OR DELETE ON trg FOR EACH ROW EXECUTE FUNCTION trow()
INSERT INTO trg VALUES (2, 'two'), (3, 'three')
\sql INSERT INTO trg VALUES (2, 'two')
\sql UPDATE trg SET b = 'y' WHERE a = 1
\sql DELETE FROM trg WHERE a = 1
UPDATE trg SET b = 'y' WHERE a = 1 RETURNING b
UPDATE trg SET a = -5 WHERE a = 1
DELETE FROM trg WHERE a = 2
DROP TRIGGER ar ON trg
CREATE TRIGGER b1 BEFORE INSERT OR UPDATE ON trg FOR EACH ROW EXECUTE FUNCTION tmod()
CREATE TRIGGER b2 BEFORE INSERT OR UPDATE OR DELETE ON trg FOR EACH ROW EXECUTE FUNCTION trow()
INSERT INTO trg VALUES (12, 'n'), (13, 'gone'), (14, 'm') RETURNING *
\sql UPDATE trg SET a = 15 WHERE a = 14
UPDATE trg SET a = 15 WHERE a = 14 RETURNING *
UPDATE trg SET a = 13 WHERE a = 15
DELETE FROM trg WHERE a = 15 RETURNING *
SELECT * FROM trg ORDER BY a
# batch
\sql INSERT INTO batch SELECT g, 'b' FROM generate_series(1, 7) g
INSERT INTO batch SELECT g, 'b' FROM generate_series(1, 7) g
INSERT INTO batch SELECT g, 'c' FROM generate_series(1, 6) g
INSERT INTO batch SELECT g, 'c' FROM generate_series(1, 2) g
INSERT INTO batch SELECT g, 'r' FROM generate_series(1, 4) g RETURNING a
\sql INSERT INTO batch VALUES (1, 'x') RETURNING a
INSERT INTO batch SELECT g, 'n' FROM generate_series(1, 0) g
INSERT INTO batch (a) SELECT g FROM generate_series(1, 4) g ON CONFLICT DO NOTHING
INSERT INTO batch SELECT a + 100, b FROM batch WHERE b = 'b'
SELECT count(*), sum(a) FROM batch
ALTER SERVER s1 OPTIONS (ADD batch_size '2')
\sql INSERT INTO uq VALUES (1, 'x')
INSERT INTO uq VALUES (1, 'x'), (2, 'y'), (1, 'z') ON CONFLICT DO NOTHING
INSERT INTO uq VALUES (3, 'x'), (1, 'y'), (4, 'z')
INSERT INTO batch SELECT 10 / (3 - g), 'e' FROM generate_series(1, 7) g
\sql INSERT INTO trg VALUES (1, 'x')
ALTER SERVER s1 OPTIONS (DROP batch_size)
CREATE FOREIGN TABLE wide (a int, b text, c int) SERVER s1 OPTIONS (schema_name 'r', table_name 't2', batch_size '100000')
\sql INSERT INTO wide VALUES (1)
# views
CREATE VIEW v AS SELECT a AS va, b AS vb, c FROM t2 WHERE a > 4
CREATE VIEW vc AS SELECT a, b, c FROM t2 WHERE a > 4 WITH CHECK OPTION
\sql UPDATE v SET vb = 'v' WHERE va = 5
UPDATE v SET vb = 'v' WHERE va = 5 RETURNING *
UPDATE v SET vb = 'v' WHERE va = 1
\sql UPDATE v x SET vb = 'v' WHERE x.va = 5
\sql UPDATE v t2 SET vb = 'v' WHERE localf(va) = 6
INSERT INTO v VALUES (3, 'below', 1) RETURNING *
DELETE FROM v WHERE va = 3
DELETE FROM v WHERE c = 1 RETURNING va
\sql INSERT INTO vc VALUES (3, 'below', 1)
INSERT INTO vc VALUES (3, 'below', 1)
INSERT INTO vc VALUES (70, 'above', 1)
\sql UPDATE vc SET a = 1 WHERE a = 70
UPDATE vc SET a = 1 WHERE a = 70
UPDATE vc SET b = 'fine' WHERE a = 70 RETURNING *
DELETE FROM vc WHERE a = 70
SELECT * FROM t2 ORDER BY a
CREATE FOREIGN TABLE rv (a int, b text, c int) SERVER s1 OPTIONS (schema_name 'r', table_name 'v')
CREATE VIEW vrv AS SELECT * FROM rv WHERE a > 0 WITH CHECK OPTION
INSERT INTO rv VALUES (80, 'rv', 2)
INSERT INTO rv VALUES (80, 'rv', 1)
INSERT INTO vrv VALUES (-1, 'rv', 1)
DELETE FROM rv WHERE a = 80
# names and errors
INSERT INTO t2 VALUES (300, '00120', 1), (301, ' 7e1', 2) RETURNING b
UPDATE t2 SET b = '0' || b WHERE localf(a) > 300 RETURNING b
UPDATE t2 SET c = l.x FROM LATERAL (SELECT t2.a + 1 AS x) l
UPDATE t2 SET c = g FROM generate_series(1, 2) g WHERE g = t2.a AND false
UPDATE t2 SET c = max(a)
UPDATE t2 SET c = 1 RETURNING max(a)
UPDATE t2 SET c = 1 WHERE max(a) = 1
DELETE FROM t2 WHERE max(a) = 1
UPDATE t2 SET c = row_number() OVER ()
UPDATE t2 x SET c = 1 FROM t2 x WHERE x.a = 1
UPDATE t2 SET c = o.a FROM t2 AS o WHERE t2.a = o.a AND o.a > 299 RETURNING t2.a, t2.c, o.a, o.c
UPDATE v SET vb = t2.b || 'x' FROM t2 WHERE v.va = t2.a AND t2.a = 300 RETURNING t2.a, v.va, vb, t2.b
DELETE FROM v USING t2 WHERE v.va = t2.a AND t2.a = 301 RETURNING v.*, t2.b
UPDATE t2 SET nosuch = 1
UPDATE t2 SET c = nosuch
UPDATE t2 SET c = 1, c = 2
UPDATE t2 SET c = 'x'
UPDATE t2 SET c = b
UPDATE t2 SET c = 1 WHERE nosuch = 1
UPDATE t2 x SET c = 1 WHERE t2.a = 1
UPDATE t2 SET c = 1 RETURNING nosuch
DELETE FROM t2 RETURNING nosuch
INSERT INTO t2 (a, a) VALUES (1, 1)
UPDATE t2 SET c = 5 WHERE a = 300 RETURNING t2
UPDATE t2 SET c = localf(5) WHERE a = 300 RETURNING t2, t2.b
DELETE FROM t2 WHERE ctid = '(0,0)'
INSERT INTO t2 VALUES (302, 'x', 1) RETURNING a, (SELECT count(*) FROM loc WHERE loc.a < t2.c + 2)
DELETE FROM t2 WHERE a = 302 RETURNING a, (SELECT max(b) FROM loc WHERE loc.a = t2.c)
CREATE SCHEMA other
CREATE FOREIGN TABLE other.t2 (a int, b text, c int) SERVER s1 OPTIONS (schema_name 'r')
UPDATE other.t2 SET c = 6 WHERE other.t2.a = 300 RETURNING t2.a
UPDATE other.t2 SET c = o.c + localf(1) FROM public.t2 o WHERE t2.a = 300 AND o.a = t2.a RETURNING t2.c
DELETE FROM ONLY other.t2 WHERE a = 300 RETURNING *
DO $$ DECLARE x int; y text; n int; BEGIN INSERT INTO t2 VALUES (310, 'pl', 1) RETURNING a, b INTO x, y; UPDATE t2 SET c = x WHERE a = x; GET DIAGNOSTICS n = ROW_COUNT; RAISE NOTICE '% % % %', x, y, n, FOUND; DELETE FROM t2 WHERE a = x + 1; RAISE NOTICE '%', FOUND; UPDATE t2 SET c = localf(c) WHERE a = x RETURNING c INTO n; RAISE NOTICE '%', n; DELETE FROM t2 WHERE a = x; END $$
# updatable
ALTER SERVER s1 OPTIONS (ADD updatable 'false')
INSERT INTO t2 VALUES (1)
UPDATE t2 SET a = 1
DELETE FROM t2
DELETE FROM v
ALTER FOREIGN TABLE t2 OPTIONS (ADD updatable 'true')
UPDATE t2 SET c = 2 WHERE a = 5
ALTER FOREIGN TABLE t2 OPTIONS (SET updatable 'false')
ALTER SERVER s1 OPTIONS (SET updatable 'true')
UPDATE t2 SET c = 3 WHERE a = 5
ALTER FOREIGN TABLE t2 OPTIONS (DROP updatable)
# transactions
BEGIN
INSERT INTO uq VALUES (100, 'kept')
SAVEPOINT s
INSERT INTO uq VALUES (100, 'dup')
ROLLBACK TO s
INSERT INTO uq VALUES (101, 'after')
SAVEPOINT s2
UPDATE uq SET b = 'undone' WHERE a = 100
UPDATE uq SET b = 'undone' WHERE localf(a) = 101
ROLLBACK TO s2
SELECT * FROM uq ORDER BY a
COMMIT
SELECT * FROM uq ORDER BY a
BEGIN
DELETE FROM uq
ROLLBACK
SELECT count(*) FROM uq
DO $$ BEGIN INSERT INTO uq VALUES (102, 'first'); BEGIN INSERT INTO uq VALUES (100, 'dup'); EXCEPTION WHEN unique_violation THEN RAISE NOTICE 'caught %', SQLERRM; END; INSERT INTO uq VALUES (103, 'last'); END $$
SELECT a FROM uq WHERE a > 100 ORDER BY a
PREPARE ins (int, text) AS INSERT INTO uq VALUES ($1, $2) RETURNING a
EXECUTE ins(110, 'p')
EXECUTE ins(110, 'p')
EXECUTE ins(111, NULL)
PREPARE upd (int, text) AS UPDATE uq SET b = $2 WHERE a = $1
EXECUTE upd(110, 'direct')
EXECUTE upd(110, NULL)
\ext UPDATE uq SET b = $2 WHERE a = $1 RETURNING * | 110 | ext
\ext INSERT INTO uq (a, b) VALUES ($1, $2) | 112 | ext
\ext DELETE FROM uq WHERE a = $1 | 112
BEGIN READ ONLY
INSERT INTO uq VALUES (1)
ROLLBACK
UPDATE uq SET b = 'n' WHERE a = 110 AND random() >= 0
# conversion errors
UPDATE bad SET a = 2 RETURNING a, b
UPDATE bad SET a = localf(1) RETURNING b
UPDATE bad SET a = 2 RETURNING a
INSERT INTO bad VALUES (1, 2) RETURNING *
DELETE FROM bad
BEGIN
DECLARE c CURSOR FOR SELECT * FROM t2
FETCH c
UPDATE t2 SET a = 1 WHERE CURRENT OF c
ROLLBACK
# remote estimates
ALTER FOREIGN TABLE t2 OPTIONS (ADD use_remote_estimate 'true')
UPDATE t2 SET c = 1 WHERE a = 5
UPDATE t2 SET c = localf(1) WHERE a = 5
ALTER FOREIGN TABLE t2 OPTIONS (DROP use_remote_estimate)
# privileges
CREATE ROLE u
GRANT SELECT ON t2 TO u
GRANT SELECT, UPDATE ON v TO u
SET ROLE u
UPDATE t2 SET a = 1
INSERT INTO t2 VALUES (1)
DELETE FROM v
RESET ROLE
GRANT INSERT, UPDATE, DELETE ON uq TO u
SET ROLE u
UPDATE uq SET b = 'x'
UPDATE uq SET b = 'x' WHERE a = 1
UPDATE uq SET b = b
UPDATE uq SET b = 'x' RETURNING a
DELETE FROM uq
DELETE FROM uq WHERE a = 1
DELETE FROM uq RETURNING a
INSERT INTO uq VALUES (1)
INSERT INTO uq VALUES (1) RETURNING a
INSERT INTO uq VALUES (1) RETURNING 1
INSERT INTO uq VALUES (1) ON CONFLICT DO NOTHING
UPDATE uq SET b = 'x' FROM t WHERE t.a = 1
RESET ROLE
GRANT UPDATE ON vc TO u
SET ROLE u
UPDATE vc SET b = 'x'
UPDATE vc SET b = 'x' WHERE a = 1
UPDATE v SET vb = 'x' WHERE va = 1
RESET ROLE
# structured
EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) UPDATE t2 SET c = 7 WHERE a = 3
EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) INSERT INTO batch VALUES (1, 'x')
# truncate
CREATE FOREIGN TABLE ser (id serial, v text) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE ref (a int) SERVER s1 OPTIONS (schema_name 'r')
CREATE TABLE loct (a int)
INSERT INTO loct VALUES (1)
INSERT INTO ser (v) VALUES ('a'), ('b')
TRUNCATE ser
INSERT INTO ser (v) VALUES ('c') RETURNING *
TRUNCATE ser RESTART IDENTITY
INSERT INTO ser (v) VALUES ('d') RETURNING *
TRUNCATE batch, loct, uq
SELECT count(*) FROM loct
TRUNCATE t
INSERT INTO loct VALUES (1)
TRUNCATE loct, t
SELECT count(*) FROM loct
TRUNCATE t CASCADE
TRUNCATE ONLY ref
BEGIN
TRUNCATE ser
ROLLBACK
SELECT count(*) FROM ser WHERE id > 0
ALTER SERVER s1 OPTIONS (ADD truncatable 'false')
TRUNCATE ser
ALTER FOREIGN TABLE ser OPTIONS (ADD truncatable 'true')
TRUNCATE ser
ALTER FOREIGN TABLE ser OPTIONS (SET truncatable 'false')
ALTER SERVER s1 OPTIONS (DROP truncatable)
TRUNCATE ser
CREATE TRIGGER tt AFTER TRUNCATE ON batch FOR EACH STATEMENT EXECUTE FUNCTION tst()
TRUNCATE batch
SET ROLE u
TRUNCATE batch
RESET ROLE
# copy
\copy t (a, b, c) FROM STDIN | 1	one	1.5 | 2	\N	2
\copy t FROM STDIN | 3	three	3	2024-01-01 00:00:00+00
\copy t (a, c) FROM STDIN | 4	-4 | 5	1000
\copy t (a) FROM STDIN | 6 | x
\copy t (a) FROM STDIN | 7 | 1
\copy batch FROM STDIN | 1	a | 2	b | 3	c | 4	d
\copy batch FROM STDIN CSV | 1,a | 2,b
\copy batch FROM STDIN |
\copy uq FROM STDIN | 1	a | 1	b
\copy gen (a) FROM STDIN | 5
\copy gen FROM STDIN | 6
\copy trg FROM STDIN | 20	copy | 13	gone | -1	null
DROP TRIGGER b1 ON trg
DROP TRIGGER b2 ON trg
CREATE TRIGGER ar AFTER INSERT ON trg FOR EACH ROW EXECUTE FUNCTION trow()
\copy trg FROM STDIN | 21	copy | -1	null | 22	x
ALTER FOREIGN TABLE batch ALTER b SET DEFAULT 'def'
\copy batch (a) FROM STDIN | 9
\copy batch FROM STDIN (FREEZE) | 9	x
SELECT * FROM batch ORDER BY a, b
SET ROLE u
\copy batch FROM STDIN | 1	a
RESET ROLE
ALTER FOREIGN TABLE batch OPTIONS (ADD updatable 'false')
\copy batch FROM STDIN | 1	a
\copy batch TO STDOUT

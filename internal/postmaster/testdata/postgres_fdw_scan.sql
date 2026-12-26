# setup
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')
CREATE TYPE pair AS (a int, b text)
CREATE DOMAIN pos AS int CHECK (VALUE > 0)
CREATE FOREIGN TABLE ft1 (c1 int OPTIONS (column_name 'C 1'), c2 int NOT NULL, c3 text, c4 timestamptz, c5 timestamp, c6 varchar(10), c7 char(10)) SERVER s1 OPTIONS (schema_name 'S 1', table_name 'T 1')
CREATE FOREIGN TABLE small (a int, b text) SERVER s1
CREATE FOREIGN TABLE small2 (a int, b text) SERVER s1 OPTIONS (table_name 'small', fetch_size '2')
CREATE FOREIGN TABLE ftempty (a int, b text) SERVER s1 OPTIONS (table_name 'empty')
CREATE FOREIGN TABLE bad (a int, b text) SERVER s1
CREATE FOREIGN TABLE diverr (a int, b int) SERVER s1
CREATE FOREIGN TABLE slow (a int) SERVER s1
CREATE FOREIGN TABLE nosuch (a int) SERVER s1
CREATE FOREIGN TABLE renamed (x int OPTIONS (column_name 'Other Name'), "select" text) SERVER s1
CREATE FOREIGN TABLE colls (a text COLLATE "C", b text) SERVER s1
CREATE FOREIGN TABLE types (id int, i2 int2, i8 int8, f4 float4, f8 float8, n numeric, n2 numeric(10,2), b bool, t text, vc varchar(5), c char(5), nm name, qc "char", ba bytea, d date, ti time, tiz timetz, ts timestamp, tsz timestamptz, ts0 timestamp(0), iv interval, u uuid, j json, jb jsonb, x text, inet inet, cidr cidr, mac macaddr, mac8 macaddr8, bi bit(4), vb varbit, m money, o oid, pt point, ls lseg, bx box, pa path, po polygon, li line, ci circle, tsv tsvector, tsq tsquery, lsn pg_lsn, xi xid, r4 int4range, nr numrange, tr tstzrange, dr daterange, mr int4multirange, ia int[], ta text[], na numeric[], da date[], tza timestamptz[], ba2 bytea[], ba3 bool[], e mood, ea mood[], p pair, pas pair[], dom pos) SERVER s1
CREATE TABLE loc (a int, b text)
INSERT INTO loc VALUES (1, 'one'), (2, 'two'), (2, 'zwei'), (4, 'four'), (NULL, NULL)
# basic scans
SELECT * FROM small
SELECT * FROM small
SELECT b FROM small
SELECT 1 FROM small
SELECT count(*) FROM small
SELECT * FROM ftempty
SELECT * FROM small LIMIT 1
SELECT * FROM small LIMIT 0
SELECT * FROM renamed
SELECT small FROM small
SELECT small.*, small IS NULL FROM small
SELECT x.a, x.q FROM small AS x(a, q)
SELECT tableoid::regclass, a FROM small
SELECT ctid, a FROM small
SELECT ctid, tableoid::regclass, * FROM small WHERE ctid = '(0,2)'
\sql SELECT * FROM small
\sql SELECT 1 FROM small
\sql SELECT count(*) FROM small
\sql SELECT small FROM small
\sql SELECT ctid, b FROM small
\sql SELECT * FROM renamed
\sql SELECT * FROM small WHERE ctid = '(0,2)'
# fetch_size
SELECT * FROM small2
SELECT * FROM small2 LIMIT 2
SELECT * FROM small2 LIMIT 3
SELECT count(*) FROM ft1
ALTER FOREIGN TABLE ft1 OPTIONS (ADD fetch_size '1000')
SELECT count(*) FROM ft1
ALTER FOREIGN TABLE ft1 OPTIONS (SET fetch_size '999')
SELECT count(*), sum(c1) FROM ft1
ALTER FOREIGN TABLE ft1 OPTIONS (SET fetch_size '1001')
SELECT count(*), sum(c1) FROM ft1
ALTER FOREIGN TABLE ft1 OPTIONS (DROP fetch_size)
ALTER SERVER s1 OPTIONS (ADD fetch_size '3')
SELECT * FROM small
SELECT * FROM small2
ALTER SERVER s1 OPTIONS (DROP fetch_size)
# types
SELECT id, i2, i8, f4, f8, n, n2, b, t, vc, c, nm, qc, ba, d, ti, tiz, ts, tsz, ts0, iv FROM types
SELECT id, u, j, jb, x, inet, cidr, mac, mac8, bi, vb, m, o, pt, ls, bx, pa, po, li, ci, tsv, tsq, lsn, xi FROM types
SELECT id, r4, nr, tr, dr, mr, ia, ta, na, da, tza, ba2, ba3, e, ea, p, pas, dom FROM types
SELECT id, pg_typeof(iv), i8 + 1, f8 * 2, n + 1, length(vc), c || '|', d + 1, ts + iv, tsz, ia[1], ta[2], (p).b, dom + 1, e > 'sad', r4 @> 2, jb -> 'b' -> 1 FROM types WHERE id < 3
SELECT types FROM types WHERE id = 2
SET datestyle = 'German, DMY'
SET intervalstyle = 'iso_8601'
SET timezone = 'Asia/Tokyo'
SET extra_float_digits = 0
SET bytea_output = 'escape'
SELECT f4, f8, ba, d, tiz, ts, tsz, iv, da, tza, tr FROM types WHERE id = 1
SELECT count(*) FROM types WHERE tsz = '29.02.2020 21:34:56.5' AND iv = 'P1Y2M-3DT4H5M6.7S'
\ext SELECT id FROM types WHERE tsz = $1::timestamptz AND f8 < $2::float8 AND iv = $3::interval | 29.02.2020 21:34:56.5 | 0.30000000000000004 | P1Y2M-3DT4H5M6.7S
RESET datestyle
RESET intervalstyle
SET timezone = 'UTC'
RESET extra_float_digits
RESET bytea_output
# conversion errors
SELECT * FROM bad
SELECT b FROM bad
SELECT a FROM bad AS x(a) WHERE b = 'z'
SELECT count(a) FROM (SELECT a FROM bad OFFSET 0) s
CREATE FOREIGN TABLE neg (id int, i2 pos OPTIONS (column_name 'i2')) SERVER s1 OPTIONS (table_name 'types')
SELECT * FROM neg
CREATE FOREIGN TABLE small_enum (a int, b mood) SERVER s1 OPTIONS (table_name 'small')
SELECT * FROM small_enum
CREATE FOREIGN TABLE cut (id int, t varchar(3), n2 numeric(2,1), ts0 timestamp(0)) SERVER s1 OPTIONS (table_name 'types')
SELECT * FROM cut WHERE id < 3
SELECT * FROM cut WHERE id = 4
SELECT small_enum FROM small_enum
# remote errors
SELECT * FROM nosuch
SELECT * FROM diverr
SELECT * FROM diverr LIMIT 1
BEGIN
SELECT count(b) FROM (SELECT b FROM diverr OFFSET 0) s
SELECT 1
ROLLBACK
BEGIN
SELECT a FROM small WHERE a = 1
SAVEPOINT s
SELECT * FROM nosuch
ROLLBACK TO s
SELECT a FROM small WHERE a = 2
RELEASE s
SELECT a FROM small WHERE a = 3
COMMIT
BEGIN
SAVEPOINT s
SELECT a FROM small WHERE a = 1
ROLLBACK TO s
SELECT a FROM small WHERE a = 2
COMMIT
\cancel SELECT * FROM slow
SELECT a FROM small WHERE a = 1
BEGIN
SAVEPOINT s
\cancel SELECT * FROM slow
ROLLBACK TO s
SELECT a FROM small WHERE a = 1
COMMIT
# local conditions
CREATE FUNCTION odd(int) RETURNS bool LANGUAGE sql IMMUTABLE AS 'SELECT $1 % 2 = 1'
CREATE FUNCTION isodd(i int) RETURNS bool LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN i % 2 = 1; END'
\sql SELECT * FROM small WHERE isodd(a)
SELECT * FROM small WHERE isodd(a)
\sql SELECT b FROM small WHERE isodd(a) AND a > 1
SELECT b FROM small WHERE isodd(a) AND a > 1
\sql SELECT b FROM small WHERE random() > 2 AND a = 1
\sql SELECT * FROM small WHERE false
SELECT * FROM small WHERE false
SELECT * FROM small WHERE now() < '1990-01-01'
\sql SELECT * FROM small WHERE now() < '1990-01-01'
\sql SELECT * FROM small WHERE b = current_user
\sql SELECT * FROM ft1 WHERE c4 < now()
\sql SELECT * FROM ft1 WHERE c4 < '2020-01-01'::timestamp
\sql SELECT * FROM colls WHERE a < b
\sql SELECT * FROM colls WHERE a = 'a' AND b < 'x' COLLATE "C"
\sql SELECT * FROM colls WHERE a < 'b'
\sql SELECT * FROM types WHERE e = 'ok'
\sql SELECT * FROM types WHERE p = ROW(1, 'x')::pair
# rescans
SET enable_hashjoin = off
SET enable_mergejoin = off
SET enable_material = off
SELECT l.a, s.b FROM loc l, small2 s WHERE l.a = s.a
SELECT l.a, (SELECT b FROM small2 s WHERE s.a = l.a) FROM loc l
\sql SELECT l.a, (SELECT b FROM small2 s WHERE s.a = l.a) FROM loc l
SELECT l.a, (SELECT count(*) FROM (SELECT * FROM small2 s OFFSET 0) x WHERE x.a > 1 OR l.a IS NULL) FROM loc l
SELECT l.a, x.b FROM loc l, LATERAL (SELECT b FROM small2 s WHERE s.a >= l.a ORDER BY a LIMIT 1) x
SELECT l.a, x.b FROM loc l LEFT JOIN LATERAL (SELECT b FROM small2 s WHERE s.a = l.a OFFSET 0) x ON true
SELECT l.a FROM loc l WHERE EXISTS (SELECT 1 FROM small2 s WHERE s.a = l.a)
SELECT l.a FROM loc l WHERE l.a NOT IN (SELECT a FROM small2 s WHERE s.a IS NOT NULL)
SELECT b FROM small WHERE a = (SELECT max(a) FROM loc WHERE a < 3)
\sql SELECT b FROM small WHERE a = (SELECT max(a) FROM loc WHERE a < 3)
SELECT b FROM small WHERE a IN (SELECT a FROM loc)
SELECT g, (SELECT s.b FROM small s WHERE s.a = g LIMIT 1) FROM generate_series(1, 3) g
RESET enable_hashjoin
RESET enable_mergejoin
RESET enable_material
# cursors
BEGIN
DECLARE a CURSOR FOR SELECT * FROM small2
FETCH 1 FROM a
FETCH 2 FROM a
FETCH ALL FROM a
FETCH 1 FROM a
CLOSE a
DECLARE a SCROLL CURSOR FOR SELECT * FROM small2 ORDER BY a
FETCH 3 FROM a
FETCH BACKWARD 2 FROM a
MOVE FIRST FROM a
FETCH ALL FROM a
FETCH ABSOLUTE 2 FROM a
DECLARE b CURSOR FOR SELECT a FROM small
FETCH b
FETCH NEXT FROM a
COMMIT
BEGIN
DECLARE h CURSOR WITH HOLD FOR SELECT * FROM small2
FETCH 1 FROM h
COMMIT
FETCH 1 FROM h
FETCH ALL FROM h
CLOSE h
BEGIN
DECLARE a CURSOR FOR SELECT * FROM small
SAVEPOINT s
FETCH 1 FROM a
DECLARE b CURSOR FOR SELECT * FROM small
FETCH 1 FROM b
ROLLBACK TO s
FETCH 1 FROM a
ROLLBACK
BEGIN
DECLARE a NO SCROLL CURSOR FOR SELECT * FROM small
FETCH 1 FROM a
ROLLBACK
# prepared statements
PREPARE p(int) AS SELECT * FROM small WHERE a = $1
EXECUTE p(1)
EXECUTE p(2)
EXECUTE p(NULL)
\sql EXECUTE p(2)
SET plan_cache_mode = force_generic_plan
EXECUTE p(1)
\sql EXECUTE p(2)
RESET plan_cache_mode
\ext SELECT * FROM small WHERE a = $1 | 2
\ext SELECT * FROM small WHERE a = $1::int | NULL
\ext SELECT * FROM small WHERE a > $1 AND b = $2 | 1 | two
\ext SELECT * FROM small WHERE b = $1 | it's \ here
SET plan_cache_mode = force_generic_plan
\ext SELECT * FROM small WHERE a > $1 AND b = $2 | 1 | two
\ext SELECT * FROM small WHERE a = $1::int | NULL
\ext SELECT id FROM types WHERE d = $1 AND n > $2 | 2020-02-29 | 1.0
RESET plan_cache_mode
DEALLOCATE p
# functions
CREATE FUNCTION f1(k int) RETURNS SETOF text LANGUAGE sql AS 'SELECT b FROM small WHERE a = k'
SELECT f1(1)
SELECT * FROM f1(2)
CREATE FUNCTION f2(k int) RETURNS text LANGUAGE plpgsql AS 'DECLARE r text; BEGIN SELECT b INTO r FROM small WHERE a = k; RETURN r; END'
SELECT f2(1)
SELECT f2(a) FROM loc WHERE a < 3
CREATE FUNCTION f3() RETURNS int LANGUAGE plpgsql AS 'DECLARE n int := 0; r record; BEGIN FOR r IN SELECT * FROM small2 LOOP n := n + coalesce(r.a, 10); END LOOP; RETURN n; END'
SELECT f3()
CREATE FUNCTION f4() RETURNS text LANGUAGE plpgsql AS 'BEGIN PERFORM * FROM nosuch; RETURN 1; EXCEPTION WHEN undefined_table THEN RETURN SQLERRM; END'
SELECT f4()
# system columns and row locks
SELECT tableoid::regclass, ctid, a FROM small WHERE a = 1
SELECT * FROM small WHERE tableoid = 'small'::regclass AND a = 1
SELECT xmin IS NULL, a FROM small WHERE a = 1
SELECT * FROM small WHERE a = 1 FOR UPDATE
SELECT * FROM small WHERE a = 1 FOR SHARE
SELECT * FROM small WHERE a = 1 FOR NO KEY UPDATE
SELECT * FROM small WHERE a = 1 FOR KEY SHARE
\sql SELECT * FROM small WHERE a = 1 FOR UPDATE
\sql SELECT b FROM small WHERE a = 1 FOR UPDATE
\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR UPDATE OF l
\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR SHARE OF s
SELECT s.b FROM small s, loc l WHERE s.a = l.a AND l.a = 1 FOR SHARE OF s
# writes that read
CREATE TABLE copy AS SELECT * FROM small
SELECT * FROM copy
INSERT INTO copy SELECT a + 10, b FROM small WHERE a > 0
UPDATE copy SET b = s.b || '!' FROM small s WHERE copy.a = s.a + 10
SELECT * FROM copy
COPY (SELECT * FROM small WHERE a = 1) TO '/dev/null'
DROP TABLE copy
# views
CREATE ROLE bob
CREATE USER MAPPING FOR bob SERVER s1 OPTIONS (user 'postgres', password_required 'false')
CREATE VIEW vsmall AS SELECT * FROM small WHERE a < 3
GRANT SELECT ON vsmall TO bob
SET ROLE bob
SELECT * FROM vsmall
SELECT * FROM small
SELECT v.a FROM vsmall v, small s WHERE v.a = s.a
SELECT v.a, w.b FROM vsmall v, vsmall w WHERE v.a = w.a ORDER BY 1
RESET ROLE
GRANT SELECT ON small TO bob
CREATE VIEW vinv WITH (security_invoker) AS SELECT * FROM small WHERE a < 3
GRANT SELECT ON vinv TO bob
SET ROLE bob
SELECT * FROM small WHERE a = 1
SELECT * FROM vinv
SELECT v.a, i.b FROM vsmall v, vinv i WHERE v.a = i.a ORDER BY 1
RESET ROLE
\sql SELECT b FROM vsmall WHERE a = 2
\sql SELECT x.p FROM vsmall x(p, q) WHERE x.p > 0 AND length(x.q) > 0
\sql SELECT x FROM vsmall x WHERE a = 1
CREATE VIEW vexpr (k, t) AS SELECT a * 2, b || '!' FROM small WHERE a > 0
\sql SELECT t FROM vexpr WHERE k = 4
SELECT * FROM vexpr WHERE k > 1 ORDER BY k
SELECT l.a, e.t FROM loc l JOIN vexpr e ON l.a = e.k ORDER BY 1
SELECT l.a, e.t FROM loc l LEFT JOIN vexpr e ON l.a = e.k ORDER BY 1
SELECT count(*) FROM vexpr
CREATE VIEW vbar WITH (security_barrier) AS SELECT * FROM small WHERE a < 3
SELECT b FROM vbar WHERE a = 2
CREATE MATERIALIZED VIEW mv AS SELECT * FROM small
SELECT count(*) FROM mv
# modes
BEGIN READ ONLY
SELECT count(a) FROM (SELECT a FROM small OFFSET 0) x
COMMIT
BEGIN ISOLATION LEVEL SERIALIZABLE
SELECT a FROM small WHERE a = 1
COMMIT
EXPLAIN (COSTS OFF) SELECT * FROM small WHERE a = 1
EXPLAIN (ANALYZE, VERBOSE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) SELECT * FROM small WHERE a = 1
EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) SELECT * FROM small WHERE a = 1
# conditions as the planner hands them over
\sql SELECT * FROM ft1 WHERE c1 = c2 AND c2 = 1
\sql SELECT * FROM ft1 WHERE c2 = c1 AND c3 = 'x' AND c1 = 7 AND c2 > 1
\sql SELECT * FROM ft1 WHERE c1 = c1
\sql SELECT * FROM ft1 WHERE c1 = 1 AND c1 = 2
\sql SELECT * FROM ft1 WHERE c1 = c2 AND c3 LIKE 'a%'
\sql SELECT * FROM ft1 WHERE c1 = c2 AND isodd(c1) AND c2 = 5
\sql SELECT * FROM ft1 WHERE c1 IN (1, 2) AND c3 > 'a' AND c1 > 3
\sql SELECT * FROM ft1 WHERE (c1 = 1 AND c2 = 2) OR (c1 = 1 AND c2 = 3)
\sql SELECT * FROM ft1 WHERE NOT (c1 = 1 OR c2 = 2)
\sql SELECT * FROM ft1 WHERE c1 = ANY (ARRAY[1, 2, 3]) AND c2 = 1 AND c1 % 2 = 1 AND length(c3) > 3
\sql SELECT * FROM ft1 WHERE c1 IS NOT NULL AND c2 IS NOT NULL
\sql SELECT * FROM ft1 WHERE c2 IS NULL
\sql SELECT * FROM ft1 WHERE c1 = c2 + 1 AND c2 = 3
SELECT c1 FROM ft1 WHERE c1 = c2 AND c2 = 1
SELECT c1 FROM ft1 WHERE c1 = c2 AND isodd(c1)
SELECT c1 FROM ft1 WHERE c1 = c2 AND isodd(c1) AND c2 = 5
# order
\sql SELECT * FROM ft1 ORDER BY c1
\sql SELECT * FROM ft1 ORDER BY c3 DESC, c1
\sql SELECT * FROM ft1 ORDER BY c3 COLLATE "C"
\sql SELECT * FROM colls ORDER BY a
\sql SELECT * FROM ft1 ORDER BY c1 NULLS FIRST, c2 DESC NULLS LAST
\sql SELECT * FROM ft1 ORDER BY c1 + 1
\sql SELECT c1 + 1 FROM ft1 ORDER BY 1
\sql SELECT * FROM ft1 ORDER BY isodd(c1), c1
\sql SELECT * FROM ft1 ORDER BY random()
\sql SELECT * FROM ft1 WHERE c1 = 1 ORDER BY c1, c2
\sql SELECT * FROM ft1 WHERE isodd(c1) ORDER BY c1
\sql SELECT * FROM types ORDER BY d DESC, n
\sql SELECT * FROM types ORDER BY e
\sql SELECT * FROM ft1 ORDER BY c1 FOR UPDATE
\sql SELECT * FROM ft1 ORDER BY c1 LIMIT 3
\sql SELECT * FROM ft1 WHERE c1 > 1 ORDER BY c1 OFFSET 2
\sql SELECT * FROM (SELECT * FROM ft1 ORDER BY c1 OFFSET 0) x WHERE isodd(c2)
\sql SELECT DISTINCT c1 FROM ft1 ORDER BY c1
\sql SELECT c2, row_number() OVER (ORDER BY c1) FROM ft1
\sql SELECT c1 FROM ft1 t ORDER BY t.c1
SELECT * FROM small ORDER BY a
SELECT * FROM small ORDER BY a DESC
SELECT * FROM small2 ORDER BY b NULLS FIRST
SELECT a, b FROM colls ORDER BY a
SELECT a, b FROM colls ORDER BY b
SELECT c1 FROM ft1 WHERE c1 > 990 ORDER BY c2, c1 DESC
SELECT id, d FROM types ORDER BY d DESC
SELECT a FROM (SELECT a FROM small ORDER BY a DESC) x
# remote estimates
CREATE TABLE few (a int, b int, t text)
INSERT INTO few VALUES (1, 47, 'x'), (2, 48, '00048'), (3, NULL, NULL)
ANALYZE few
CREATE TABLE many AS SELECT g AS a, g % 100 AS b FROM generate_series(1, 5000) g
ANALYZE many
CREATE TABLE keyed (a int PRIMARY KEY, b int)
INSERT INTO keyed SELECT a, a FROM many
ANALYZE keyed
ALTER FOREIGN TABLE ft1 OPTIONS (ADD use_remote_estimate 'true')
EXPLAIN SELECT * FROM ft1
EXPLAIN SELECT c1 FROM ft1 WHERE c1 = 5
EXPLAIN SELECT * FROM ft1 WHERE c2 = 5 AND isodd(c1)
EXPLAIN SELECT * FROM ft1 ORDER BY c3
\sql SELECT * FROM ft1 ORDER BY c1
\sql SELECT * FROM ft1 ORDER BY c3 COLLATE "C"
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1
\sql SELECT * FROM few, ft1 WHERE ft1.c1 = few.b
\sql SELECT * FROM few, ft1 WHERE few.b + 1 = ft1.c1
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 = 7
\sql SELECT * FROM (SELECT b, a FROM few OFFSET 0) x, ft1 WHERE x.b = ft1.c1 AND x.a = ft1.c2
SELECT ft1.c1, ft1.c2 FROM (SELECT b, a FROM few UNION ALL SELECT 48, 8 OFFSET 0) x, ft1 WHERE x.b = ft1.c1 AND x.a = ft1.c2
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c3 = few.t
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND isodd(ft1.c2 + few.a)
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 > few.a
\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 = few.a AND ft1.c5 > ft1.c4
\sql SELECT * FROM ft1 x, ft1 y WHERE x.c1 = y.c2 AND x.c3 = '00005'
\sql SELECT * FROM keyed k, ft1 WHERE k.b = 5 AND k.a = ft1.c1
\sql SELECT * FROM keyed k, ft1 WHERE k.b = 5 AND ft1.c2 = k.b AND k.a = ft1.c1
\sql SELECT * FROM few LEFT JOIN ft1 ON few.b = ft1.c1
\sql SELECT * FROM few WHERE EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)
\sql SELECT * FROM few WHERE NOT EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)
\sql SELECT * FROM few f, few g, ft1 WHERE f.b = ft1.c1 AND g.a = ft1.c2
\sql SELECT * FROM many m, ft1 WHERE m.a = ft1.c1 ORDER BY m.a
\sql SELECT * FROM ft1, (SELECT max(b) AS m FROM few) x WHERE ft1.c1 = x.m
\sql SELECT * FROM few o WHERE a = (SELECT count(*) FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 > o.a)
SELECT few.a, c1, c3 FROM few, ft1 WHERE few.b = ft1.c1
SELECT few.a, c1, c3 FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c3 = few.t
SELECT few.a, c1, c2 FROM few, ft1 WHERE few.b = ft1.c1 AND isodd(ft1.c2 + few.a)
SELECT few.a, c1, c2 FROM few LEFT JOIN ft1 ON few.b = ft1.c1 AND ft1.c2 > 7 ORDER BY 1
SELECT few.a FROM few WHERE NOT EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)
SELECT o.a, (SELECT count(*) FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 > o.a * 3) FROM few o
SELECT o.a, (SELECT count(*) FROM few, ft1 WHERE few.b = ft1.c1 AND isodd(ft1.c2 + o.a)) FROM few o
SELECT count(*), sum(m.a) FROM many m, ft1 WHERE m.a = ft1.c1
\ext SELECT few.a, c1 FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 = $1::int | 7
SELECT c1, few.a FROM ft1 LEFT JOIN few ON few.b = ft1.c1 WHERE c1 < 3
\sql SELECT * FROM ft1 LEFT JOIN few ON few.b = ft1.c1 WHERE c1 < 3
\sql SELECT * FROM few f LEFT JOIN ft1 ON ft1.c1 = f.b LEFT JOIN few g ON g.b = ft1.c2
EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) SELECT * FROM few, ft1 WHERE few.b = ft1.c1
PREPARE re(int) AS SELECT c1 FROM ft1 WHERE c1 = $1
EXECUTE re(5)
EXPLAIN (VERBOSE) EXECUTE re(5)
SET plan_cache_mode = force_generic_plan
EXPLAIN (VERBOSE) EXECUTE re(5)
EXECUTE re(6)
RESET plan_cache_mode
DEALLOCATE re
ALTER FOREIGN TABLE ft1 OPTIONS (SET use_remote_estimate 'false')
ALTER SERVER s1 OPTIONS (ADD use_remote_estimate 'true')
EXPLAIN SELECT c1 FROM ft1 WHERE c1 = 5
EXPLAIN SELECT * FROM small WHERE a = 1
EXPLAIN SELECT * FROM nosuch
EXPLAIN SELECT * FROM bad WHERE a = 1
CREATE ROLE nomap
GRANT SELECT ON small TO nomap
SET ROLE nomap
SELECT * FROM small
RESET ROLE
ALTER SERVER s1 OPTIONS (DROP use_remote_estimate)
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE (c2 = 1 AND c3 = '00001') OR c2 = 0
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE (c2 = 1 AND c3 = 'a') OR (c2 = 1 AND c3 = 'b')
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE c2 = 1 OR c2 = 2
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE (c2, c3) = (1, 'x')
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE (c2 = 1 OR c3 = 'b') AND random() < 2
EXPLAIN (VERBOSE, COSTS OFF) SELECT c1 FROM ft1 WHERE c2 = 1 OR (c3 = 'b' AND random() < 2)
SELECT c1 FROM ft1 WHERE (c2, c3) IN ((1, '00001'), (2, '00012'))
SELECT ft1.c1, few.a FROM ft1 JOIN few ON few.b = ft1.c1 WHERE (ft1.c2 = 1 OR ft1.c3 = '00002') AND (few.a = 1 OR few.b = 2)

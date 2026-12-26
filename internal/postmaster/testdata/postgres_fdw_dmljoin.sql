# setup
CREATE FOREIGN TABLE t1 (id int NOT NULL, a int, b text, v numeric(8,2) DEFAULT 5) SERVER s1
CREATE FOREIGN TABLE t2 (id int NOT NULL, a int, c text, w bigint) SERVER s1
CREATE FOREIGN TABLE t3 (id int NOT NULL, a int, d varchar(8)) SERVER s1
CREATE FOREIGN TABLE o2 (id int NOT NULL, a int, c text, w bigint) SERVER s2 OPTIONS (table_name 't2')
CREATE FOREIGN TABLE nulls (x int, y text) SERVER s1
CREATE FOREIGN TABLE gen (a int, b int GENERATED ALWAYS AS (a * 2) STORED) SERVER s1
CREATE FOREIGN TABLE noupd (id int, a int, d varchar(8)) SERVER s1 OPTIONS (table_name 't3', updatable 'false')
CREATE TABLE loc (a int, b text)
INSERT INTO loc VALUES (1, 'one'), (2, 'two'), (NULL, NULL)
CREATE FUNCTION localf(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1 + 1; END'
CREATE VIEW v1 (vid, va, vb) AS SELECT id, a, b FROM t1 WHERE id < 9
CREATE VIEW vchk AS SELECT id, a, b FROM t1 WHERE a < 3 WITH CHECK OPTION
CREATE VIEW vj AS SELECT x.id, x.c, y.d FROM t2 x JOIN t3 y ON y.id = x.id
CREATE VIEW vl AS SELECT x.id, x.c, y.d FROM t2 x LEFT JOIN t3 y ON y.id = x.id
ALTER SERVER s1 OPTIONS (ADD fdw_startup_cost '1000000')
ALTER SERVER s2 OPTIONS (ADD fdw_startup_cost '1000000')
# one statement
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id
\dml UPDATE t1 x SET a = x.a + y.a, b = upper(y.c) || x.b FROM t2 y WHERE x.id = y.id AND y.w > 2
\dml UPDATE t1 SET v = t2.w, a = t2.w, b = t2.id FROM t2 WHERE t1.id = t2.id AND t1.a < 3
\dml UPDATE t1 SET v = DEFAULT, a = NULL, b = 'k' FROM t2 WHERE t1.id = t2.id AND t2.c = 'c1'
\dml UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id
\dml UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t1.id = t3.id AND t2.a + t3.a > t1.a
\dml UPDATE t1 SET b = o.b || o.id FROM t1 o WHERE t1.id = o.id + 1
\dml UPDATE t1 SET a = 0 FROM t2
\dml UPDATE t1 SET a = 0 FROM t2 WHERE t1.id < 3 AND t2.a = 1
\dml UPDATE t1 SET a = CASE WHEN t2.a IS NULL THEN -1 WHEN t2.a = 1 THEN t1.id ELSE t2.a END FROM t2 WHERE t1.id = t2.id
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id
\dml DELETE FROM t1 USING t2, t3 WHERE t1.id = t2.id AND t2.a = t3.a
\dml DELETE FROM t1 USING t1 o WHERE t1.a = o.a AND t1.id > o.id
\dml DELETE FROM t2 y USING t1 x WHERE x.id = y.id AND x.b IN ('b0', 'b1') AND y.a IS NOT NULL
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.a = 77
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND false
# RETURNING of one statement
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING *
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.*, t2.*
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.c, t1.b, t2.id, t2.c, t1.b || t2.w
\dml UPDATE t1 SET b = t2.c, a = 100 FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.a, t1.a, t1.id
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w, t2, t1
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.id, localf(t2.a), 5 AS five
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING 100
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.tableoid::regclass, t2.tableoid::regclass, t2.id
\dml UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id RETURNING t3.d, t2.w, t1.id
\dml UPDATE t1 SET b = o.b || 'x' FROM t1 o WHERE t1.id = o.id AND o.id < 4 RETURNING o.b, t1.b, o.id
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.c, t1.*
\dml DELETE FROM t1 USING t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id RETURNING t1.id, t3.*, t2.a
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1 IS NULL, t2 IS NOT NULL, t1.ctid = '(0,2)'
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.id, (SELECT b FROM loc WHERE loc.a = t2.w)
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w = 1000 RETURNING t2.id, t1.id
# rows of NULLs
\dml UPDATE nulls SET y = 'was ' || coalesce(nulls.x::text, 'null') FROM t3 WHERE t3.id = 1
\dml UPDATE nulls SET y = coalesce(o.x, -1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x
\dml DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls IS NULL
\dml UPDATE nulls SET y = localf(1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x
\dml DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x AND localf(coalesce(o.x, 1)) = 2 RETURNING nulls, o, o IS NULL, nulls IS NULL
\dml UPDATE t1 SET b = nulls::text FROM nulls WHERE t1.id = coalesce(nulls.x, 2) RETURNING t1.id, t1.b, nulls
# parameters
\dml UPDATE t1 SET a = (SELECT max(a) FROM loc) FROM t2 WHERE t1.id = t2.id AND t2.a = (SELECT min(a) FROM loc) RETURNING t1.id, t1.a, t2.a
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w > (SELECT count(*) FROM loc) RETURNING t2.w
PREPARE up(int, text) AS UPDATE t1 SET b = t2.c || $2 FROM t2 WHERE t1.id = t2.id AND t2.w = $1 RETURNING t1.id, t1.b, t2.w
\dml EXECUTE up(1, 'p')
\dml EXECUTE up(2, 'q')
\dml EXECUTE up(NULL, 'q')
\ext UPDATE t1 SET b = t2.c || $2::text FROM t2 WHERE t1.id = t2.id AND t2.w = $1::int RETURNING t1.id, t1.b, t2.w | 3 | r
\changes 1
\ext DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w = $1::int | 3
\changes 2
# row by row over a join
\dml UPDATE t1 SET a = localf(t2.a) FROM t2 WHERE t1.id = t2.id
\dml UPDATE t1 SET a = localf(t2.a), b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.*, t1.*
\dml UPDATE t1 SET a = localf(t2.a) FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2, t1
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND localf(t1.a + t2.a) > 2 RETURNING t1.id, t2.id
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND localf(t1.a + t2.a) > 2 RETURNING t2.c, t1.id
\dml DELETE FROM t1 USING t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id AND localf(t3.a) = t1.a + 1
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.id, t2.ctid IS NULL
\dml UPDATE t1 SET (a, b) = (SELECT l.a, l.b FROM loc l WHERE l.a = t2.w) FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.*
\dml UPDATE gen SET a = t2.id FROM t2 WHERE gen.a = t2.w RETURNING gen.*, t2.w
\dml DELETE FROM gen USING t2 WHERE gen.a = t2.w AND t2.w = 1 RETURNING gen.*, t2.w
# with a local table
\dml UPDATE t1 SET b = loc.b FROM t2, loc WHERE t1.id = t2.id AND t2.w = loc.a RETURNING t1.id, t1.b, t2.c, loc.a
\dml DELETE FROM t1 USING t2, loc WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b
\dml DELETE FROM loc USING t1, t2 WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b
INSERT INTO loc VALUES (1, 'one'), (2, 'two')
# subqueries
\dml DELETE FROM t1 WHERE id IN (SELECT id FROM t2)
\dml DELETE FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id AND t2.a > 0) RETURNING id
\dml UPDATE t1 SET a = 9 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id)
\dml UPDATE t1 SET a = 9 WHERE id NOT IN (SELECT id FROM t2)
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND EXISTS (SELECT 1 FROM t3 WHERE t3.id = t2.w AND t3.a > 0)
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t1.a IN (SELECT a FROM t3 WHERE d < 'd3') RETURNING t1.id, t2.id
\dml UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d
\dml UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d, s
\dml DELETE FROM t1 USING (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.id = y.id AND x.a = 1) s WHERE t1.id = s.id AND s.d IS NULL
\dml DELETE FROM t1 USING (SELECT x.id FROM t2 x FULL JOIN t3 y ON x.id = y.id WHERE y.id IS NULL) s WHERE t1.id = s.id
\dml DELETE FROM t1 USING (SELECT id, a FROM t2 WHERE a > 0) s WHERE t1.id = s.id RETURNING s.*, t1.id
\dml DELETE FROM t1 USING (SELECT max(id) AS m FROM t2 GROUP BY a) s WHERE t1.id = s.m RETURNING s.m, t1.id
\dml DELETE FROM t1 USING vj WHERE t1.id = vj.id RETURNING vj.*, t1.id
\dml DELETE FROM t1 USING vl WHERE t1.id = vl.id AND vl.d IS NULL
# views as the target
\dml UPDATE v1 SET vb = t2.c || va FROM t2 WHERE v1.vid = t2.id AND t2.w > 1 RETURNING v1.*, t2.w
\dml DELETE FROM v1 USING t2 WHERE v1.vid = t2.id AND t2.a > 0 RETURNING vid, t2.*, v1
\dml UPDATE vchk SET b = t2.c FROM t2 WHERE vchk.id = t2.id AND t2.w < 4
\dml UPDATE vchk SET a = t2.w FROM t2 WHERE vchk.id = t2.id RETURNING vchk.id
# what the server is not asked for
\dml UPDATE t1 SET b = o2.c FROM o2 WHERE t1.id = o2.id AND o2.w < 4 RETURNING t1.id, o2.c
\dml UPDATE noupd SET a = 1 FROM t2 WHERE noupd.id = t2.id
CREATE FUNCTION trf() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE NOTICE ''% % % % %'', TG_WHEN, TG_OP, TG_LEVEL, OLD, NEW; IF TG_OP = ''DELETE'' THEN RETURN OLD; END IF; RETURN NEW; END'
CREATE TRIGGER tr BEFORE UPDATE ON t1 FOR EACH ROW EXECUTE FUNCTION trf()
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t1.*, t2.w
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t1.*, t2.w
DROP TRIGGER tr ON t1
CREATE TRIGGER tr AFTER UPDATE OR DELETE ON t1 FOR EACH ROW EXECUTE FUNCTION trf()
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t2.w
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t2.w
DROP TRIGGER tr ON t1
CREATE TRIGGER tr AFTER UPDATE OR DELETE ON t1 FOR EACH STATEMENT EXECUTE FUNCTION trf()
\dml UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t2.w
DROP TRIGGER tr ON t1
# as a part of something else
\dml WITH u AS (UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.id, t2.w) SELECT u.id, u.w, loc.b FROM u LEFT JOIN loc ON loc.a = u.w ORDER BY 1
\dml WITH s AS MATERIALIZED (SELECT 2 AS k) DELETE FROM t1 USING t2, s WHERE t1.id = t2.id AND t2.w = s.k RETURNING t2.*, k
DO $$ DECLARE n int; r record; BEGIN UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id; GET DIAGNOSTICS n = ROW_COUNT; RAISE NOTICE '%', n; DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w = 1 RETURNING t2.c, t1.id INTO r; RAISE NOTICE '%', r; END $$
\changes 3
BEGIN
UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w = 1
UPDATE t1 SET b = t1.b || t2.w FROM t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t1.id, t1.b
SAVEPOINT s
DELETE FROM t1 USING t2 WHERE t1.id = t2.id
ROLLBACK TO s
COMMIT
\changes 4
BEGIN
DELETE FROM t1 USING t2 WHERE t1.id = t2.id
ROLLBACK
\changes 5
# errors
\dml UPDATE t3 SET d = 'no' FROM t2 WHERE t3.id = t2.id
\dml UPDATE t3 SET d = t2.c || 'too long' FROM t2 WHERE t3.id = t2.id
\dml UPDATE t1 SET id = 1 FROM t2 WHERE t1.id = t2.id
\dml UPDATE t1 SET a = t1.a / (t2.a - 1) FROM t2 WHERE t1.id = t2.id
\dml UPDATE t1 SET b = c FROM t2 WHERE id = 1
# privileges
CREATE ROLE dml
CREATE USER MAPPING FOR dml SERVER s1 OPTIONS (user 'postgres', password_required 'false')
GRANT UPDATE, DELETE ON t1 TO dml
SET ROLE dml
UPDATE t1 SET b = 'x' FROM t2
DELETE FROM t1 USING t2
RESET ROLE
GRANT SELECT ON t2 TO dml
SET ROLE dml
\dml UPDATE t1 SET b = 'x' FROM t2 WHERE t2.w = 1
DELETE FROM t1 USING t2 WHERE t1.id = t2.id
RESET ROLE
GRANT SELECT ON t1 TO dml
SET ROLE dml
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 3 RETURNING t1.id
RESET ROLE
# EXPLAIN
EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id RETURNING t2.w
EXPLAIN (COSTS OFF) DELETE FROM t1 USING t2 WHERE t1.id = t2.id
EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w
\changes 6
# with remote estimates
ALTER SERVER s1 OPTIONS (ADD use_remote_estimate 'true')
\dml UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id RETURNING t3.d, t2.w, t1.id
\dml DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND localf(t1.a + t2.a) > 2 RETURNING t2.c, t1.id
# a join in FROM and USING
\dml UPDATE t1 SET b = d FROM t2 JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id
\dml DELETE FROM t1 USING t2 LEFT JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id
ALTER SERVER s1 OPTIONS (DROP use_remote_estimate)
# outer joins beside the target
\dml DELETE FROM t1 USING t2 LEFT JOIN (t3 JOIN t2 o ON t3.id = o.w) ON t2.w = o.id WHERE t1.id = t2.id RETURNING t1.id, o.id, t3.d
\dml UPDATE t1 SET b = coalesce(t3.d, 'none') FROM t2 LEFT JOIN t3 ON t2.id = t3.id AND t3.a > 0 WHERE t1.id = t2.id AND t1.a > 0 RETURNING t1.id, t1.b
\dml UPDATE t1 SET b = 'f' FROM t2 FULL JOIN t3 USING (id) WHERE t1.id = id
\dml DELETE FROM t1 USING t3 RIGHT JOIN t2 ON t2.w = t3.id AND t3.a = 1 WHERE t1.id = t2.id AND coalesce(t3.a, 0) = 0 RETURNING t1.id, t3.d
\dml DELETE FROM t1 USING (t2 LEFT JOIN t3 ON t2.id = t3.id) LEFT JOIN t3 z ON z.id = t2.w AND t3.d IS NULL WHERE t1.id = t2.id AND t1.a = t2.a RETURNING t1.id, t3.d, z.d

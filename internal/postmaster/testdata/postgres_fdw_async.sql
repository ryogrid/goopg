# setup
CREATE TABLE async_pt (a int, b int, c text) PARTITION BY RANGE (a)
CREATE FOREIGN TABLE async_p1 PARTITION OF async_pt FOR VALUES FROM (1000) TO (2000) SERVER s1 OPTIONS (table_name 'base_tbl1')
CREATE FOREIGN TABLE async_p2 PARTITION OF async_pt FOR VALUES FROM (2000) TO (3000) SERVER s2 OPTIONS (table_name 'base_tbl2')
INSERT INTO async_p1 SELECT 1000 + i, i, to_char(i, 'FM0000') FROM generate_series(0, 999, 5) i
INSERT INTO async_p2 SELECT 2000 + i, i, to_char(i, 'FM0000') FROM generate_series(0, 999, 5) i
ANALYZE async_pt
CREATE TABLE result_tbl (a int, b int, c text)
CREATE FUNCTION leq(int, int) RETURNS bool LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1 = $2; END'
# simple queries
\plan INSERT INTO result_tbl SELECT * FROM async_pt WHERE b % 100 = 0
INSERT INTO result_tbl SELECT * FROM async_pt WHERE b % 100 = 0
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
\plan INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
\plan INSERT INTO result_tbl SELECT a, b, 'AAA' || c FROM async_pt WHERE leq(b, 505)
INSERT INTO result_tbl SELECT a, b, 'AAA' || c FROM async_pt WHERE leq(b, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
SELECT count(*), sum(a), min(c) FROM async_pt
SELECT count(*), sum(a) FROM async_pt WHERE b % 7 < 3 AND leq(b % 2, 1)
# one foreign partition fails
CREATE FOREIGN TABLE async_p_broken PARTITION OF async_pt FOR VALUES FROM (10000) TO (10001) SERVER s1 OPTIONS (table_name 'non_existent_table')
SELECT * FROM async_pt
DROP FOREIGN TABLE async_p_broken
SELECT count(*) FROM async_pt
# partitions that share a connection
CREATE FOREIGN TABLE async_p3 PARTITION OF async_pt FOR VALUES FROM (3000) TO (4000) SERVER s2 OPTIONS (table_name 'base_tbl3')
INSERT INTO async_p3 SELECT 3000 + i, i, to_char(i, 'FM0000') FROM generate_series(0, 999, 5) i
ANALYZE async_pt
\plan INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
SELECT count(*), sum(a) FROM async_pt
SELECT a FROM async_p2 WHERE a % 400 = 0 UNION ALL SELECT a FROM async_p3 WHERE a % 400 = 0
DROP FOREIGN TABLE async_p3
\remote TRUNCATE base_tbl3
# local and remote partitions
CREATE TABLE async_p3 PARTITION OF async_pt FOR VALUES FROM (3000) TO (4000)
INSERT INTO async_p3 SELECT 3000 + i, i, to_char(i, 'FM0000') FROM generate_series(0, 999, 5) i
ANALYZE async_pt
\plan INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
INSERT INTO result_tbl SELECT * FROM async_pt WHERE leq(b, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
SELECT count(*), sum(a) FROM async_pt
# partitionwise joins
SET enable_partitionwise_join TO true
CREATE TABLE join_tbl (a1 int, b1 int, c1 text, a2 int, b2 int, c2 text)
\plan INSERT INTO join_tbl SELECT * FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
INSERT INTO join_tbl SELECT * FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
SELECT * FROM join_tbl ORDER BY a1
DELETE FROM join_tbl
\plan INSERT INTO join_tbl SELECT t1.a, t1.b, 'AAA' || t1.c, t2.a, t2.b, 'AAA' || t2.c FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
INSERT INTO join_tbl SELECT t1.a, t1.b, 'AAA' || t1.c, t2.a, t2.b, 'AAA' || t2.c FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
SELECT * FROM join_tbl ORDER BY a1
DELETE FROM join_tbl
SET enable_partitionwise_join TO false
# rescan without pruning
SET enable_hashjoin TO false
\plan INSERT INTO join_tbl SELECT * FROM async_p1 t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
INSERT INTO join_tbl SELECT * FROM async_p1 t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0
SELECT * FROM join_tbl ORDER BY a1
DELETE FROM join_tbl
# the inner side is read again for each outer row
SET enable_mergejoin TO false
SET enable_material TO false
CREATE SEQUENCE sq
CREATE TABLE outer_tbl (x int)
INSERT INTO outer_tbl VALUES (1), (2), (3)
SELECT x, count(n), count(DISTINCT n), sum(b), max(c) FROM outer_tbl LEFT JOIN (SELECT a, b, c, nextval('sq') n FROM async_pt WHERE b < 10) s ON a > x GROUP BY x ORDER BY x
SELECT last_value FROM sq
\plan SELECT * FROM outer_tbl LEFT JOIN async_pt ON b + x = 7
SELECT * FROM outer_tbl LEFT JOIN async_pt ON b + x = 7 ORDER BY x, a
\plan SELECT * FROM outer_tbl LEFT JOIN async_p1 ON b + x = 7
SELECT * FROM outer_tbl LEFT JOIN async_p1 ON b + x = 7 ORDER BY x, a
\plan SELECT x FROM outer_tbl WHERE NOT EXISTS (SELECT 1 FROM async_p1 WHERE a + b < x + 1000 AND b < 900)
SELECT x FROM outer_tbl WHERE NOT EXISTS (SELECT 1 FROM async_p1 WHERE a + b < x + 1000 AND b < 900)
SELECT * FROM async_pt RIGHT JOIN outer_tbl ON b + x = 7 WHERE x < 3 ORDER BY x, a
EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) SELECT * FROM outer_tbl LEFT JOIN async_pt ON b + x = 7
EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) SELECT * FROM outer_tbl LEFT JOIN async_p1 ON b + x = 7
RESET enable_material
EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) SELECT * FROM outer_tbl LEFT JOIN async_p1 ON b + x = 7
DROP TABLE outer_tbl
DROP SEQUENCE sq
RESET enable_mergejoin
RESET enable_hashjoin
# pruning
\plan SELECT * FROM async_pt WHERE a < 3000
\plan SELECT * FROM async_pt WHERE a < 2000
SET plan_cache_mode TO force_generic_plan
PREPARE async_pt_query (int, int) AS INSERT INTO result_tbl SELECT * FROM async_pt WHERE a < $1 AND leq(b, $2)
\plan EXECUTE async_pt_query (3000, 505)
EXECUTE async_pt_query (3000, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
\plan EXECUTE async_pt_query (2000, 505)
EXECUTE async_pt_query (2000, 505)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
RESET plan_cache_mode
CREATE TABLE local_tbl (a int, b int, c text)
INSERT INTO local_tbl VALUES (1505, 505, 'foo'), (2505, 505, 'bar')
ANALYZE local_tbl
\remote CREATE INDEX base_tbl1_idx ON base_tbl1 (a)
\remote CREATE INDEX base_tbl2_idx ON base_tbl2 (a)
CREATE INDEX async_p3_idx ON async_p3 (a)
\remote ANALYZE
ANALYZE async_p3
ALTER FOREIGN TABLE async_p1 OPTIONS (use_remote_estimate 'true')
ALTER FOREIGN TABLE async_p2 OPTIONS (use_remote_estimate 'true')
\plan SELECT * FROM local_tbl, async_pt WHERE local_tbl.a = async_pt.a AND local_tbl.c = 'bar'
SELECT * FROM local_tbl, async_pt WHERE local_tbl.a = async_pt.a AND local_tbl.c = 'bar'
SELECT l.a, x.b, x.c FROM local_tbl l, LATERAL (SELECT * FROM async_p1 WHERE a >= l.a AND b < 510 UNION ALL SELECT * FROM async_p2 WHERE a = l.a) x ORDER BY 1, 2
ALTER FOREIGN TABLE async_p1 OPTIONS (DROP use_remote_estimate)
ALTER FOREIGN TABLE async_p2 OPTIONS (DROP use_remote_estimate)
DROP TABLE local_tbl
DROP INDEX async_p3_idx
# UNION
SET enable_sort TO off
SET enable_incremental_sort TO off
ALTER SERVER s2 OPTIONS (ADD fdw_startup_cost '0.00')
\plan INSERT INTO result_tbl (SELECT a, b, 'AAA' || c FROM async_p1 ORDER BY a LIMIT 10) UNION (SELECT a, b, 'AAA' || c FROM async_p2 WHERE b < 10)
INSERT INTO result_tbl (SELECT a, b, 'AAA' || c FROM async_p1 ORDER BY a LIMIT 10) UNION (SELECT a, b, 'AAA' || c FROM async_p2 WHERE b < 10)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
\plan INSERT INTO result_tbl (SELECT a, b, 'AAA' || c FROM async_p1 ORDER BY a LIMIT 10) UNION ALL (SELECT a, b, 'AAA' || c FROM async_p2 WHERE b < 10)
INSERT INTO result_tbl (SELECT a, b, 'AAA' || c FROM async_p1 ORDER BY a LIMIT 10) UNION ALL (SELECT a, b, 'AAA' || c FROM async_p2 WHERE b < 10)
SELECT * FROM result_tbl ORDER BY a
DELETE FROM result_tbl
RESET enable_incremental_sort
RESET enable_sort
ALTER SERVER s2 OPTIONS (DROP fdw_startup_cost)
# gating Results
\plan SELECT * FROM async_pt WHERE CURRENT_USER = SESSION_USER
\plan (SELECT * FROM async_p1 WHERE CURRENT_USER = SESSION_USER) UNION ALL (SELECT * FROM async_p2 WHERE CURRENT_USER = SESSION_USER)
\plan SELECT * FROM ((SELECT * FROM async_p1 WHERE b < 10) UNION ALL (SELECT * FROM async_p2 WHERE b < 10)) s WHERE CURRENT_USER = SESSION_USER
SELECT count(*) FROM async_pt WHERE CURRENT_USER = SESSION_USER
# what is asynchronous
\plan SELECT * FROM async_pt ORDER BY a
SELECT a, c FROM async_pt WHERE b < 10 ORDER BY a
\plan SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p2
\plan SELECT a FROM async_p1 UNION ALL SELECT a FROM (SELECT a, random() AS r FROM async_p2) x WHERE r < 2
\plan SELECT a FROM async_p1 UNION ALL SELECT max(a) FROM async_p2 HAVING random() < 2
\plan SELECT a FROM async_p1 UNION ALL SELECT max(a) FROM async_p2 GROUP BY b
\plan SELECT a FROM async_p1 UNION ALL (SELECT a FROM async_p2 LIMIT 3)
\plan SELECT a FROM async_p1 UNION ALL SELECT generate_series(1, 2) FROM async_p2
\plan SELECT a FROM async_p1 UNION ALL SELECT x.a FROM async_p2 x JOIN async_p2 y ON x.a = y.a
\plan SELECT a FROM async_p1 WHERE random() < 2 UNION ALL SELECT 1
\plan SELECT a FROM async_p1 UNION ALL (SELECT a FROM async_p2 UNION ALL SELECT a FROM async_p1) UNION ALL VALUES (1)
\plan WITH x AS (SELECT * FROM async_p1 WHERE b < 10) SELECT a FROM x UNION ALL SELECT a FROM async_p2 WHERE b < 10
WITH x AS (SELECT * FROM async_p1 WHERE b < 10) SELECT a FROM x WHERE leq(b, 5) UNION ALL SELECT a FROM async_p1 WHERE b < 10
WITH x AS MATERIALIZED (SELECT * FROM async_p1 WHERE b < 10) SELECT a FROM x UNION ALL SELECT a FROM async_p1 WHERE b < 10
CREATE VIEW async_v AS SELECT a, b FROM async_p1 WHERE b < 10
\plan SELECT a FROM async_v UNION ALL SELECT a FROM async_p2
SELECT a, b FROM async_v UNION ALL SELECT a, b FROM async_p1 WHERE b < 10
DROP VIEW async_v
\plan SELECT count(*) FROM async_pt t1, (SELECT DISTINCT b FROM async_pt) t2 WHERE t1.b = t2.b
SELECT count(*) FROM async_pt t1, (SELECT DISTINCT b FROM async_pt) t2 WHERE t1.b = t2.b
SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM async_p1 WHERE b < 10 FOR UPDATE
SET enable_async_append TO off
\plan SELECT * FROM async_pt
SELECT count(*), sum(a) FROM async_pt
RESET enable_async_append
ALTER FOREIGN TABLE async_p2 OPTIONS (ADD async_capable 'false')
\plan SELECT * FROM async_pt
SELECT count(*), sum(a) FROM async_pt
ALTER FOREIGN TABLE async_p2 OPTIONS (DROP async_capable)
CREATE FOREIGN TABLE inh_ft (a int, b int, c text) SERVER s1 OPTIONS (table_name 'base_tbl1')
CREATE FOREIGN TABLE inh_ft2 () INHERITS (inh_ft) SERVER s2 OPTIONS (table_name 'base_tbl2')
\plan SELECT * FROM inh_ft
SELECT count(*), sum(a) FROM inh_ft
DROP FOREIGN TABLE inh_ft CASCADE
# pending requests
SET enable_mergejoin TO false
SET enable_hashjoin TO false
\plan SELECT * FROM async_pt t1, async_p2 t2 WHERE t1.a = t2.a AND leq(t1.b, 505)
SELECT * FROM async_pt t1, async_p2 t2 WHERE t1.a = t2.a AND leq(t1.b, 505)
CREATE TABLE local_tbl (a int, b int, c text)
INSERT INTO local_tbl VALUES (1505, 505, 'foo')
ANALYZE local_tbl
\plan SELECT * FROM local_tbl t1 LEFT JOIN (SELECT *, (SELECT count(*) FROM async_pt WHERE a < 3000) FROM async_pt WHERE a < 3000) t2 ON t1.a = t2.a
SELECT * FROM local_tbl t1 LEFT JOIN (SELECT *, (SELECT count(*) FROM async_pt WHERE a < 3000) FROM async_pt WHERE a < 3000) t2 ON t1.a = t2.a
\plan SELECT * FROM async_pt t1 WHERE leq(t1.b, 505) LIMIT 1
SELECT count(*) FROM (SELECT * FROM async_pt t1 WHERE leq(t1.b, 505) LIMIT 1) x
SELECT count(*) FROM (SELECT * FROM async_pt LIMIT 250) x
SELECT a, (SELECT max(a) FROM async_p1 WHERE b < x.b) FROM async_pt x WHERE b < 20 AND a < 3000 ORDER BY a
SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 WHERE b >= l.x UNION ALL SELECT a FROM async_p1 WHERE b >= l.x) f LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)
SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1) f LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)
SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1) f OFFSET 150 LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)
CREATE FOREIGN TABLE remote_tbl (a int, b int, c text) SERVER s1 OPTIONS (table_name 'base_tbl3')
INSERT INTO remote_tbl VALUES (2505, 505, 'bar')
CREATE FOREIGN TABLE insert_tbl (a int, b int, c text) SERVER s1 OPTIONS (table_name 'base_tbl4')
\plan INSERT INTO insert_tbl (SELECT * FROM local_tbl UNION ALL SELECT * FROM remote_tbl)
INSERT INTO insert_tbl (SELECT * FROM local_tbl UNION ALL SELECT * FROM remote_tbl)
SELECT * FROM insert_tbl ORDER BY a
INSERT INTO insert_tbl (SELECT * FROM async_pt WHERE b < 10 UNION ALL SELECT * FROM async_p1 WHERE a < 1010)
SELECT count(*), sum(a) FROM insert_tbl
\plan WITH t AS (UPDATE remote_tbl SET c = c || c RETURNING *) INSERT INTO join_tbl SELECT * FROM async_pt LEFT JOIN t ON (async_pt.a = t.a AND async_pt.b = t.b) WHERE leq(async_pt.b, 505)
WITH t AS (UPDATE remote_tbl SET c = c || c RETURNING *) INSERT INTO join_tbl SELECT * FROM async_pt LEFT JOIN t ON (async_pt.a = t.a AND async_pt.b = t.b) WHERE leq(async_pt.b, 505)
SELECT * FROM join_tbl ORDER BY a1
DELETE FROM join_tbl
WITH t AS (INSERT INTO remote_tbl SELECT * FROM async_pt WHERE b < 10 RETURNING *) SELECT count(*) FROM t
DROP TABLE local_tbl
RESET enable_mergejoin
RESET enable_hashjoin
# errors, transactions and cursors
CREATE FOREIGN TABLE laterr (a int, b int, c text) SERVER s2 OPTIONS (table_name 'laterr')
SELECT sum(a) FROM (SELECT * FROM async_p1 UNION ALL SELECT * FROM laterr) x
\ext SELECT sum(a) FROM (SELECT * FROM async_p1 UNION ALL SELECT * FROM laterr) x
SELECT a FROM (SELECT a FROM laterr UNION ALL SELECT a FROM laterr WHERE b > 400) x LIMIT 101
SELECT count(a) FROM (SELECT a FROM laterr UNION ALL SELECT a FROM laterr WHERE b > 400 LIMIT 201) x
\ext SELECT a FROM (SELECT a FROM laterr UNION ALL SELECT a FROM laterr WHERE b > 400) x LIMIT 201
SELECT count(*), sum(a) FROM async_pt
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
FETCH 2 FROM c
SELECT count(*) FROM async_p1
FETCH 2 FROM c
SAVEPOINT s
SELECT 1 / (a - a) FROM async_p1
ROLLBACK TO s
FETCH 1 FROM c
CLOSE c
SELECT count(*) FROM async_pt
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
FETCH 2 FROM c
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
FETCH 2 FROM c
ROLLBACK
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
SAVEPOINT s
SELECT count(*) FROM async_p2 WHERE a < 0
FETCH 101 FROM c
RELEASE s
FETCH 1 FROM c
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
SAVEPOINT s
SELECT count(*) FROM async_p1
FETCH 101 FROM c
RELEASE s
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1
FETCH 1 FROM c
SAVEPOINT s
FETCH 100 FROM c
SELECT count(*) FROM async_p1
ROLLBACK TO s
COMMIT
DO $$ DECLARE r record; n int := 0; BEGIN FOR r IN SELECT * FROM async_pt LOOP n := n + 1; IF n > 150 THEN EXIT; END IF; END LOOP; RAISE NOTICE '%', n; END $$
DO $$ BEGIN PERFORM 1 / (b - 5) FROM async_pt; EXCEPTION WHEN division_by_zero THEN RAISE NOTICE 'caught'; END $$
SELECT count(*), sum(a) FROM async_pt
\ext SELECT count(*), sum(a) FROM async_pt WHERE a < $1::int | 2100
CREATE FOREIGN TABLE sleeper (a int, b int, c text) SERVER s2 OPTIONS (table_name 'sleeper')
\cancel SELECT * FROM async_p1 WHERE a < 0 UNION ALL SELECT * FROM sleeper
SET statement_timeout TO '300ms'
SELECT * FROM async_p1 WHERE a < 0 UNION ALL SELECT * FROM sleeper
RESET statement_timeout
SELECT count(*), sum(a) FROM async_pt
SELECT 1 / (a - 1000) FROM async_p1 UNION ALL SELECT a FROM sleeper
SELECT count(*), sum(a) FROM async_pt
# requests in process
CREATE FOREIGN TABLE nap (a int, b int, c text) SERVER s2 OPTIONS (table_name 'nap')
CREATE FOREIGN TABLE naperr (a int, b int, c text) SERVER s2 OPTIONS (table_name 'naperr')
SELECT a FROM async_p1 UNION ALL SELECT a FROM nap LIMIT 1
\ext SELECT a FROM async_p1 UNION ALL SELECT a FROM nap LIMIT 1
SELECT a FROM async_p1 UNION ALL SELECT a FROM naperr LIMIT 1
\ext SELECT a FROM async_p1 UNION ALL SELECT a FROM naperr LIMIT 1
SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 WHERE b >= l.x UNION ALL SELECT a FROM nap WHERE b < l.x) f LIMIT 1) FROM (VALUES (5), (10)) l(x)
SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM nap) f LIMIT 1) FROM (VALUES (5), (10)) l(x)
SELECT a, (SELECT count(*) FROM nap WHERE nap.b < x.b) FROM (SELECT a, b FROM async_p1 WHERE b < 5 UNION ALL SELECT a, b FROM nap) x ORDER BY a DESC
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
\fetch FETCH 1 FROM c
SELECT count(*) FROM nap
FETCH 3 FROM c
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
\fetch FETCH 1 FROM c
INSERT INTO async_p2 VALUES (2999, 999, 'new')
FETCH 3 FROM c
DELETE FROM async_p2 WHERE a = 2999
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
\fetch FETCH 1 FROM c
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
\fetch FETCH 1 FROM c
ROLLBACK
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
SAVEPOINT s
SELECT count(*) FROM async_p2
\fetch FETCH 1 FROM c
RELEASE s
FETCH 3 FROM c
COMMIT
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p1 WHERE b < 10 UNION ALL SELECT a FROM nap
SAVEPOINT s
SELECT count(*) FROM async_p2
\fetch FETCH 1 FROM c
ROLLBACK TO s
FETCH 3 FROM c
ROLLBACK
BEGIN
DECLARE c CURSOR FOR SELECT a FROM async_p2
SAVEPOINT s
SELECT count(*) FROM async_p2
FETCH 98 FROM c
ROLLBACK TO s
FETCH 2 FROM c
FETCH 2 FROM c
ROLLBACK
SELECT count(*), sum(a) FROM async_pt
# update and delete
\plan UPDATE async_pt SET c = c || c WHERE b = 0 RETURNING *
WITH u AS (UPDATE async_pt SET c = c || c WHERE b = 0 RETURNING *) SELECT * FROM u ORDER BY a
\plan DELETE FROM async_pt WHERE b = 0 RETURNING *
WITH d AS (DELETE FROM async_pt WHERE b = 0 RETURNING *) SELECT * FROM d ORDER BY a
\plan UPDATE async_pt SET c = 'x' WHERE leq(b, 505)
UPDATE async_pt SET c = 'x' WHERE leq(b, 505)
SELECT * FROM async_pt WHERE b = 505 ORDER BY a
# EXPLAIN ANALYZE
EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) SELECT * FROM async_pt WHERE leq(b, 510)
DELETE FROM async_p1
DELETE FROM async_p2
DELETE FROM async_p3
EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) SELECT * FROM async_pt
# a fetch is processed before a rescan
CREATE TABLE base_tbl (a int, b int)
INSERT INTO base_tbl VALUES (1, 11), (2, 22), (3, 33)
CREATE FOREIGN TABLE foreign_tbl (b int) SERVER s1 OPTIONS (table_name 'base_tbl')
CREATE FOREIGN TABLE foreign_tbl2 () INHERITS (foreign_tbl) SERVER s1 OPTIONS (table_name 'base_tbl')
\plan SELECT a FROM base_tbl WHERE (a, random() > 0) IN (SELECT a, random() > 0 FROM foreign_tbl)
SELECT a FROM base_tbl WHERE (a, random() > 0) IN (SELECT a, random() > 0 FROM foreign_tbl)
DROP FOREIGN TABLE foreign_tbl CASCADE
# pruning at run time of the members of UNION ALL
INSERT INTO async_p1 SELECT 1000 + i, i, 'x' FROM generate_series(0, 999, 5) i
INSERT INTO async_p2 SELECT 2000 + i, i, 'x' FROM generate_series(0, 999, 5) i
DROP TABLE async_p3
ANALYZE async_pt
\plan SELECT l.a, (SELECT sum(b) FROM (SELECT a, b FROM async_pt UNION ALL SELECT b, a FROM async_pt) x WHERE x.a > l.a) FROM (VALUES (900), (1800), (2700), (5000)) l(a)
CREATE TABLE local_pt (a int, b int) PARTITION BY LIST ((a / 1000))
CREATE TABLE local_p1 PARTITION OF local_pt FOR VALUES IN (0, 1)
CREATE TABLE local_p2 PARTITION OF local_pt FOR VALUES IN (2, 3)
INSERT INTO local_pt SELECT i, i FROM generate_series(1, 3000) i
SELECT l.a, (SELECT sum(b) FROM (SELECT a, b FROM async_pt UNION ALL SELECT a, b FROM local_pt) x WHERE x.a > l.a) FROM (VALUES (900), (1800), (2700), (5000)) l(a)
DROP TABLE local_pt

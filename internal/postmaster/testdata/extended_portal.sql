# setup
CREATE TABLE t (a int, b text)
INSERT INTO t SELECT g, 'row ' || g FROM generate_series(1, 5) g
# rows in parts
\msg begin; bind p SELECT a, b FROM t ORDER BY a; describe p; execute p 2; execute p 2; execute p 2; execute p 2; sync
\msg query COMMIT
\msg bind p SELECT a FROM t ORDER BY a; execute p 5; execute p 1; execute p 0; sync
\msg bind p SELECT a FROM t ORDER BY a; execute p 0; execute p 0; sync
\msg bind p SELECT a FROM t WHERE a > 9; execute p 2; execute p 2; sync
\msg bind p SELECT a, NULL::int, '' FROM t WHERE a < 3 ORDER BY a; execute p 1; execute p 1; execute p 1; sync
# a portal ends with its transaction
\msg bind p SELECT a FROM t ORDER BY a; execute p 1; sync; execute p 1; sync
\msg begin; bind p SELECT a FROM t ORDER BY a; execute p 1; sync; execute p 1; sync; query COMMIT; execute p 1; sync
\msg bind p SELECT a FROM t ORDER BY a; execute p 1; sync; query SELECT 7; execute p 1; sync
\msg begin; bind p SELECT a FROM t ORDER BY a; bind q SELECT -a FROM t ORDER BY a; execute p 1; execute q 2; execute p 0; execute q 0; close p; execute p 0; sync; query ROLLBACK
# statements with other results
\msg bind p INSERT INTO t SELECT g, 'new' FROM generate_series(6, 8) g RETURNING a; execute p 2; execute p 2; execute p 2; sync
\msg bind p UPDATE t SET b = b || '!' WHERE a > 6 RETURNING a, b; execute p 0; sync
\msg bind p WITH d AS (DELETE FROM t WHERE a > 6 RETURNING a) SELECT a FROM d ORDER BY a; execute p 1; execute p 1; execute p 1; sync
\msg begin; bind p DELETE FROM t WHERE a = 6; execute p 1; execute p 1; sync; query ROLLBACK
\msg bind p SHOW enable_sort; execute p 1; execute p 1; sync
\msg bind p EXPLAIN (COSTS OFF) SELECT a FROM t; execute p 1; execute p 1; sync
\msg bind p ; execute p 1; execute p 1; sync
# FETCH in parts
\msg begin; bind d DECLARE c CURSOR FOR SELECT a FROM t ORDER BY a; execute d 0; bind p FETCH 4 FROM c; execute p 3; query FETCH 1 FROM c; sync
\msg begin; bind p FETCH ALL FROM c; execute p 0; sync; query ROLLBACK
\msg begin; bind d DECLARE c CURSOR FOR SELECT a FROM t ORDER BY a; execute d 0; bind p FETCH 3 FROM c; execute p 2; bind q FETCH 1 FROM c; execute q 0; execute p 2; execute p 2; sync; query ROLLBACK
# errors after some rows
\msg bind p SELECT 6 / (3 - a) FROM t ORDER BY a; execute p 0; sync
\msg bind p SELECT 6 / (3 - a) FROM t; execute p 0; sync
\msg bind p SELECT 6 / (3 - a) FROM t; execute p 2; execute p 2; sync
\msg begin; bind p SELECT 6 / (3 - a) FROM t; execute p 2; execute p 2; sync; execute p 2; sync; query ROLLBACK; execute p 2; sync
\msg begin; bind p SELECT 6 / (3 - a) FROM t; execute p 5; sync; query ROLLBACK
\msg bind p INSERT INTO t VALUES (10, 'x'), (11, 'y') RETURNING 1 / (a - 11); execute p 0; sync
SELECT count(*) FROM t
# a portal is a cursor
\msg begin; bind p SELECT a FROM t ORDER BY a; execute p 1; query SELECT name, statement, is_scrollable FROM pg_cursors; query FETCH 1 FROM p; execute p 1; query CLOSE p; execute p 1; sync; query ROLLBACK
\msg begin; bind d DECLARE p CURSOR FOR SELECT a FROM t; execute d 0; bind p SELECT 1; sync; query ROLLBACK
\msg begin; query SAVEPOINT s; bind p SELECT a FROM t ORDER BY a; execute p 1; query ROLLBACK TO s; execute p 1; sync; query ROLLBACK
\msg begin; bind p SELECT a FROM t ORDER BY a; execute p 1; bind d DELETE FROM t; execute d 0; execute p 0; sync; query ROLLBACK
\msg begin; bind p SELECT a FROM t ORDER BY a FOR UPDATE; execute p 1; execute p 0; sync; query ROLLBACK
\msg begin; bind p SELECT a FROM t ORDER BY a; execute p 1; bind c COMMIT; execute c 0; execute p 1; sync
\msg begin; bind  SELECT a FROM t ORDER BY a; execute  1; execute  1; query SELECT name FROM pg_cursors; execute  1; sync; query ROLLBACK
# with parameters and parallel plans
SET parallel_setup_cost = 0
SET parallel_tuple_cost = 0
SET min_parallel_table_scan_size = 0
\msg begin; bind p SELECT count(*), a % 2 FROM t GROUP BY 2 ORDER BY 2; execute p 1; execute p 1; execute p 1; sync; query ROLLBACK
\msg bind p SELECT sum(a) FROM t; execute p 1; execute p 1; sync
# rows without columns
\msg bind p SELECT FROM t; execute p 0; execute p 0; sync
\msg begin; bind p SELECT FROM t; execute p 4; execute p 4; sync; query ROLLBACK
\msg begin; bind p DELETE FROM t WHERE a > 100 RETURNING a; execute p 0; execute p 0; sync; query ROLLBACK
# START TRANSACTION has a tag of its own; a second BEGIN warns, and its modes count
START TRANSACTION READ ONLY;
START TRANSACTION READ WRITE;
SHOW transaction_read_only;
BEGIN ISOLATION LEVEL SERIALIZABLE;
ROLLBACK;

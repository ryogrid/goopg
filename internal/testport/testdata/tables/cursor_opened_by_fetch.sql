-- DECLARE plans the query and takes the snapshot and the locks; the first FETCH
-- begins to run it
CREATE TABLE t (a int, b int);
INSERT INTO t SELECT i, i % 3 FROM generate_series(1, 6) i;
CREATE SEQUENCE s;
CREATE FUNCTION noisy(int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'row %', $1; RETURN $1; END $$;
-- an error of a value is the FETCH's
BEGIN;
DECLARE c CURSOR FOR SELECT 6 / (a - 3) FROM t ORDER BY 1;
SAVEPOINT p;
FETCH c;
ROLLBACK TO p;
FETCH c;
ROLLBACK;
-- and so are the messages and the effects of functions
BEGIN;
DECLARE c CURSOR FOR SELECT sum(noisy(a)), max(nextval('s')) FROM t WHERE a < 4;
SELECT is_called FROM s;
MOVE 0 IN c;
SELECT is_called FROM s;
FETCH 1 FROM c;
SELECT is_called FROM s;
FETCH ALL FROM c;
COMMIT;
-- rows as at the DECLARE, for a sort, a hash join and an aggregate
BEGIN;
DECLARE c1 CURSOR FOR SELECT * FROM t ORDER BY a DESC;
DECLARE c2 CURSOR FOR SELECT x.a, y.a FROM t x JOIN t y ON x.a = y.a + 3 ORDER BY 1;
DECLARE c3 CURSOR FOR SELECT count(*), sum(a) FROM t;
INSERT INTO t VALUES (100, 1), (103, 1);
DELETE FROM t WHERE a = 2;
UPDATE t SET a = -a WHERE a = 6;
FETCH ALL FROM c1;
FETCH ALL FROM c2;
FETCH ALL FROM c3;
SELECT count(*), sum(a) FROM t;
FETCH BACKWARD 2 FROM c1;
ROLLBACK;
-- one that no FETCH has asked for
BEGIN;
DECLARE c CURSOR FOR SELECT noisy(a) FROM t ORDER BY 1;
CLOSE c;
DECLARE c CURSOR FOR SELECT noisy(a) FROM t ORDER BY 1;
COMMIT;
-- WITH HOLD runs at COMMIT
BEGIN;
DECLARE h CURSOR WITH HOLD FOR SELECT noisy(a) FROM t WHERE a < 3 ORDER BY 1;
DELETE FROM t WHERE a = 1;
COMMIT;
FETCH ALL FROM h;
CLOSE h;
BEGIN;
DECLARE h CURSOR WITH HOLD FOR SELECT 1 / (a - 3) FROM t ORDER BY 1;
INSERT INTO t VALUES (7, 7);
COMMIT;
SELECT count(*) FROM t;
-- the lock and the permissions are those of the DECLARE
BEGIN;
DECLARE c CURSOR FOR SELECT * FROM t ORDER BY a;
SELECT mode FROM pg_locks WHERE relation = 't'::regclass AND pid = pg_backend_pid();
COMMIT;
CREATE ROLE cursor_opened_by_fetch;
BEGIN;
SAVEPOINT p;
SET LOCAL ROLE cursor_opened_by_fetch;
DECLARE c CURSOR FOR SELECT * FROM t ORDER BY a;
ROLLBACK TO p;
DECLARE c CURSOR FOR SELECT * FROM t ORDER BY a;
SET LOCAL ROLE cursor_opened_by_fetch;
FETCH 1 FROM c;
ROLLBACK;
DROP ROLE cursor_opened_by_fetch;

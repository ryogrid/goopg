# setup
CREATE TABLE t (a int PRIMARY KEY, b text)
CREATE TABLE c (a int REFERENCES t DEFERRABLE INITIALLY DEFERRED)
CREATE SEQUENCE s
CREATE PROCEDURE p(n int) LANGUAGE plpgsql AS $$ BEGIN INSERT INTO t VALUES (n); COMMIT; INSERT INTO t VALUES (n + 1); ROLLBACK; END $$
CREATE PROCEDURE q(n int) LANGUAGE plpgsql AS $$ BEGIN INSERT INTO t VALUES (n); END $$
# an error undoes the statements since the last Sync
\msg bind  INSERT INTO t VALUES (1); execute  0; bind  SELECT 1/0; execute  0; bind  INSERT INTO t VALUES (2); execute  0; sync
\msg bind  SELECT count(*) FROM t; execute  0; sync
\msg bind  INSERT INTO t VALUES (3); execute  0; bind  INSERT INTO t VALUES (3); execute  0; sync
\msg bind  INSERT INTO t VALUES (4); execute  0; sync; bind  SELECT 1/0; execute  0; sync
\msg bind  INSERT INTO t VALUES (5); execute  0; bind  SELECT nosuch; execute  0; sync
\msg bind  INSERT INTO t VALUES (6); execute  0; execute nosuch 0; sync
\msg bind  SELECT a FROM t ORDER BY a; execute  0; sync
# a statement sees those before it
\msg bind  INSERT INTO t VALUES (10, 'x'); execute  0; bind  UPDATE t SET b = b || 'y' WHERE a = 10; execute  0; bind  SELECT a, b FROM t ORDER BY a; execute  0; bind  DELETE FROM t WHERE a = 10; execute  0; bind  SELECT a, b FROM t ORDER BY a; execute  0; sync
\msg bind  CREATE TABLE n (a int); execute  0; bind  INSERT INTO n VALUES (1), (2); execute  0; bind  SELECT sum(a) FROM n; execute  0; bind  SELECT 1/0; execute  0; sync
\msg bind  SELECT to_regclass('n'); execute  0; sync
\msg bind  CREATE TABLE n (a int); execute  0; bind  INSERT INTO n VALUES (1), (2); execute  0; sync; bind  SELECT sum(a) FROM n; execute  0; sync
\msg bind  CREATE TYPE mood AS ENUM ('a'); execute  0; bind  ALTER TYPE mood ADD VALUE 'b'; execute  0; bind  SELECT 'b'::mood; execute  0; sync
\msg bind  SELECT now() AS a INTO TEMP n1; execute  0; bind  SELECT pg_sleep(0.01); execute  0; bind  SELECT a = now() FROM n1; execute  0; sync; bind  SELECT a = now() FROM n1; execute  0; sync
\msg bind  SELECT nextval('s'); execute  0; bind  SELECT currval('s'), lastval(); execute  0; sync
# rows in parts
\msg bind p SELECT a FROM generate_series(1, 5) a; execute p 2; bind q INSERT INTO t VALUES (20); execute q 0; execute p 2; execute p 2; execute p 2; sync; execute p 2; sync
\msg bind p SELECT 6 / (3 - a) FROM generate_series(1, 5) a; execute p 2; sync
\msg bind p SELECT 6 / (3 - a) FROM generate_series(1, 5) a; execute p 2; execute p 2; sync
\msg bind p SELECT count(*) FROM t; bind q INSERT INTO t VALUES (21); execute q 0; execute p 0; sync
\msg bind p SELECT a FROM t ORDER BY a FOR UPDATE; execute p 1; bind q DELETE FROM t WHERE a = 21; execute q 0; execute p 0; sync
# the commit fails
\msg bind  INSERT INTO c VALUES (99); execute  0; sync
\msg bind  INSERT INTO c VALUES (98); execute  0; bind  INSERT INTO t VALUES (98); execute  0; sync
\msg bind  INSERT INTO c VALUES (97); execute  0; bind  INSERT INTO t VALUES (96); execute  0; sync
\msg bind  SET CONSTRAINTS ALL IMMEDIATE; execute  0; bind  INSERT INTO c VALUES (95); execute  0; sync
SELECT a FROM c
SELECT a FROM t ORDER BY a
# transaction control
\msg bind  INSERT INTO t VALUES (30); execute  0; bind  ROLLBACK; execute  0; bind  INSERT INTO t VALUES (31); execute  0; sync
\msg bind  INSERT INTO t VALUES (32); execute  0; bind  COMMIT; execute  0; bind  SELECT 1/0; execute  0; sync
\msg bind  INSERT INTO t VALUES (33); execute  0; bind  BEGIN; execute  0; bind  INSERT INTO t VALUES (34); execute  0; sync; query ROLLBACK
\msg bind  BEGIN; execute  0; bind  INSERT INTO t VALUES (35); execute  0; bind  COMMIT; execute  0; bind  INSERT INTO t VALUES (36); execute  0; bind  SELECT 1/0; execute  0; sync
\msg bind  INSERT INTO t VALUES (37); execute  0; bind  SAVEPOINT x; execute  0; sync
\msg bind  SAVEPOINT x; execute  0; sync
\msg bind  INSERT INTO t VALUES (38); execute  0; bind  COMMIT AND CHAIN; execute  0; sync
\msg bind  SELECT count(*) FROM c; execute  0; bind  SET TRANSACTION ISOLATION LEVEL SERIALIZABLE; execute  0; sync
\msg bind  SET TRANSACTION READ ONLY; execute  0; bind  INSERT INTO t VALUES (39); execute  0; sync
SELECT a FROM t ORDER BY a
# statements that need a transaction block
\msg bind  LOCK TABLE t; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  LOCK TABLE t; execute  0; sync
\msg bind  DECLARE x CURSOR FOR SELECT a FROM t; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  DECLARE x CURSOR FOR SELECT a FROM t ORDER BY a; execute  0; bind  FETCH 2 FROM x; execute  0; sync; bind  FETCH 2 FROM x; execute  0; sync
\msg bind  DECLARE y CURSOR WITH HOLD FOR SELECT a FROM t ORDER BY a; execute  0; bind  FETCH 1 FROM y; execute  0; sync; bind  FETCH 1 FROM y; execute  0; bind  CLOSE y; execute  0; sync
# statements that cannot run in one
\msg bind  VACUUM t; execute  0; bind  VACUUM t; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  VACUUM t; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  COMMIT; execute  0; bind  VACUUM t; execute  0; sync
\msg bind  INSERT INTO t VALUES (40); execute  0; bind  CREATE INDEX CONCURRENTLY i ON t (b); execute  0; sync
\msg bind  CREATE INDEX CONCURRENTLY i ON t (b); execute  0; bind  DROP INDEX CONCURRENTLY i; execute  0; bind  SELECT 1/0; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  DROP DATABASE nosuch; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  CREATE DATABASE d1; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  DISCARD ALL; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  ALTER SYSTEM SET work_mem = '5MB'; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  DROP TABLESPACE nosuch; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  REINDEX TABLE CONCURRENTLY t; execute  0; sync
\msg bind  ANALYZE t; execute  0; bind  ANALYZE t, c; execute  0; sync
\msg bind  CALL p(50); execute  0; sync
\msg bind  INSERT INTO t VALUES (52); execute  0; bind  CALL p(53); execute  0; sync
\msg bind  INSERT INTO t VALUES (54); execute  0; bind  CALL q(55); execute  0; sync
SELECT a FROM t ORDER BY a
\msg begin; bind  SET TRANSACTION ISOLATION LEVEL SERIALIZABLE; execute  0; bind  SHOW transaction_isolation; execute  0; sync; query ROLLBACK
\msg begin; bind  SET LOCAL TRANSACTION READ ONLY; execute  0; bind  SHOW transaction_read_only; execute  0; bind  INSERT INTO t VALUES (59); execute  0; sync; query ROLLBACK
# settings
\msg bind  SET work_mem = '3MB'; execute  0; bind  SHOW work_mem; execute  0; sync; bind  SHOW work_mem; execute  0; sync
\msg bind  SET work_mem = '7MB'; execute  0; bind  SELECT 1/0; execute  0; sync; bind  SHOW work_mem; execute  0; sync
\msg bind  SET LOCAL work_mem = '8MB'; execute  0; bind  SHOW work_mem; execute  0; sync; bind  SHOW work_mem; execute  0; sync
\msg bind  SELECT 1; execute  0; bind  SET LOCAL work_mem = '8MB'; execute  0; bind  SHOW work_mem; execute  0; sync; bind  SHOW work_mem; execute  0; sync
\msg bind  SELECT set_config('work_mem', '9MB', true); execute  0; bind  SHOW work_mem; execute  0; sync; bind  SHOW work_mem; execute  0; sync
\msg bind  RESET work_mem; execute  0; bind  SELECT nosuch; execute  0; sync; bind  SHOW work_mem; execute  0; sync
# the scopes of SET
\msg bind  SET SESSION work_mem = '1MB'; execute  0; bind  SHOW work_mem; execute  0; sync
\msg bind  SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ ONLY; execute  0; bind  SHOW transaction_read_only; execute  0; sync
\msg bind  SHOW transaction_read_only; execute  0; bind  SHOW transaction_isolation; execute  0; sync
\msg bind  SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL READ COMMITTED, READ WRITE; execute  0; sync
\msg bind  SET SESSION nothing; execute  0; sync
# a Query message without Sync before it
\msg bind  INSERT INTO t VALUES (60); execute  0; query SELECT count(*) FROM t WHERE a = 60; sync

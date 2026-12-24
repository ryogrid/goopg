-- UPDATE and DELETE of a foreign table below a WITH list, joined on the server:
-- the target is one of the joined tables, not a second copy of its table
SET client_min_messages = warning;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
CREATE TABLE a (id int PRIMARY KEY, x int); CREATE TABLE b (id int, x int); CREATE TABLE log (id int);
INSERT INTO a SELECT i, i FROM generate_series(1, 200) i; INSERT INTO b VALUES (2, 20), (3, 30);
CREATE FOREIGN TABLE fa (id int, x int) SERVER lb OPTIONS (table_name 'a');
CREATE FOREIGN TABLE fb (id int, x int) SERVER lb OPTIONS (table_name 'b');
CREATE FOREIGN TABLE flog (id int) SERVER lb OPTIONS (table_name 'log');
ANALYZE fa; ANALYZE fb;
EXPLAIN (VERBOSE, COSTS OFF) WITH c AS MATERIALIZED (SELECT id FROM fb) UPDATE fa SET x = 0 FROM fb WHERE fa.id = fb.id;
WITH c AS (INSERT INTO log VALUES (1)) UPDATE fa SET x = 0 FROM fb WHERE fa.id = fb.id;
SELECT count(*), count(*) FILTER (WHERE x <> id), min(x) FROM a;
WITH c AS (INSERT INTO flog VALUES (2) RETURNING id) UPDATE fa SET x = fb.x FROM fb WHERE fa.id = fb.id RETURNING fa.*, fb.*, (SELECT id FROM c);
SELECT count(*), count(*) FILTER (WHERE x <> id), min(x) FROM a;
WITH c AS MATERIALIZED (SELECT id FROM fb) DELETE FROM fa USING fb WHERE fa.id = fb.id AND fb.id < 3 RETURNING fa.id, fb.x;
WITH c AS (DELETE FROM log RETURNING id), d AS (DELETE FROM fa USING fb WHERE fa.id = fb.id RETURNING fa.*) SELECT * FROM c, d ORDER BY 1, 2;
SELECT count(*), count(*) FILTER (WHERE x <> id), min(x) FROM a;

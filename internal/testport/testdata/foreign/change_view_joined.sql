-- UPDATE and DELETE with a join: views as the target, and joins in subqueries
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
CREATE TABLE b1 (id int, a int, b text); CREATE TABLE b2 (id int, c text);
CREATE TABLE b3 (id int, c text);
INSERT INTO b1 SELECT g, g % 3, 'b' || g FROM generate_series(1, 9) g; INSERT INTO b2 SELECT g, 'c' || g FROM generate_series(1, 9) g; INSERT INTO b3 SELECT * FROM b2;
CREATE FOREIGN TABLE f1 (id int, a int, b text) SERVER lo OPTIONS (table_name 'b1');
CREATE FOREIGN TABLE f2 (id int, c text) SERVER lo OPTIONS (table_name 'b2');
CREATE FOREIGN TABLE f3 (id int, c text) SERVER lo OPTIONS (table_name 'b3');
CREATE VIEW w1 AS SELECT * FROM f1 WHERE a > 0; CREATE VIEW w2 AS SELECT id, b, a FROM w1 WHERE id < 8 WITH CHECK OPTION;
CREATE VIEW j AS SELECT f2.id, f2.c FROM f2 JOIN f3 USING (id);
ALTER SERVER lo OPTIONS (fdw_startup_cost '1', fdw_tuple_cost '0.1'); ANALYZE f1, f2, f3; SET enable_mergejoin = off; SET enable_hashjoin = off; SET enable_nestloop = off;
-- the table below a view has a range-table entry after those of FROM, one for each view
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM w1 USING f2 WHERE w1.id = f2.id;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM w2 USING f2 WHERE w2.id = f2.id;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM w2 USING f2 JOIN f3 ON f2.id = f3.id WHERE w2.id = f2.id;
-- a join in a subquery of USING is sent whole too
EXPLAIN (COSTS OFF) DELETE FROM w2 x USING j WHERE x.id = j.id;
EXPLAIN (COSTS OFF) DELETE FROM f1 USING (SELECT f3.c, id FROM f2 JOIN f3 USING (id)) q WHERE f1.id = q.id RETURNING q.*, f1.b;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM w1 WHERE id IN (SELECT id FROM f2 WHERE c > 'c5');
EXPLAIN (VERBOSE, COSTS OFF) UPDATE w2 SET b = s.c FROM (SELECT id, c FROM f2 WHERE c > 'c3') s WHERE w2.id = s.id;
UPDATE w2 SET b = s.c FROM (SELECT id, c FROM f2 WHERE c > 'c3') s WHERE w2.id = s.id RETURNING w2.*, s.*;
UPDATE w2 SET b = y.b || 'z' FROM w2 y WHERE w2.id = y.id RETURNING w2.*, y.*;
DELETE FROM w2 USING f2 JOIN f3 ON f2.id = f3.id WHERE w2.id = f2.id AND f3.c < 'c5' RETURNING *;
DELETE FROM w1 WHERE id IN (SELECT id FROM f2 WHERE c > 'c7') RETURNING id;
UPDATE f1 SET b = q.c || f1.a FROM (SELECT f3.c || 'x' AS c, id FROM f2 JOIN f3 USING (id)) q WHERE f1.id = q.id AND f1.id > 6 RETURNING q.*, f1.*;
DELETE FROM f1 USING (SELECT f3.c || 'x' AS c, id FROM f2 JOIN f3 USING (id)) q WHERE f1.id = q.id AND f1.id = 5 RETURNING q.*, f1.b;
SELECT * FROM b1 ORDER BY id;

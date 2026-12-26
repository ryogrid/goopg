-- Scans below a UNION ALL or a LIMIT fetch only the columns that are read.
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
CREATE TABLE b1 (a int, b int, c text);
CREATE TABLE b2 (LIKE b1);
INSERT INTO b1 SELECT g, g % 100, 'x' || g FROM generate_series(1, 200) g;
INSERT INTO b2 SELECT 1000 + g, g, CASE WHEN g % 3 > 0 THEN 'y' || g END FROM generate_series(1, 200) g;
CREATE FOREIGN TABLE f1 (a int, b int, c text) SERVER lo OPTIONS (table_name 'b1');
CREATE FOREIGN TABLE f2 (a int, b int, c text) SERVER lo OPTIONS (table_name 'b2');
CREATE TABLE pt (a int, b int, c text) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE p1 PARTITION OF pt FOR VALUES FROM (0) TO (1000) SERVER lo OPTIONS (table_name 'b1');
CREATE FOREIGN TABLE p2 PARTITION OF pt FOR VALUES FROM (1000) TO (2000) SERVER lo OPTIONS (table_name 'b2');
CREATE TABLE loc (a int, b int, c text);
INSERT INTO loc VALUES (3, 1, 'l'), (5, 2, NULL);
ANALYZE loc;
CREATE FUNCTION odd(int) RETURNS bool LANGUAGE plpgsql AS 'BEGIN RETURN $1 % 2 = 1; END';
-- The remote statements, and the result.
CREATE FUNCTION remote(q text) RETURNS SETOF text LANGUAGE plpgsql AS $$
DECLARE l text;
BEGIN
  FOR l IN EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF) ' || q LOOP
    IF l ~ 'Remote SQL' THEN l := btrim(l); RETURN NEXT l; END IF;
  END LOOP;
  FOR l IN EXECUTE 'SELECT r::text FROM (' || q || ') r' LOOP RETURN NEXT l; END LOOP;
END $$;
EXPLAIN (VERBOSE, COSTS OFF) SELECT sum(a) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x;
SELECT * FROM remote('SELECT sum(a) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x');
SELECT * FROM remote('SELECT count(*) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x');
SELECT * FROM remote('SELECT count(*), count(x) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM loc UNION ALL SELECT * FROM f2) x WHERE c <> ''x3''');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x WHERE odd(b)');
SELECT * FROM remote('SELECT sum(b), max(d) FROM (SELECT a, b, c AS d FROM f1 UNION ALL SELECT b, a, c || ''q'' FROM f2) x');
SELECT sum(a), max(b) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x (b, a, r);
SELECT sum(p) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x (p);
SELECT sum(p) FROM (SELECT * FROM pt OFFSET 0) x (p);
SELECT * FROM remote('SELECT sum(a) FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2 ORDER BY b, a LIMIT 10) x');
SELECT * FROM remote('SELECT l.a, x.b FROM loc l, LATERAL (SELECT * FROM f1 WHERE a >= l.a AND a < 6 UNION ALL SELECT * FROM f2 WHERE a = l.a) x ORDER BY 1, 2');
SELECT * FROM remote('SELECT count(*) FROM (SELECT * FROM pt LIMIT 250) x');
SELECT * FROM remote('SELECT count(*) FROM (SELECT * FROM pt WHERE odd(b) LIMIT 50) x');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT * FROM pt OFFSET 0) x');
SELECT * FROM remote('SELECT x.a FROM (SELECT * FROM pt OFFSET 0) x JOIN loc USING (a) ORDER BY 1');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT a, b, c FROM pt ORDER BY 2 DESC, 1 LIMIT 7) x');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT a, -b AS d, c FROM pt ORDER BY d, a LIMIT 7) x');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT a, c FROM pt ORDER BY c NULLS FIRST, a LIMIT 7) x');
SELECT * FROM remote('SELECT sum(a) FROM (SELECT DISTINCT ON (b % 10) a, b, c FROM pt ORDER BY b % 10, a) x');
SELECT * FROM remote('SELECT count(*) FROM (SELECT DISTINCT b, c FROM pt OFFSET 0) x');
SELECT * FROM remote('SELECT sum(n) FROM (SELECT b, count(c) AS n FROM pt GROUP BY b OFFSET 0) x');
SELECT * FROM remote('SELECT a FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x WHERE EXISTS (SELECT FROM loc WHERE loc.b = x.b AND x.a < 10)');
SELECT * FROM remote('SELECT a FROM loc WHERE a IN (SELECT a FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x) ORDER BY 1');
SELECT * FROM remote('WITH x AS (SELECT * FROM f1 UNION ALL SELECT * FROM f2) SELECT max(b) FROM x');
CREATE VIEW v AS SELECT * FROM f1 UNION ALL SELECT * FROM f2;
SELECT * FROM remote('SELECT x.b, y.a FROM v x JOIN v y ON x.a = y.b WHERE y.a < 4 ORDER BY 1, 2');
SELECT * FROM remote('SELECT x FROM v x WHERE a = 7');
-- A volatile output is computed though nothing reads it.
CREATE FUNCTION note(int) RETURNS int LANGUAGE plpgsql VOLATILE AS 'BEGIN RAISE NOTICE ''note %'', $1; RETURN $1; END';
SELECT count(*) FROM (SELECT a, note(b) FROM f1 WHERE a < 3) x;
SELECT sum(a) FROM (SELECT a, note(b) AS n FROM f1 WHERE a < 3 OFFSET 0) x;
SELECT sum(a) FROM (SELECT a, note(b) AS n FROM f1 WHERE a < 3 UNION ALL SELECT b, note(a) FROM f2 WHERE b < 3) x;
SELECT sum(a) FROM (SELECT a, generate_series(1, b) FROM f1 WHERE a < 4 OFFSET 0) x;
-- Row marks read the whole row.
EXPLAIN (VERBOSE, COSTS OFF) SELECT x.a FROM loc, (SELECT * FROM f1 OFFSET 0) x WHERE x.a = loc.a FOR UPDATE OF loc;
SELECT x.a FROM loc, (SELECT * FROM f1 OFFSET 0) x WHERE x.a = loc.a ORDER BY 1 FOR UPDATE OF loc;
UPDATE loc SET b = x.b + 1 FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x WHERE x.a = loc.a RETURNING loc.*;
DELETE FROM loc USING (SELECT * FROM pt OFFSET 0) x WHERE x.a = loc.a AND x.a = 5 RETURNING loc.*;
INSERT INTO loc SELECT a, 9 FROM (SELECT * FROM f1 UNION ALL SELECT * FROM f2) x WHERE a % 1000 = 9 RETURNING *;
SELECT * FROM remote('SELECT count(*) FROM (SELECT a, random() FROM f1 WHERE a < 3) x');
SELECT * FROM remote('SELECT a FROM (SELECT a, random() FROM f1) x ORDER BY a LIMIT 2');
SELECT a, count(*) FROM (SELECT a, note(b) FROM f1 WHERE a < 3) x GROUP BY a ORDER BY a;
-- The outputs of a grouping by partitions are not columns of the scans below it.
SET enable_partitionwise_aggregate = on;
SELECT * FROM remote('SELECT sum(x.s) FROM (SELECT a, sum(b) AS s FROM pt WHERE odd(a) GROUP BY a) x');
SELECT * FROM remote('SELECT sum(x.s) FROM (SELECT a, sum(b) AS s FROM pt WHERE odd(a) GROUP BY a LIMIT 1000) x');
SELECT * FROM remote('SELECT sum(x.s) FROM (SELECT a, sum(b) AS s FROM pt WHERE odd(a) GROUP BY a UNION ALL SELECT a, b FROM f1) x');
SELECT * FROM remote('SELECT x.s, loc.b FROM loc LEFT JOIN (SELECT a, b % 7 AS m, max(c) AS s FROM pt WHERE odd(a) GROUP BY a, b % 7) x ON x.a = loc.a ORDER BY 2');
SELECT * FROM remote('SELECT sum(x.s) FROM (SELECT DISTINCT ON (a) a, sum(b) AS s FROM pt WHERE odd(a) GROUP BY a) x');
RESET enable_partitionwise_aggregate;

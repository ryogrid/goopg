-- an IN with a grouped subquery adds one entry to the range table, a simple one its tables too
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, use_remote_estimate ''true'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
CREATE TABLE o0 (k int, c int); CREATE TABLE o1 (k int, c int); CREATE TABLE i0 (k int, q int); CREATE TABLE i1 (k int, q int);
INSERT INTO o0 SELECT g, g % 7 FROM generate_series(0, 1998, 2) g; INSERT INTO o1 SELECT g, g % 7 FROM generate_series(1, 1999, 2) g;
INSERT INTO i0 SELECT k, n FROM o0, generate_series(1, 3) n; INSERT INTO i1 SELECT k, n FROM o1, generate_series(1, 3) n;
ANALYZE o0; ANALYZE o1; ANALYZE i0; ANALYZE i1;
CREATE TABLE i (k int, q int) PARTITION BY RANGE (k);
CREATE TABLE o (k int, c int) PARTITION BY RANGE (k);
CREATE FOREIGN TABLE fo0 PARTITION OF o FOR VALUES FROM (0) TO (1000) SERVER lb OPTIONS (table_name 'o0');
CREATE FOREIGN TABLE fo1 PARTITION OF o FOR VALUES FROM (1000) TO (2000) SERVER lb OPTIONS (table_name 'o1');
CREATE FOREIGN TABLE fi0 PARTITION OF i FOR VALUES FROM (0) TO (1000) SERVER lb OPTIONS (table_name 'i0');
CREATE FOREIGN TABLE fi1 PARTITION OF i FOR VALUES FROM (1000) TO (2000) SERVER lb OPTIONS (table_name 'i1');
ANALYZE o; ANALYZE i;
SET enable_partitionwise_join = on;
CREATE FUNCTION remote(q text) RETURNS SETOF text LANGUAGE plpgsql AS $$
DECLARE l text;
BEGIN
  FOR l IN EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF) ' || q LOOP
    IF l LIKE '%Remote SQL%INNER%' THEN RETURN NEXT trim(both from l); END IF;
  END LOOP;
END $$;
SELECT remote('SELECT o.k, i.q FROM o JOIN i ON o.k = i.k WHERE o.k IN (SELECT k FROM i GROUP BY k HAVING sum(q) > 5000)');
SELECT remote('SELECT o.k, sum(i.q) FROM o, i WHERE o.k = i.k AND o.k IN (SELECT k FROM i GROUP BY k HAVING sum(q) > 5000) GROUP BY o.k ORDER BY 1');
SELECT remote('SELECT o.k, i.q FROM o JOIN i ON o.k = i.k WHERE i.q < 2 AND o.k IN (SELECT k FROM i i2 WHERE q > 7)');

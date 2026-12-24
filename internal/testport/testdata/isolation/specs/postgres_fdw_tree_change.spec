# UPDATE and DELETE of a partitioned table with a foreign partition, whose local
# rows are changed while the statement waits for them.

setup
{
  CREATE EXTENSION IF NOT EXISTS postgres_fdw;
  DO $d$ BEGIN
    EXECUTE format('CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host %L, port %L, dbname %L)',
      '127.0.0.1', current_setting('port'), current_database());
  END $d$;
  CREATE USER MAPPING FOR CURRENT_USER SERVER loopback OPTIONS (user 'postgres');
  CREATE TABLE d (k int, w text);
  CREATE TABLE r (id int, k int, v text);
  CREATE TABLE p (id int, k int, v text) PARTITION BY RANGE (id);
  CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10);
  CREATE FOREIGN TABLE p2 PARTITION OF p FOR VALUES FROM (10) TO (20) SERVER loopback OPTIONS (table_name 'r');
  CREATE TABLE p3 PARTITION OF p FOR VALUES FROM (20) TO (30);
}

setup
{
  INSERT INTO d VALUES (1, 'one'), (2, 'two'), (3, 'three');
  INSERT INTO p VALUES (1, 1, 'a'), (2, 2, 'b'), (11, 1, 'c'), (12, 2, 'd'), (21, 1, 'e'), (22, 2, 'f');
}

teardown
{
  DROP TABLE p, r, d;
  DROP SERVER loopback CASCADE;
}

session s1
setup { BEGIN; }
step s1v { UPDATE p1 SET v = v || '-1' WHERE id = 1; UPDATE p3 SET v = v || '-1' WHERE id = 21; }
step s1k { UPDATE p1 SET k = 2 WHERE id = 1; UPDATE p3 SET k = 9 WHERE id = 21; }
step s1d { DELETE FROM p1 WHERE id = 1; }
step s1m { UPDATE p SET id = 23 WHERE id = 1; }
step s1c { COMMIT; }

session s2
step s2u { UPDATE p SET v = p.v || d.w FROM d WHERE d.k = p.k AND d.k < 3 RETURNING p.*, d.*; }
step s2o { UPDATE p SET v = v || '-2' WHERE k = 1 RETURNING tableoid::regclass, old.v, new.v; }
step s2d { DELETE FROM p USING d WHERE d.k = p.k AND d.w = 'one' RETURNING p.*, d.*; }
step s2r { SELECT tableoid::regclass, * FROM p ORDER BY id, v; }

permutation s1v s2u s1c s2r
permutation s1k s2u s1c s2r
permutation s1d s2u s1c s2r
permutation s1m s2u s1c s2r
permutation s1v s2o s1c s2r
permutation s1k s2o s1c s2r
permutation s1v s2d s1c s2r
permutation s1k s2d s1c s2r
permutation s1d s2d s1c s2r

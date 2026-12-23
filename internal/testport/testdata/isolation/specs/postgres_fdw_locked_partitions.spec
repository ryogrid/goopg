# SELECT FOR UPDATE that waits for a concurrent update of a partitioned table
# with a foreign partition, and with partitionwise joins.

setup
{
 CREATE EXTENSION IF NOT EXISTS postgres_fdw;
 DO $d$ BEGIN
  EXECUTE format('CREATE SERVER rm_loop FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host %L, port %L, dbname %L)',
    '127.0.0.1', current_setting('port'), current_database());
 END $d$;
 CREATE USER MAPPING FOR CURRENT_USER SERVER rm_loop OPTIONS (user 'postgres');
 CREATE TABLE rm_far (t text, a int, b int);
 INSERT INTO rm_far VALUES ('eleven', 11, 1), ('twelve', 12, 2);
 CREATE TABLE rm_p (a int, b int, t text) PARTITION BY RANGE (a);
 CREATE TABLE rm_p1 PARTITION OF rm_p FOR VALUES FROM (0) TO (10);
 CREATE FOREIGN TABLE rm_p2 PARTITION OF rm_p FOR VALUES FROM (10) TO (20) SERVER rm_loop OPTIONS (table_name 'rm_far');
 INSERT INTO rm_p1 VALUES (1, 1, 'one'), (2, 2, 'two');
 CREATE TABLE rm_q (a int, b int) PARTITION BY RANGE (a);
 CREATE TABLE rm_q1 PARTITION OF rm_q FOR VALUES FROM (0) TO (10);
 CREATE TABLE rm_q2 PARTITION OF rm_q FOR VALUES FROM (10) TO (20);
 INSERT INTO rm_q VALUES (1, 1), (2, 2), (11, 1), (12, 2);
 CREATE TABLE rm_r (a int, b int) PARTITION BY RANGE (a);
 CREATE TABLE rm_r1 PARTITION OF rm_r FOR VALUES FROM (0) TO (10);
 CREATE TABLE rm_r2 PARTITION OF rm_r FOR VALUES FROM (10) TO (20);
 INSERT INTO rm_r VALUES (1, 1), (2, 2), (11, 1), (12, 2);
 CREATE INDEX rm_r_a ON rm_r (a);
 CREATE TABLE rm_t (a int, b int);
 INSERT INTO rm_t VALUES (1, 1), (2, 2), (3, 1);
}

teardown
{
 DROP TABLE rm_p, rm_far, rm_q, rm_r, rm_t;
 DROP SERVER rm_loop CASCADE;
}

session s1
setup		{ BEGIN; }
step up		{ UPDATE rm_p1 SET b = b + 100, t = t || '!' WHERE a = 1; }
step uq		{ UPDATE rm_q SET b = b + 100 WHERE a IN (1, 11); }
step ut		{ UPDATE rm_t SET b = b + 1 WHERE a = 1; }
step mq		{ UPDATE rm_q SET a = 5 WHERE a = 11; }
step dq		{ DELETE FROM rm_q WHERE a = 11; }
step c1		{ COMMIT; }

session s2
setup		{ BEGIN; SET LOCAL enable_partitionwise_join = on; }
step ix		{ SET LOCAL enable_seqscan = off; }
step nl		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; }
step mj		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_nestloop = off; }
step f1		{ SELECT * FROM rm_p ORDER BY a FOR UPDATE; }
step f2		{ SELECT * FROM rm_p WHERE b = 1 ORDER BY a FOR UPDATE; }
step f3		{ SELECT * FROM rm_t, rm_p WHERE rm_t.b = rm_p.b ORDER BY rm_t.a, rm_p.a FOR UPDATE OF rm_t; }
step f4		{ SELECT * FROM rm_t, rm_p WHERE rm_t.b = rm_p.b ORDER BY rm_t.a, rm_p.a FOR UPDATE; }
step f5		{ SELECT * FROM rm_q, rm_p WHERE rm_q.a = rm_p.a ORDER BY rm_q.a FOR UPDATE OF rm_q; }
step f6		{ SELECT * FROM rm_q, rm_p WHERE rm_q.a = rm_p.a AND rm_q.b = rm_p.b ORDER BY rm_q.a FOR UPDATE; }
step j1		{ SELECT * FROM rm_q, rm_r WHERE rm_q.a = rm_r.a ORDER BY rm_q.a FOR UPDATE; }
step j2		{ SELECT * FROM rm_q, rm_r WHERE rm_q.a = rm_r.a AND rm_q.b < 50 ORDER BY rm_q.a FOR UPDATE; }
step j3		{ SELECT * FROM rm_q LEFT JOIN rm_r ON rm_q.a = rm_r.a AND rm_q.b = rm_r.b ORDER BY rm_q.a FOR UPDATE OF rm_q; }
step j4		{ SELECT * FROM rm_q, rm_r, rm_t WHERE rm_q.a = rm_r.a AND rm_t.b = rm_q.b ORDER BY rm_q.a, rm_t.a FOR UPDATE OF rm_t, rm_q; }
step j5		{ SELECT * FROM rm_q WHERE EXISTS (SELECT 1 FROM rm_r WHERE rm_q.a = rm_r.a AND rm_q.b = rm_r.b) ORDER BY a FOR UPDATE; }
step j6		{ SELECT rm_q.tableoid::regclass, rm_r.tableoid::regclass, * FROM rm_q, rm_r WHERE rm_q.a = rm_r.a ORDER BY rm_q.a FOR SHARE OF rm_r, rm_q; }
step c2		{ COMMIT; }

permutation up f1 c1 c2
permutation up f2 c1 c2
permutation ut f3 c1 c2
permutation ut f4 c1 c2
permutation uq f5 c1 c2
permutation up f6 c1 c2
permutation nl ut f3 c1 c2
permutation nl ut f4 c1 c2
permutation nl uq f5 c1 c2
permutation nl uq f6 c1 c2
permutation uq j1 c1 c2
permutation ix nl uq j1 c1 c2
permutation mj uq j1 c1 c2
permutation uq j2 c1 c2
permutation ix nl uq j2 c1 c2
permutation mj uq j2 c1 c2
permutation uq j3 c1 c2
permutation ix nl uq j3 c1 c2
permutation mj uq j3 c1 c2
permutation uq j4 c1 c2
permutation ix nl uq j4 c1 c2
permutation mj uq j4 c1 c2
permutation uq j5 c1 c2
permutation ix nl uq j5 c1 c2
permutation mj uq j5 c1 c2
permutation uq j6 c1 c2
permutation ix nl uq j6 c1 c2
permutation mj uq j6 c1 c2
permutation ut j4 c1 c2
permutation dq j1 c1 c2
permutation dq j4 c1 c2
permutation dq j5 c1 c2
permutation mq j1 c1 c2

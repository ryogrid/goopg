# SELECT FOR UPDATE that waits for a concurrent update, by the kind of node
# that is between LockRows and the locked table or beside it.

setup
{
 CREATE TABLE rm_p (a int, b int, t text) PARTITION BY RANGE (a);
 CREATE TABLE rm_p1 PARTITION OF rm_p FOR VALUES FROM (0) TO (10);
 CREATE TABLE rm_p2 (t text, junk int, b int, a int);
 ALTER TABLE rm_p2 DROP COLUMN junk;
 ALTER TABLE rm_p ATTACH PARTITION rm_p2 FOR VALUES FROM (10) TO (20);
 CREATE TABLE rm_p3 PARTITION OF rm_p FOR VALUES FROM (20) TO (30);
 INSERT INTO rm_p VALUES (1, 1, 'one'), (2, 2, 'two'), (11, 1, 'eleven'), (12, 2, 'twelve'), (21, 1, 'twentyone');
 CREATE INDEX rm_p_b ON rm_p (b);
 CREATE INDEX rm_p_a ON rm_p (a);
 CREATE TABLE rm_one (a int, b int) PARTITION BY RANGE (a);
 CREATE TABLE rm_one1 PARTITION OF rm_one FOR VALUES FROM (0) TO (100);
 INSERT INTO rm_one VALUES (1, 1), (2, 2);
 CREATE TABLE rm_i (a int, b int);
 CREATE TABLE rm_i1 (c int) INHERITS (rm_i);
 INSERT INTO rm_i VALUES (1, 1), (2, 2);
 INSERT INTO rm_i1 VALUES (11, 1, 5), (12, 2, 6);
 CREATE TABLE rm_t (a int, b int, n int);
 INSERT INTO rm_t VALUES (1, 1, 1), (2, 2, 2), (3, 1, NULL);
 CREATE INDEX rm_t_ab ON rm_t (a, b);
 CREATE INDEX rm_t_n ON rm_t (n);
 CREATE TABLE rm_o (x int, y int);
 INSERT INTO rm_o VALUES (1, 10), (2, 20), (11, 110);
 CREATE FUNCTION rm_f() RETURNS SETOF int LANGUAGE sql AS 'SELECT x FROM rm_o';
}

teardown
{
 DROP FUNCTION rm_f();
 DROP TABLE rm_p, rm_one, rm_i, rm_i1, rm_t, rm_o;
}

session s1
setup		{ BEGIN; }
step up		{ UPDATE rm_p SET b = b + 100, t = t || '!' WHERE a IN (1, 11); }
step uone	{ UPDATE rm_one SET b = b + 100 WHERE a = 1; }
step ui		{ UPDATE rm_i SET b = b + 100 WHERE a IN (1, 11); }
step ut		{ UPDATE rm_t SET b = b + 100 WHERE a = 1; }
step un		{ UPDATE rm_t SET n = 7 WHERE a = 3; }
step dp		{ DELETE FROM rm_p WHERE a = 11; }
step c1		{ COMMIT; }

session s2
setup		{ BEGIN; SET LOCAL enable_seqscan = on; }
step hj		{ SET LOCAL enable_mergejoin = off; SET LOCAL enable_nestloop = off; }
step mj		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_nestloop = off; }
step nl		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; }
step ix		{ SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; }
step bm		{ SET LOCAL enable_seqscan = off; SET LOCAL enable_indexscan = off; }
step pw		{ SET LOCAL enable_partitionwise_join = on; }
step p		{ SELECT * FROM rm_p FOR UPDATE; }
step pq		{ SELECT * FROM rm_p WHERE b = 1 FOR UPDATE; }
step pqo	{ SELECT * FROM rm_p WHERE b < 50 ORDER BY t FOR UPDATE; }
step pql	{ SELECT * FROM rm_p WHERE b < 50 ORDER BY a LIMIT 2 FOR UPDATE; }
step pt		{ SELECT tableoid::regclass, b, a FROM rm_p FOR UPDATE; }
step pj		{ SELECT * FROM rm_p, rm_o WHERE a = x ORDER BY a FOR UPDATE; }
step pjo	{ SELECT * FROM rm_o, rm_p WHERE a = x ORDER BY a FOR UPDATE OF rm_o; }
step pjb	{ SELECT * FROM rm_p, rm_o WHERE a = x AND b = 1 ORDER BY a FOR UPDATE OF rm_p; }
step pjl	{ SELECT * FROM rm_p LEFT JOIN rm_o ON a = x ORDER BY a FOR UPDATE OF rm_p; }
step ps		{ SELECT p.*, q.b FROM rm_p p, rm_p q WHERE p.a = q.a ORDER BY p.a FOR UPDATE OF p; }
step pe		{ SELECT * FROM rm_p WHERE a IN (SELECT x FROM rm_o) ORDER BY a FOR UPDATE; }
step one	{ SELECT * FROM rm_one WHERE b = 1 FOR UPDATE; }
step onej	{ SELECT * FROM rm_one, rm_o WHERE a = x ORDER BY a FOR UPDATE; }
step i		{ SELECT * FROM rm_i FOR UPDATE; }
step iq		{ SELECT * FROM rm_i WHERE b = 1 FOR UPDATE; }
step ij		{ SELECT * FROM rm_o, rm_i WHERE a = x ORDER BY a FOR UPDATE OF rm_i; }
step tf		{ SELECT * FROM rm_t, generate_series(1, 2) g WHERE a = g ORDER BY a FOR UPDATE OF rm_t; }
step tfq	{ SELECT * FROM rm_t, generate_series(1, 2) g WHERE b = g ORDER BY a FOR UPDATE; }
step tfl	{ SELECT * FROM rm_t, generate_series(1, b) g ORDER BY a, g FOR UPDATE OF rm_t; }
step tff	{ SELECT * FROM rm_t, rm_f() g WHERE b = g ORDER BY a FOR UPDATE; }
step tfs	{ SELECT * FROM rm_t LEFT JOIN rm_f() g ON b = g ORDER BY a FOR UPDATE OF rm_t; }
step to		{ SELECT * FROM rm_t, unnest(ARRAY[1, 2]) WITH ORDINALITY u(e, o) WHERE b = o ORDER BY a FOR UPDATE OF rm_t; }
step tv		{ SELECT * FROM rm_t, (VALUES (1, 'x'), (2, 'y')) v(k, l) WHERE b = k ORDER BY a FOR UPDATE; }
step tw		{ WITH w AS MATERIALIZED (SELECT x, y FROM rm_o) SELECT * FROM rm_t, w WHERE b = x ORDER BY a FOR UPDATE; }
step twi	{ WITH w AS (SELECT x, count(*) FROM rm_o GROUP BY x) SELECT * FROM rm_t, w WHERE b = x ORDER BY a FOR UPDATE; }
step ta		{ SELECT * FROM rm_t, (SELECT x, count(*) FROM rm_o GROUP BY x) s WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step td		{ SELECT * FROM rm_t, (SELECT DISTINCT x FROM rm_o) s WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step tu		{ SELECT * FROM rm_t, (SELECT x FROM rm_o UNION ALL SELECT y FROM rm_o) s WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step tud	{ SELECT * FROM rm_t, (SELECT x FROM rm_o UNION SELECT y FROM rm_o) s WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step tl		{ SELECT * FROM rm_t, (SELECT x FROM rm_o ORDER BY x LIMIT 2) s WHERE b = x ORDER BY a FOR UPDATE; }
step tr		{ SELECT * FROM rm_t, (SELECT x, row_number() OVER (ORDER BY y) FROM rm_o) s WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step tll	{ SELECT * FROM rm_t, LATERAL (SELECT count(*) FROM rm_o WHERE x = b) s ORDER BY a FOR UPDATE OF rm_t; }
step trc	{ WITH RECURSIVE r(k) AS (SELECT 1 UNION ALL SELECT k + 1 FROM r WHERE k < 3) SELECT * FROM rm_t, r WHERE b = k ORDER BY a FOR UPDATE; }
step tj		{ SELECT * FROM rm_t, rm_o WHERE b = x ORDER BY a FOR UPDATE OF rm_t; }
step tsr	{ SELECT generate_series(1, 2) g, a, b FROM rm_t WHERE b < 50 FOR UPDATE; }
step tni	{ SELECT * FROM rm_t WHERE NOT EXISTS (SELECT 1 FROM rm_o WHERE x = b + 100) ORDER BY a FOR UPDATE; }
step tnn	{ SELECT * FROM rm_t WHERE b NOT IN (SELECT x + 100 FROM rm_o) ORDER BY a FOR UPDATE; }
step tex	{ SELECT * FROM rm_t WHERE EXISTS (SELECT 1 FROM rm_o WHERE x = b) ORDER BY a FOR UPDATE; }
step tsq	{ SELECT * FROM (SELECT a, b FROM rm_t WHERE b = 1) s FOR UPDATE; }
step tsl	{ SELECT * FROM (SELECT a, b FROM rm_t WHERE b < 50 OFFSET 0) s, rm_o WHERE b = x FOR UPDATE OF s; }
step tab	{ SELECT * FROM rm_t WHERE a = 1 AND b = 1 FOR UPDATE; }
step tb		{ SELECT * FROM rm_t WHERE b = 1 ORDER BY a FOR UPDATE; }
step tal	{ SELECT * FROM rm_t AS r(k, l) WHERE k = 1 AND l = 1 FOR UPDATE; }
step tnu	{ SELECT * FROM rm_t WHERE n IS NULL FOR UPDATE; }
step tcq	{ SELECT * FROM rm_t WHERE b = 1 AND current_date > '2000-01-01' ORDER BY a FOR UPDATE; }
step tc		{ SELECT ctid, b FROM rm_t WHERE a = 1 FOR UPDATE; }
step c2		{ COMMIT; }

permutation up p c1 c2
permutation up pq c1 c2
permutation up pqo c1 c2
permutation up pql c1 c2
permutation up pt c1 c2
permutation up pj c1 c2
permutation up pjo c1 c2
permutation up pjb c1 c2
permutation up pjl c1 c2
permutation up ps c1 c2
permutation up pe c1 c2
permutation dp pq c1 c2
permutation dp pj c1 c2
permutation dp ps c1 c2
permutation hj up pj c1 c2
permutation hj up pjb c1 c2
permutation hj up pjl c1 c2
permutation mj up pj c1 c2
permutation mj up pjb c1 c2
permutation mj up pjl c1 c2
permutation nl up pj c1 c2
permutation nl up pjb c1 c2
permutation nl up pjl c1 c2
permutation ix up pq c1 c2
permutation ix up pj c1 c2
permutation ix up pjb c1 c2
permutation ix up ps c1 c2
permutation bm up pq c1 c2
permutation ix nl up pjb c1 c2
permutation pw up ps c1 c2
permutation uone one c1 c2
permutation uone onej c1 c2
permutation ui i c1 c2
permutation ui iq c1 c2
permutation ui ij c1 c2
permutation ut tf c1 c2
permutation ut tfq c1 c2
permutation ut tfl c1 c2
permutation ut tff c1 c2
permutation ut tfs c1 c2
permutation ut to c1 c2
permutation ut tv c1 c2
permutation ut tw c1 c2
permutation ut twi c1 c2
permutation ut ta c1 c2
permutation ut td c1 c2
permutation ut tu c1 c2
permutation ut tud c1 c2
permutation ut tl c1 c2
permutation ut tr c1 c2
permutation ut tll c1 c2
permutation ut trc c1 c2
permutation ut tj c1 c2
permutation ut tsr c1 c2
permutation ut tni c1 c2
permutation ut tnn c1 c2
permutation ut tex c1 c2
permutation ut tsq c1 c2
permutation ut tsl c1 c2
permutation ut tab c1 c2
permutation ut tb c1 c2
permutation ut tal c1 c2
permutation ut tcq c1 c2
permutation ut tc c1 c2
permutation hj ut tfq c1 c2
permutation hj ut tv c1 c2
permutation hj ut ta c1 c2
permutation hj ut tu c1 c2
permutation hj ut tj c1 c2
permutation hj ut tll c1 c2
permutation hj ut tex c1 c2
permutation hj ut tni c1 c2
permutation hj ut tw c1 c2
permutation mj ut tfq c1 c2
permutation mj ut tv c1 c2
permutation mj ut ta c1 c2
permutation mj ut tu c1 c2
permutation mj ut tj c1 c2
permutation mj ut tll c1 c2
permutation mj ut tex c1 c2
permutation mj ut tni c1 c2
permutation mj ut tw c1 c2
permutation nl ut tfq c1 c2
permutation nl ut tv c1 c2
permutation nl ut ta c1 c2
permutation nl ut tu c1 c2
permutation nl ut tj c1 c2
permutation nl ut tll c1 c2
permutation nl ut tex c1 c2
permutation nl ut tni c1 c2
permutation nl ut tw c1 c2
permutation ix ut tab c1 c2
permutation ix ut tb c1 c2
permutation ix ut tal c1 c2
permutation ix ut tj c1 c2
permutation ix ut tex c1 c2
permutation ix ut tni c1 c2
permutation ix ut tnn c1 c2
permutation ix ut tll c1 c2
permutation un tnu c1 c2
permutation ix un tnu c1 c2
permutation ix nl ut tj c1 c2
permutation bm ut tab c1 c2

# SELECT FOR UPDATE of partitioned tables that waits for a concurrent change:
# with NOWAIT and SKIP LOCKED, in subqueries, and if the row moves to another
# partition.
#
# Not here: a pulled-up UNION ALL beside the locked table. PostgreSQL checks the
# locked row again with all rows of the members, and not with the one that the
# join had.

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
step mv		{ UPDATE rm_p SET a = 5 WHERE a = 11; }
step dp		{ DELETE FROM rm_p WHERE a = 11; }
step ut		{ UPDATE rm_t SET b = b + 1 WHERE a = 1; }
step ui		{ UPDATE rm_i SET b = b + 100 WHERE a IN (1, 11); }
step uo		{ UPDATE rm_o SET y = y + 1000 WHERE x = 1; }
step c1		{ COMMIT; }

session s2
setup		{ BEGIN; SET LOCAL enable_partitionwise_join = off; }
step ix		{ SET LOCAL enable_seqscan = off; }
step nl		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; }
step pn		{ SELECT * FROM rm_p WHERE b = 1 ORDER BY a FOR UPDATE NOWAIT; }
step psk		{ SELECT * FROM rm_p ORDER BY a FOR UPDATE SKIP LOCKED; }
step pskl		{ SELECT * FROM rm_p ORDER BY a LIMIT 2 FOR UPDATE SKIP LOCKED; }
step pjn		{ SELECT * FROM rm_p, rm_o WHERE a = x ORDER BY a FOR UPDATE OF rm_p NOWAIT; }
step pks		{ SELECT * FROM rm_p WHERE b < 50 ORDER BY a FOR KEY SHARE; }
step psub		{ SELECT * FROM (SELECT a, b FROM rm_p WHERE b = 1) s ORDER BY a FOR UPDATE; }
step psubj		{ SELECT * FROM (SELECT p.a, p.b, y FROM rm_p p, rm_o WHERE p.a = x) s WHERE b = 1 ORDER BY a FOR UPDATE; }
step pex		{ SELECT * FROM rm_p p WHERE EXISTS (SELECT 1 FROM rm_o WHERE x = p.a AND y > p.b) ORDER BY a FOR UPDATE; }
step pnex		{ SELECT * FROM rm_p p WHERE NOT EXISTS (SELECT 1 FROM rm_o WHERE x = p.b) ORDER BY a FOR UPDATE; }
step pnin		{ SELECT * FROM rm_t WHERE b NOT IN (SELECT x FROM rm_o WHERE x > 1) ORDER BY a FOR UPDATE; }
step psl		{ SELECT a, b, (SELECT y FROM rm_o WHERE x = p.b) FROM rm_p p ORDER BY a FOR UPDATE; }
step plat		{ SELECT * FROM rm_t, LATERAL (SELECT * FROM rm_p WHERE rm_p.b = rm_t.b) l ORDER BY 1, l.a FOR UPDATE OF rm_t; }
step platl		{ SELECT * FROM rm_t, LATERAL (SELECT * FROM rm_p WHERE rm_p.b = rm_t.b ORDER BY a LIMIT 1) l ORDER BY 1 FOR UPDATE OF rm_t; }
step pcte		{ WITH w AS (SELECT * FROM rm_p FOR UPDATE) SELECT * FROM w WHERE b = 1 ORDER BY a; }
step pctel		{ WITH w AS MATERIALIZED (SELECT * FROM rm_o) SELECT * FROM rm_p, w WHERE b = x ORDER BY a FOR UPDATE OF rm_p; }
step pagg		{ SELECT * FROM rm_p, (SELECT max(x) AS m, count(*) FROM rm_o) q WHERE a <= m ORDER BY a FOR UPDATE OF rm_p; }
step pself		{ SELECT p.a, p.b, q.b FROM rm_p p JOIN rm_p q ON p.b = q.b ORDER BY 1, q.a FOR UPDATE; }
step p2		{ SELECT * FROM rm_p, rm_i WHERE rm_p.a = rm_i.a ORDER BY 1 FOR UPDATE; }
step pct		{ SELECT ctid IS NOT NULL, tableoid::regclass, a, b FROM rm_p WHERE b = 1 ORDER BY a FOR UPDATE; }
step pwr		{ SELECT p FROM rm_p p WHERE b = 1 ORDER BY a FOR UPDATE; }
step pfull		{ SELECT * FROM rm_o LEFT JOIN rm_p ON a = x AND b < 50 ORDER BY x FOR UPDATE OF rm_o; }
step pconst		{ SELECT 1 FROM rm_p WHERE a = 11 FOR UPDATE; }
step pparent		{ SELECT * FROM rm_p1 WHERE b = 1 FOR UPDATE; }
step only		{ SELECT * FROM ONLY rm_i WHERE b = 1 FOR UPDATE; }
step c2		{ COMMIT; }

permutation up pn c1 c2
permutation up psk c1 c2
permutation up pskl c1 c2
permutation up pjn c1 c2
permutation up pks c1 c2
permutation ix nl up pks c1 c2
permutation up psub c1 c2
permutation ix nl up psub c1 c2
permutation up psubj c1 c2
permutation ix nl up psubj c1 c2
permutation up pex c1 c2
permutation ix nl up pex c1 c2
permutation up pnex c1 c2
permutation ix nl up pnex c1 c2
permutation ut pnin c1 c2
permutation ix nl ut pnin c1 c2
permutation up psl c1 c2
permutation ix nl up psl c1 c2
permutation ut plat c1 c2
permutation ix nl ut plat c1 c2
permutation ut platl c1 c2
permutation ix nl ut platl c1 c2
permutation up pcte c1 c2
permutation ix nl up pcte c1 c2
permutation up pctel c1 c2
permutation ix nl up pctel c1 c2
permutation up pagg c1 c2
permutation ix nl up pagg c1 c2
permutation up pself c1 c2
permutation ix nl up pself c1 c2
permutation up p2 c1 c2
permutation ix nl up p2 c1 c2
permutation ui p2 c1 c2
permutation ix nl ui p2 c1 c2
permutation up pct c1 c2
permutation ix nl up pct c1 c2
permutation up pwr c1 c2
permutation ix nl up pwr c1 c2
permutation uo pfull c1 c2
permutation ix nl uo pfull c1 c2
permutation up pfull c1 c2
permutation ix nl up pfull c1 c2
permutation up pconst c1 c2
permutation ix nl up pconst c1 c2
permutation up pparent c1 c2
permutation ix nl up pparent c1 c2
permutation ui only c1 c2
permutation ix nl ui only c1 c2
permutation mv psub c1 c2
permutation dp psub c1 c2
permutation mv psubj c1 c2
permutation dp psubj c1 c2
permutation mv pself c1 c2
permutation dp pself c1 c2
permutation mv pct c1 c2
permutation dp pct c1 c2
permutation mv pconst c1 c2
permutation dp pconst c1 c2
permutation uo psubj c1 c2
permutation uo pex c1 c2

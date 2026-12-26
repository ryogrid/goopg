# SELECT FOR UPDATE over a semi or anti join whose outer row another session
# moves to a different match: the inner row that was found first counts.

setup
{
 CREATE TABLE sj_l (a int, b text);
 CREATE TABLE sj_y (id int, c text);
 CREATE TABLE sj_z (id int, c text);
 CREATE TABLE sj_p (id int, c text) PARTITION BY LIST (id);
 CREATE TABLE sj_p1 PARTITION OF sj_p FOR VALUES IN (0, 1, 2);
 CREATE TABLE sj_p2 PARTITION OF sj_p DEFAULT;
 INSERT INTO sj_l VALUES (1, 'x'), (2, 'x');
 INSERT INTO sj_y SELECT i % 5, 'y' FROM generate_series(1, 1000) i;
 INSERT INTO sj_z SELECT * FROM sj_y;
 INSERT INTO sj_p SELECT * FROM sj_y;
 CREATE INDEX ON sj_z (id);
 ANALYZE sj_l, sj_y, sj_z, sj_p;
}

teardown { DROP TABLE sj_l, sj_y, sj_z, sj_p; }

session s1
setup		{ BEGIN; }
step u2		{ UPDATE sj_l SET a = 2 WHERE a = 1; }
step u77	{ UPDATE sj_l SET a = 77 WHERE a = 1; }
step ub		{ UPDATE sj_l SET b = 'new' WHERE a = 1; }
step c1		{ COMMIT; }

session s2
setup		{ BEGIN; }
step hj		{ SET LOCAL enable_mergejoin = off; SET LOCAL enable_nestloop = off; }
step nl		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; }
step ix		{ SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; }
step bm		{ SET LOCAL enable_seqscan = off; SET LOCAL enable_indexscan = off; }
step ex		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM sj_y WHERE id = a) FOR UPDATE; }
step exz	{ SELECT b, a FROM sj_l WHERE EXISTS (SELECT FROM sj_z WHERE id = a AND c = 'y') FOR UPDATE; }
step ge		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM sj_y WHERE id > 0 AND id <= a) FOR UPDATE; }
step in		{ SELECT * FROM sj_l WHERE a IN (SELECT id FROM sj_p) FOR UPDATE; }
step ing	{ SELECT * FROM sj_l WHERE a IN (SELECT max(id) FROM sj_y GROUP BY id) FOR UPDATE; }
step inu	{ SELECT * FROM sj_l WHERE a IN (SELECT id FROM sj_y UNION ALL SELECT id FROM sj_z) FOR UPDATE; }
step nest	{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM sj_y y WHERE y.id = a AND EXISTS (SELECT FROM sj_z z WHERE z.id = y.id)) FOR UPDATE; }
step two	{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM sj_y WHERE id = a) AND EXISTS (SELECT FROM sj_z WHERE id = a) LIMIT 5 FOR UPDATE; }
step more	{ SELECT sj_l.*, x FROM sj_l JOIN (VALUES (1, 'p'), (2, 'q')) k(n, x) ON true WHERE EXISTS (SELECT FROM sj_y WHERE id = a AND id <= n) ORDER BY a, b, x FOR UPDATE OF sj_l; }
step nex	{ SELECT * FROM sj_l WHERE NOT EXISTS (SELECT FROM sj_y WHERE id + 70 = a) ORDER BY a FOR UPDATE; }
step c2		{ COMMIT; }

permutation u2 ex c1 c2
permutation u77 ex c1 c2
permutation hj u2 ex c1 c2
permutation hj u77 ex c1 c2
permutation nl u2 ex c1 c2
permutation nl u77 ex c1 c2
permutation u2 exz c1 c2
permutation u77 exz c1 c2
permutation nl u2 exz c1 c2
permutation nl u77 exz c1 c2
permutation nl ix u2 exz c1 c2
permutation nl ix u77 exz c1 c2
permutation nl bm u2 exz c1 c2
permutation nl bm u77 exz c1 c2
permutation u2 ge c1 c2
permutation u77 ge c1 c2
permutation nl u2 ge c1 c2
permutation nl u77 ge c1 c2
permutation u2 in c1 c2
permutation u77 in c1 c2
permutation hj u2 in c1 c2
permutation hj u77 in c1 c2
permutation nl u2 in c1 c2
permutation nl u77 in c1 c2
permutation u2 ing c1 c2
permutation u77 ing c1 c2
permutation nl u2 ing c1 c2
permutation nl u77 ing c1 c2
permutation u2 inu c1 c2
permutation u77 inu c1 c2
permutation u2 nest c1 c2
permutation u77 nest c1 c2
permutation nl u2 nest c1 c2
permutation nl u77 nest c1 c2
permutation u2 two c1 c2
permutation u77 two c1 c2
permutation nl u2 two c1 c2
permutation nl u77 two c1 c2
permutation u2 more c1 c2
permutation u77 more c1 c2
permutation nl u2 more c1 c2
permutation nl u77 more c1 c2
permutation u2 nex c1 c2
permutation u77 nex c1 c2
permutation hj u2 nex c1 c2
permutation hj u77 nex c1 c2
permutation nl u2 nex c1 c2
permutation nl u77 nex c1 c2
permutation ub ex c1 c2
permutation nl ub ex c1 c2
permutation nl bm ub exz c1 c2

# SELECT FOR UPDATE over joins whose inner side is a UNION ALL or a LATERAL
# subquery, and whose outer row another session changes. PostgreSQL reads a
# UNION ALL again, and has a copy of the row of another subquery.

setup
{
 CREATE TABLE sj_l (a int, b text);
 CREATE TABLE sj_y (id int, c text);
 CREATE TABLE sj_z (id int, c text);
 INSERT INTO sj_l VALUES (1, 'x'), (2, 'x');
 INSERT INTO sj_y SELECT i, 'y' FROM generate_series(1, 5000) i;
 INSERT INTO sj_z SELECT i + 5000, 'z' FROM generate_series(1, 5000) i;
 CREATE INDEX ON sj_y (id);
 CREATE INDEX ON sj_z (id);
 CREATE TABLE sj_q (id int) PARTITION BY RANGE (id); CREATE TABLE sj_q1 PARTITION OF sj_q FOR VALUES FROM (5001) TO (7001); CREATE TABLE sj_q2 PARTITION OF sj_q DEFAULT; INSERT INTO sj_q SELECT id FROM sj_z; CREATE INDEX ON sj_q (id);
 ANALYZE sj_l, sj_y, sj_z, sj_q;
}
teardown { DROP TABLE sj_l, sj_y, sj_z, sj_q; }
session s1
setup		{ BEGIN; }
step u2		{ UPDATE sj_l SET a = 2 WHERE a = 1; }
step u7001	{ UPDATE sj_l SET a = 7001 WHERE a = 1; }
step u77000	{ UPDATE sj_l SET a = 77000 WHERE a = 1; }
step ub		{ UPDATE sj_l SET b = 'new' WHERE a = 1; }
step c1		{ COMMIT; }
session s2
setup		{ BEGIN; }
step ju		{ SELECT * FROM sj_l JOIN (SELECT * FROM sj_y UNION ALL SELECT * FROM sj_z) u ON id = a FOR UPDATE OF sj_l; }
step lu		{ SELECT * FROM sj_l LEFT JOIN (SELECT * FROM sj_y UNION ALL SELECT * FROM sj_z) u ON id = a FOR UPDATE OF sj_l; }
step la		{ SELECT * FROM sj_l, LATERAL (SELECT * FROM sj_y WHERE id = a UNION ALL SELECT * FROM sj_z WHERE id = a) u FOR UPDATE OF sj_l; }
step ld		{ SELECT * FROM sj_l, LATERAL (SELECT * FROM sj_y WHERE id = a ORDER BY id LIMIT 1) u FOR UPDATE OF sj_l; }
step eu		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM (SELECT * FROM sj_y UNION ALL SELECT * FROM sj_z) u WHERE id = a) FOR UPDATE; }
step ed		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM (SELECT DISTINCT id FROM sj_y) u WHERE id = a) ORDER BY a FOR UPDATE; }
step sf		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM generate_series(a, 3) g WHERE g = a OR g = 3) FOR UPDATE; }
step sa		{ SELECT * FROM sj_l WHERE EXISTS (SELECT FROM LATERAL (SELECT count(*) n FROM sj_y WHERE id = a) c WHERE n > 0) FOR UPDATE; }
step lg		{ SELECT * FROM sj_l, LATERAL (SELECT id FROM sj_y WHERE id = a UNION ALL SELECT max(id) + 1 FROM sj_y WHERE id <= a UNION ALL SELECT * FROM generate_series(a, a) LIMIT 9) u WHERE id > 0 FOR UPDATE OF sj_l; }
step lh		{ SELECT * FROM sj_l, LATERAL (SELECT id FROM sj_y WHERE id = a UNION ALL SELECT max(id) + 1 FROM sj_y WHERE id <= a UNION ALL SELECT * FROM generate_series(a, a)) u ORDER BY a, b, id FOR UPDATE OF sj_l; }
step ln		{ SELECT * FROM sj_l, LATERAL ((SELECT id FROM sj_y WHERE id = a UNION SELECT id FROM sj_z WHERE id = a) UNION ALL SELECT id FROM sj_y WHERE id = a) u FOR UPDATE OF sj_l; }
step up		{ SELECT * FROM sj_l JOIN (SELECT id FROM sj_y UNION ALL SELECT id FROM sj_q) u ON id = a FOR UPDATE OF sj_l; }
step pp		{ SELECT * FROM sj_l JOIN sj_q ON id = a FOR UPDATE OF sj_l; }
step c2		{ COMMIT; }
permutation u2 ju c1 c2
permutation u7001 ju c1 c2
permutation u77000 ju c1 c2
permutation ub ju c1 c2
permutation u2 lu c1 c2
permutation u7001 lu c1 c2
permutation u77000 lu c1 c2
permutation ub lu c1 c2
permutation u2 la c1 c2
permutation u7001 la c1 c2
permutation u77000 la c1 c2
permutation ub la c1 c2
permutation u2 ld c1 c2
permutation u7001 ld c1 c2
permutation u77000 ld c1 c2
permutation ub ld c1 c2
permutation u2 eu c1 c2
permutation u7001 eu c1 c2
permutation u77000 eu c1 c2
permutation ub eu c1 c2
permutation u2 ed c1 c2
permutation u7001 ed c1 c2
permutation u77000 ed c1 c2
permutation ub ed c1 c2
permutation u2 sf c1 c2
permutation u7001 sf c1 c2
permutation u77000 sf c1 c2
permutation ub sf c1 c2
permutation u2 sa c1 c2
permutation u7001 sa c1 c2
permutation u77000 sa c1 c2
permutation ub sa c1 c2
permutation u2 lg c1 c2
permutation u7001 lg c1 c2
permutation u77000 lg c1 c2
permutation ub lg c1 c2
permutation u2 lh c1 c2
permutation u7001 lh c1 c2
permutation u77000 lh c1 c2
permutation ub lh c1 c2
permutation u2 ln c1 c2
permutation u7001 ln c1 c2
permutation u77000 ln c1 c2
permutation ub ln c1 c2
permutation u2 up c1 c2
permutation u7001 up c1 c2
permutation u77000 up c1 c2
permutation ub up c1 c2
permutation u2 pp c1 c2
permutation u7001 pp c1 c2
permutation u77000 pp c1 c2
permutation ub pp c1 c2

# setup
CREATE FOREIGN TABLE b (id int, k int, w int) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE few (id int, k int, w int) SERVER s1 OPTIONS (schema_name 'r', table_name 'b', fetch_size '7')
CREATE FOREIGN TABLE other (id int, k int, w int) SERVER s2 OPTIONS (schema_name 'r', table_name 'b')
CREATE TABLE a (id int, k int, v int)
INSERT INTO a VALUES (1, 1, 2), (2, 1, 3), (3, 2, 7), (4, NULL, 5), (5, 2, NULL), (6, 1, 9)
CREATE TABLE c (id int, k int, v int)
INSERT INTO c SELECT i, i % 5, i % 9 FROM generate_series(1, 30) i
ANALYZE a
ANALYZE c
SET enable_memoize = off
SET enable_material = off
# end setup
# one batch is read once
SELECT a.id, (SELECT count(*) FROM c JOIN b ON c.k = b.k WHERE c.v > a.v) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) FROM c, b WHERE c.v > a.v AND c.id < 4) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) FROM c LEFT JOIN b ON c.k > b.k WHERE c.v > a.v AND c.id < 5) FROM a ORDER BY 1
SELECT a.id, (SELECT sum(x.id) FROM (SELECT id FROM c WHERE c.v > a.v UNION ALL SELECT id FROM b) x) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) FROM (SELECT id FROM b OFFSET 0) x WHERE x.id > a.v) FROM a ORDER BY 1
SELECT a.id FROM a WHERE NOT EXISTS (SELECT id FROM b WHERE w > 1 INTERSECT SELECT id FROM c WHERE c.v > a.v) ORDER BY 1
SELECT a.id, (SELECT count(*) FROM (SELECT id FROM b WHERE w > 1 EXCEPT SELECT id FROM c WHERE c.v > a.v) x) FROM a ORDER BY 1
SELECT a.id, (SELECT string_agg(x.id::text, ',' ORDER BY x.id) FROM (SELECT id FROM b WHERE w > 8 UNION SELECT id FROM c WHERE c.v > a.v AND c.id > 25) x) FROM a ORDER BY 1
SELECT a.id, (SELECT x.r FROM (SELECT id, rank() OVER (ORDER BY id DESC) AS r FROM b OFFSET 0) x WHERE x.id = a.v) FROM a ORDER BY 1
# several batches are read again
SELECT a.id, (SELECT count(*) FROM (SELECT id FROM few OFFSET 0) x WHERE x.id > a.v) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) FROM c, few WHERE c.v > a.v AND c.id = 3) FROM a ORDER BY 1
# a row that is found early
SELECT a.id, (SELECT x.id FROM (SELECT id FROM few OFFSET 0) x WHERE x.id > a.v LIMIT 1) FROM a ORDER BY 1
SELECT a.id FROM a WHERE EXISTS (SELECT 1 FROM (SELECT id, k FROM few OFFSET 0) x WHERE x.id > a.v AND x.k = 3) ORDER BY 1
# other values of a parameter
SELECT a.id, (SELECT count(*) FROM b WHERE b.k = a.k) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) + a.id FROM b WHERE b.k = a.k AND random() >= 0) FROM a ORDER BY 1
SELECT a.id, (SELECT count(*) FROM b, (SELECT id FROM other OFFSET 0) o WHERE b.k = a.k AND o.id > a.v) FROM a ORDER BY 1
# a subplan in a subplan
SELECT a.id, (SELECT count(*) FROM c WHERE c.id < 4 AND c.v < (SELECT max(x.id) FROM (SELECT id, k FROM b OFFSET 0) x WHERE x.id > a.v AND x.k = c.k)) FROM a ORDER BY 1
# the inner side of a LATERAL join
SELECT a.id, x.n FROM a, LATERAL (SELECT count(*) AS n FROM c JOIN b ON c.k = b.k WHERE c.v > a.v) x ORDER BY 1
SELECT a.id, x.n FROM a, LATERAL (SELECT count(*) AS n FROM c, b WHERE c.v > a.v AND c.id < 4) x ORDER BY 1
SELECT a.id, x.n FROM a, LATERAL (SELECT sum(id) AS n FROM (SELECT id FROM c WHERE c.v > a.v UNION ALL SELECT id FROM b) y) x ORDER BY 1
SELECT a.id, x.id FROM a LEFT JOIN LATERAL (SELECT id FROM (SELECT id FROM b OFFSET 0) y WHERE y.id > a.v * 3 ORDER BY id LIMIT 1) x ON true ORDER BY 1
SELECT a.id, x.id FROM a, LATERAL (SELECT id FROM (SELECT id FROM few OFFSET 0) y WHERE y.id > a.v LIMIT 1) x ORDER BY 1
SELECT a.id, (SELECT sum(x.n) FROM c c1, LATERAL (SELECT count(*) AS n FROM c c2 JOIN (SELECT k FROM b OFFSET 0) y ON y.k = c2.k WHERE c2.v > c1.v) x WHERE c1.id < a.k + 2) FROM a ORDER BY 1
# the cursors go with the statement
SELECT count(*) FROM b
BEGIN
DECLARE s CURSOR FOR SELECT a.id, (SELECT count(*) FROM (SELECT id FROM few OFFSET 0) x WHERE x.id > a.v) FROM a ORDER BY 1
FETCH 2 FROM s
SELECT a.id, (SELECT count(*) FROM (SELECT id FROM few OFFSET 0) x WHERE x.id > a.v) FROM a WHERE id < 3 ORDER BY 1
FETCH 2 FROM s
CLOSE s
COMMIT

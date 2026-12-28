# setup
CREATE FOREIGN TABLE f (id int, k int, v text) SERVER s1 OPTIONS (schema_name 'r', fetch_size '5')
CREATE TABLE o (a int, b int)
INSERT INTO o SELECT g, g % 2 FROM generate_series(1, 4) g
ANALYZE o
ANALYZE f
SET enable_hashjoin = off
SET enable_mergejoin = off
# end setup
# random() keeps the results of a SubPlan from being used again for equal parameters
# a Materialize
SELECT a, (SELECT count(*) FROM f x JOIN o p ON x.id = p.a AND random() >= 0 WHERE p.b = o.b) FROM o
# a condition that is tested once
SELECT a, (SELECT count(*) FROM f WHERE o.b = 1 AND random() >= 0) FROM o
# a row before IN
SELECT a FROM o WHERE (a, b) IN (SELECT id, k % 2 FROM f WHERE k = o.b AND random() >= 0) OR a < 0
SELECT a FROM o WHERE (a, b) NOT IN (SELECT id, k % 2 FROM f WHERE k = o.b AND random() >= 0) OR a < 0
# DISTINCT ON
SELECT a, (SELECT sum(id) FROM (SELECT DISTINCT ON (k) id FROM f WHERE id > o.a ORDER BY k, id) q WHERE random() >= 0) FROM o
# WITH, read twice
SELECT a, (WITH w AS MATERIALIZED (SELECT id FROM f WHERE k = o.b AND random() >= 0) SELECT count(*) FROM w x JOIN w y USING (id)) FROM o
# an Append, and a SubPlan in a SubPlan
SELECT a, (SELECT count(*) FROM (SELECT id FROM f WHERE k = o.b UNION ALL SELECT id FROM f WHERE id = o.a) q WHERE random() >= 0) FROM o
SELECT a, (SELECT max((SELECT count(*) FROM f WHERE id = p.a AND random() >= 0)) FROM o p WHERE p.b = o.b AND random() >= 0) FROM o
# without a parameter the first batch is not fetched again
SELECT a, (SELECT id + o.a FROM (SELECT id FROM f OFFSET 0) q LIMIT 1) FROM o

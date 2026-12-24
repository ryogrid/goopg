# setup
CREATE TABLE o (id int, cust int, note text) PARTITION BY RANGE (id)
CREATE FOREIGN TABLE o1 PARTITION OF o FOR VALUES FROM (0) TO (100) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE o2 (note text, id int, cust int) SERVER s2 OPTIONS (schema_name 'r')
ALTER TABLE o ATTACH PARTITION o2 FOR VALUES FROM (100) TO (200)
CREATE TABLE o3 PARTITION OF o FOR VALUES FROM (200) TO (300)
CREATE TABLE i (id int, line int, qty int) PARTITION BY RANGE (id)
CREATE FOREIGN TABLE i1 PARTITION OF i FOR VALUES FROM (0) TO (100) SERVER s1 OPTIONS (schema_name 'r')
CREATE FOREIGN TABLE i2 PARTITION OF i FOR VALUES FROM (100) TO (200) SERVER s2 OPTIONS (schema_name 'r')
CREATE TABLE i3 PARTITION OF i FOR VALUES FROM (200) TO (300)
INSERT INTO o3 SELECT g, g % 7, 'o' || g FROM generate_series(200, 210) g
INSERT INTO i3 SELECT g, 1, g % 5 FROM generate_series(200, 210, 2) g
ANALYZE o
ANALYZE i
SET enable_partitionwise_join = on
# the join of two partitions of one server is done there
\plan SELECT o.note, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1
SELECT o.id, o.note, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 ORDER BY 1
\plan SELECT o.id, i.qty FROM o LEFT JOIN i ON o.id = i.id AND i.line = 2 WHERE o.cust = 2
SELECT o.id, i.qty FROM o LEFT JOIN i ON o.id = i.id AND i.line = 2 WHERE o.cust = 2 ORDER BY 1
CREATE TEMP TABLE f AS SELECT count(*), sum(a.id) AS a, sum(b.id) AS b FROM (SELECT * FROM o WHERE cust < 3) a FULL JOIN (SELECT * FROM i WHERE qty < 3) b ON a.id = b.id
SELECT * FROM f
SELECT count(*), sum(o.id) FROM o WHERE cust = 1 AND EXISTS (SELECT 1 FROM i WHERE i.id = o.id AND i.qty > 2)
SELECT count(*), sum(o.id) FROM o WHERE cust = 1 AND NOT EXISTS (SELECT 1 FROM i WHERE i.id = o.id AND i.qty > 2)
# three relations
\plan SELECT a.id, b.qty, c.note FROM o a JOIN i b ON a.id = b.id JOIN o c ON b.id = c.id WHERE a.cust = 3 AND b.line = 1 AND a.id < 200
SELECT a.id, b.qty, c.note FROM o a JOIN i b ON a.id = b.id JOIN o c ON b.id = c.id WHERE a.cust = 3 AND b.line = 1 ORDER BY 1
# which partition a row is from
CREATE TEMP TABLE w AS SELECT o.tableoid::regclass AS o, i.tableoid::regclass AS i FROM o LEFT JOIN i ON o.id = i.id AND i.line = 1 WHERE o.cust = 4
SELECT o, i, count(*) FROM w GROUP BY 1, 2 ORDER BY 1, 2
# one partition is left
\plan SELECT o.note, i.qty FROM o JOIN i ON o.id = i.id WHERE o.id = 101 AND i.line = 1
\plan SELECT o.note, i.qty FROM o LEFT JOIN i ON o.id = i.id AND i.line = 1 WHERE o.id < 5
SELECT o.note, i.qty FROM o LEFT JOIN i ON o.id = i.id AND i.line = 1 WHERE o.id < 5 ORDER BY o.id
# a row mark or a row of a table needs all columns: no join by partitions
\plan SELECT o.id, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 AND o.id < 200 FOR UPDATE OF o
SELECT o.id, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 AND o.id < 30 ORDER BY 1 FOR UPDATE OF o
SELECT o, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 AND o.id < 30 ORDER BY 1
# partitions that a value of the execution leaves out are not asked
SELECT id, note FROM o WHERE id = (SELECT max(line) + 149 FROM i3)
SELECT id, note FROM o WHERE id IN ((SELECT max(line) + 149 FROM i3), 205) ORDER BY id
SELECT x.* FROM (VALUES (5), (205)) v (n), LATERAL (SELECT * FROM o WHERE o.id = v.n OFFSET 0) x
# the only partition that is left has its columns in another order
SELECT * FROM o WHERE id = 101
SELECT o, o.tableoid::regclass, i.line FROM o LEFT JOIN i USING (id) WHERE id = 102
SELECT o.*, i.qty FROM o JOIN i USING (id) WHERE id = 102 AND line = 2 FOR UPDATE OF o
SELECT a.note, b.cust, c.note FROM o a JOIN o b USING (id) LEFT JOIN o c USING (id) WHERE id = 105 AND a.note = 'o105'
SELECT cust, count(*), max(note) FROM o WHERE id > 100 AND id < 120 GROUP BY cust ORDER BY 1
UPDATE o SET note = 'x' || note WHERE id = 103 RETURNING *
UPDATE o SET cust = o.cust + i.qty, note = i.line || o.note FROM i WHERE o.id = 106 AND i.id = o.id AND i.line = 1 RETURNING o.*, i.qty
UPDATE o SET note = b.note || o.cust FROM o b WHERE o.id = 107 AND b.id = o.id RETURNING o, b
DELETE FROM o USING i WHERE o.id = 104 AND i.id = o.id RETURNING o
SELECT * FROM o WHERE id IN (103, 104)
SELECT * FROM o WHERE id BETWEEN 105 AND 108 ORDER BY id
# a condition goes into a subquery that is joined
SELECT o.note, x.c FROM o JOIN (SELECT id, count(*) AS c FROM i GROUP BY id) x USING (id) WHERE id = 7
# a parameter leaves one partition to change
PREPARE u(int) AS UPDATE o SET cust = cust + 1 WHERE id = $1 RETURNING id, cust
PREPARE d(int) AS DELETE FROM i WHERE id = $1 AND line = 2 RETURNING *
PREPARE uj(int) AS UPDATE o SET cust = i.line FROM i WHERE o.id = $1 AND i.id = o.id AND i.line = 1 RETURNING o.id, o.cust
EXECUTE u(8)
EXECUTE u(208)
EXECUTE u(1000)
EXECUTE d(109)
EXECUTE uj(13)
# PostgreSQL 18.3 crashes in a generic plan if the first partition is left out
SET plan_cache_mode = force_generic_plan
EXPLAIN (COSTS OFF) EXECUTE u(8)
EXPLAIN (COSTS OFF) EXECUTE d(9)
EXPLAIN (COSTS OFF) EXECUTE uj(12)
RESET plan_cache_mode
# a constant reaches the relation of EXISTS
SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM i WHERE i.id = o.id) AND o.id = 7
SELECT o.id FROM o WHERE NOT EXISTS (SELECT 1 FROM i WHERE i.id = o.id) AND o.id = 8
# * leaves the tableoid out
SELECT * FROM o LEFT JOIN i ON o.id = i.id WHERE cust = 3 AND o.id < 30 ORDER BY o.id, line
SELECT * FROM o FULL JOIN i ON o.id = i.id WHERE coalesce(cust, 3) = 3 AND coalesce(line, 1) = 1 ORDER BY o.id, i.id LIMIT 12
# an outer join with a constant is not one of partitions, but both sides ask one
SET plan_cache_mode = force_generic_plan
PREPARE lj(int) AS SELECT o.note, i.qty FROM o LEFT JOIN i USING (id) WHERE id = $1 ORDER BY 2
PREPARE aj(int) AS SELECT o.note FROM o WHERE id = $1 AND NOT EXISTS (SELECT 1 FROM i WHERE i.id = o.id)
EXPLAIN (COSTS OFF) EXECUTE lj(12)
EXPLAIN (COSTS OFF) EXECUTE aj(12)
EXECUTE lj(17)
EXECUTE lj(12)
EXECUTE aj(12)
RESET plan_cache_mode
# off
SET enable_partitionwise_join = off
# a simple subquery of JOIN USING takes the condition
SET plan_cache_mode = force_generic_plan
PREPARE sj(int) AS SELECT x.note, i.qty FROM (SELECT * FROM o) x JOIN i USING (id) WHERE id = $1
EXPLAIN (COSTS OFF) EXECUTE sj(17)
RESET plan_cache_mode
\plan SELECT o.note, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 AND o.id < 200
# the entries of partitions in the range table come after all of the query, those of pruned ones are missing
SET enable_partitionwise_join = on
CREATE TABLE sp (id int, w int) PARTITION BY RANGE (id)
CREATE TABLE sp1 PARTITION OF sp FOR VALUES FROM (0) TO (100) PARTITION BY RANGE (id)
CREATE FOREIGN TABLE sp11 PARTITION OF sp1 FOR VALUES FROM (0) TO (50) SERVER s1 OPTIONS (schema_name 'r', table_name 'i1')
CREATE FOREIGN TABLE sp12 PARTITION OF sp1 FOR VALUES FROM (50) TO (100) SERVER s1 OPTIONS (schema_name 'r', table_name 'i1')
CREATE FOREIGN TABLE sp2 PARTITION OF sp FOR VALUES FROM (100) TO (200) SERVER s2 OPTIONS (schema_name 'r', table_name 'i2')
ALTER FOREIGN TABLE sp11 ALTER w OPTIONS (column_name 'qty')
ALTER FOREIGN TABLE sp12 ALTER w OPTIONS (column_name 'qty')
ALTER FOREIGN TABLE sp2 ALTER w OPTIONS (column_name 'qty')
CREATE TABLE got (id int, w int)
\plan SELECT a.id, b.w FROM sp a JOIN sp b ON a.id = b.id
\plan SELECT a.id, b.w FROM sp a JOIN sp b ON a.id = b.id WHERE a.id IN (3, 120)
\plan SELECT a.id, b.w FROM sp a JOIN sp b ON a.id = b.id WHERE a.id > 60 AND b.id > 60
\plan SELECT a.id, b.w FROM sp a LEFT JOIN sp b ON a.id = b.id WHERE a.id > 100
\plan SELECT o.id FROM o WHERE o.id < 200 AND EXISTS (SELECT 1 FROM i WHERE i.id = o.id AND i.qty = 5)
\plan SELECT o.id FROM o WHERE o.id < 200 AND o.id IN (SELECT i.id FROM i WHERE i.qty = 5)
\plan SELECT o.note, x.qty FROM (SELECT * FROM o WHERE cust = 2) o JOIN (SELECT * FROM i WHERE line = 1) x ON o.id = x.id WHERE o.id < 200
\plan INSERT INTO got SELECT o.id, i.qty FROM o JOIN i ON o.id = i.id WHERE o.id < 200
\plan INSERT INTO got SELECT o.id, i.qty FROM o JOIN i ON o.id = i.id WHERE o.id < 200 ORDER BY 1 LIMIT 3
\plan INSERT INTO got SELECT o.id, min(i.qty) FROM o JOIN i ON o.id = i.id WHERE o.id < 200 GROUP BY o.id
CREATE VIEW vj AS SELECT o.id, max(i.qty) AS q FROM o JOIN i ON o.id = i.id WHERE o.id IN (3, 205) GROUP BY o.id
\plan SELECT a.id, b.w, vj.q FROM sp a JOIN sp b ON a.id = b.id LEFT JOIN vj ON vj.id = a.id WHERE a.id IN (3, 120)

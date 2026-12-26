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
SET enable_partitionwise_aggregate = on
# the key is in GROUP BY: a partition is grouped on its server
\plan SELECT id, count(*), min(note) FROM o GROUP BY id
CREATE TEMP TABLE g1 AS SELECT id, count(*) AS n, min(note) AS m, sum(cust) AS s FROM o GROUP BY id
SELECT count(*), sum(n), sum(s), min(m), max(m) FROM g1
\plan SELECT o.id, sum(i.qty) FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 GROUP BY o.id
SELECT o.id, sum(i.qty) FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 GROUP BY o.id ORDER BY 1
# HAVING goes there, or stays here
\plan SELECT id, sum(qty) FROM i GROUP BY id HAVING sum(qty) > 8
SELECT id, sum(qty) FROM i GROUP BY id HAVING sum(qty) > 8 ORDER BY 1
CREATE FUNCTION here(int) RETURNS bool LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1 % 2 = 0; END'
\plan SELECT id, sum(qty) FROM i GROUP BY id HAVING here(max(line) + id)
SELECT id, sum(qty) FROM i WHERE id < 8 OR id > 190 GROUP BY id HAVING here(max(line) + id + 1) ORDER BY 1
# in the order of the groups
SELECT id, count(*) FROM i GROUP BY id ORDER BY id DESC LIMIT 3
SELECT id, sum(qty) AS q FROM i GROUP BY id ORDER BY q DESC, id LIMIT 4
# partial groups are made here
\plan SELECT cust, count(*), max(id) FROM o GROUP BY cust
SELECT cust, count(*), max(id), avg(id) FROM o GROUP BY cust ORDER BY 1
\plan SELECT count(*) FROM o
SELECT count(*), sum(id) FROM o
SELECT o.cust, sum(i.qty), count(*) FROM o JOIN i ON o.id = i.id AND i.line = 1 GROUP BY o.cust ORDER BY 1
# what the grouping reads comes from which partition
SELECT tableoid::regclass, count(*) FROM o GROUP BY 1 ORDER BY 1
SELECT id, tableoid::regclass, count(*) FROM o WHERE cust = 1 AND id > 170 GROUP BY 1, 2 ORDER BY 1
# DISTINCT over the orders of the servers
\plan SELECT DISTINCT id FROM i
SELECT count(*) FROM (SELECT DISTINCT id FROM i) x
SELECT DISTINCT qty FROM i ORDER BY 1
# off
SET enable_partitionwise_aggregate = off
\plan SELECT id, count(*) FROM o GROUP BY id

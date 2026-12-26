# setup
CREATE TABLE p (part int, name text) PARTITION BY RANGE (part)
CREATE FOREIGN TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (1000) SERVER s1 OPTIONS (schema_name 'r', use_remote_estimate 'true')
CREATE FOREIGN TABLE p2 PARTITION OF p FOR VALUES FROM (1000) TO (2000) SERVER s2 OPTIONS (schema_name 'r', use_remote_estimate 'true')
CREATE TABLE ps (part int, supp int, qty int) PARTITION BY RANGE (part)
CREATE FOREIGN TABLE ps1 PARTITION OF ps FOR VALUES FROM (0) TO (1000) SERVER s1 OPTIONS (schema_name 'r', use_remote_estimate 'true')
CREATE FOREIGN TABLE ps2 (qty int, part int, supp int) SERVER s2 OPTIONS (schema_name 'r', use_remote_estimate 'true')
ALTER TABLE ps ATTACH PARTITION ps2 FOR VALUES FROM (1000) TO (2000)
CREATE FOREIGN TABLE guess (part int, supp int, qty int) SERVER s1 OPTIONS (schema_name 'r', table_name 'ps1')
CREATE TABLE l (part int, supp int, need int)
INSERT INTO l SELECT g, g % 4 + 1, g % 30 FROM generate_series(1, 1999, 3) g
INSERT INTO l VALUES (NULL, 1, 3), (5, NULL, 3), (6, 2, NULL)
ANALYZE l
ANALYZE p
ANALYZE ps
ANALYZE guess
# the cost of a SubPlan counts for each row
EXPLAIN SELECT part FROM l WHERE need > (SELECT count(*) FROM l x WHERE x.part < l.part) AND supp + 0 > 1
EXPLAIN SELECT part FROM l WHERE need NOT IN (SELECT x.need FROM l x WHERE x.part < l.part) AND supp + 0 > 1
EXPLAIN SELECT supp FROM ps1 WHERE qty > (SELECT sum(need) FROM l WHERE l.part = ps1.part AND l.supp = ps1.supp)
EXPLAIN SELECT supp FROM guess WHERE qty > (SELECT sum(need) FROM l WHERE l.part = guess.part AND l.supp = guess.supp)
EXPLAIN SELECT supp FROM ps1 WHERE supp NOT IN (SELECT supp FROM l WHERE need = 3)
EXPLAIN SELECT supp FROM guess WHERE supp NOT IN (SELECT supp FROM l WHERE need = 3)
SELECT count(*), sum(part) FROM ps1 WHERE qty > (SELECT sum(need) FROM l WHERE l.part = ps1.part AND l.supp = ps1.supp)
# a parameterized scan has the SubPlan too
EXPLAIN SELECT supp FROM ps1, p1 WHERE p1.part = ps1.part AND name LIKE 'forest%' AND qty > (SELECT sum(need) FROM l WHERE l.part = ps1.part AND l.supp = ps1.supp)
SELECT ps1.part, supp, qty FROM ps1, p1 WHERE p1.part = ps1.part AND name LIKE 'forest%' AND qty > (SELECT sum(need) FROM l WHERE l.part = ps1.part AND l.supp = ps1.supp) ORDER BY 1, 2
# every partition gets the condition, with its own columns
EXPLAIN SELECT supp FROM ps WHERE qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE qty NOT IN (SELECT need FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE qty = 3 OR EXISTS (SELECT 1 FROM l WHERE l.part = ps.part AND l.need = ps.qty)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE supp + 1 NOT IN (SELECT need FROM l WHERE need < 4)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE (part, supp) NOT IN (SELECT part, supp FROM l WHERE part IS NOT NULL AND supp IS NOT NULL)
SELECT count(*), sum(part), sum(supp), sum(qty) FROM ps WHERE qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.need > (SELECT min(x.need) FROM l x WHERE x.supp = ps.supp AND x.part >= l.part))
EXPLAIN SELECT supp FROM ps, p WHERE p.part = ps.part AND name LIKE 'forest%' AND qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SET enable_partitionwise_join = on
EXPLAIN SELECT supp FROM ps, p WHERE p.part = ps.part AND name LIKE 'forest%' AND qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT ps.part, supp, qty FROM ps, p WHERE p.part = ps.part AND name LIKE 'forest%' AND qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp) ORDER BY 1, 2
EXPLAIN SELECT supp FROM ps WHERE part IN (SELECT part FROM p WHERE name LIKE 'forest%') AND qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT part, supp, qty FROM ps WHERE part IN (SELECT part FROM p WHERE name LIKE 'forest%') AND qty > (SELECT sum(need) FROM l WHERE l.part = ps.part AND l.supp = ps.supp) ORDER BY 1, 2
EXPLAIN (VERBOSE, COSTS OFF) SELECT supp FROM ps WHERE supp > (SELECT count(*) FROM l WHERE l.need = ps.supp)
# one hash table for the partitions
EXPLAIN (COSTS OFF) SELECT count(*) FROM ps WHERE qty = 7 OR NOT EXISTS (SELECT 1 FROM l WHERE l.part = ps.part AND l.supp = ps.supp)
SELECT count(*) FROM ps WHERE qty = 7 OR NOT EXISTS (SELECT 1 FROM l WHERE l.part = ps.part AND l.supp = ps.supp)

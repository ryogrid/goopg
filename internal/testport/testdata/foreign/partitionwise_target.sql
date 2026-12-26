CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
CREATE TABLE o1 (id int, cust int, amt numeric, note text); CREATE TABLE o2 (LIKE o1); CREATE TABLE o3 (LIKE o1);
CREATE TABLE o (id int, cust int, amt numeric, note text) PARTITION BY HASH (id);
CREATE FOREIGN TABLE o_1 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER lo OPTIONS (table_name 'o1');
CREATE FOREIGN TABLE o_2 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER lo OPTIONS (table_name 'o2');
CREATE TABLE o_3 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 2);
INSERT INTO o SELECT g % 200, g % 200 % 7, g % 13, 'n' || g % 5 FROM generate_series(1, 2000) g;
ANALYZE o1; ANALYZE o2; ANALYZE o;
SET enable_partitionwise_aggregate = on; SET enable_partitionwise_join = on;
-- an aggregate that only HAVING reads is not fetched, and the columns have the order of the select list
EXPLAIN (VERBOSE, COSTS OFF) SELECT cust, count(*), id FROM o GROUP BY id, cust HAVING sum(amt) > 65 ORDER BY id;
SELECT cust, count(*), id FROM o GROUP BY id, cust HAVING sum(amt) > 65 ORDER BY id LIMIT 5;
-- ORDER BY reads more than the select list
EXPLAIN (VERBOSE, COSTS OFF) SELECT id FROM o GROUP BY id HAVING count(*) > 5 ORDER BY max(amt) DESC, id;
SELECT id FROM o GROUP BY id HAVING count(*) > 5 ORDER BY max(amt) DESC, id LIMIT 5;
SELECT id AS x, sum(amt) AS y FROM o GROUP BY id HAVING count(*) > 5 ORDER BY y DESC, x LIMIT 5;
SELECT sum(amt) FROM o GROUP BY id HAVING min(cust) = 3 ORDER BY id LIMIT 3;
-- expressions over aggregates
SELECT id + 1, sum(amt) / count(*) + max(cust) FROM o GROUP BY id HAVING avg(amt) > 6 ORDER BY 1 LIMIT 4;
SELECT CASE WHEN count(*) > 5 THEN max(note) ELSE min(note) END, id FROM o GROUP BY id HAVING sum(cust) > 3 ORDER BY id LIMIT 4;
SELECT DISTINCT count(*) FROM o GROUP BY id HAVING max(cust) < 5 ORDER BY 1;
SELECT DISTINCT ON (count(*)) count(*), id FROM o GROUP BY id HAVING max(cust) < 5 ORDER BY 1, sum(amt) DESC, id;
SELECT id, count(*), rank() OVER (ORDER BY sum(amt) DESC, id) FROM o GROUP BY id HAVING min(amt) < 3 ORDER BY 3 LIMIT 4;
SELECT id, generate_series(1, 2) + max(cust) FROM o GROUP BY id HAVING min(amt) < 3 ORDER BY id LIMIT 4;
SELECT id, (SELECT count(*) FROM o1 WHERE o1.id > o.id) FROM o GROUP BY id HAVING sum(amt) > 65 ORDER BY id LIMIT 3;
SELECT 1 FROM o GROUP BY id HAVING sum(amt) > 80;
SELECT count(*) FROM (SELECT id, sum(amt) s, max(note) m FROM o GROUP BY id HAVING count(*) > 5) q WHERE s > 60;
SELECT q.id, q.s, a.cust FROM (SELECT id, sum(amt) s, max(note) m FROM o GROUP BY id HAVING count(*) > 5) q JOIN o a USING (id) WHERE a.amt = 0 ORDER BY 1, 2, 3 LIMIT 5;
SELECT cust FROM o WHERE id IN (SELECT id FROM o GROUP BY id HAVING sum(amt) > 80) GROUP BY cust ORDER BY 1;
-- a condition that is evaluated here reads the aggregate
SELECT id, max(cust) FROM o GROUP BY id HAVING sum(amt) > 65 AND random() < 2 ORDER BY id LIMIT 4;
SELECT count(*), sum(amt) FROM o GROUP BY id, id % 2 HAVING max(note) LIKE 'n%' ORDER BY id % 2, id LIMIT 3;
SELECT a.id, count(*) FROM o a JOIN o b USING (id) GROUP BY a.id HAVING sum(b.amt) > 600 ORDER BY 1 LIMIT 4;
PREPARE p(int) AS SELECT id, min(cust) FROM o GROUP BY id HAVING count(*) > $1 AND sum(amt) > 65 ORDER BY id LIMIT 3;
EXECUTE p(5); EXECUTE p(100);
SELECT id, grouping(id), count(*) FROM o GROUP BY ROLLUP (id) HAVING sum(amt) > 80 ORDER BY 1 LIMIT 3;

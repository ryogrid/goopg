-- Costs that a plan with hashing depends on, the same as in PostgreSQL. Widths are
-- left out: goopg prints others, and no Planned Partitions.
SET work_mem = '1MB'; SET hash_mem_multiplier = 1.0; SET effective_cache_size = '4GB';
SET max_parallel_workers_per_gather = 0;
CREATE FUNCTION plan(q text) RETURNS SETOF text LANGUAGE plpgsql AS $$
DECLARE l text;
BEGIN
	RETURN NEXT q;
	FOR l IN EXECUTE 'EXPLAIN ' || q LOOP
		IF l !~ 'Planned Partitions' THEN
			RETURN NEXT regexp_replace(l, ' width=\d+', '');
		END IF;
	END LOOP;
END $$;

CREATE TABLE o (ok int, ck int, prio text, note text) PARTITION BY HASH (ok);
CREATE TABLE o0 PARTITION OF o FOR VALUES WITH (MODULUS 2, REMAINDER 0) WITH (autovacuum_enabled = off);
CREATE TABLE o1 PARTITION OF o FOR VALUES WITH (MODULUS 2, REMAINDER 1) WITH (autovacuum_enabled = off);
CREATE TABLE l (ok int, line int, qty int) PARTITION BY HASH (ok);
CREATE TABLE l0 PARTITION OF l FOR VALUES WITH (MODULUS 2, REMAINDER 0) WITH (autovacuum_enabled = off);
CREATE TABLE l1 PARTITION OF l FOR VALUES WITH (MODULUS 2, REMAINDER 1) WITH (autovacuum_enabled = off);
CREATE TABLE c (ck int, name text) WITH (autovacuum_enabled = off);
INSERT INTO o SELECT i, CASE WHEN i % 10 = 0 THEN 7 ELSE i % 1000 END, 'p' || i % 5, repeat('n', 50) FROM generate_series(1, 20000) i;
INSERT INTO l SELECT i % 20000 + 1, i / 20000, i % 50 FROM generate_series(0, 59999) i;
INSERT INTO c SELECT i, 'name' || i FROM generate_series(0, 1999) i;
SET default_statistics_target = 1000;
ANALYZE o; ANALYZE l; ANALYZE c;
RESET default_statistics_target;

-- The width of the rows of a partitioned table is that of its statistics, also where
-- all columns are read, and those of a join partition by partition.
SELECT plan('SELECT * FROM o JOIN l USING (ok)');
SET enable_partitionwise_join = on;
SELECT plan('SELECT * FROM o JOIN l USING (ok)');
SELECT plan('SELECT prio, qty FROM o JOIN l USING (ok)');
RESET enable_partitionwise_join;

-- The number of buckets limits how well a key spreads the rows; the most common value
-- of o.ck has a tenth of them.
SET enable_mergejoin = off; SET enable_nestloop = off;
SELECT plan('WITH big AS MATERIALIZED (SELECT * FROM o WHERE ok < 1000) SELECT name FROM c LEFT JOIN big USING (ck)');
SELECT plan('SELECT name FROM c LEFT JOIN o0 USING (ck) WHERE name < ''name2''');
-- Rows of one value that do not fit into the memory.
SET work_mem = '64kB';
SELECT plan('SELECT name FROM c FULL JOIN o0 USING (ck)');
SET work_mem = '1MB';
RESET enable_mergejoin; RESET enable_nestloop;

-- The columns above a Hash Right Semi Join are those of its inner side.
SELECT plan('SELECT prio, count(*) FROM o0 WHERE ok < 200 AND EXISTS (SELECT 1 FROM l0 WHERE l0.ok = o0.ok) GROUP BY prio');
-- A grouped IN subquery finds one row at most.
SELECT plan('SELECT note FROM o0 WHERE ok IN (SELECT ok FROM l0 GROUP BY ok HAVING sum(qty) > 100)');

-- The transition values of an aggregate count for the size of the hash table, and
-- hash_mem_multiplier does not count for a Sort or a Materialize.
SELECT plan('SELECT ok, sum(qty::numeric), avg(qty) FROM l0 GROUP BY ok');
SELECT plan('SELECT ok, max(qty) FROM l0 GROUP BY ok');
SET hash_mem_multiplier = 8.0;
SELECT plan('SELECT * FROM l0 ORDER BY qty');
SET enable_hashjoin = off; SET enable_mergejoin = off;
SELECT plan('SELECT * FROM c JOIN l0 ON ck < qty');
RESET ALL; SET max_parallel_workers_per_gather = 0;

-- Every partition returns the columns for its partial groups in the same order.
SET enable_partitionwise_join = on; SET enable_partitionwise_aggregate = on;
EXPLAIN (VERBOSE, COSTS OFF) SELECT l.line, sum(l.qty * o.ck) FROM o JOIN l ON l.ok = o.ok GROUP BY l.line ORDER BY 2 DESC;

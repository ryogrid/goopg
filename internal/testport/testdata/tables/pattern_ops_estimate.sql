-- The size of an index scan for a pattern with an index that is not in the order of the
-- statistics: the bounds of the histogram that match are counted.
CREATE TABLE acc (aid int PRIMARY KEY, abalance int, name text, n2 text COLLATE "C", n3 varchar(20), b bytea);
INSERT INTO acc SELECT g, g, 'name'||g, 'name'||g, 'name'||g, ('name'||g)::bytea FROM generate_series(1,20000) g;
CREATE INDEX acc_name ON acc (name text_pattern_ops);
CREATE INDEX acc_name2 ON acc (n2);
CREATE INDEX acc_name3 ON acc (n3 COLLATE "C");
CREATE INDEX acc_b ON acc (b);
VACUUM ANALYZE acc;
SET enable_bitmapscan = off;
EXPLAIN (COSTS OFF) SELECT abalance FROM acc WHERE name LIKE 'name123%';
EXPLAIN (COSTS OFF) SELECT abalance FROM acc WHERE n2 LIKE 'name123%';
EXPLAIN (COSTS OFF) SELECT abalance FROM acc WHERE n3 LIKE 'name123%';
EXPLAIN (COSTS OFF) SELECT abalance FROM acc WHERE b LIKE 'name123%'::bytea;
EXPLAIN (COSTS OFF) SELECT abalance FROM acc WHERE name LIKE 'name1234%';
EXPLAIN (COSTS OFF) SELECT name FROM acc WHERE name LIKE 'name123%';
SELECT count(*) FROM acc WHERE name LIKE 'name123%';

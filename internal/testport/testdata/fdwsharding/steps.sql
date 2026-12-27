-- The coordinator of TestPort_PostgresFdwSharding. PORT1 to PORT3 are the
-- shards, each a database of its own.
\pset format unaligned
\pset tuples_only on
CREATE EXTENSION postgres_fdw;
CREATE SERVER s1 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT1', dbname 'shard1', batch_size '100');
CREATE USER MAPPING FOR postgres SERVER s1 OPTIONS (user 'postgres');
CREATE SERVER s2 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT2', dbname 'shard2', batch_size '100');
CREATE USER MAPPING FOR postgres SERVER s2 OPTIONS (user 'postgres');
CREATE SERVER s3 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT3', dbname 'shard3', batch_size '100');
CREATE USER MAPPING FOR postgres SERVER s3 OPTIONS (user 'postgres');
CREATE TABLE orders (oid int, cust int NOT NULL, region text, d date, amount numeric) PARTITION BY HASH (oid);
CREATE FOREIGN TABLE orders_1 PARTITION OF orders FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'orders');
CREATE FOREIGN TABLE orders_2 PARTITION OF orders FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'orders');
CREATE FOREIGN TABLE orders_3 PARTITION OF orders FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'orders');
CREATE TABLE items (oid int, line int, sku int, qty int, price numeric) PARTITION BY HASH (oid);
CREATE FOREIGN TABLE items_1 PARTITION OF items FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'items');
CREATE FOREIGN TABLE items_2 PARTITION OF items FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'items');
CREATE FOREIGN TABLE items_3 PARTITION OF items FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'items');
CREATE TABLE notes (oid int, note text) PARTITION BY HASH (oid);
CREATE FOREIGN TABLE notes_1 PARTITION OF notes FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'notes');
CREATE FOREIGN TABLE notes_2 PARTITION OF notes FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'notes');
CREATE FOREIGN TABLE notes_3 PARTITION OF notes FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'notes');
CREATE TABLE customers (cust int, name text) PARTITION BY HASH (cust);
CREATE FOREIGN TABLE customers_1 PARTITION OF customers FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'customers');
CREATE FOREIGN TABLE customers_2 PARTITION OF customers FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'customers');
CREATE FOREIGN TABLE customers_3 PARTITION OF customers FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'customers');
CREATE TABLE pair (a int, b int, v text) PARTITION BY HASH (a, b);
CREATE FOREIGN TABLE pair_1 PARTITION OF pair FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'pair');
CREATE FOREIGN TABLE pair_2 PARTITION OF pair FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'pair');
CREATE FOREIGN TABLE pair_3 PARTITION OF pair FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'pair');
CREATE TABLE pair2 (a int, b int, w text) PARTITION BY HASH (a, b);
CREATE FOREIGN TABLE pair2_1 PARTITION OF pair2 FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'pair2');
CREATE FOREIGN TABLE pair2_2 PARTITION OF pair2 FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'pair2');
CREATE FOREIGN TABLE pair2_3 PARTITION OF pair2 FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'pair2');
CREATE TABLE tkey (k text, v int) PARTITION BY HASH (k);
CREATE FOREIGN TABLE tkey_1 PARTITION OF tkey FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'tkey');
CREATE FOREIGN TABLE tkey_2 PARTITION OF tkey FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'tkey');
CREATE FOREIGN TABLE tkey_3 PARTITION OF tkey FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'tkey');
CREATE TABLE tkey2 (k text, w int) PARTITION BY HASH (k);
CREATE FOREIGN TABLE tkey2_1 PARTITION OF tkey2 FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'tkey2');
CREATE FOREIGN TABLE tkey2_2 PARTITION OF tkey2 FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'tkey2');
CREATE FOREIGN TABLE tkey2_3 PARTITION OF tkey2 FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'tkey2');
CREATE TABLE ukey (k uuid, v int) PARTITION BY HASH (k);
CREATE FOREIGN TABLE ukey_1 PARTITION OF ukey FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'ukey');
CREATE FOREIGN TABLE ukey_2 PARTITION OF ukey FOR VALUES WITH (MODULUS 3, REMAINDER 1) SERVER s2 OPTIONS (table_name 'ukey');
CREATE FOREIGN TABLE ukey_3 PARTITION OF ukey FOR VALUES WITH (MODULUS 3, REMAINDER 2) SERVER s3 OPTIONS (table_name 'ukey');
-- two levels: the tenant chooses the shard, the day one of two partitions there
CREATE TABLE ev (tenant text, day date, v int) PARTITION BY LIST (tenant);
CREATE TABLE ev_a PARTITION OF ev FOR VALUES IN ('a') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev_a1 PARTITION OF ev_a FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s1 OPTIONS (table_name 'ev_1');
CREATE FOREIGN TABLE ev_a2 PARTITION OF ev_a FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s1 OPTIONS (table_name 'ev_2');
CREATE TABLE ev_b PARTITION OF ev FOR VALUES IN ('b') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev_b1 PARTITION OF ev_b FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s2 OPTIONS (table_name 'ev_1');
CREATE FOREIGN TABLE ev_b2 PARTITION OF ev_b FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s2 OPTIONS (table_name 'ev_2');
CREATE TABLE ev_c PARTITION OF ev FOR VALUES IN ('c') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev_c1 PARTITION OF ev_c FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s3 OPTIONS (table_name 'ev_1');
CREATE FOREIGN TABLE ev_c2 PARTITION OF ev_c FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s3 OPTIONS (table_name 'ev_2');
CREATE TABLE ev2 (tenant text, day date, w int) PARTITION BY LIST (tenant);
CREATE TABLE ev2_a PARTITION OF ev2 FOR VALUES IN ('a') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev2_a1 PARTITION OF ev2_a FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s1 OPTIONS (table_name 'ev2_1');
CREATE FOREIGN TABLE ev2_a2 PARTITION OF ev2_a FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s1 OPTIONS (table_name 'ev2_2');
CREATE TABLE ev2_b PARTITION OF ev2 FOR VALUES IN ('b') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev2_b1 PARTITION OF ev2_b FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s2 OPTIONS (table_name 'ev2_1');
CREATE FOREIGN TABLE ev2_b2 PARTITION OF ev2_b FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s2 OPTIONS (table_name 'ev2_2');
CREATE TABLE ev2_c PARTITION OF ev2 FOR VALUES IN ('c') PARTITION BY RANGE (day);
CREATE FOREIGN TABLE ev2_c1 PARTITION OF ev2_c FOR VALUES FROM ('2026-01-01') TO ('2026-07-01') SERVER s3 OPTIONS (table_name 'ev2_1');
CREATE FOREIGN TABLE ev2_c2 PARTITION OF ev2_c FOR VALUES FROM ('2026-07-01') TO ('2027-01-01') SERVER s3 OPTIONS (table_name 'ev2_2');
-- equal keys with different bounds
CREATE TABLE ra (a int, v int) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE ra_1 PARTITION OF ra FOR VALUES FROM (0) TO (100) SERVER s1;
CREATE FOREIGN TABLE ra_2 PARTITION OF ra FOR VALUES FROM (100) TO (200) SERVER s2;
CREATE FOREIGN TABLE ra_3 PARTITION OF ra FOR VALUES FROM (200) TO (300) SERVER s3;
CREATE TABLE rb (a int, w int) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE rb_1 PARTITION OF rb FOR VALUES FROM (0) TO (150) SERVER s1;
CREATE FOREIGN TABLE rb_2 PARTITION OF rb FOR VALUES FROM (150) TO (300) SERVER s2;
CREATE TABLE rc (a int, w int) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE rc_1 PARTITION OF rc FOR VALUES FROM (0) TO (100) SERVER s1;
CREATE FOREIGN TABLE rc_2 PARTITION OF rc FOR VALUES FROM (100) TO (200) SERVER s2;
CREATE TABLE regions (region text PRIMARY KEY, name text);
CREATE FOREIGN TABLE ref1 (id int, name text) SERVER s1 OPTIONS (table_name 'ref');

-- Placement: INSERT and COPY are routed, in batches
INSERT INTO regions SELECT chr(65+g), 'region '||g FROM generate_series(0, 4) g;
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO orders SELECT g, g%200, chr(65+g%5), date '2026-01-01'+g%365, g%977 FROM generate_series(0, 1999) g;
INSERT INTO orders SELECT g, g%200, chr(65+g%5), date '2026-01-01'+g%365, g%977 FROM generate_series(0, 1999) g;
INSERT INTO items SELECT g, l, (g*7+l)%500, l, (g%89)+l FROM generate_series(0, 1999) g, generate_series(1, 3) l;
INSERT INTO notes SELECT g*10, 'note '||g FROM generate_series(0, 99) g;
INSERT INTO customers SELECT g, 'customer '||g FROM generate_series(0, 199) g;
INSERT INTO pair SELECT g%10, g, 'v'||g FROM generate_series(0, 99) g;
INSERT INTO pair2 SELECT g%10, g, 'w'||g FROM generate_series(0, 99) g;
INSERT INTO tkey SELECT 'key '||g, g FROM generate_series(1, 60) g;
INSERT INTO tkey2 SELECT 'key '||g, g FROM generate_series(1, 60) g;
INSERT INTO ukey SELECT md5(g::text)::uuid, g FROM generate_series(1, 60) g;
INSERT INTO ev SELECT chr(97+g%3), date '2026-01-01'+g, g FROM generate_series(0, 364) g;
INSERT INTO ev2 SELECT chr(97+g%3), date '2026-01-01'+g, g FROM generate_series(0, 364) g;
INSERT INTO ra SELECT g, g FROM generate_series(0, 299) g;
INSERT INTO rb SELECT g, g FROM generate_series(0, 299) g;
INSERT INTO rc SELECT g, g FROM generate_series(0, 199) g;
INSERT INTO ref1 SELECT g, 'ref '||g FROM generate_series(1, 20) g;
SELECT tableoid::regclass, count(*) FROM orders GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM items GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM notes GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM customers GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM pair GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM pair2 GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM tkey GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM tkey2 GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM ukey GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM ev GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM ev2 GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM ra GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM rb GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM rc GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM ref1 GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, count(*) FROM regions GROUP BY 1 ORDER BY 1;
COPY notes FROM stdin;
1001	copied
1002	copied
1003	copied
1004	copied
\.
INSERT INTO rb VALUES (300, 0);
INSERT INTO orders VALUES (5, 1, 'A', '2026-01-01', 1);
INSERT INTO orders VALUES (5, 1, 'A', '2026-01-01', 1) ON CONFLICT DO NOTHING;
INSERT INTO orders VALUES (5, 1, 'A', '2026-01-01', 1) ON CONFLICT (oid) DO NOTHING;
INSERT INTO orders VALUES (3000, 1, 'A', '2026-01-01', 1), (3001, 1, 'A', '2026-01-01', 1) RETURNING tableoid::regclass, *;
ANALYZE;

-- One partition at a time: the settings of a new session
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty) FROM items GROUP BY oid;
SET enable_partitionwise_join = on;
SET enable_partitionwise_aggregate = on;

-- Default costs: one shard for a key, pruning
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders WHERE oid = 42;
SELECT * FROM orders WHERE oid = 42;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders WHERE oid IN (1, 2);
SELECT count(*) FROM orders WHERE oid IN (1, 2);
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = 42 ORDER BY i.line;
SELECT o.oid, i.line, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = 42 ORDER BY i.line;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty) FROM items WHERE oid = 42 GROUP BY oid;
SELECT oid, sum(qty) FROM items WHERE oid = 42 GROUP BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM tkey WHERE k = 'key 7';
SELECT v FROM tkey WHERE k = 'key 7';
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM ukey WHERE k = md5('7')::uuid;
SELECT v FROM ukey WHERE k = md5('7')::uuid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM pair WHERE a = 3 AND b = 13;
SELECT v FROM pair WHERE a = 3 AND b = 13;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM pair WHERE a = 3;
SELECT count(*) FROM pair WHERE a = 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM ev WHERE tenant = 'b' AND day >= '2026-08-01';
SELECT count(*) FROM ev WHERE tenant = 'b' AND day >= '2026-08-01';

-- Default costs: joins on the key
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.region = 'A' AND i.sku < 10 ORDER BY 1, 3;
SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.region = 'A' AND i.sku < 10 ORDER BY 1, 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o LEFT JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
SELECT o.oid, i.qty FROM orders o LEFT JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, n.note FROM orders o LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1;
SELECT o.oid, n.note FROM orders o LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM (SELECT * FROM notes WHERE oid < 100) n FULL JOIN (SELECT * FROM orders WHERE cust = 10) o ON n.oid = o.oid;
SELECT count(*) FROM (SELECT * FROM notes WHERE oid < 100) n FULL JOIN (SELECT * FROM orders WHERE cust = 10) o ON n.oid = o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid FROM orders o WHERE cust < 20 AND EXISTS (SELECT 1 FROM items i WHERE i.oid = o.oid AND i.sku = 7) ORDER BY 1;
SELECT o.oid FROM orders o WHERE cust < 20 AND EXISTS (SELECT 1 FROM items i WHERE i.oid = o.oid AND i.sku = 7) ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders o WHERE cust = 10 AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.oid = o.oid);
SELECT count(*) FROM orders o WHERE cust = 10 AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.oid = o.oid);
EXPLAIN (VERBOSE, COSTS OFF) SELECT p.a, p.b, v, w FROM pair p JOIN pair2 q ON p.a = q.a AND p.b = q.b WHERE p.a = 3 ORDER BY 2;
SELECT p.a, p.b, v, w FROM pair p JOIN pair2 q ON p.a = q.a AND p.b = q.b WHERE p.a = 3 ORDER BY 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT p.a, v, w FROM pair p JOIN pair2 q ON p.a = q.a;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v, w FROM tkey JOIN tkey2 USING (k) WHERE v < 5 ORDER BY 1;
SELECT v, w FROM tkey JOIN tkey2 USING (k) WHERE v < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT sum(v), sum(w) FROM ev JOIN ev2 USING (tenant, day);
SELECT sum(v), sum(w) FROM ev JOIN ev2 USING (tenant, day);
EXPLAIN (VERBOSE, COSTS OFF) SELECT v, w FROM ev JOIN ev2 USING (tenant) WHERE ev.day = ev2.day + 1 AND v < 10;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v + w) FROM ra JOIN rb USING (a);
SELECT count(*), sum(v + w) FROM ra JOIN rb USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v + w) FROM ra JOIN rc USING (a);
SELECT count(*), sum(v + w) FROM ra JOIN rc USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v), sum(w) FROM ra LEFT JOIN rc USING (a);
SELECT count(*), sum(v), sum(w) FROM ra LEFT JOIN rc USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT x.oid, y.oid FROM orders x JOIN orders y ON x.oid = y.oid AND x.cust = y.cust WHERE x.cust = 7 ORDER BY 1;
SELECT x.oid, y.oid FROM orders x JOIN orders y ON x.oid = y.oid AND x.cust = y.cust WHERE x.cust = 7 ORDER BY 1;

-- Default costs: joins on another column, with a local table, with a table of one shard
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, c.name FROM orders o JOIN customers c USING (cust) WHERE o.oid < 5 ORDER BY 1;
SELECT o.oid, c.name FROM orders o JOIN customers c USING (cust) WHERE o.oid < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, r.name FROM orders o JOIN ref1 r ON r.id = o.cust WHERE o.oid < 5 ORDER BY 1;
SELECT o.oid, r.name FROM orders o JOIN ref1 r ON r.id = o.cust WHERE o.oid < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty, r.name FROM orders o JOIN items i USING (oid) JOIN regions r USING (region) WHERE o.cust = 5 AND i.line = 1 ORDER BY 1;
SELECT o.oid, i.qty, r.name FROM orders o JOIN items i USING (oid) JOIN regions r USING (region) WHERE o.cust = 5 AND i.line = 1 ORDER BY 1;

-- Default costs: aggregates
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty * price) FROM items GROUP BY oid ORDER BY oid LIMIT 5;
SELECT oid, sum(qty * price) FROM items GROUP BY oid ORDER BY oid LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty * price) FROM items GROUP BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.cust, count(*) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid, o.cust HAVING sum(i.qty) > 5 AND o.cust = 3 ORDER BY 1;
SELECT o.oid, o.cust, count(*) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid, o.cust HAVING sum(i.qty) > 5 AND o.cust = 3 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT region, count(*), sum(amount), avg(amount), max(d) FROM orders GROUP BY region ORDER BY region;
SELECT region, count(*), sum(amount), avg(amount), max(d) FROM orders GROUP BY region ORDER BY region;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.region, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
SELECT o.region, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders;
SELECT count(*) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(DISTINCT cust) FROM orders;
SELECT count(DISTINCT cust) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT a, b, count(*) FROM pair GROUP BY a, b ORDER BY a, b LIMIT 3;
SELECT a, b, count(*) FROM pair GROUP BY a, b ORDER BY a, b LIMIT 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT a, count(*) FROM pair GROUP BY a ORDER BY a;
SELECT a, count(*) FROM pair GROUP BY a ORDER BY a;
EXPLAIN (VERBOSE, COSTS OFF) SELECT tenant, day, sum(v) FROM ev GROUP BY tenant, day ORDER BY 1, 2 LIMIT 3;
SELECT tenant, day, sum(v) FROM ev GROUP BY tenant, day ORDER BY 1, 2 LIMIT 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT tenant, sum(v) FROM ev GROUP BY tenant ORDER BY 1;
SELECT tenant, sum(v) FROM ev GROUP BY tenant ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT DISTINCT oid FROM items WHERE sku < 5 ORDER BY 1;
SELECT DISTINCT oid FROM items WHERE sku < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT DISTINCT region FROM orders ORDER BY 1;
SELECT DISTINCT region FROM orders ORDER BY 1;

-- Default costs: order and limit
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders ORDER BY amount DESC, oid LIMIT 5;
SELECT * FROM orders ORDER BY amount DESC, oid LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders WHERE oid = 42 ORDER BY amount LIMIT 1;
SELECT * FROM orders WHERE oid = 42 ORDER BY amount LIMIT 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line FROM orders o JOIN items i USING (oid) ORDER BY o.oid, i.line LIMIT 5;
SELECT o.oid, i.line FROM orders o JOIN items i USING (oid) ORDER BY o.oid, i.line LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid FROM orders WHERE cust = 5 ORDER BY oid OFFSET 2 LIMIT 3;
SELECT oid FROM orders WHERE cust = 5 ORDER BY oid OFFSET 2 LIMIT 3;

-- A real network: a statement and a row cost more
ALTER SERVER s1 OPTIONS (ADD fdw_startup_cost '1000', ADD fdw_tuple_cost '10');
ALTER SERVER s2 OPTIONS (ADD fdw_startup_cost '1000', ADD fdw_tuple_cost '10');
ALTER SERVER s3 OPTIONS (ADD fdw_startup_cost '1000', ADD fdw_tuple_cost '10');

-- Network: one shard for a key, pruning
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders WHERE oid = 42;
SELECT * FROM orders WHERE oid = 42;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders WHERE oid IN (1, 2);
SELECT count(*) FROM orders WHERE oid IN (1, 2);
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = 42 ORDER BY i.line;
SELECT o.oid, i.line, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = 42 ORDER BY i.line;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty) FROM items WHERE oid = 42 GROUP BY oid;
SELECT oid, sum(qty) FROM items WHERE oid = 42 GROUP BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM tkey WHERE k = 'key 7';
SELECT v FROM tkey WHERE k = 'key 7';
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM ukey WHERE k = md5('7')::uuid;
SELECT v FROM ukey WHERE k = md5('7')::uuid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v FROM pair WHERE a = 3 AND b = 13;
SELECT v FROM pair WHERE a = 3 AND b = 13;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM pair WHERE a = 3;
SELECT count(*) FROM pair WHERE a = 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM ev WHERE tenant = 'b' AND day >= '2026-08-01';
SELECT count(*) FROM ev WHERE tenant = 'b' AND day >= '2026-08-01';

-- Network: joins on the key
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.region = 'A' AND i.sku < 10 ORDER BY 1, 3;
SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.region = 'A' AND i.sku < 10 ORDER BY 1, 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o LEFT JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
SELECT o.oid, i.qty FROM orders o LEFT JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, n.note FROM orders o LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1;
SELECT o.oid, n.note FROM orders o LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM (SELECT * FROM notes WHERE oid < 100) n FULL JOIN (SELECT * FROM orders WHERE cust = 10) o ON n.oid = o.oid;
SELECT count(*) FROM (SELECT * FROM notes WHERE oid < 100) n FULL JOIN (SELECT * FROM orders WHERE cust = 10) o ON n.oid = o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid FROM orders o WHERE cust < 20 AND EXISTS (SELECT 1 FROM items i WHERE i.oid = o.oid AND i.sku = 7) ORDER BY 1;
SELECT o.oid FROM orders o WHERE cust < 20 AND EXISTS (SELECT 1 FROM items i WHERE i.oid = o.oid AND i.sku = 7) ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders o WHERE cust = 10 AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.oid = o.oid);
SELECT count(*) FROM orders o WHERE cust = 10 AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.oid = o.oid);
EXPLAIN (VERBOSE, COSTS OFF) SELECT p.a, p.b, v, w FROM pair p JOIN pair2 q ON p.a = q.a AND p.b = q.b WHERE p.a = 3 ORDER BY 2;
SELECT p.a, p.b, v, w FROM pair p JOIN pair2 q ON p.a = q.a AND p.b = q.b WHERE p.a = 3 ORDER BY 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT p.a, v, w FROM pair p JOIN pair2 q ON p.a = q.a;
EXPLAIN (VERBOSE, COSTS OFF) SELECT v, w FROM tkey JOIN tkey2 USING (k) WHERE v < 5 ORDER BY 1;
SELECT v, w FROM tkey JOIN tkey2 USING (k) WHERE v < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT sum(v), sum(w) FROM ev JOIN ev2 USING (tenant, day);
SELECT sum(v), sum(w) FROM ev JOIN ev2 USING (tenant, day);
EXPLAIN (VERBOSE, COSTS OFF) SELECT v, w FROM ev JOIN ev2 USING (tenant) WHERE ev.day = ev2.day + 1 AND v < 10;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v + w) FROM ra JOIN rb USING (a);
SELECT count(*), sum(v + w) FROM ra JOIN rb USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v + w) FROM ra JOIN rc USING (a);
SELECT count(*), sum(v + w) FROM ra JOIN rc USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*), sum(v), sum(w) FROM ra LEFT JOIN rc USING (a);
SELECT count(*), sum(v), sum(w) FROM ra LEFT JOIN rc USING (a);
EXPLAIN (VERBOSE, COSTS OFF) SELECT x.oid, y.oid FROM orders x JOIN orders y ON x.oid = y.oid AND x.cust = y.cust WHERE x.cust = 7 ORDER BY 1;
SELECT x.oid, y.oid FROM orders x JOIN orders y ON x.oid = y.oid AND x.cust = y.cust WHERE x.cust = 7 ORDER BY 1;

-- Network: joins on another column, with a local table, with a table of one shard
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, c.name FROM orders o JOIN customers c USING (cust) WHERE o.oid < 5 ORDER BY 1;
SELECT o.oid, c.name FROM orders o JOIN customers c USING (cust) WHERE o.oid < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, r.name FROM orders o JOIN ref1 r ON r.id = o.cust WHERE o.oid < 5 ORDER BY 1;
SELECT o.oid, r.name FROM orders o JOIN ref1 r ON r.id = o.cust WHERE o.oid < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty, r.name FROM orders o JOIN items i USING (oid) JOIN regions r USING (region) WHERE o.cust = 5 AND i.line = 1 ORDER BY 1;
SELECT o.oid, i.qty, r.name FROM orders o JOIN items i USING (oid) JOIN regions r USING (region) WHERE o.cust = 5 AND i.line = 1 ORDER BY 1;

-- Network: aggregates
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty * price) FROM items GROUP BY oid ORDER BY oid LIMIT 5;
SELECT oid, sum(qty * price) FROM items GROUP BY oid ORDER BY oid LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty * price) FROM items GROUP BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.cust, count(*) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid, o.cust HAVING sum(i.qty) > 5 AND o.cust = 3 ORDER BY 1;
SELECT o.oid, o.cust, count(*) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid, o.cust HAVING sum(i.qty) > 5 AND o.cust = 3 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT region, count(*), sum(amount), avg(amount), max(d) FROM orders GROUP BY region ORDER BY region;
SELECT region, count(*), sum(amount), avg(amount), max(d) FROM orders GROUP BY region ORDER BY region;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.region, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
SELECT o.region, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders;
SELECT count(*) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(DISTINCT cust) FROM orders;
SELECT count(DISTINCT cust) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT a, b, count(*) FROM pair GROUP BY a, b ORDER BY a, b LIMIT 3;
SELECT a, b, count(*) FROM pair GROUP BY a, b ORDER BY a, b LIMIT 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT a, count(*) FROM pair GROUP BY a ORDER BY a;
SELECT a, count(*) FROM pair GROUP BY a ORDER BY a;
EXPLAIN (VERBOSE, COSTS OFF) SELECT tenant, day, sum(v) FROM ev GROUP BY tenant, day ORDER BY 1, 2 LIMIT 3;
SELECT tenant, day, sum(v) FROM ev GROUP BY tenant, day ORDER BY 1, 2 LIMIT 3;
EXPLAIN (VERBOSE, COSTS OFF) SELECT tenant, sum(v) FROM ev GROUP BY tenant ORDER BY 1;
SELECT tenant, sum(v) FROM ev GROUP BY tenant ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT DISTINCT oid FROM items WHERE sku < 5 ORDER BY 1;
SELECT DISTINCT oid FROM items WHERE sku < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT DISTINCT region FROM orders ORDER BY 1;
SELECT DISTINCT region FROM orders ORDER BY 1;

-- Network: order and limit
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders ORDER BY amount DESC, oid LIMIT 5;
SELECT * FROM orders ORDER BY amount DESC, oid LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders WHERE oid = 42 ORDER BY amount LIMIT 1;
SELECT * FROM orders WHERE oid = 42 ORDER BY amount LIMIT 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line FROM orders o JOIN items i USING (oid) ORDER BY o.oid, i.line LIMIT 5;
SELECT o.oid, i.line FROM orders o JOIN items i USING (oid) ORDER BY o.oid, i.line LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid FROM orders WHERE cust = 5 ORDER BY oid OFFSET 2 LIMIT 3;
SELECT oid FROM orders WHERE cust = 5 ORDER BY oid OFFSET 2 LIMIT 3;

-- The costs come from the shards
\shards ANALYZE;
ALTER SERVER s1 OPTIONS (DROP fdw_startup_cost, DROP fdw_tuple_cost, ADD use_remote_estimate 'true');
ALTER SERVER s2 OPTIONS (DROP fdw_startup_cost, DROP fdw_tuple_cost, ADD use_remote_estimate 'true');
ALTER SERVER s3 OPTIONS (DROP fdw_startup_cost, DROP fdw_tuple_cost, ADD use_remote_estimate 'true');

-- Remote estimates: one shard for a key, pruning
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = 42 ORDER BY i.line;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty) FROM items WHERE oid = 42 GROUP BY oid;

-- Remote estimates: joins on the key
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.region, i.qty FROM orders o JOIN items i ON o.oid = i.oid WHERE o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o LEFT JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line, n.note FROM orders o JOIN items i USING (oid) LEFT JOIN notes n USING (oid) WHERE o.cust = 10 ORDER BY 1, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM (SELECT * FROM notes WHERE oid < 100) n FULL JOIN (SELECT * FROM orders WHERE cust = 10) o ON n.oid = o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid FROM orders o WHERE cust < 20 AND EXISTS (SELECT 1 FROM items i WHERE i.oid = o.oid AND i.sku = 7) ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT p.a, p.b, v, w FROM pair p JOIN pair2 q ON p.a = q.a AND p.b = q.b WHERE p.a = 3 ORDER BY 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT sum(v), sum(w) FROM ev JOIN ev2 USING (tenant, day);

-- Remote estimates: joins on another column, with a local table, with a table of one shard
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, c.name FROM orders o JOIN customers c USING (cust) WHERE o.oid < 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;

-- Remote estimates: aggregates
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, sum(qty * price) FROM items GROUP BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, o.cust, count(*) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.oid, o.cust HAVING sum(i.qty) > 5 AND o.cust = 3 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT region, count(*), sum(amount), avg(amount), max(d) FROM orders GROUP BY region ORDER BY region;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.region, sum(i.qty * i.price) FROM orders o JOIN items i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT DISTINCT oid FROM items WHERE sku < 5 ORDER BY 1;

-- Remote estimates: order and limit
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders ORDER BY amount DESC, oid LIMIT 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line FROM orders o JOIN items i USING (oid) ORDER BY o.oid, i.line LIMIT 5;

-- Asynchronous scans
ALTER SERVER s1 OPTIONS (SET use_remote_estimate 'false', ADD async_capable 'true');
ALTER SERVER s2 OPTIONS (SET use_remote_estimate 'false', ADD async_capable 'true');
ALTER SERVER s3 OPTIONS (SET use_remote_estimate 'false', ADD async_capable 'true');
EXPLAIN (VERBOSE, COSTS OFF) SELECT count(*) FROM orders WHERE cust < 100;
SELECT count(*) FROM orders WHERE cust < 100;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
SELECT o.oid, i.qty FROM orders o JOIN items i ON o.oid = i.oid AND i.line = 2 WHERE o.cust = 5 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
SELECT r.name, count(*) FROM orders o JOIN regions r USING (region) GROUP BY r.name ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM (SELECT oid FROM orders WHERE cust = 5 UNION ALL SELECT oid FROM items WHERE sku = 7) u ORDER BY 1;
SELECT * FROM (SELECT oid FROM orders WHERE cust = 5 UNION ALL SELECT oid FROM items WHERE sku = 7) u ORDER BY 1;

-- Pruning at run time
PREPARE one(int) AS SELECT * FROM orders WHERE oid = $1;
SET plan_cache_mode = force_generic_plan;
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE one(42);
EXECUTE one(42);
PREPARE two(int) AS SELECT o.oid, i.line FROM orders o JOIN items i ON o.oid = i.oid WHERE o.oid = $1 ORDER BY 2;
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE two(42);
EXECUTE two(42);
PREPARE many(int[]) AS SELECT oid, cust FROM orders WHERE oid = ANY ($1) ORDER BY oid;
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE many('{1,2}');
EXECUTE many('{1,2}');
-- The array of a subquery
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, cust FROM orders WHERE oid = ANY (ARRAY(SELECT g FROM generate_series(1, 2) g)) ORDER BY oid;
SELECT oid, cust FROM orders WHERE oid = ANY (ARRAY(SELECT g FROM generate_series(1, 2) g)) ORDER BY oid;
EXPLAIN (VERBOSE, COSTS OFF) WITH big AS MATERIALIZED (SELECT oid, cust FROM orders WHERE oid < 4) SELECT c.name FROM big, customers_1 c WHERE c.cust = big.cust AND c.cust = ANY (ARRAY(SELECT cust FROM big));
SELECT count(*) FROM orders WHERE oid = ANY (ARRAY(SELECT NULL::int));
CREATE TABLE wanted (k text, c text COLLATE "C", vc varchar(9), i int, a int[]);
INSERT INTO wanted SELECT k, k, k, g, ARRAY[g, g + 1] FROM (SELECT k, row_number() OVER (ORDER BY k)::int g FROM tkey) t WHERE g % 7 = 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT k FROM wanted)) ORDER BY k;
SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT k FROM wanted)) ORDER BY k;
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT lower(k) || '' FROM wanted UNION ALL SELECT max(vc) FROM wanted)) ORDER BY k;
SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT lower(k) || '' FROM wanted UNION ALL SELECT max(vc) FROM wanted)) ORDER BY k;
-- not sent: the array has the collation C
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT c FROM wanted)) ORDER BY k;
SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT c FROM wanted)) ORDER BY k;
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, v FROM tkey WHERE k = ANY (ARRAY(SELECT k COLLATE "C" FROM wanted)) ORDER BY k;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, cust FROM orders WHERE oid = ANY (ARRAY(SELECT a FROM wanted)) ORDER BY oid;
SELECT oid, cust FROM orders WHERE oid = ANY (ARRAY(SELECT a FROM wanted)) ORDER BY oid;
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, v FROM tkey WHERE k = (SELECT min(k) FROM wanted);
PREPARE upd(int, numeric) AS UPDATE orders SET amount = $2 WHERE oid = $1;
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE upd(42, 7);
EXECUTE upd(42, 7);
RESET plan_cache_mode;
EXPLAIN (VERBOSE, COSTS OFF) SELECT cust FROM orders WHERE oid = (SELECT max(id) FROM ref1);
SELECT cust FROM orders WHERE oid = (SELECT max(id) FROM ref1);
SET enable_hashjoin = off;
SET enable_mergejoin = off;
EXPLAIN (VERBOSE, COSTS OFF) SELECT g, o.cust FROM generate_series(1, 3) g LEFT JOIN orders o ON o.oid = g ORDER BY 1;
SELECT g, o.cust FROM generate_series(1, 3) g LEFT JOIN orders o ON o.oid = g ORDER BY 1;
RESET enable_hashjoin;
RESET enable_mergejoin;

-- LATERAL: one parameterised query per outer row, to the shard of its key
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.id, s.* FROM ref1 r, LATERAL (SELECT count(*) n, max(amount) m FROM orders o WHERE o.oid = r.id) s WHERE r.id < 4 ORDER BY 1;
SELECT r.id, s.* FROM ref1 r, LATERAL (SELECT count(*) n, max(amount) m FROM orders o WHERE o.oid = r.id) s WHERE r.id < 4 ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT g.region, s.* FROM regions g LEFT JOIN LATERAL (SELECT oid, amount FROM orders o WHERE o.region = g.region ORDER BY amount DESC, oid LIMIT 2) s ON true ORDER BY 1, 3 DESC, 2;
SELECT g.region, s.* FROM regions g LEFT JOIN LATERAL (SELECT oid, amount FROM orders o WHERE o.region = g.region ORDER BY amount DESC, oid LIMIT 2) s ON true ORDER BY 1, 3 DESC, 2;
EXPLAIN (VERBOSE, COSTS OFF) SELECT r.id, s.* FROM ref1 r, LATERAL (SELECT i.line, sum(i.qty * o.cust) FROM orders o JOIN items i ON i.oid = o.oid WHERE o.oid = r.id GROUP BY i.line ORDER BY 2 DESC LIMIT 1) s WHERE r.id < 6 ORDER BY 1;
SELECT r.id, s.* FROM ref1 r, LATERAL (SELECT i.line, sum(i.qty * o.cust) FROM orders o JOIN items i ON i.oid = o.oid WHERE o.oid = r.id GROUP BY i.line ORDER BY 2 DESC LIMIT 1) s WHERE r.id < 6 ORDER BY 1;
SELECT r.id, (SELECT max(o.oid) FROM orders o WHERE o.cust = r.id) FROM ref1 r ORDER BY 1;

-- UPDATE and DELETE
EXPLAIN (VERBOSE, COSTS OFF) UPDATE orders SET region = lower(region) WHERE cust = 6 AND random() >= 0;
ALTER SERVER s1 OPTIONS (SET async_capable 'false');
ALTER SERVER s2 OPTIONS (SET async_capable 'false');
ALTER SERVER s3 OPTIONS (SET async_capable 'false');
EXPLAIN (VERBOSE, COSTS OFF) UPDATE orders SET amount = amount + 1 WHERE cust = 5;
UPDATE orders SET amount = amount + 1 WHERE cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE orders SET amount = amount + 1 WHERE oid = 42;
UPDATE orders SET amount = amount + 1 WHERE oid = 42;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE orders SET amount = amount + 1 WHERE oid = 42 RETURNING oid, amount;
UPDATE orders SET amount = amount + 1 WHERE oid = 42 RETURNING oid, amount;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE orders SET region = lower(region) WHERE cust = 6 AND random() >= 0;
UPDATE orders SET region = lower(region) WHERE cust = 6 AND random() >= 0;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM items WHERE oid = 77;
DELETE FROM items WHERE oid = 77;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM items i USING orders o WHERE o.oid = i.oid AND o.cust = 5;
DELETE FROM items i USING orders o WHERE o.oid = i.oid AND o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE items i SET qty = 0 FROM orders o WHERE o.oid = i.oid AND o.cust = 6 AND i.line = 1;
UPDATE items i SET qty = 0 FROM orders o WHERE o.oid = i.oid AND o.cust = 6 AND i.line = 1;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM items i USING orders o WHERE o.oid = i.oid AND o.oid = 42;
DELETE FROM items i USING orders o WHERE o.oid = i.oid AND o.oid = 42;
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM notes WHERE oid IN (SELECT oid FROM orders WHERE cust = 10);
DELETE FROM notes WHERE oid IN (SELECT oid FROM orders WHERE cust = 10);

-- UPDATE of the key moves rows
EXPLAIN (VERBOSE, COSTS OFF) UPDATE pair SET a = a + 100 WHERE a = 3 AND b = 13;
UPDATE pair SET a = a + 100 WHERE a = 3 AND b = 13;
SELECT tableoid::regclass, * FROM pair WHERE b = 13;
UPDATE pair SET b = b + 1000 WHERE a = 4;
SELECT count(*), sum(b) FROM pair WHERE a = 4;
UPDATE ev SET day = day + 200 WHERE tenant = 'a' AND day = '2026-01-01';
UPDATE ev SET tenant = 'b' WHERE tenant = 'a' AND day = '2026-01-04';
UPDATE ev SET tenant = 'a' WHERE tenant = 'c' AND day = '2026-01-03';
SELECT tableoid::regclass, count(*), sum(v) FROM ev GROUP BY 1 ORDER BY 1;

-- Partitions come and go
ALTER TABLE rb DETACH PARTITION rb_2;
SELECT count(*) FROM rb;
ALTER TABLE rb ATTACH PARTITION rb_2 FOR VALUES FROM (150) TO (300);
SELECT count(*) FROM rb;
TRUNCATE notes;
SELECT count(*) FROM notes;

-- Transactions
BEGIN;
INSERT INTO notes SELECT g, 'x' FROM generate_series(1, 6) g;
SAVEPOINT a;
DELETE FROM notes;
ROLLBACK TO a;
SELECT count(*) FROM notes;
COMMIT;
SELECT count(*) FROM notes;
BEGIN;
DELETE FROM notes;
INSERT INTO orders VALUES (5, 1, 'A', '2026-01-01', 1);
ROLLBACK;
SELECT count(*) FROM notes;
BEGIN;
SELECT * FROM orders WHERE oid = 42 FOR UPDATE;
SELECT oid FROM orders WHERE cust = 8 ORDER BY oid FOR UPDATE;
COMMIT;

-- A local partition beside those of the shards
CREATE TABLE mix (k text, v int) PARTITION BY LIST (k);
CREATE TABLE mix_l PARTITION OF mix FOR VALUES IN ('here');
CREATE FOREIGN TABLE mix_1 PARTITION OF mix FOR VALUES IN ('one') SERVER s1 OPTIONS (table_name 'mix');
CREATE FOREIGN TABLE mix_2 PARTITION OF mix FOR VALUES IN ('two') SERVER s2 OPTIONS (table_name 'mix');
INSERT INTO mix VALUES ('here', 1), ('here', 2), ('one', 3), ('two', 4);
EXPLAIN (VERBOSE, COSTS OFF) UPDATE mix SET k = 'one' WHERE k = 'here' AND v = 1;
UPDATE mix SET k = 'one' WHERE k = 'here' AND v = 1;
UPDATE mix SET k = 'one' WHERE v = 2;
UPDATE mix SET k = 'two' WHERE k IN ('here', 'two') AND v = 2 RETURNING tableoid::regclass, *;
UPDATE mix SET k = 'here' WHERE v = 4;
SELECT tableoid::regclass, * FROM mix ORDER BY v;
EXPLAIN (VERBOSE, COSTS OFF) SELECT k, count(*) FROM mix GROUP BY k ORDER BY k;
BEGIN;
DELETE FROM mix;
UPDATE orders SET amount = 0 WHERE oid < 10;
ROLLBACK;
SELECT count(*), sum(v) FROM mix;
-- Not possible
MERGE INTO orders o USING regions r ON o.region = r.region WHEN MATCHED THEN UPDATE SET amount = 0;
ALTER TABLE orders ADD PRIMARY KEY (oid);
BEGIN;
UPDATE notes SET note = 'y';
PREPARE TRANSACTION 'shards';
ROLLBACK;
-- Not sent: whole rows, row locks, grouping sets, windows, a bare LIMIT
EXPLAIN (VERBOSE, COSTS OFF) SELECT o FROM orders o JOIN items i USING (oid) WHERE o.cust = 5;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.qty FROM orders o JOIN items i USING (oid) WHERE o.cust = 5 FOR UPDATE OF o;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, count(*) FROM orders GROUP BY GROUPING SETS ((oid), ());
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid, row_number() OVER (PARTITION BY oid) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT max(oid) FROM orders;
EXPLAIN (VERBOSE, COSTS OFF) SELECT oid FROM orders LIMIT 3;
-- Subqueries, unions, INSERT ... SELECT
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.oid, i.line FROM orders o LEFT JOIN items i USING (oid) WHERE o.oid IN (1, 2);
EXPLAIN (VERBOSE, COSTS OFF) SELECT sum(c) FROM (SELECT oid, count(*) c FROM items GROUP BY oid) s;
SELECT sum(c) FROM (SELECT oid, count(*) c FROM items GROUP BY oid) s;
EXPLAIN (VERBOSE, COSTS OFF) WITH t AS (SELECT oid, sum(qty) q FROM items GROUP BY oid) SELECT o.oid, q FROM orders o JOIN t USING (oid) WHERE o.cust = 8;
WITH t AS (SELECT oid, sum(qty) q FROM items GROUP BY oid) SELECT o.oid, q FROM orders o JOIN t USING (oid) WHERE o.cust = 8 ORDER BY 1;
INSERT INTO notes SELECT oid, 'n' FROM orders WHERE cust = 8;
SELECT count(*) FROM notes;

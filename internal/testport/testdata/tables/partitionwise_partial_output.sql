-- The aggregates of a Finalize over partitions print as in the first partition.
CREATE TABLE o (oid int, region text, cust int) PARTITION BY HASH (oid);
CREATE TABLE o_p1 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 0);
CREATE TABLE o_p2 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 1);
CREATE TABLE o_p3 PARTITION OF o FOR VALUES WITH (MODULUS 3, REMAINDER 2);
CREATE TABLE i (oid int, line int, qty int, price numeric) PARTITION BY HASH (oid);
CREATE TABLE i_p1 PARTITION OF i FOR VALUES WITH (MODULUS 3, REMAINDER 0);
CREATE TABLE i_p2 PARTITION OF i FOR VALUES WITH (MODULUS 3, REMAINDER 1);
CREATE TABLE i_p3 PARTITION OF i FOR VALUES WITH (MODULUS 3, REMAINDER 2);
INSERT INTO o SELECT g, 'r' || g % 4, g % 10 FROM generate_series(1, 3000) g;
INSERT INTO i SELECT g, 1, 2, 3 FROM generate_series(1, 3000) g;
ANALYZE o; ANALYZE i;
SET enable_partitionwise_join = on; SET enable_partitionwise_aggregate = on; SET max_parallel_workers_per_gather = 0;
EXPLAIN (VERBOSE, COSTS OFF) SELECT o.region, sum(i.qty * i.price) FROM o JOIN i ON o.oid = i.oid GROUP BY o.region ORDER BY 1;
EXPLAIN (VERBOSE, COSTS OFF) SELECT region, sum(cust) FROM o GROUP BY region ORDER BY 1;

-- Index-only scans with equalities, bounds and IS [NOT] NULL together, scans that read no
-- column, and run-time pruning by the bounds behind an array.
SET max_parallel_workers_per_gather = 0;
CREATE TABLE io (id int PRIMARY KEY, k int, a int, b text, pad text);
INSERT INTO io SELECT i, i % 20, CASE WHEN i % 7 = 0 THEN NULL ELSE i % 101 END, 'b' || i % 13, repeat('x', 200)
  FROM generate_series(1, 6000) i;
INSERT INTO io SELECT i, NULL, i % 5, NULL, 'n' FROM generate_series(6001, 6040) i;
CREATE INDEX io_ka ON io (k, a);
CREATE INDEX io_dab ON io (k DESC, a DESC NULLS LAST, b);
VACUUM ANALYZE io;
\pset null '(null)'

EXPLAIN (COSTS OFF) SELECT count(*) FROM io;
SELECT count(*) FROM io;
EXPLAIN (COSTS OFF) SELECT count(*), sum(1) FROM io;
SELECT count(*), sum(1) FROM io;
SELECT 1 AS one FROM io LIMIT 2;
SELECT count(*) FROM io x JOIN (SELECT count(*) AS c FROM io) y ON true WHERE x.k = 3 AND y.c > 1;
EXPLAIN (COSTS OFF) SELECT count(*) FROM io WHERE k = 7 AND a > 50;
SELECT count(*), min(a), max(a) FROM io WHERE k = 7 AND a > 50;
SELECT count(*), min(a), max(a) FROM io WHERE k = 7 AND a >= 50 AND a < 60;
EXPLAIN (COSTS OFF) SELECT a FROM io WHERE k = 7 AND a BETWEEN 90 AND 93 ORDER BY a;
SELECT a, count(*) FROM io WHERE k = 7 AND a BETWEEN 90 AND 93 GROUP BY a ORDER BY a;
EXPLAIN (COSTS OFF) SELECT a FROM io WHERE k = 7 AND a < 20 ORDER BY a DESC LIMIT 5;
SELECT a FROM io WHERE k = 7 AND a < 20 ORDER BY a DESC LIMIT 5;
SELECT a FROM io WHERE k = 7 AND a < 20 ORDER BY a LIMIT 5;
EXPLAIN (COSTS OFF) SELECT count(*) FROM io WHERE k = 14 AND a IS NULL;
SELECT count(*), count(a) FROM io WHERE k = 14 AND a IS NULL;
SELECT count(*), count(a) FROM io WHERE k = 14 AND a IS NOT NULL;
SELECT count(*), count(a) FROM io WHERE k IS NULL AND a > 2;
SELECT count(*) FROM io WHERE k = 3 AND a > 5 AND a > 90;
SELECT count(*) FROM io WHERE k = 3 AND a > 90 AND a < 5;
SELECT count(*) FROM io WHERE k = 3 AND a > NULL;
SELECT k, a FROM io WHERE k = 3 AND a > 97 GROUP BY k, a ORDER BY k DESC, a DESC;

PREPARE p(int, int) AS SELECT count(*), min(a) FROM io WHERE k = $1 AND a > $2;
SET plan_cache_mode = force_generic_plan;
EXPLAIN (COSTS OFF) EXECUTE p(7, 50);
EXECUTE p(7, 50);
EXECUTE p(7, NULL);
EXECUTE p(NULL, 5);
RESET plan_cache_mode;

-- A row that a transaction changed is looked for in the table.
BEGIN;
UPDATE io SET a = 1000 WHERE id = 7;
DELETE FROM io WHERE id = 27;
SELECT count(*), max(a) FROM io WHERE k = 7 AND a > 26;
SELECT count(*) FROM io;
ROLLBACK;
SELECT count(*), max(a) FROM io WHERE k = 7 AND a > 26;

-- A cursor reads one page of the index after the other, in both directions.
BEGIN;
DECLARE c SCROLL CURSOR FOR SELECT k, a FROM io WHERE k = 5 AND a > 98 ORDER BY k, a;
FETCH 2 FROM c;
FETCH BACKWARD 1 FROM c;
FETCH ABSOLUTE -1 FROM c;
COMMIT;

SET enable_seqscan = off;
SET enable_bitmapscan = off;
SELECT count(*), sum(o.k) FROM io o JOIN io i ON i.k = o.k AND i.a > 98 WHERE o.id < 40;
SELECT o.id, (SELECT count(*) FROM io i WHERE i.k = o.k AND i.a > o.a + 80) FROM io o WHERE o.id < 6 ORDER BY 1;

-- The bounds are on the column behind the array, not on the partition key.
CREATE TABLE iop (a int, b int, c text) PARTITION BY RANGE (b);
CREATE TABLE iop1 PARTITION OF iop FOR VALUES FROM (0) TO (10);
CREATE TABLE iop2 PARTITION OF iop FOR VALUES FROM (10) TO (20);
CREATE TABLE iop3 PARTITION OF iop FOR VALUES FROM (20) TO (30);
INSERT INTO iop SELECT i, i % 30, repeat('y', 100) FROM generate_series(1, 3000) i;
CREATE INDEX ON iop (b, a);
VACUUM ANALYZE iop;
EXPLAIN (COSTS OFF)
  SELECT count(c) FROM iop WHERE b = ANY ('{5,15,25}') AND a > (SELECT 14);
SELECT count(c) FROM iop WHERE b = ANY ('{5,15,25}') AND a > (SELECT 14);
SELECT count(*) FROM iop WHERE b = ANY ('{5,15,25}') AND a > (SELECT 14);
SELECT count(c) FROM iop WHERE b = 5 AND a > (SELECT 14);
SELECT count(*) FROM iop WHERE b = 5 AND a > (SELECT 14);

-- All partitions with nothing to read of them, and with seqscans off.
EXPLAIN (COSTS OFF) SELECT count(*) FROM iop;
SELECT count(*) FROM iop;
EXPLAIN (COSTS OFF) SELECT a FROM iop WHERE b > 12;
EXPLAIN (COSTS OFF) SELECT c FROM iop WHERE b > 12;
EXPLAIN (COSTS OFF) SELECT c FROM iop;
RESET enable_seqscan;
EXPLAIN (COSTS OFF) SELECT count(*) FROM iop;
EXPLAIN (COSTS OFF) SELECT max(length(c)) FROM iop;
SELECT count(*), (SELECT count(*) FROM iop x WHERE x.b = 3) FROM iop;

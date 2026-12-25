-- Keys that are equal but not the same (1.0 and 1.00, -0 and 0, other values of
-- INCLUDE columns) do not share a posting list, or an index-only scan returns
-- one of them for all.
SET enable_seqscan = off; SET enable_bitmapscan = off; SET max_parallel_workers_per_gather = 0;
CREATE TABLE n (id int, x numeric, f float8, i interval);
INSERT INTO n SELECT g, CASE WHEN g % 2 = 0 THEN 1.0 ELSE 1.00 END, CASE WHEN g % 2 = 0 THEN '-0' ELSE '0' END::float8,
  CASE WHEN g % 2 = 0 THEN '1 day' ELSE '24 hours' END::interval FROM generate_series(1, 2000) g;
CREATE INDEX nx ON n (x);
CREATE INDEX nf ON n (f);
CREATE INDEX ni ON n (i);
CREATE INDEX nxi ON n (id, x);
CREATE INDEX ne ON n ((x + 1));
CREATE TABLE d (k int, v int);
INSERT INTO d SELECT g % 3, g FROM generate_series(1, 3000) g;
CREATE INDEX di ON d (k) INCLUDE (v);
CREATE INDEX dk ON d (k);
VACUUM ANALYZE n;
VACUUM ANALYZE d;
EXPLAIN (COSTS OFF) SELECT x::text, count(*) FROM n WHERE x = 1 GROUP BY 1 ORDER BY 1;
SELECT x::text, count(*) FROM n WHERE x = 1 GROUP BY 1 ORDER BY 1;
SELECT f::text, count(*) FROM n WHERE f = 0 GROUP BY 1 ORDER BY 1;
SELECT i::text, count(*) FROM n WHERE i = '1 day' GROUP BY 1 ORDER BY 1;
SELECT count(DISTINCT v), sum(v) FROM d WHERE k = 1;
-- The same for an index that is filled row by row, and after its pages were split.
CREATE TABLE m (x numeric, v int);
CREATE INDEX mx ON m (x);
CREATE INDEX mv ON m (v);
INSERT INTO m SELECT CASE WHEN g % 2 = 0 THEN 1.0 ELSE 1.00 END, 7 FROM generate_series(1, 3000) g;
VACUUM ANALYZE m;
SELECT x::text, count(*) FROM m WHERE x = 1 GROUP BY 1 ORDER BY 1;
SELECT relname, relpages FROM pg_class WHERE relname IN ('nx', 'nf', 'ni', 'nxi', 'di', 'dk', 'mx', 'mv') ORDER BY 1;
REINDEX TABLE m;
SELECT x::text, count(*) FROM m WHERE x = 1 GROUP BY 1 ORDER BY 1;
CREATE TABLE j (j jsonb);
INSERT INTO j SELECT CASE WHEN g % 2 = 0 THEN '1.0' ELSE '1.00' END::jsonb FROM generate_series(1, 2000) g;
CREATE INDEX jx ON j (j);
VACUUM ANALYZE j;
EXPLAIN (COSTS OFF) SELECT j::text, count(*) FROM j WHERE j = '1' GROUP BY 1 ORDER BY 1;
SELECT j::text, count(*) FROM j WHERE j = '1' GROUP BY 1 ORDER BY 1;
SELECT relpages > 8 AS no_posting_lists FROM pg_class WHERE relname = 'jx';

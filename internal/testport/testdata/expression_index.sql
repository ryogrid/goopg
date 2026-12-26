-- Index scans whose conditions are on expressions that are keys of the index.
CREATE FUNCTION plan(q text) RETURNS SETOF text LANGUAGE plpgsql AS $$
DECLARE line text;
BEGIN
  FOR line IN EXECUTE 'EXPLAIN ' || q LOOP
    RETURN NEXT regexp_replace(line, ' width=[0-9]+', '');
  END LOOP;
END $$;
CREATE TABLE ei (a int, b int, t varchar(20), d date, n numeric);
INSERT INTO ei SELECT i, i % 100, 'Name' || i % 500, date '2020-01-01' + i % 300, CASE WHEN i % 4 > 0 THEN i % 40 END FROM generate_series(1, 20000) i;
CREATE INDEX ei_a2 ON ei ((a * 2));
CREATE INDEX ei_low ON ei (lower(t), a);
CREATE INDEX ei_ba ON ei (b, (a % 1000), (n + 1));
CREATE INDEX ei_part ON ei (abs(a - 1000)) WHERE b < 50;
CREATE INDEX ei_part2 ON ei ((a + 1)) WHERE a * 2 > 100;
CREATE INDEX ei_bool ON ei ((a % 5000 = 3));
CREATE INDEX ei_nn ON ei ((nullif(a, a / 10 * 10)));
CREATE INDEX ei_desc ON ei ((a * 7) DESC);
ANALYZE ei;
SET enable_bitmapscan = off; SET max_parallel_workers_per_gather = 0;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = 20$q$);
SELECT * FROM ei WHERE a * 2 = 20;
SELECT plan($q$SELECT * FROM ei WHERE 20 = a * 2$q$);
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = 20::bigint$q$);
SELECT plan($q$SELECT * FROM ei WHERE a * 2 < 20$q$);
SELECT count(*) FROM ei WHERE a * 2 < 20;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 BETWEEN 10 AND 20$q$);
SELECT count(*), sum(a) FROM ei WHERE a * 2 BETWEEN 10 AND 20;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 IN (10, 20, 31)$q$);
SELECT a FROM ei WHERE a * 2 IN (10, 20, 31);
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = 10 OR a * 2 = 20$q$);
SELECT a FROM ei WHERE a * 2 = 10 OR a * 2 = 20;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = 10 AND b = 5$q$);
SELECT a FROM ei WHERE a * 2 = 10 AND b = 5;
SELECT plan($q$SELECT * FROM ei WHERE lower(t) = 'name5' AND a = 5$q$);
SELECT * FROM ei WHERE lower(t) = 'name5' AND a = 5;
SELECT plan($q$SELECT * FROM ei WHERE lower(t) = 'name5' AND a > 19000$q$);
SELECT * FROM ei WHERE lower(t) = 'name5' AND a > 19000;
SELECT plan($q$SELECT * FROM ei WHERE lower(t) IN ('name5', 'name6') AND a > 19000$q$);
SELECT a FROM ei WHERE lower(t) IN ('name5', 'name6') AND a > 19000 ORDER BY 1;
SELECT plan($q$SELECT * FROM ei WHERE b = 7 AND a % 1000 = 107$q$);
SELECT a FROM ei WHERE b = 7 AND a % 1000 = 107 ORDER BY 1;
SELECT plan($q$SELECT * FROM ei WHERE b = 7 AND a % 1000 = 107 AND n + 1 IS NULL$q$);
SELECT count(*) FROM ei WHERE b = 8 AND a % 1000 = 108 AND n + 1 IS NULL;
SELECT count(*) FROM ei WHERE b = 8 AND a % 1000 = 108 AND n + 1 IS NOT NULL;
EXPLAIN (COSTS OFF) SELECT * FROM ei WHERE abs(a - 1000) = 5 AND b < 50;
SELECT a FROM ei WHERE abs(a - 1000) = 5 AND b < 50 ORDER BY 1;
SELECT plan($q$SELECT * FROM ei WHERE abs(a - 1000) = 5$q$);
EXPLAIN (COSTS OFF) SELECT * FROM ei WHERE a + 1 = 70 AND a * 2 > 120;
SELECT a FROM ei WHERE a + 1 = 70 AND a * 2 > 120;
SELECT plan($q$SELECT * FROM ei WHERE a + 1 = 70$q$);
SELECT plan($q$SELECT * FROM ei WHERE a % 5000 = 3$q$);
SELECT a FROM ei WHERE a % 5000 = 3 ORDER BY 1;
SELECT count(*) FROM ei WHERE NOT a % 5000 = 3;
SELECT count(*) FROM ei WHERE (a % 5000 = 3) IS TRUE;
SELECT plan($q$SELECT * FROM ei WHERE nullif(a, a / 10 * 10) IS NULL$q$);
SELECT count(*) FROM ei WHERE nullif(a, a / 10 * 10) IS NULL;
SELECT count(*) FROM ei WHERE nullif(a, a / 10 * 10) < 100;
SELECT plan($q$SELECT * FROM ei WHERE a * 7 > 139900$q$);
SELECT count(*) FROM ei WHERE a * 7 > 139900;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 < 50 ORDER BY a * 2$q$);
SELECT plan($q$SELECT * FROM ei WHERE a * 2 < 50 ORDER BY a * 2 DESC$q$);
SELECT plan($q$SELECT * FROM ei WHERE lower(t) = 'name5' ORDER BY a$q$);
EXPLAIN (VERBOSE, COSTS OFF) SELECT a FROM ei WHERE a * 2 = 20;
EXPLAIN (VERBOSE, COSTS OFF) SELECT a FROM ei x WHERE lower(t) = 'name5' AND a = 5;
SELECT plan($q$SELECT ctid, tableoid::regclass, a FROM ei WHERE a * 2 = 20$q$);
SELECT ctid, tableoid::regclass, a FROM ei WHERE a * 2 = 20;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = (SELECT 20)$q$);
SELECT a FROM ei WHERE a * 2 = (SELECT 20);
PREPARE q(int) AS SELECT a FROM ei WHERE a * 2 = $1;
SET plan_cache_mode = force_generic_plan;
EXPLAIN (COSTS OFF) EXECUTE q(20);
EXECUTE q(20);
RESET plan_cache_mode;
SELECT plan($q$SELECT * FROM ei WHERE a * 2 = 20 FOR UPDATE$q$);
SELECT a FROM ei WHERE a * 2 = 20 FOR UPDATE;
SELECT plan($q$UPDATE ei SET b = b + 1 WHERE a * 2 = 20$q$);
UPDATE ei SET b = b + 1 WHERE a * 2 = 20;
SELECT * FROM ei WHERE a * 2 = 20;
UPDATE ei SET a = 30001 WHERE a * 2 = 20;
SELECT * FROM ei WHERE a * 2 = 20;
SELECT * FROM ei WHERE a * 2 = 60002;
SELECT plan($q$DELETE FROM ei WHERE a * 2 = 60002$q$);
DELETE FROM ei WHERE a * 2 = 60002;
SELECT count(*) FROM ei;
DELETE FROM ei WHERE nullif(a, a / 10 * 10) IS NULL AND a < 100;
SELECT count(*) FROM ei;
-- the same rows with and without the indexes after every kind of change
CREATE TABLE ch (id int PRIMARY KEY, a int, t text, k int);
CREATE INDEX ch_a ON ch ((a * 3), id);
CREATE UNIQUE INDEX ch_t ON ch (lower(t)) WHERE k > 0;
CREATE INDEX ch_n ON ch ((nullif(a, 5)) DESC, (t || '.'));
INSERT INTO ch SELECT i, i % 20, 'T' || i, i % 3 FROM generate_series(1, 600) i;
UPDATE ch SET a = a + 1 WHERE id % 7 = 0;
UPDATE ch SET k = k + 1 WHERE id % 5 = 0;
UPDATE ch SET a = NULL WHERE id % 11 = 0;
BEGIN;
SAVEPOINT s;
UPDATE ch SET a = 100, t = t || 'x';
ROLLBACK TO s;
DELETE FROM ch WHERE id % 13 = 0;
COMMIT;
INSERT INTO ch VALUES (1, 1, 'T1', 1), (601, 7, 'T601', 1) ON CONFLICT (id) DO UPDATE SET a = 8, t = 'U1';
INSERT INTO ch VALUES (700, 7, 't601', 1) ON CONFLICT (lower(t)) WHERE k > 0 DO UPDATE SET a = 9;
MERGE INTO ch USING (VALUES (2, 11), (3, 12), (900, 13)) v (id, a) ON ch.id = v.id
  WHEN MATCHED THEN UPDATE SET a = v.a WHEN NOT MATCHED THEN INSERT VALUES (v.id, v.a, 'M' || v.id, 1);
INSERT INTO ch VALUES (1001, 5, 'C1', 1), (1002, NULL, 'C2', 2), (1003, 11, NULL, 1);
VACUUM ch;
UPDATE ch SET a = a - 1 WHERE id % 17 = 0;
CREATE FUNCTION rows_of(cond text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE r text; r2 text; line text; used bool := false;
BEGIN
  SET LOCAL enable_seqscan = off; SET LOCAL enable_indexscan = on;
  FOR line IN EXECUTE 'EXPLAIN SELECT * FROM ch WHERE ' || cond LOOP
    used := used OR line ~ 'Index Cond.*(a [*] 3|lower|NULLIF)';
  END LOOP;
  EXECUTE 'SELECT string_agg(id::text, '','' ORDER BY id) FROM ch WHERE ' || cond INTO r;
  SET LOCAL enable_seqscan = on; SET LOCAL enable_indexscan = off; SET LOCAL enable_indexonlyscan = off;
  EXECUTE 'SELECT string_agg(id::text, '','' ORDER BY id) FROM ch WHERE ' || cond INTO r2;
  RETURN used || ' ' || (r IS NOT DISTINCT FROM r2) || ' ' || coalesce(md5(r), 'none');
END $$;
CREATE VIEW checks AS SELECT c, rows_of(c) FROM unnest(ARRAY[
  'a * 3 = 21', 'a * 3 < 9', 'a * 3 >= 57', 'a * 3 IN (3, 6, 300)', 'a * 3 IS NULL', 'a * 3 = 24 AND id > 300', 'a * 3 = 27 AND id = 601',
  'lower(t) = ''t601'' AND k > 0', 'lower(t) = ''u1'' AND k = 1', 'lower(t) > ''t8'' AND k = 1', 'lower(t) IS NULL AND k = 1',
  'nullif(a, 5) IS NULL', 'nullif(a, 5) IS NOT NULL', 'nullif(a, 5) > 18', 'nullif(a, 5) <= 1', 'nullif(a, 5) = 6 AND t || ''.'' = ''T6.''',
  'nullif(a, 5) IS NULL AND t || ''.'' = ''C2.''', 'nullif(a, 5) = 6 AND t || ''.'' IS NULL', 'a * 3 = NULL', 'a * 3 BETWEEN 20 AND 10']) c;
SELECT * FROM checks;
REINDEX TABLE ch;
SELECT count(*), count(*) FILTER (WHERE rows_of LIKE 'true true%') FROM checks;
-- a partition with its columns in another order
CREATE TABLE pt (a int, t text, b int) PARTITION BY LIST (b);
CREATE TABLE pt1 PARTITION OF pt FOR VALUES IN (1);
CREATE TABLE pt2 (b int, gone int, t text, a int);
ALTER TABLE pt2 DROP gone;
ALTER TABLE pt ATTACH PARTITION pt2 FOR VALUES IN (2);
CREATE INDEX pt_i ON pt ((a * 2), lower(t));
INSERT INTO pt SELECT i, 'P' || i, i % 2 + 1 FROM generate_series(1, 4000) i;
ANALYZE pt;
EXPLAIN (COSTS OFF) SELECT * FROM pt WHERE a * 2 = 50 AND lower(t) = 'p25';
SELECT * FROM pt WHERE a * 2 = 50 AND lower(t) = 'p25';
SELECT * FROM pt WHERE a * 2 IN (50, 52) ORDER BY a;
UPDATE pt SET t = 'x' WHERE a * 2 = 50 RETURNING *;
DELETE FROM pt WHERE a * 2 = 50 AND lower(t) = 'x' RETURNING *;

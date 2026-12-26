# import
SET timezone = 'UTC';
CREATE SCHEMA r;
CREATE TYPE r.color AS ENUM ('red', 'green', 'blue');
IMPORT FOREIGN SCHEMA r LIMIT TO (def, o, vw, pt, empty, serial) FROM SERVER s1 INTO imp1;
\d+ imp1.*
IMPORT FOREIGN SCHEMA r LIMIT TO (def) FROM SERVER s1 INTO imp2 OPTIONS (import_default 'true', import_collate 'false', import_generated 'false', import_not_null 'false');
\d+ imp2.*
IMPORT FOREIGN SCHEMA r EXCEPT (t, serial, pt1) FROM SERVER s1 INTO imp3 OPTIONS (import_default 'true', import_generated 'false');
\d+ imp3.*
IMPORT FOREIGN SCHEMA r LIMIT TO (t) FROM SERVER s1 INTO imp4;
IMPORT FOREIGN SCHEMA nosuch FROM SERVER s1 INTO imp4;
IMPORT FOREIGN SCHEMA r LIMIT TO (pt1) FROM SERVER s1 INTO imp4;
\d imp4.*
CREATE FOREIGN TABLE t (id int NOT NULL, c varchar(12), txt text, ch char(4), n numeric(12,3), nn numeric, f float8, r4 float4, i2 int2, i8 int8, b bool, by bytea, d date, tm time, ts timestamp, tz timestamptz, iv interval, u uuid, j json, jb jsonb, ia int[], ta text[], na numeric[], col r.color) SERVER s1 OPTIONS (schema_name 'r');
CREATE FOREIGN TABLE o (id int, v int, w text) SERVER s1 OPTIONS (schema_name 'r');
CREATE FOREIGN TABLE modt (id int, c varchar(12), n numeric(8,2), ts timestamptz) SERVER s1 OPTIONS (schema_name 'r');
CREATE TABLE loc AS SELECT g AS id, 'l' || g AS name FROM generate_series(1, 20) g;
ANALYZE loc;
# scan
SELECT count(*), sum(id), min(c), max(tz) FROM t;
SELECT * FROM t WHERE id IN (1, 2, 11, 499) ORDER BY id;
SELECT id FROM t WHERE c = 'c0007';
SELECT id FROM t WHERE txt IS NULL AND id < 40 ORDER BY id;
SELECT id, col FROM t WHERE col = 'blue' AND id < 9 ORDER BY id;
SELECT id FROM t WHERE n = 1.000;
SELECT id FROM t WHERE nn > 548.9 ORDER BY nn DESC;
SELECT id FROM t WHERE tz = '2020-01-01 06:00:00+00' OR ts = '2020-01-01 07:00:00';
SELECT id FROM t WHERE d BETWEEN '2020-01-05' AND '2020-01-07' ORDER BY id;
SELECT id FROM t WHERE by = '\x0aff' ORDER BY id;
SELECT id FROM t WHERE u = '00000000-0000-0000-0000-000000000042';
SELECT id FROM t WHERE i8 = 420000000000 AND i2 = 42 AND f > 13.9 AND NOT b IS NULL;
SELECT id FROM t WHERE b AND id < 10 ORDER BY id;
SELECT id FROM t WHERE ia[1] = 33 OR ia = array[34, NULL, -34] ORDER BY id;
SELECT id FROM t WHERE id = ANY (array[3, 5, NULL, 700]) ORDER BY id;
SELECT id FROM t WHERE id <> ALL (array[1, 2]) AND id < 5 ORDER BY id;
SELECT id FROM t WHERE c LIKE 'c000_' AND c NOT LIKE '%3' AND txt ~ '^t[1-5]$' AND txt !~* 'T4' ORDER BY id;
SELECT id FROM t WHERE upper(c) = 'C0012' AND length(txt) = 2 AND abs(-id) = 12 AND mod(id, 5) = 2;
SELECT id FROM t WHERE (id + 1) * 2 = 20 AND id / 2 = 4 AND id % 2 = 1 AND -id = -9;
SELECT id FROM t WHERE coalesce(txt, 'none') = 'none' AND id < 30 ORDER BY id;
SELECT id FROM t WHERE CASE WHEN id > 5 THEN id ELSE 0 END = 6;
SELECT id FROM t WHERE nullif(id, 7) IS NULL;
SELECT id FROM t WHERE txt IS DISTINCT FROM 't1' AND id < 13 AND id IS NOT NULL ORDER BY id;
SELECT id FROM t WHERE iv = interval '5 min' OR tm = '00:06';
SELECT id FROM t WHERE c || txt = 'c0003t3';
SELECT id FROM t WHERE ch = '3' AND id < 10 ORDER BY id;
SELECT id FROM t WHERE jb = '{"a": 5, "b": [1, "x"]}';
SELECT id FROM t WHERE n::int = 2 ORDER BY id LIMIT 3;
SELECT ctid, tableoid::regclass, id FROM t WHERE id = 1;
SELECT t FROM t WHERE id = 1;
SELECT id, c FROM t ORDER BY id DESC LIMIT 3 OFFSET 2;
SELECT id, txt FROM t WHERE id < 25 ORDER BY txt NULLS FIRST, id DESC LIMIT 5;
SELECT id, w FROM o WHERE id < 9 ORDER BY w COLLATE "C" DESC, id;
SELECT DISTINCT v FROM o ORDER BY v;
SELECT id FROM t WHERE c > 'c0495' ORDER BY c;
SELECT * FROM imp1.vw ORDER BY id;
SELECT * FROM imp1.pt ORDER BY a;
SELECT * FROM imp1.empty;
SELECT count(*) FROM t WHERE false;
# joins
SELECT t.id, t.c, o.v, o.w FROM t JOIN o ON t.id = o.id WHERE t.id < 4 ORDER BY t.id;
SELECT t.id, o.id FROM t LEFT JOIN o ON t.id = o.id + 498 WHERE t.id > 497 ORDER BY t.id;
SELECT t.id, o.id FROM (SELECT * FROM t WHERE id < 3) t FULL JOIN (SELECT * FROM o WHERE id BETWEEN 2 AND 3) o ON t.id = o.id ORDER BY 1, 2;
SELECT t.id, o FROM t LEFT JOIN o ON t.id = o.id AND o.v = 1 WHERE t.id < 3 ORDER BY t.id;
SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM o WHERE o.id = t.id AND o.v = 7 AND o.w = 'w3') AND t.id < 60 ORDER BY t.id;
SELECT t.id FROM t WHERE NOT EXISTS (SELECT 1 FROM o WHERE o.id = t.id + 2) ORDER BY t.id;
SELECT loc.name, t.c FROM loc JOIN t USING (id) WHERE loc.id < 4 ORDER BY 1;
SELECT loc.id, (SELECT t.c FROM t WHERE t.id = loc.id) FROM loc WHERE id > 17 ORDER BY 1;
SELECT a.id, b.v, c.v FROM t a, o b, o c WHERE a.id = b.id AND b.id = c.id + 1 AND a.id < 4 ORDER BY 1;
# aggregates
SELECT v, count(*), sum(t.n), avg(t.nn), min(t.d), max(t.txt) FROM t JOIN o USING (id) GROUP BY v ORDER BY v;
SELECT count(DISTINCT v), count(*) FILTER (WHERE v > 5), sum(id::float8), bool_or(v = 3) FROM o;
SELECT v, sum(id) FROM o GROUP BY v HAVING sum(id) > 12500 ORDER BY v;
SELECT string_agg(w, ',' ORDER BY id DESC) FROM o WHERE id < 6;
SELECT array_agg(id ORDER BY id) FROM o WHERE id < 6;
SELECT stddev(id), variance(n), avg(f) FROM t;
SELECT w, v, count(*) FROM o WHERE id < 50 GROUP BY GROUPING SETS ((w), (v)) ORDER BY 1, 2;
SELECT v + 1, count(*) FROM o GROUP BY v + 1 ORDER BY 1 LIMIT 2;
SELECT count(*) FROM (SELECT DISTINCT v, w FROM o) s;
# parameters
PREPARE p1(int) AS SELECT c, tz FROM t WHERE id = $1;
EXECUTE p1(9);
SET plan_cache_mode = force_generic_plan;
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE p1(9);
EXECUTE p1(10);
PREPARE p2(text, numeric, timestamptz, bool, int[], bytea, date, r.color) AS SELECT id FROM t WHERE c > $1 AND nn < $2 AND tz > $3 AND b = $4 AND ia <> $5 AND by <> $6 AND d <> $7 ORDER BY id LIMIT 3;
EXECUTE p2('c0010', 55.5, '2020-01-01 03:00:00+00', true, '{1,2}', '\x00', '2020-01-13', 'red');
EXECUTE p2(NULL, 55.5, '2020-01-01 03:00:00+00', true, '{1,2}', '\x00', '2020-01-13', 'red');
RESET plan_cache_mode;
# remote estimates
ALTER SERVER s1 OPTIONS (ADD use_remote_estimate 'true');
EXPLAIN (VERBOSE, COSTS OFF) SELECT t.id, o.v FROM t JOIN o USING (id) WHERE t.id = 5;
SELECT t.id, o.v FROM t JOIN o USING (id) WHERE t.id = 5;
SELECT loc.name, t.c FROM loc JOIN t ON t.id = loc.id WHERE loc.name = 'l7';
SELECT v, count(*) FROM o WHERE id < 100 GROUP BY v ORDER BY v LIMIT 3;
SELECT id FROM t ORDER BY id LIMIT 2;
ALTER SERVER s1 OPTIONS (DROP use_remote_estimate);
SELECT o.id, x.id, x.c FROM o LEFT JOIN (t x JOIN imp1.vw y ON x.id = y.id) ON o.id = x.id AND o.v > 2 WHERE o.id < 9 ORDER BY o.id;
SELECT o.id, x.w, y.id FROM o LEFT JOIN (o x FULL JOIN imp1.vw y ON x.id = y.id + 495) ON o.id = x.id WHERE o.id > 494 ORDER BY o.id;
SELECT o.id FROM o LEFT JOIN imp1.vw y ON o.id = y.id WHERE y.id IS NULL ORDER BY o.id LIMIT 3;
SELECT o.id, y FROM o LEFT JOIN imp1.vw y ON o.id = y.id WHERE o.id IN (5, 6) ORDER BY o.id;
SELECT a.s, b.id FROM (SELECT v, sum(id) s FROM o GROUP BY v) a LEFT JOIN o b ON a.v = b.id ORDER BY a.s;
SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM t WHERE t.id = o.id AND t.n < 1) ORDER BY o.id;
SELECT o.id FROM o WHERE NOT EXISTS (SELECT 1 FROM t WHERE t.id = o.id AND t.id > 3) ORDER BY o.id;
# modification
INSERT INTO modt (id, c) VALUES (1, '02001'), (2, '1e3'), (3, NULL) RETURNING *;
INSERT INTO modt SELECT g, 'x' || g, g / 3.0, '2022-02-02 02:02:02+02' FROM generate_series(10, 14) g;
INSERT INTO modt (id, c) VALUES (1, 'dup');
INSERT INTO modt (id, c) VALUES (1, 'dup'), (4, 'four') ON CONFLICT DO NOTHING RETURNING id, c;
INSERT INTO modt (id, c) VALUES (1, 'dup') ON CONFLICT (id) DO NOTHING;
INSERT INTO modt (id, c) VALUES (5, 'far too long for this');
INSERT INTO modt (id, c) VALUES (100000, 'chk');
UPDATE modt SET c = c || '!', n = n + 1 WHERE id < 3 RETURNING id, c, n;
UPDATE modt SET c = c || random()::int::text WHERE id = 10 RETURNING length(c);
UPDATE modt SET ts = NULL, n = 0.005 WHERE id = 11 RETURNING *;
UPDATE modt SET c = o.w FROM o WHERE modt.id = o.id AND o.id = 12 RETURNING modt.c, o.v;
UPDATE modt SET c = o.w || t.txt FROM o, t WHERE modt.id = o.id AND o.id = t.id AND t.id = 12 RETURNING modt.c, o.v, t.txt;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE modt SET c = o.w || t.txt FROM o, t WHERE modt.id = o.id AND o.id = t.id AND t.id = 12 RETURNING modt.c, o.v, t.txt;
UPDATE modt SET c = o.w FROM o LEFT JOIN (SELECT id, txt FROM t WHERE id < 11) x ON o.id = x.id WHERE modt.id = o.id RETURNING modt.id, modt.c, x.txt, o;
UPDATE modt SET c = loc.name FROM loc WHERE modt.id = loc.id AND loc.id = 13 RETURNING modt.c;
UPDATE modt SET (c, n) = ('multi', 9) WHERE id = 14;
UPDATE modt SET id = 2 WHERE id = 3;
DELETE FROM modt WHERE id = 14 RETURNING *;
DELETE FROM modt USING o WHERE modt.id = o.id AND o.v = 3 RETURNING modt.id, o.v;
DELETE FROM modt WHERE id = 10 AND random() < 2 RETURNING id;
SELECT * FROM modt ORDER BY id;
INSERT INTO modt (id, c) VALUES (6, NULL) RETURNING c IS NULL, tableoid::regclass;
WITH d AS (DELETE FROM modt WHERE id = 6 RETURNING id) INSERT INTO modt SELECT id + 1, 'cte' FROM d RETURNING id, c;
# batches and COPY
ALTER FOREIGN TABLE modt OPTIONS (ADD batch_size '7');
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO modt (id, c) SELECT g, 'b' FROM generate_series(1000, 1019) g;
INSERT INTO modt SELECT g, 'b' || g, g / 7.0, '2022-01-01 00:00:00+00' FROM generate_series(1000, 1019) g;
SELECT count(*), min(c), sum(n) FROM modt WHERE id >= 1000;
COPY modt (id, c, n) FROM STDIN;
2000	02000	1.25
2001	\N	2.5
2002	tab\\t	-3
\.
COPY modt FROM STDIN (FORMAT csv);
2010,"a,b",7,2020-01-01 00:00:00+00
2011,,,
\.
COPY modt (id, c) FROM STDIN;
2000	again
\.
SELECT * FROM modt WHERE id >= 2000 ORDER BY id;
COPY (SELECT id, c FROM modt WHERE id >= 2000 ORDER BY id) TO STDOUT;
ALTER FOREIGN TABLE modt OPTIONS (DROP batch_size);
# row locks, cursors, transactions
SELECT id, c FROM modt WHERE id = 1 FOR UPDATE;
SELECT id, c FROM modt WHERE id = 1 FOR SHARE;
SELECT t.id FROM t JOIN o USING (id) WHERE t.id < 3 ORDER BY 1 FOR UPDATE OF t;
EXPLAIN (VERBOSE, COSTS OFF) SELECT t.id FROM t JOIN o USING (id) WHERE t.id < 3 FOR UPDATE OF t;
ALTER SERVER s1 OPTIONS (ADD fetch_size '30');
SELECT count(*), sum(length(x.c)) FROM (SELECT c FROM t OFFSET 0) x;
SELECT count(*) FROM loc, LATERAL (SELECT * FROM t WHERE t.id > loc.id * 20 OFFSET 0) x;
BEGIN;
DECLARE c SCROLL CURSOR FOR SELECT id FROM t ORDER BY id;
FETCH 2 FROM c;
MOVE 60 FROM c;
FETCH 2 FROM c;
FETCH BACKWARD 1 FROM c;
MOVE ABSOLUTE 0 IN c;
FETCH 1 FROM c;
COMMIT;
ALTER SERVER s1 OPTIONS (DROP fetch_size);
BEGIN;
UPDATE modt SET c = 'outer' WHERE id = 1;
SAVEPOINT s;
UPDATE modt SET c = 'inner' WHERE id = 1;
SELECT c FROM modt WHERE id = 1;
ROLLBACK TO s;
SELECT c FROM modt WHERE id = 1;
SAVEPOINT s2;
SELECT 1 / (id - 1) FROM modt WHERE id = 1;
ROLLBACK TO s2;
INSERT INTO modt (id, c) VALUES (1, 'dup');
ROLLBACK TO s2;
INSERT INTO modt (id, c) VALUES (50, 'kept');
RELEASE s2;
COMMIT;
SELECT id, c FROM modt WHERE id IN (1, 50) ORDER BY id;
BEGIN;
DELETE FROM modt;
SELECT count(*) FROM modt;
ROLLBACK;
SELECT count(*) FROM modt;
BEGIN ISOLATION LEVEL SERIALIZABLE;
SELECT count(*) FROM o;
COMMIT;
BEGIN READ ONLY;
SELECT count(*) FROM o;
INSERT INTO modt (id) VALUES (60);
ROLLBACK;
# errors of the server
CREATE FOREIGN TABLE nosuch (a int) SERVER s1 OPTIONS (schema_name 'r');
SELECT * FROM nosuch;
CREATE FOREIGN TABLE badcol (id int, nocol int) SERVER s1 OPTIONS (schema_name 'r', table_name 'o');
SELECT * FROM badcol;
CREATE FOREIGN TABLE badtype (id int, w int) SERVER s1 OPTIONS (schema_name 'r', table_name 'o');
SELECT * FROM badtype WHERE id = 1;
SELECT * FROM badtype WHERE w = 1;
CREATE FOREIGN TABLE nullable (id int, c text) SERVER s1 OPTIONS (schema_name 'r', table_name 't');
INSERT INTO nullable VALUES (9999, NULL);
SELECT id FROM t WHERE 1 / (id - 5) > 0 AND id < 7;
UPDATE t SET c = 'far too long for it' WHERE id = 1;
INSERT INTO imp1.vw VALUES (1, 'x');
UPDATE t SET col = 'red' WHERE id = 1 RETURNING col;
# analyze and truncate
ANALYZE t;
SELECT reltuples FROM pg_class WHERE oid = 't'::regclass;
SELECT attname, null_frac, n_distinct, avg_width FROM pg_stats WHERE tablename = 't' ORDER BY attname;
ALTER FOREIGN TABLE o OPTIONS (ADD analyze_sampling 'off');
ANALYZE o;
SELECT reltuples, relpages > 0 FROM pg_class WHERE oid = 'o'::regclass;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'random');
ANALYZE o;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'system');
ANALYZE o;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'bernoulli');
ANALYZE o;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'auto');
ANALYZE o;
SELECT reltuples FROM pg_class WHERE oid = 'o'::regclass;
SET default_statistics_target = 1;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'random');
ANALYZE o;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'system');
ANALYZE o;
ALTER FOREIGN TABLE o OPTIONS (SET analyze_sampling 'bernoulli');
ANALYZE o;
RESET default_statistics_target;
ANALYZE imp1.vw;
TRUNCATE modt;
SELECT count(*) FROM modt;
TRUNCATE imp1.serial RESTART IDENTITY CASCADE;
ALTER FOREIGN TABLE modt OPTIONS (ADD truncatable 'false');
TRUNCATE modt;
# async append
CREATE TABLE apt (a int, b text) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE a1 PARTITION OF apt FOR VALUES FROM (0) TO (500) SERVER s1 OPTIONS (schema_name 'r2', async_capable 'true', fetch_size '40');
CREATE FOREIGN TABLE a2 PARTITION OF apt FOR VALUES FROM (500) TO (1000) SERVER s2 OPTIONS (schema_name 'r2', async_capable 'true', fetch_size '40');
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM apt WHERE a % 100 = 7;
SELECT * FROM apt WHERE a % 100 = 7 ORDER BY a;
SELECT b, count(*), sum(a) FROM apt GROUP BY b ORDER BY b;
SELECT count(*) FROM (SELECT * FROM apt LIMIT 60) s;
SELECT loc.id, (SELECT count(*) FROM apt WHERE a < loc.id * 40) FROM loc ORDER BY 1 LIMIT 3;
WITH u AS (UPDATE apt SET b = 'u' || a WHERE a IN (1, 501) RETURNING *) SELECT * FROM u ORDER BY a;
INSERT INTO apt VALUES (490, 'new1'), (990, 'new2') RETURNING *;
DELETE FROM apt WHERE a IN (490, 990) RETURNING *;
# password
GRANT SELECT ON ALL TABLES IN SCHEMA public TO hubuser;
CREATE USER MAPPING FOR hubuser SERVER s1 OPTIONS (user 'pwuser', password 'secret');
SET ROLE hubuser;
SELECT count(*) FROM o;
SELECT count(*) FROM t;
RESET ROLE;
ALTER USER MAPPING FOR hubuser SERVER s1 OPTIONS (SET password 'wrong');
SET ROLE hubuser;
SELECT count(*) FROM o;
RESET ROLE;
ALTER USER MAPPING FOR hubuser SERVER s1 OPTIONS (DROP password);
SET ROLE hubuser;
SELECT count(*) FROM o;
RESET ROLE;
SELECT count(*) FROM postgres_fdw_get_connections();
SELECT postgres_fdw_disconnect_all();

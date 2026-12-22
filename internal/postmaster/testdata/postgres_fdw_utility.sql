# analyze
CREATE FOREIGN TABLE ft1 (c1 int OPTIONS (column_name 'C 1'), c2 int NOT NULL, c3 text, c4 numeric) SERVER s1 OPTIONS (schema_name 'S 1', table_name 'T 1')
CREATE FOREIGN TABLE few (a int, b text) SERVER s1
CREATE FOREIGN TABLE empty (a int, b text) SERVER s1
CREATE FOREIGN TABLE never (a int, b text) SERVER s1
CREATE FOREIGN TABLE bad (a int, b text) SERVER s1
CREATE FOREIGN TABLE nosuch (a int) SERVER s1
CREATE FOREIGN TABLE v ("C 1" int, c2 int) SERVER s1
CREATE FOREIGN TABLE mv ("C 1" int, c2 int) SERVER s1
CREATE FOREIGN TABLE rparted (a int, b text) SERVER s1 OPTIONS (table_name 'parted')
CREATE FOREIGN TABLE nocols () SERVER s1
SELECT relname, relpages, reltuples FROM pg_class WHERE relname IN ('ft1', 'few', 'empty') ORDER BY 1
SELECT count(*) FROM pg_stats WHERE tablename = 'ft1'
ANALYZE
SELECT relname, relpages, reltuples FROM pg_class WHERE relname IN ('ft1', 'few', 'empty') ORDER BY 1
EXPLAIN SELECT * FROM ft1 WHERE c2 = 5
ANALYZE ft1
SELECT relname, relpages, reltuples, relallvisible FROM pg_class WHERE relname = 'ft1'
SELECT schemaname, tablename, attname, inherited, null_frac, avg_width, n_distinct, most_common_vals, most_common_freqs, correlation FROM pg_stats WHERE tablename = 'ft1' ORDER BY attname
SELECT attname, (histogram_bounds::text::text[])[1], (histogram_bounds::text::text[])[101], array_length(histogram_bounds::text::text[], 1) FROM pg_stats WHERE tablename = 'ft1' ORDER BY attname
EXPLAIN SELECT * FROM ft1
EXPLAIN SELECT * FROM ft1 WHERE c2 = 5
EXPLAIN SELECT * FROM ft1 WHERE c1 < 100
EXPLAIN SELECT * FROM ft1 WHERE c3 IS NULL
ANALYZE few
SELECT attname, null_frac, avg_width, n_distinct, most_common_vals, most_common_freqs, histogram_bounds, correlation FROM pg_stats WHERE tablename = 'few' ORDER BY attname
ANALYZE empty
SELECT relname, relpages, reltuples FROM pg_class WHERE relname = 'empty'
SELECT count(*) FROM pg_stats WHERE tablename = 'empty'
EXPLAIN SELECT * FROM empty
ANALYZE never
SELECT relname, relpages, reltuples FROM pg_class WHERE relname = 'never'
ANALYZE nocols
SELECT relname, relpages, reltuples FROM pg_class WHERE relname = 'nocols'
ANALYZE few (b)
ANALYZE few (nosuch)
ANALYZE few (b, b)
ANALYZE few, never
# errors
ANALYZE bad
ANALYZE nosuch
SELECT count(*) FROM pg_stats WHERE tablename = 'bad'
BEGIN
ANALYZE few
SAVEPOINT a
ANALYZE nosuch
ROLLBACK TO a
ANALYZE few
COMMIT
# vacuum
VACUUM few
VACUUM ANALYZE few
VACUUM (ANALYZE)
VACUUM (FULL, ANALYZE) few
# messages
ANALYZE VERBOSE few
ANALYZE (VERBOSE) ft1
# sampling
SET default_statistics_target = 1
ALTER SERVER s1 OPTIONS (ADD fetch_size '10000')
ANALYZE ft1
SELECT relpages, reltuples FROM pg_class WHERE relname = 'ft1'
ALTER SERVER s1 OPTIONS (ADD analyze_sampling 'invalid')
ALTER SERVER s1 OPTIONS (ADD analyze_sampling 'auto')
ANALYZE ft1
ALTER SERVER s1 OPTIONS (SET analyze_sampling 'system')
ANALYZE ft1
ALTER SERVER s1 OPTIONS (SET analyze_sampling 'bernoulli')
ANALYZE ft1
ALTER SERVER s1 OPTIONS (SET analyze_sampling 'random')
ANALYZE ft1
ALTER SERVER s1 OPTIONS (SET analyze_sampling 'off')
ANALYZE ft1
SELECT relpages, reltuples FROM pg_class WHERE relname = 'ft1'
ALTER FOREIGN TABLE ft1 OPTIONS (ADD analyze_sampling 'random')
ANALYZE ft1
ALTER FOREIGN TABLE ft1 OPTIONS (ADD fetch_size '1000')
ANALYZE ft1
ALTER FOREIGN TABLE ft1 OPTIONS (DROP analyze_sampling, SET fetch_size '7')
ANALYZE ft1
ALTER FOREIGN TABLE ft1 OPTIONS (DROP fetch_size)
ALTER SERVER s1 OPTIONS (DROP analyze_sampling)
ANALYZE few
ANALYZE never
ANALYZE mv
ANALYZE v
ALTER FOREIGN TABLE v OPTIONS (ADD analyze_sampling 'system')
ANALYZE v
ANALYZE rparted
ALTER FOREIGN TABLE ft1 ALTER COLUMN c3 SET STATISTICS 2
ANALYZE ft1
ALTER FOREIGN TABLE ft1 ALTER COLUMN c3 SET STATISTICS 0
ANALYZE ft1
ALTER FOREIGN TABLE ft1 ALTER COLUMN c1 SET STATISTICS 0, ALTER COLUMN c2 SET STATISTICS 0, ALTER COLUMN c4 SET STATISTICS 0
ANALYZE ft1
ALTER FOREIGN TABLE ft1 ALTER COLUMN c1 SET STATISTICS -1, ALTER COLUMN c2 SET STATISTICS -1, ALTER COLUMN c3 SET STATISTICS -1, ALTER COLUMN c4 SET STATISTICS -1
RESET default_statistics_target
ALTER SERVER s1 OPTIONS (DROP fetch_size)
ALTER FOREIGN TABLE few ALTER COLUMN a SET (n_distinct = -0.25)
ANALYZE few
SELECT attname, n_distinct FROM pg_stats WHERE tablename = 'few' ORDER BY attname
ALTER FOREIGN TABLE few ALTER COLUMN a RESET (n_distinct)
# owner
CREATE ROLE ann SUPERUSER
CREATE ROLE bob
GRANT USAGE ON FOREIGN SERVER s1 TO bob
CREATE USER MAPPING FOR bob SERVER s1 OPTIONS (user 'other', password_required 'false')
CREATE FOREIGN TABLE bobs (a int, b text) SERVER s1 OPTIONS (table_name 'few')
ALTER FOREIGN TABLE bobs OWNER TO bob
ANALYZE bobs
ALTER FOREIGN TABLE bobs OWNER TO ann
ANALYZE bobs
SET ROLE bob
ANALYZE bobs
RESET ROLE
# inheritance
CREATE TABLE inh (a int, b text)
INSERT INTO inh SELECT i, 'l' FROM generate_series(1, 20) i
CREATE FOREIGN TABLE inh_f () INHERITS (inh) SERVER s1 OPTIONS (table_name 'part_a')
ANALYZE inh
SELECT tablename, attname, inherited, null_frac, avg_width, n_distinct, most_common_vals, most_common_freqs FROM pg_stats WHERE tablename LIKE 'inh%' ORDER BY 1, 2, 3
SELECT relname, relpages, reltuples FROM pg_class WHERE relname LIKE 'inh%' ORDER BY 1
ALTER TABLE inh ALTER COLUMN a SET (n_distinct_inherited = -0.5)
ANALYZE inh
SELECT attname, inherited, n_distinct FROM pg_stats WHERE tablename = 'inh' ORDER BY 1, 2
ANALYZE inh_f
SELECT relname, relpages, reltuples FROM pg_class WHERE relname LIKE 'inh%' ORDER BY 1
# partitions
CREATE TABLE p (a int, b text) PARTITION BY RANGE (a)
CREATE TABLE p_loc PARTITION OF p FOR VALUES FROM (1000) TO (2000)
INSERT INTO p SELECT i, 'b' FROM generate_series(1000, 1199) i
CREATE FOREIGN TABLE p_a (b text, a int) SERVER s1 OPTIONS (table_name 'part_a')
ALTER TABLE p ATTACH PARTITION p_a FOR VALUES FROM (0) TO (100)
ANALYZE p
SELECT tablename, attname, inherited, null_frac, avg_width, n_distinct, most_common_vals, most_common_freqs FROM pg_stats WHERE tablename LIKE 'p\_%' OR tablename = 'p' ORDER BY 1, 2, 3
SELECT relname, reltuples FROM pg_class WHERE relname IN ('p', 'p_a', 'p_loc') ORDER BY 1
ANALYZE
VACUUM ANALYZE p
ANALYZE VERBOSE p
CREATE FOREIGN TABLE p_bad PARTITION OF p FOR VALUES FROM (200) TO (300) SERVER s1 OPTIONS (table_name 'nosuch')
ANALYZE p
DROP FOREIGN TABLE p_bad
DROP TABLE p, inh CASCADE
# import
CREATE TYPE typ1 AS (m1 int, m2 varchar)
CREATE SCHEMA dest1
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest1
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, a.attgenerated, a.attfdwoptions, l.collname, ft.ftoptions FROM pg_class c JOIN pg_foreign_table ft ON ft.ftrelid = c.oid LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 LEFT JOIN pg_collation l ON l.oid = a.attcollation WHERE c.relnamespace = 'dest1'::regnamespace AND relname < 't4' ORDER BY 1, a.attnum
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, a.attgenerated, a.attfdwoptions, l.collname, ft.ftoptions FROM pg_class c JOIN pg_foreign_table ft ON ft.ftrelid = c.oid LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 LEFT JOIN pg_collation l ON l.oid = a.attcollation WHERE c.relnamespace = 'dest1'::regnamespace AND relname >= 't4' ORDER BY 1, a.attnum
SELECT count(*) FROM pg_attrdef d JOIN pg_class c ON c.oid = adrelid WHERE relnamespace = 'dest1'::regnamespace
SELECT * FROM dest1.t4
SELECT count(*) FROM pg_depend d JOIN pg_class c ON c.oid = d.objid WHERE d.classid = 'pg_class'::regclass AND c.relnamespace = 'dest1'::regnamespace AND refclassid = 'pg_foreign_server'::regclass AND deptype = 'n'
CREATE SCHEMA dest2
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest2 OPTIONS (import_default 'true')
SELECT c.relname, attname, pg_get_expr(adbin, adrelid) FROM pg_attrdef d JOIN pg_class c ON c.oid = adrelid JOIN pg_attribute a ON a.attrelid = c.oid AND adnum = attnum WHERE relnamespace = 'dest2'::regnamespace ORDER BY 1, 2
CREATE SCHEMA dest3
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest3 OPTIONS (import_collate 'false', import_generated 'off', import_not_null 'false')
SELECT c.relname, a.attname, a.attnotnull, a.attgenerated, l.collname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 LEFT JOIN pg_collation l ON l.oid = a.attcollation WHERE c.relnamespace = 'dest3'::regnamespace AND relname IN ('t1', 't2', 'x 6') ORDER BY 1, a.attnum
CREATE SCHEMA dest4
IMPORT FOREIGN SCHEMA import_source LIMIT TO (t1, nonesuch, t4_part) FROM SERVER s1 INTO dest4
IMPORT FOREIGN SCHEMA import_source EXCEPT (t1, "x 4", nonesuch, t4) FROM SERVER s1 INTO dest4 OPTIONS (import_not_null 'on')
SELECT relname FROM pg_class WHERE relnamespace = 'dest4'::regnamespace ORDER BY 1
IMPORT FOREIGN SCHEMA import_source LIMIT TO (T1, "T1", other.t3) FROM SERVER s1 INTO dest4
IMPORT FOREIGN SCHEMA nothing FROM SERVER s1 INTO dest4
# import quoting and types
CREATE SCHEMA "De st"
IMPORT FOREIGN SCHEMA "it's \" LIMIT TO ("select ""q"" '\") FROM SERVER s1 INTO "De st" OPTIONS (import_default 'on')
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, a.attfdwoptions, ft.ftoptions FROM pg_class c JOIN pg_foreign_table ft ON ft.ftrelid = c.oid JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 WHERE c.relnamespace = '"De st"'::regnamespace ORDER BY a.attnum
SELECT * FROM "De st"."select ""q"" '\"
CREATE SCHEMA kinds
IMPORT FOREIGN SCHEMA kinds FROM SERVER s1 INTO kinds
SELECT count(*) FROM pg_class WHERE relnamespace = 'kinds'::regnamespace
CREATE TYPE "Mood" AS ENUM ('sad', 'ok')
IMPORT FOREIGN SCHEMA kinds FROM SERVER s1 INTO kinds
SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull FROM pg_attribute a WHERE a.attrelid = 'kinds.k'::regclass AND attnum > 0 ORDER BY attnum
# import errors
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest4
SELECT count(*) FROM pg_class WHERE relnamespace = 'dest4'::regnamespace
IMPORT FOREIGN SCHEMA nonesuch FROM SERVER s1 INTO dest4
IMPORT FOREIGN SCHEMA nonesuch FROM SERVER s1 INTO notthere
IMPORT FOREIGN SCHEMA nonesuch FROM SERVER nowhere INTO notthere
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest4 OPTIONS (import_foo 'x')
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest4 OPTIONS (import_default 'maybe')
IMPORT FOREIGN SCHEMA import_source FROM SERVER s1 INTO dest4 OPTIONS (import_default '1')
SET ROLE bob
IMPORT FOREIGN SCHEMA import_source LIMIT TO (t2) FROM SERVER s1 INTO dest4
RESET ROLE
GRANT CREATE, USAGE ON SCHEMA dest4 TO bob
REVOKE USAGE ON FOREIGN SERVER s1 FROM bob
SET ROLE bob
IMPORT FOREIGN SCHEMA import_source LIMIT TO (t2) FROM SERVER s1 INTO dest4
RESET ROLE
GRANT USAGE ON FOREIGN SERVER s1 TO bob
CREATE SCHEMA dest5
GRANT CREATE, USAGE ON SCHEMA dest5 TO bob
SET ROLE bob
IMPORT FOREIGN SCHEMA import_source LIMIT TO (t2) FROM SERVER s1 INTO dest5
RESET ROLE
SELECT relname, pg_get_userbyid(relowner) FROM pg_class WHERE relnamespace = 'dest5'::regnamespace
BEGIN
IMPORT FOREIGN SCHEMA import_source EXCEPT (t1) FROM SERVER s1 INTO dest5
ROLLBACK
IMPORT FOREIGN SCHEMA import_source EXCEPT (t2) FROM SERVER s1 INTO dest5
ROLLBACK
SELECT relname FROM pg_class WHERE relnamespace = 'dest5'::regnamespace ORDER BY 1
CREATE FOREIGN DATA WRAPPER nohandler
CREATE SERVER s2 FOREIGN DATA WRAPPER nohandler
IMPORT FOREIGN SCHEMA import_source FROM SERVER s2 INTO dest5
DROP SERVER s1

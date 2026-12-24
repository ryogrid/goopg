-- Plans of prepared statements with and without the values of the parameters.
SET enable_partitionwise_join = on;
SET max_parallel_workers_per_gather = 0;
CREATE TABLE a (k int, v text) PARTITION BY RANGE (k);
CREATE TABLE a1 PARTITION OF a FOR VALUES FROM (0) TO (100);
CREATE TABLE a2 PARTITION OF a FOR VALUES FROM (100) TO (200);
CREATE TABLE b (k int, w text) PARTITION BY RANGE (k);
CREATE TABLE b1 PARTITION OF b FOR VALUES FROM (0) TO (100);
CREATE TABLE b2 PARTITION OF b FOR VALUES FROM (100) TO (200);
INSERT INTO a SELECT i, 'a' || i FROM generate_series(0, 199) i;
INSERT INTO b SELECT i, 'b' || i FROM generate_series(0, 199) i;
ANALYZE a, b;

-- five custom plans, then the cheaper one
PREPARE j(int) AS SELECT v, w FROM a JOIN b USING (k) WHERE k = $1;
EXPLAIN (COSTS OFF) EXECUTE j(5);
EXPLAIN (COSTS OFF) EXECUTE j(105);
EXPLAIN (COSTS OFF) EXECUTE j(NULL);
EXPLAIN (COSTS OFF) EXECUTE j(500);
EXECUTE j(105);
SELECT name, generic_plans, custom_plans FROM pg_prepared_statements;
EXECUTE j(6);
EXECUTE j(107);
EXECUTE j(NULL);
SELECT name, generic_plans + custom_plans FROM pg_prepared_statements;

-- plan_cache_mode
PREPARE m(int) AS SELECT v FROM a WHERE k = $1;
SET plan_cache_mode = force_generic_plan;
EXPLAIN (COSTS OFF) EXECUTE m(5);
EXECUTE m(5);
SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = 'm';
SET plan_cache_mode = force_custom_plan;
EXPLAIN (COSTS OFF) EXECUTE m(5);
EXECUTE m(105);
SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = 'm';
RESET plan_cache_mode;

-- a parameter without a declared type
PREPARE u AS SELECT v FROM a WHERE k = $1;
EXPLAIN (COSTS OFF) EXECUTE u(5);
SELECT parameter_types FROM pg_prepared_statements WHERE name = 'u';

-- no parameters: always the generic plan
PREPARE n AS SELECT count(*) FROM a;
EXECUTE n;
EXECUTE n;
SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = 'n';

-- the value decides between the plans: custom plans stay
CREATE TABLE skew (x int, pad text);
INSERT INTO skew SELECT CASE WHEN i <= 100 THEN i ELSE 0 END, repeat('x', 50) FROM generate_series(1, 20000) i;
CREATE INDEX skew_x ON skew (x);
VACUUM ANALYZE skew;
SET enable_bitmapscan = off;
PREPARE s(int) AS SELECT count(pad) FROM skew WHERE x = $1;
EXPLAIN (COSTS OFF) EXECUTE s(7);
EXPLAIN (COSTS OFF) EXECUTE s(0);
EXECUTE s(7);
EXECUTE s(0);
EXECUTE s(8);
EXECUTE s(9);
EXECUTE s(10);
EXPLAIN (COSTS OFF) EXECUTE s(11);
RESET enable_bitmapscan;

-- values of other types
CREATE TABLE ty (i2 int2, i8 int8, n numeric, f float8, t text, vc varchar(10), c char(4), d date, ts timestamptz, bo bool, u uuid, ia int[], nm name);
INSERT INTO ty VALUES (1, 5000000000, 1.50, 1e20, 'it''s \', 'v', 'c', '2020-02-03', '2020-02-03 04:05:06+00', true, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{1,NULL,3}', 'n');
SET plan_cache_mode = force_custom_plan;
SET timezone = 'Asia/Tokyo';
SET datestyle = 'SQL, DMY';
PREPARE t1(int2, int8, numeric, float8) AS SELECT count(*) FROM ty WHERE i2 = $1 AND i8 = $2 AND n = $3 AND f = $4;
EXECUTE t1(1, 5000000000, 1.5, 1e20);
PREPARE t2(text, varchar, bpchar, name, bool) AS SELECT count(*) FROM ty WHERE t = $1 AND vc = $2 AND c = $3 AND nm = $4 AND bo = $5;
EXECUTE t2('it''s \', 'v', 'c', 'n', true);
PREPARE t3(date, timestamptz, uuid, int[]) AS SELECT $1, $2, $3, $4, count(*) FROM ty WHERE d = $1 AND ts = $2 AND u = $3 AND ia = $4;
EXECUTE t3('03/02/2020', '03/02/2020 13:05:06', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{1,NULL,3}');
PREPARE t4(int8, int2, float4, text, numeric) AS SELECT pg_typeof($1), pg_typeof($2), pg_typeof($3), pg_typeof($4), pg_typeof($5), $3, $5, $1 * 1000000000, $4 || 'x';
EXECUTE t4(5, 6, 1.1, 'abc', 1.10);
EXECUTE t4(NULL, NULL, NULL, NULL, NULL);
RESET plan_cache_mode;

-- CREATE TABLE AS and data changes (EXPLAIN of a local partitioned target differs with a literal, too)
CREATE TABLE made AS EXECUTE j(5);
SELECT * FROM made;
PREPARE up(int, text) AS UPDATE a SET v = $2 WHERE k = $1 RETURNING *;
EXECUTE up(5, 'new');
EXECUTE up(105, NULL);
PREPARE de(int) AS DELETE FROM a WHERE k = $1;
EXECUTE de(5);

-- an error in a custom plan
PREPARE er(int) AS SELECT 1 / $1;
EXECUTE er(0);
EXECUTE er(1);

-- a function has a custom plan as well
CREATE FUNCTION f(int) RETURNS text LANGUAGE sql AS 'SELECT v FROM a WHERE k = $1';
SELECT f(6), f(106), f(NULL);
DROP TABLE a, b, skew, ty, made CASCADE;
-- LIMIT $1 is known to the join search
RESET plan_cache_mode;
CREATE TABLE lb (id int PRIMARY KEY, g int, v text);
INSERT INTO lb SELECT i, i % 100, 'v' || i FROM generate_series(1, 20000) i;
CREATE TABLE lc (id int PRIMARY KEY, w text);
INSERT INTO lc SELECT i, 'w' || i FROM generate_series(1, 20000) i;
VACUUM ANALYZE lb; VACUUM ANALYZE lc;
SET max_parallel_workers_per_gather = 0;
PREPARE l(int) AS SELECT * FROM lb JOIN lc USING (id) LIMIT $1;
EXPLAIN (COSTS OFF) EXECUTE l(1);
EXPLAIN (COSTS OFF) EXECUTE l(20000);
PREPARE m(int) AS SELECT * FROM lb ORDER BY g, id LIMIT $1;
EXPLAIN (COSTS OFF) EXECUTE m(1);
SET plan_cache_mode = force_generic_plan;
EXPLAIN (COSTS OFF) EXECUTE l(1);
DROP TABLE lb, lc;
RESET plan_cache_mode;
-- A polymorphic parameter has the type of its value, not one of its own.
set datestyle = iso;
create table poly (c1 int primary key, c2 int, c3 date);
insert into poly select i, i % 10, date '2024-01-01' + i from generate_series(1, 200) i;
create function least_accum(anyelement, variadic anyarray) returns anyelement language sql as 'select least($1, min($2[i])) from generate_subscripts($2,1) g(i)';
create aggregate least_agg(variadic items anyarray) (stype = anyelement, sfunc = least_accum);
select c2, least_agg(c1), least_agg(c3) from poly group by c2 order by c2;
create function poly_find(anyelement) returns bigint language sql as 'select count(*) from poly where c1 < $1';
select poly_find(9), poly_find(100::bigint), poly_find(99.5), poly_find(9::smallint);
create function poly_greater(anyelement, anyelement) returns bool language sql as 'select $1 > $2';
select poly_greater(10, 9), poly_greater('10'::text, '9'::text), poly_greater(10.0, 9.5), poly_greater(null::int, 1);
create function poly_max(anyarray) returns anyelement language sql as 'select max(x) from unnest($1) x';
select poly_max(array[2, 10, 9]), poly_max(array['2', '10', '9']);
create function poly_compat(anycompatible, anycompatible) returns bool language sql as 'select $1 > $2';
select poly_compat(10, 9.5), poly_compat(10, 9);
create type mood as enum ('sad', 'ok', 'happy');
create function poly_enum(anyenum, anyenum) returns bool language sql as 'select $1 > $2';
select poly_enum('happy'::mood, 'ok'::mood), poly_enum('ok'::mood, 'happy'::mood);
create function poly_range(anyrange, anyelement) returns bool language sql as 'select $1 @> $2';
select poly_range(int4range(5, 100), 20), poly_range(int4range(5, 100), 3);
drop function poly_enum, poly_range;
drop type mood;
drop aggregate least_agg(variadic anyarray);
drop function least_accum, poly_find, poly_greater, poly_max, poly_compat;
drop table poly;

-- The columns of UNION, INTERSECT and EXCEPT have the common type of the branches
-- (select_common_type) and a typmod only if all branches have the same.
SET TimeZone = 'UTC';
CREATE TABLE p (c char(5), c3 char(3), t text, d date, ts timestamp, tz timestamptz, v varchar(3), tm time, i int, n numeric(6,2), n1 numeric(6,1), f float8);
INSERT INTO p VALUES ('a', 'a', 'a', '2020-01-01', '2020-01-01', '2020-01-01', 'a', '00:00', 1, 1, 1, 1);
SELECT c FROM p UNION SELECT t FROM p;
SELECT t FROM p UNION SELECT c FROM p;
SELECT pg_typeof(x), x FROM (SELECT d AS x FROM p UNION ALL SELECT ts FROM p) s;
SELECT d AS x FROM p UNION SELECT ts FROM p;
SELECT ts AS x FROM p UNION SELECT d FROM p;
SELECT d AS x FROM p INTERSECT SELECT ts FROM p;
SELECT d AS x FROM p EXCEPT SELECT tz FROM p;
SELECT c FROM p EXCEPT SELECT t FROM p;
SELECT t FROM p EXCEPT SELECT c FROM p;
SELECT d FROM p UNION SELECT ts FROM p UNION SELECT tz FROM p ORDER BY 1;
SELECT pg_typeof(x), length(x) FROM (SELECT c AS x FROM p UNION SELECT v FROM p) s;
-- literals
SELECT 'b' UNION SELECT c FROM p ORDER BY 1;
SELECT c FROM p UNION SELECT 'bcdefghij' ORDER BY 1;
SELECT '2021-01-01' UNION SELECT d FROM p ORDER BY 1;
SELECT NULL UNION SELECT d FROM p ORDER BY 1;
SELECT pg_typeof(x), x FROM (SELECT NULL AS x UNION ALL SELECT 1) s;
SELECT n FROM p UNION ALL SELECT '2.345';
SELECT 'x' UNION SELECT d FROM p;
SELECT d FROM p UNION SELECT 'x';
-- types that do not match
SELECT d FROM p UNION SELECT i FROM p;
SELECT i FROM p UNION SELECT t FROM p;
SELECT t FROM p INTERSECT SELECT i FROM p;
SELECT tm FROM p EXCEPT SELECT ts - ts FROM p;
SELECT array[1] UNION SELECT 1;
SELECT i FROM p UNION (SELECT 'a' UNION SELECT 'b');
VALUES (1), (2) UNION VALUES ('3'), ('4') ORDER BY 1;
SELECT '1'::money UNION SELECT 5;
-- typmods
CREATE TABLE q AS SELECT c, n, v, i FROM p UNION SELECT 'bcdefghij', 2.345, 'bcdefghij', 2;
CREATE TABLE q2 AS SELECT c, n, v FROM p UNION SELECT c, n, v FROM p;
CREATE TABLE q3 AS SELECT c, n, v FROM p UNION SELECT c3, n1, 'x'::varchar(9) FROM p;
SELECT attrelid::regclass, attname, format_type(atttypid, atttypmod) FROM pg_attribute
  WHERE attrelid IN ('q'::regclass, 'q2'::regclass, 'q3'::regclass) AND attnum > 0 ORDER BY attrelid, attnum;
SELECT * FROM q ORDER BY 1;
CREATE TABLE q4 AS SELECT n FROM p UNION SELECT '2.345';
SELECT * FROM q4 ORDER BY 1;
-- a length that is missing is not one
SELECT format_type(1560,-1), format_type(1560,NULL), format_type(1561,-1),format_type(1014,-1),format_type(1014,NULL),format_type(1042,3);
-- arrays
SELECT array[1] UNION SELECT array[1.0];
SELECT array[1.0] UNION SELECT array[1];
SELECT array[1] UNION ALL SELECT array[1.5::float8];
SELECT pg_typeof(x) FROM (SELECT array[1] AS x UNION ALL SELECT array[1.0]) s;
SELECT array['a'::char(3)] UNION SELECT array['a'::text];
SELECT array[date '2020-01-01'] UNION SELECT array[timestamp '2020-01-01'];
SELECT array[1] UNION SELECT array['a'::text];
SELECT array[1] EXCEPT SELECT NULL;
SELECT NULL UNION SELECT array[1] ORDER BY 1;
SELECT '{1,2}' UNION SELECT array[1] ORDER BY 1;
SELECT array[]::int[] UNION SELECT array[1.0] ORDER BY 1;
SELECT pg_typeof(x) FROM (SELECT array[c] AS x FROM p UNION ALL SELECT array[t] FROM p) s;
-- the recursive term must not change a type
WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x + 1.5 FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT 1::int2 UNION ALL SELECT x + 1 FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT 1.0 UNION ALL SELECT 2 FROM r WHERE x < 2) SELECT * FROM r;
WITH RECURSIVE r(x, y) AS (SELECT 1, c FROM p UNION ALL SELECT x + 1, y || 'b' FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x, y) AS (SELECT 1, 'a' UNION ALL SELECT x + 1, y || 'b' FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x, y) AS (SELECT 1, 'a'::varchar UNION ALL SELECT x + 1, y || 'b' FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x, y) AS (SELECT 1, 'a'::varchar(3) UNION ALL SELECT x + 1, (y || 'b')::varchar(5) FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x, y) AS (SELECT 1, NULL UNION ALL SELECT x + 1, y || 'b' FROM r WHERE x < 3) SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT date '2020-01-01' UNION ALL SELECT x + interval '1 day' FROM r WHERE x < '2020-01-03') SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT array[1] UNION ALL SELECT x || 1.5 FROM r WHERE cardinality(x) < 3) SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT array[1] UNION ALL SELECT x || 2 FROM r WHERE cardinality(x) < 3) SELECT * FROM r;
WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT 'a'::text FROM r) SELECT * FROM r;
WITH RECURSIVE r(x) AS ((SELECT 1 UNION ALL SELECT 2.5) UNION ALL SELECT x + 1 FROM r WHERE x < 3) SELECT * FROM r;
-- two literals are text
SELECT pg_typeof(x), x FROM (SELECT NULL AS x UNION ALL SELECT NULL UNION ALL SELECT 1) s;
SELECT NULL UNION ALL SELECT NULL UNION ALL SELECT 1;
SELECT 'a' UNION ALL SELECT 'b' UNION ALL SELECT 1;
SELECT NULL UNION ALL SELECT NULL UNION ALL SELECT 'x';
SELECT pg_typeof(x) FROM (SELECT NULL AS x UNION ALL SELECT NULL) s;
-- RECURSIVE without a reference to itself is an ordinary query
WITH RECURSIVE r(x) AS (SELECT 'x'::char(20) UNION SELECT 'x'::char(5)) SELECT pg_typeof(x), octet_length(x) FROM r;
WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT 2.5 UNION ALL SELECT 3 ORDER BY 1 DESC) SELECT * FROM r;

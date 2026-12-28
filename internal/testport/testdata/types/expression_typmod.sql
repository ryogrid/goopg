-- The length or precision of an expression is that of exprTypmod, and a cast to a
-- type that the operand has already with another length is not left out.
CREATE TABLE tm_t (v varchar(3), c char(4), n numeric(5,1), b bit(3), vb varbit(5), ts timestamp(1), i interval(1), va varchar(3)[], na numeric(5,1)[], w varchar(6), w2 varchar, t text, k int, tz timestamptz(2), ti time(1), iy interval year to month);
INSERT INTO tm_t VALUES ('abc', 'ab', 1.25, '101', '10110', '2020-01-01 01:01:01.26', '4.56 s', '{abc,d}', '{1.25,2}', 'abcdef', '0123456789', 'text value', 1, '2020-01-01 01:01:01.267+00', '01:01:01.26', '1 year');
SELECT v, c, n, b, vb, ts, i, va, na, w, w2, tz, ti, iy FROM tm_t \gdesc
-- the same type and length in every argument, or not
SELECT CASE WHEN k = 1 THEN v ELSE v END a1, CASE WHEN k = 1 THEN v ELSE w END a2, CASE WHEN k = 1 THEN v END a3, CASE WHEN k = 1 THEN v ELSE '0123456789' END a4, CASE WHEN k = 1 THEN v ELSE NULL END a5,
       COALESCE(v, v) b1, COALESCE(v, w) b2, COALESCE(v, '0123456789') b3, COALESCE(n, 1.234) b4, COALESCE(c, 'x') b5,
       GREATEST(v, v) d1, LEAST(v, w) d2, GREATEST(n, n) d3, GREATEST(n, 2) d4,
       NULLIF(v, 'x') e1, NULLIF(n, 1) e2, NULLIF(c, 'q') e3, NULLIF(w, v) e4 FROM tm_t \gdesc
SELECT ARRAY[v, v] a1, ARRAY[v, w] a2, ARRAY[v, '0123456789'] a3, ARRAY[n, n] a4, ARRAY[n, 1.234] a5, ARRAY[ARRAY[v], ARRAY[v]] a6, ARRAY[va, va] a7, ARRAY[c] a8,
       va[1] b1, na[1] b2, va[1:1] b3, (ARRAY[v, v])[1] b4, (ARRAY[v, w])[2] b5, (ARRAY[n, n])[1] b6, ARRAY(SELECT v FROM tm_t) b7, (SELECT v FROM tm_t) b8, (SELECT n FROM tm_t) b9, ARRAY[]::varchar(3)[] b10 FROM tm_t \gdesc
-- functions, operators and aggregates have none
SELECT upper(v) a1, abs(n) a2, n + n a3, -n a4, +n a5, b | b a6, ~b a7, b || b a8, v || v a9, c || c a10, i * 2 a11, -i a12, ts + i a13, date_trunc('day', ts) a14, round(n, 1) a15, va || va a16, va || v a17, array_append(va, v) a18, array_cat(na, na) a19, unnest(va) a20, substring(b, 1) a21, ts - ts a22, b << 1 a23, ti + i a24, tz + i a25 FROM tm_t \gdesc
SELECT max(v) a1, min(c) a2, max(n) a3, sum(n) a4, array_agg(v) a5, array_agg(n) a6, bit_or(b) a7, max(ts) a8, sum(i) a9, max(i) a10, any_value(v) a11, any_value(n) a12, max(va) a13, mode() WITHIN GROUP (ORDER BY v) a14, percentile_disc(0.5) WITHIN GROUP (ORDER BY n) a15, max(ti) a16 FROM tm_t \gdesc
SELECT lag(v) OVER x a1, lead(n, 1) OVER x a2, lag(v, 1, '0123456789') OVER x a3, first_value(v) OVER x a4, last_value(n) OVER x a5, nth_value(c, 1) OVER x a6, max(n) OVER x a7, max(v) OVER x a8, first_value(va) OVER x a9, any_value(b) OVER x a10 FROM tm_t WINDOW x AS (ORDER BY k) \gdesc
-- casts
SELECT v::varchar(3) a1, v::varchar a2, v::varchar(9) a3, v::text a4, w::varchar(3) a5, n::numeric a6, n::numeric(7,2) a7, c::char(4) a8, c::bpchar a9, c::char a10, va::varchar(3)[] a11, va::varchar[] a12, va::varchar(2)[] a13, ts::timestamp a14, ts::timestamp(0) a15, i::interval a16, i::interval(3) a17, b::bit(3) a18, b::bit(2) a19, b::varbit a20, (v COLLATE "C") a21, v::varchar(3) COLLATE "C" a22, current_timestamp(2) a23, localtime(1) a24, localtimestamp(3) a30, current_time(0) a31, current_time a25, k::numeric(5,1) a26, NULL::varchar(3) a27, iy::interval(1) a28, i::interval year a29 FROM tm_t \gdesc
-- VALUES and set operations
SELECT * FROM (VALUES ('abc'::varchar(3), 1.5::numeric(4,1), 'x'::char(3), '{a}'::varchar(3)[]), ('0123456789', 2.345, 'abcdef', '{abcdef}')) v(a, n, c, va) \gdesc
SELECT * FROM (VALUES ('abc'::varchar(3), 1.5::numeric(4,1)), ('012'::varchar(3), 2.3::numeric(4,1))) v(a, n) \gdesc
VALUES ('abc'::varchar(3), 1.5::numeric(4,1), 1::numeric(5,1)), ('0123456789', 2.345, 2) \gdesc
VALUES ('abc'::varchar(3)), (NULL) \gdesc
SELECT v, n, c, v x, va FROM tm_t UNION ALL SELECT w, n, 'x', v, va FROM tm_t \gdesc
SELECT v, n, NULL x, c FROM tm_t UNION SELECT v, 1.234, v, NULL FROM tm_t \gdesc
SELECT v FROM tm_t UNION SELECT v FROM tm_t UNION ALL SELECT w FROM tm_t \gdesc
SELECT v FROM tm_t INTERSECT SELECT w FROM tm_t \gdesc
WITH RECURSIVE r(v, n, q) AS (SELECT v, n, 1 FROM tm_t UNION ALL SELECT v, n, q + 1 FROM r WHERE q < 2) SELECT * FROM r \gdesc
-- joins
SELECT v, n FROM tm_t a FULL JOIN tm_t b USING (v, n) \gdesc
SELECT v FROM (SELECT v FROM tm_t) a FULL JOIN (SELECT w FROM tm_t) b(v) USING (v) \gdesc
SELECT v FROM (SELECT v FROM tm_t) a JOIN (SELECT w FROM tm_t) b(v) USING (v) \gdesc
SELECT v FROM (SELECT v FROM tm_t) a RIGHT JOIN (SELECT w FROM tm_t) b(v) USING (v) \gdesc
SELECT v FROM (SELECT v FROM tm_t) a LEFT JOIN (SELECT w FROM tm_t) b(v) USING (v) \gdesc
SELECT v FROM (SELECT v FROM tm_t) a FULL JOIN (SELECT t FROM tm_t) b(v) USING (v) \gdesc
SELECT x.* FROM (SELECT n FROM tm_t) a FULL JOIN (SELECT n::numeric(7,2) FROM tm_t) b USING (n) AS x \gdesc
-- subqueries, composites and functions
SELECT (a).v x1, (a).n x2, (a).va[1] x3, q.v x4 FROM (SELECT a, v FROM tm_t a) q \gdesc
CREATE FUNCTION tm_f1(varchar(3)) RETURNS varchar(3) LANGUAGE sql AS 'SELECT ''0123456789''::varchar';
CREATE FUNCTION tm_f2(OUT a varchar(3), OUT n numeric(5,1)) LANGUAGE sql AS 'SELECT ''0123456789''::varchar, 1.234';
CREATE FUNCTION tm_f3() RETURNS TABLE (a varchar(3), n numeric(5,1)) LANGUAGE sql AS 'SELECT ''0123456789''::varchar, 1.234';
CREATE FUNCTION tm_f4() RETURNS SETOF tm_t LANGUAGE sql AS 'SELECT * FROM tm_t';
CREATE FUNCTION tm_f5(x anyelement) RETURNS anyelement LANGUAGE sql AS 'SELECT x';
SELECT tm_f1('a') a1, (tm_f2()).a a2, tm_f5(v) a4, tm_f5(n) a5 FROM tm_t \gdesc
SELECT * FROM tm_f1('a') \gdesc
SELECT * FROM tm_f2() \gdesc
SELECT * FROM tm_f3() \gdesc
SELECT v, n, c FROM tm_f4() \gdesc
SELECT * FROM unnest(ARRAY['abc'::varchar(3)], ARRAY[1.5::numeric(4,1)]) \gdesc
SELECT * FROM json_to_record('{"a":"0123","b":1.234}') r(a varchar(3), b numeric(5,1)) \gdesc
SELECT tm_f1('a')::varchar(3), tm_f1('a') FROM tm_t;
SELECT a::varchar(3), n::numeric(5,1), a, n FROM tm_f2();
SELECT a::varchar(3), n::numeric(5,1), a, n FROM tm_f3();
SELECT tm_f5('0123456789'::varchar)::varchar(3), tm_f5(1.234)::numeric(5,1);
-- the values
SELECT a::varchar(3) FROM (VALUES ('abc'::varchar(3)), ('0123456789')) v(a);
SELECT a::varchar(3) FROM (VALUES ('0123456789'), ('abc'::varchar(3)) ORDER BY 1) v(a);
SELECT n::numeric(4,1) FROM (VALUES (1.5::numeric(4,1)), (2.345)) v(n);
SELECT c::char(3) || '|' FROM (VALUES ('x'::char(3)), ('abcdef')) v(c);
SELECT (lag(a, 1, '0123456789') OVER (ORDER BY a))::varchar(3), (first_value(a) OVER ())::varchar(3) FROM (SELECT v a FROM tm_t) v;
SELECT (ARRAY['abc'::varchar(3), '0123456789'])[2]::varchar(3), (ARRAY['abc'::varchar(3), '0123456789'])::varchar(3)[];
SELECT unnest(ARRAY['abc'::varchar(3), '0123456789'])::varchar(3);
SELECT x::varchar(3) FROM (SELECT unnest(ARRAY['abc'::varchar(3), '0123456789']) x) v;
SELECT x::varchar(3) FROM unnest(ARRAY['abc'::varchar(3), '0123456789']) x;
SELECT a::varchar(3) FROM (SELECT v FROM tm_t) x(a) FULL JOIN (SELECT w2 FROM tm_t) y(a) USING (a) ORDER BY 1;
SELECT a::varchar(3) FROM (SELECT v FROM tm_t UNION ALL SELECT w2 FROM tm_t) x(a);
SELECT v::varchar(3), n::numeric(5,1) FROM (SELECT CASE WHEN k = 1 THEN w2 ELSE v END v, GREATEST(n, 9.876) n FROM tm_t) x;
-- stored columns
CREATE TABLE tm_c1 AS SELECT a, n FROM (VALUES ('abc'::varchar(3), 1.5::numeric(4,1)), ('0123456789', 2.345)) v(a, n);
CREATE TABLE tm_c2 AS SELECT lag(v, 1, '0123456789') OVER () a, ARRAY[v, w2] b, COALESCE(NULLIF(v, 'abc'), w2) c, max(n) OVER () d, unnest(va || w2) e, tm_f1('a') f, NULLIF(n, 9) g FROM tm_t;
SELECT v, n, c INTO tm_c3 FROM (SELECT v, n, c FROM tm_t UNION ALL SELECT w2, 1.234, 'abcdefgh' FROM tm_t) u;
CREATE VIEW tm_v AS SELECT CASE WHEN k = 1 THEN w2 ELSE v END a, (ARRAY[v, w2])[2] b, v, n, max(c) OVER () m FROM tm_t;
CREATE MATERIALIZED VIEW tm_m AS SELECT * FROM (VALUES ('abc'::varchar(3)), ('0123456789')) v(a);
CREATE TABLE tm_c4 AS SELECT * FROM tm_v;
CREATE TABLE tm_c5 AS SELECT v FROM (SELECT v FROM tm_t) a FULL JOIN (SELECT w2 FROM tm_t) b(v) USING (v);
SELECT attrelid::regclass, attname, format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid::regclass::text LIKE 'tm\__' AND attnum > 0 OR attrelid::regclass::text LIKE 'tm\_c_' AND attnum > 0 ORDER BY attrelid::regclass::text, attnum;
SELECT * FROM tm_c1; SELECT * FROM tm_c2; SELECT * FROM tm_c3; SELECT * FROM tm_c4; SELECT * FROM tm_c5 ORDER BY 1; SELECT * FROM tm_m; SELECT a::varchar(3), b::varchar(3) FROM tm_v;
INSERT INTO tm_t (v, n) VALUES ('x', 2) RETURNING v, n, v || 'y' vy, COALESCE(v, w2) cv, n::numeric(4,1) \gdesc
UPDATE tm_t SET v = 'x' WHERE k = 1 RETURNING v, n, old.v ov, new.n nn, NULLIF(w, v) \gdesc
WITH u AS (UPDATE tm_t SET v = 'z' WHERE k = 1 RETURNING v, COALESCE(v, w2) c) SELECT v, c, c::varchar(1) FROM u \gdesc
DROP MATERIALIZED VIEW tm_m; DROP VIEW tm_v; DROP FUNCTION tm_f1, tm_f2, tm_f3, tm_f4, tm_f5; DROP TABLE tm_c1, tm_c2, tm_c3, tm_c4, tm_c5, tm_t;
CREATE TABLE tm_c6 AS SELECT localtimestamp a, localtimestamp(2) b, current_time(1) c;
SELECT attname, format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'tm_c6'::regclass AND attnum > 0 ORDER BY attnum;
SELECT extract(microseconds FROM b) % 10000 = 0 AS rounded, pg_typeof(localtimestamp), localtimestamp = localtimestamp::timestamp FROM tm_c6;
DROP TABLE tm_c6;

# setup
CREATE FOREIGN TABLE t1 (id int NOT NULL, a int, b text, v numeric) SERVER s1
CREATE FOREIGN TABLE t2 (id int NOT NULL, a int, c text, w int) SERVER s1
CREATE FOREIGN TABLE t3 (id int NOT NULL, a int, d varchar(8)) SERVER s1
CREATE FOREIGN TABLE o1 (id int NOT NULL, a int, b text) SERVER s2 OPTIONS (table_name 't1')
CREATE FOREIGN TABLE bad (id int, n int) SERVER s1
CREATE FOREIGN TABLE nulls (x int, y int) SERVER s1
CREATE TABLE loc (a int, b text)
INSERT INTO loc VALUES (1, 'one'), (2, 'two'), (NULL, NULL)
CREATE FUNCTION odd(i int) RETURNS bool LANGUAGE sql IMMUTABLE STRICT AS 'SELECT i % 2 = 1'
# grouping
\plan SELECT count(*) FROM t1
SELECT count(*) FROM t1
\plan SELECT count(*), count(a), sum(a), avg(v), min(b), max(id), stddev(a), bool_and(a > 0) FROM t1
SELECT count(*), count(a), sum(a), avg(v), min(b), max(id), stddev(a), bool_and(a > 0) FROM t1
\plan SELECT a, count(*) FROM t1 GROUP BY a
SELECT a, count(*) FROM t1 GROUP BY a
\plan SELECT a, count(*) + 1, sum(id) * 2 FROM t1 GROUP BY a ORDER BY a
SELECT a, count(*) + 1, sum(id) * 2 FROM t1 GROUP BY a ORDER BY a
\plan SELECT a % 2, sum(id) FROM t1 GROUP BY a % 2 ORDER BY a % 2 NULLS FIRST
SELECT a % 2, sum(id) FROM t1 GROUP BY a % 2 ORDER BY a % 2 NULLS FIRST
\plan SELECT count(*) FROM t1 GROUP BY a ORDER BY a DESC
SELECT count(*) FROM t1 GROUP BY a ORDER BY a DESC
\plan SELECT a, a, count(*) FROM t1 GROUP BY 1, 2 ORDER BY 1
SELECT a, a, count(*) FROM t1 GROUP BY 1, 2 ORDER BY 1
\plan SELECT 'x', 5, a FROM t1 GROUP BY a ORDER BY a
SELECT 'x', 5, a FROM t1 GROUP BY a ORDER BY a
\plan SELECT sum(id) FROM t1 WHERE a > 100
SELECT sum(id) FROM t1 WHERE a > 100
\plan SELECT a, sum(id) FROM t1 WHERE a > 100 GROUP BY a
SELECT a, sum(id) FROM t1 WHERE a > 100 GROUP BY a
# HAVING
\plan SELECT a, count(*) FROM t1 GROUP BY a HAVING count(*) > 2 AND a < 3 ORDER BY 2 DESC, 1
SELECT a, count(*) FROM t1 GROUP BY a HAVING count(*) > 2 AND a < 3 ORDER BY 2 DESC, 1
\plan SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a
SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a
\plan SELECT a FROM t1 GROUP BY a HAVING odd(sum(id)::int) AND count(*) > 1 ORDER BY a
SELECT a FROM t1 GROUP BY a HAVING odd(sum(id)::int) AND count(*) > 1 ORDER BY a
\plan SELECT count(*) FROM t1 HAVING count(*) > 5
SELECT count(*) FROM t1 HAVING count(*) > 5
\plan SELECT a FROM t1 GROUP BY a HAVING sum(id) > (SELECT min(a) FROM loc) ORDER BY a
SELECT a FROM t1 GROUP BY a HAVING sum(id) > (SELECT min(a) FROM loc) ORDER BY a
SELECT a, max(id) IS NULL, a IS NULL, a IS DISTINCT FROM 1, (max(id) > 9) IS TRUE FROM t1 GROUP BY a HAVING max(id) IS NOT NULL ORDER BY a
SELECT b, a IS NULL, max(a) IS NULL FROM loc GROUP BY b, a HAVING max(a) IS NOT NULL OR b IS NULL ORDER BY b
\plan SELECT exists(SELECT 1 FROM loc), sum(a) FROM t1
SELECT exists(SELECT 1 FROM loc), sum(a) FROM t1
SELECT a, count(*) FROM t1 GROUP BY a HAVING NOT exists(SELECT 1 FROM loc WHERE a > 100) AND count(*) > 1 ORDER BY a
SELECT x.id, exists(SELECT 1 FROM loc WHERE a = 100) FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY 1 LIMIT 2
# conditions that hold for the missing row of an outer join
SELECT x.id, y.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id + 100 WHERE coalesce(y.id, 3) = 3 ORDER BY 1 LIMIT 3
SELECT x.id, y.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id + 100 WHERE CASE WHEN y.id IS NULL THEN 1 END = 1 ORDER BY 1 LIMIT 3
SELECT l.a, y.id, z.id FROM loc l LEFT JOIN t2 y ON l.a = y.id + 100 LEFT JOIN t3 z ON coalesce(y.id, 3) = z.id WHERE l.a = 1
# aggregates with DISTINCT, ORDER BY and FILTER
\plan SELECT count(DISTINCT a), sum(DISTINCT a) FROM t1
SELECT count(DISTINCT a), sum(DISTINCT a) FROM t1
\plan SELECT array_agg(a ORDER BY id DESC) FROM t1 WHERE id < 6
SELECT array_agg(a ORDER BY id DESC) FROM t1 WHERE id < 6
\plan SELECT string_agg(b, ',' ORDER BY b DESC, id) FROM t1 WHERE id < 6
SELECT string_agg(b, ',' ORDER BY b DESC, id) FROM t1 WHERE id < 6
\plan SELECT array_agg(DISTINCT a ORDER BY a DESC NULLS LAST) FROM t1
SELECT array_agg(DISTINCT a ORDER BY a DESC NULLS LAST) FROM t1
\plan SELECT count(*) FILTER (WHERE a > 1), sum(id) FILTER (WHERE b <> 'b1') FROM t1
SELECT count(*) FILTER (WHERE a > 1), sum(id) FILTER (WHERE b <> 'b1') FROM t1
\plan SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY id), mode() WITHIN GROUP (ORDER BY a) FROM t1
SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY id), mode() WITHIN GROUP (ORDER BY a) FROM t1
\plan SELECT a, percentile_disc(a / 10.0) WITHIN GROUP (ORDER BY id) FROM t1 WHERE a > 0 GROUP BY a ORDER BY a
SELECT a, percentile_disc(a / 10.0) WITHIN GROUP (ORDER BY id) FROM t1 WHERE a > 0 GROUP BY a ORDER BY a
# what goopg has to compute
\plan SELECT a, sum(id) * random() >= 0 FROM t1 GROUP BY a ORDER BY a
SELECT a, sum(id) * random() >= 0 FROM t1 GROUP BY a ORDER BY a
\plan SELECT odd(count(*)::int) FROM t1
SELECT odd(count(*)::int) FROM t1
\plan SELECT sum(odd(id)::int) FROM t1
SELECT sum(odd(id)::int) FROM t1
\plan SELECT count(*) FROM t1 WHERE odd(id)
SELECT count(*) FROM t1 WHERE odd(id)
\plan SELECT odd(a), count(*) FROM t1 GROUP BY odd(a) ORDER BY 1
SELECT odd(a), count(*) FROM t1 GROUP BY odd(a) ORDER BY 1
\plan SELECT max(b COLLATE "C") FROM t1
SELECT max(b COLLATE "C") FROM t1
\plan SELECT b COLLATE "C", count(*) FROM t1 WHERE id < 4 GROUP BY 1 ORDER BY 1
SELECT b COLLATE "C", count(*) FROM t1 WHERE id < 4 GROUP BY 1 ORDER BY 1
\plan SELECT a, count(*) FROM t1 GROUP BY GROUPING SETS ((a), ()) ORDER BY a
SELECT a, count(*) FROM t1 GROUP BY GROUPING SETS ((a), ()) ORDER BY a
\plan SELECT a, count(*), grouping(a) FROM t1 GROUP BY ROLLUP (a) ORDER BY a
SELECT a, count(*), grouping(a) FROM t1 GROUP BY ROLLUP (a) ORDER BY a
\plan SELECT a, sum(count(*)) OVER (ORDER BY a) FROM t1 GROUP BY a ORDER BY a
SELECT a, sum(count(*)) OVER (ORDER BY a) FROM t1 GROUP BY a ORDER BY a
\plan SELECT DISTINCT count(*) FROM t1 GROUP BY a ORDER BY 1
SELECT DISTINCT count(*) FROM t1 GROUP BY a ORDER BY 1
\plan SELECT DISTINCT a FROM t1 ORDER BY a LIMIT 2
SELECT DISTINCT a FROM t1 ORDER BY a LIMIT 2
\plan SELECT a, generate_series(1, 2) FROM t1 GROUP BY a ORDER BY a, 2 LIMIT 3
SELECT a, generate_series(1, 2) FROM t1 GROUP BY a ORDER BY a, 2 LIMIT 3
# joins
\plan SELECT x.a, count(*), sum(y.w) FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.a ORDER BY x.a
SELECT x.a, count(*), sum(y.w) FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.a ORDER BY x.a
\plan SELECT x.a, count(y.id) FROM t1 x LEFT JOIN t2 y ON x.id = y.id AND y.a > 1 GROUP BY x.a ORDER BY 2, 1
SELECT x.a, count(y.id) FROM t1 x LEFT JOIN t2 y ON x.id = y.id AND y.a > 1 GROUP BY x.a ORDER BY 2, 1
\plan SELECT count(x.id), count(y.id) FROM t1 x FULL JOIN t2 y ON x.id = y.a
SELECT count(x.id), count(y.id) FROM t1 x FULL JOIN t2 y ON x.id = y.a
\plan SELECT count(*) FROM t1 x, t2 y
SELECT count(*) FROM t1 x, t2 y
\plan SELECT count(*) FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)
SELECT count(*) FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)
\plan SELECT count(*) FROM t1 x JOIN loc l ON x.id = l.a
SELECT count(*) FROM t1 x JOIN loc l ON x.id = l.a
\plan SELECT y.d, count(*) FROM t1 x JOIN t3 y ON x.id = y.id WHERE x.a = 1 GROUP BY y.d ORDER BY y.d
SELECT y.d, count(*) FROM t1 x JOIN t3 y ON x.id = y.id WHERE x.a = 1 GROUP BY y.d ORDER BY y.d
\plan SELECT s.a, max(s.n) FROM (SELECT a, id + 1 AS n FROM t1) s GROUP BY s.a ORDER BY 1
SELECT s.a, max(s.n) FROM (SELECT a, id + 1 AS n FROM t1) s GROUP BY s.a ORDER BY 1
\plan SELECT count(*) FROM (SELECT a FROM t1 ORDER BY id LIMIT 3) s
SELECT count(*) FROM (SELECT a FROM t1 ORDER BY id LIMIT 3) s
\plan SELECT max(n) FROM (SELECT a, count(*) AS n FROM t1 GROUP BY a) s
SELECT max(n) FROM (SELECT a, count(*) AS n FROM t1 GROUP BY a) s
\plan SELECT l.a, (SELECT count(*) + l.a FROM t1 WHERE t1.a = l.a) FROM loc l ORDER BY l.a
SELECT l.a, (SELECT count(*) + l.a FROM t1 WHERE t1.a = l.a) FROM loc l ORDER BY l.a
\plan SELECT l.a, (SELECT max(x.id) FROM t1 x WHERE x.a < l.a HAVING count(*) > l.a) FROM loc l ORDER BY l.a
SELECT l.a, (SELECT max(x.id) FROM t1 x WHERE x.a < l.a HAVING count(*) > l.a) FROM loc l ORDER BY l.a
\plan SELECT count(x), count(y.*) FROM t1 x LEFT JOIN t2 y ON x.id = y.a
SELECT count(x), count(y.*) FROM t1 x LEFT JOIN t2 y ON x.id = y.a
# LIMIT
\plan SELECT id FROM t1 ORDER BY id LIMIT 3
SELECT id FROM t1 ORDER BY id LIMIT 3
\plan SELECT id FROM t1 ORDER BY id DESC LIMIT 3 OFFSET 2
SELECT id FROM t1 ORDER BY id DESC LIMIT 3 OFFSET 2
\plan SELECT id FROM t1 ORDER BY id OFFSET 7
SELECT id FROM t1 ORDER BY id OFFSET 7
\plan SELECT id FROM t1 WHERE odd(id) ORDER BY id LIMIT 3
SELECT id FROM t1 WHERE odd(id) ORDER BY id LIMIT 3
\plan SELECT id FROM t1 ORDER BY odd(id), id LIMIT 3
SELECT id FROM t1 ORDER BY odd(id), id LIMIT 3
\plan SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 3
SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 3
\plan SELECT a, count(*) FROM t1 GROUP BY a ORDER BY count(*) DESC, a LIMIT 2 OFFSET 1
SELECT a, count(*) FROM t1 GROUP BY a ORDER BY count(*) DESC, a LIMIT 2 OFFSET 1
\plan SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a LIMIT 2
SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a LIMIT 2
\plan SELECT a FROM t1 ORDER BY a FETCH FIRST 2 ROWS WITH TIES
SELECT a FROM t1 ORDER BY a FETCH FIRST 2 ROWS WITH TIES
\plan SELECT id FROM t1 ORDER BY id LIMIT (SELECT min(a) + 1 FROM loc)
SELECT id FROM t1 ORDER BY id LIMIT (SELECT min(a) + 1 FROM loc)
\plan SELECT id FROM t1 ORDER BY id LIMIT NULL OFFSET 8
SELECT id FROM t1 ORDER BY id LIMIT NULL OFFSET 8
\plan SELECT id, b FROM t1 ORDER BY id LIMIT 2 FOR UPDATE
SELECT id, b FROM t1 ORDER BY id LIMIT 2 FOR UPDATE
\plan SELECT id, b FROM t1 WHERE a > 0 ORDER BY id FOR SHARE
SELECT id, b FROM t1 WHERE a > 0 ORDER BY id FOR SHARE
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 2 FOR UPDATE OF x
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 2 FOR UPDATE OF x
\plan SELECT l.a, s.id FROM loc l, LATERAL (SELECT id FROM t1 WHERE t1.a = l.a ORDER BY id LIMIT 1) s ORDER BY l.a
SELECT l.a, s.id FROM loc l, LATERAL (SELECT id FROM t1 WHERE t1.a = l.a ORDER BY id LIMIT 1) s ORDER BY l.a
\plan SELECT id FROM t1 ORDER BY id LIMIT -1
SELECT id FROM t1 ORDER BY id LIMIT -1
\plan SELECT id FROM t1 ORDER BY id LIMIT 0
SELECT id FROM t1 ORDER BY id LIMIT 0
# errors come from the server
SELECT sum(1 / (id - id)) FROM t1
SELECT a, 1 / (count(*) - count(*)) FROM t1 GROUP BY a
# a value that the column's type cannot have
SELECT max(n) FROM bad
SELECT n, count(*) FROM bad GROUP BY n
# parameters
\ext SELECT a, count(*) FROM t1 WHERE id > $1::int GROUP BY a HAVING count(*) >= $1::int ORDER BY a LIMIT $2::int | 1 | 2
PREPARE p(int, int) AS SELECT a, count(*) + $1 FROM t1 WHERE id > $1 GROUP BY a ORDER BY a LIMIT $2
EXECUTE p(1, 2)
EXECUTE p(3, 1)
SET plan_cache_mode = force_generic_plan
EXECUTE p(1, 2)
RESET plan_cache_mode
# a view of another owner, and another server
SELECT count(*) FROM t1 x JOIN o1 y ON x.id = y.id
# cheaper here
ALTER SERVER s1 OPTIONS (ADD fdw_startup_cost '1')
\plan SELECT count(*) FROM t1 x, t2 y
SELECT count(*) FROM t1 x, t2 y
\plan SELECT id, count(*) FROM t1 GROUP BY id ORDER BY id LIMIT 2
SELECT id, count(*) FROM t1 GROUP BY id ORDER BY id LIMIT 2
# DISTINCT over an expression that the server computes
\plan SELECT DISTINCT sum(id) / 1000 AS s FROM t1 GROUP BY a ORDER BY 1
SELECT DISTINCT sum(id) / 1000 AS s FROM t1 GROUP BY a ORDER BY 1
\plan SELECT DISTINCT sum(id) + 1, a FROM t1 GROUP BY a HAVING count(*) > 0 ORDER BY 2 DESC, 1
SELECT DISTINCT sum(id) + 1, a FROM t1 GROUP BY a HAVING count(*) > 0 ORDER BY 2 DESC, 1
\plan SELECT DISTINCT ON (a % 3) a % 3, sum(id) + 1 AS s, a FROM t1 GROUP BY a ORDER BY a % 3, sum(id) DESC
SELECT DISTINCT ON (a % 3) a % 3, sum(id) + 1 AS s, a FROM t1 GROUP BY a ORDER BY a % 3, sum(id) DESC
\plan SELECT DISTINCT a + 1, (SELECT 5) + count(*) FROM t1 GROUP BY a ORDER BY 1 LIMIT 3
SELECT DISTINCT a + 1, (SELECT 5) + count(*) FROM t1 GROUP BY a ORDER BY 1 LIMIT 3
\plan SELECT DISTINCT a, a - a, random() < 2 FROM t1 GROUP BY a ORDER BY a
SELECT DISTINCT a, a - a, random() < 2 FROM t1 GROUP BY a ORDER BY a
# remote estimates
ALTER SERVER s1 OPTIONS (ADD use_remote_estimate 'true')
\plan SELECT a, count(*) FROM t1 GROUP BY a ORDER BY a LIMIT 2
SELECT a, count(*) FROM t1 GROUP BY a ORDER BY a LIMIT 2
\plan SELECT x.a, sum(y.w) FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.a HAVING sum(y.w) > 0 ORDER BY 2
SELECT x.a, sum(y.w) FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.a HAVING sum(y.w) > 0 ORDER BY 2
\plan SELECT id, b FROM t1 LIMIT 2
SELECT id FROM t1 WHERE id = 4 LIMIT 2
CREATE SEQUENCE sorted_once
SELECT a - a - nextval('sorted_once') AS s, count(*) > 0 FROM t1 GROUP BY a ORDER BY 1

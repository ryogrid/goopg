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
ALTER SERVER s1 OPTIONS (ADD fdw_startup_cost '1000000')
# inner joins
\plan SELECT x.b, y.c FROM t1 x, t2 y WHERE x.id = y.id
SELECT x.b, y.c FROM t1 x, t2 y WHERE x.id = y.id
\plan SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id AND x.a < y.a WHERE x.b <> 'b1'
SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id AND x.a < y.a WHERE x.b <> 'b1'
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id JOIN t3 z ON y.w = z.id
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id JOIN t3 z ON y.w = z.id
\plan SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE odd(x.a)
SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE odd(x.a)
\plan SELECT x.b, y.b FROM t1 x JOIN o1 y ON x.id = y.id
\plan SELECT x.id, y.id FROM t1 x JOIN t1 y ON x.a = y.id WHERE x.id < 5
SELECT x.id, y.id FROM t1 x JOIN t1 y ON x.a = y.id WHERE x.id < 5
# outer joins
\plan SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id
SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id
\plan SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id AND x.a = 1 AND y.a > 0
SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id AND x.a = 1 AND y.a > 0
\plan SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.a = 1 AND (y.a > 0 OR y.a IS NULL)
SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.a = 1 AND (y.a > 0 OR y.a IS NULL)
\plan SELECT x.id, y.c FROM t1 x RIGHT JOIN t2 y ON x.id = y.id AND x.a > 0
SELECT x.id, y.c FROM t1 x RIGHT JOIN t2 y ON x.id = y.id AND x.a > 0
\plan SELECT x.id, y.c, z.d FROM t1 x LEFT JOIN t2 y ON x.id = y.id LEFT JOIN t3 z ON y.w = z.id
SELECT x.id, y.c, z.d FROM t1 x LEFT JOIN t2 y ON x.id = y.id LEFT JOIN t3 z ON y.w = z.id
\plan SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON odd(x.id) AND x.id = y.id
SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON odd(x.id) AND x.id = y.id
SELECT x.id, y.id, z.id FROM t1 x JOIN t2 y ON x.a = y.a LEFT JOIN t3 z ON x.id = z.id AND x.a = 1 WHERE x.id < 5
# semijoins
\plan SELECT x.id FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)
SELECT x.id FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)
\plan SELECT x.id FROM t1 x WHERE x.id IN (SELECT y.a FROM t2 y WHERE y.w > x.a)
SELECT x.id FROM t1 x WHERE x.id IN (SELECT y.a FROM t2 y WHERE y.w > x.a)
SELECT x.id FROM t1 x WHERE x.id NOT IN (SELECT y.id FROM t2 y)
SELECT x.id FROM t1 x WHERE NOT EXISTS (SELECT 1 FROM t2 y WHERE y.id = x.id)
# rows and system columns of the nullable side
SELECT x, y FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3
SELECT y IS NULL, y.* IS NULL, x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3
SELECT x.id, n FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4
SELECT n IS NULL, n::text IS NULL, x.id FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4
SELECT x.id, y.ctid IS NULL, x.tableoid::regclass, y.tableoid::regclass FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3
SELECT x.id, y.id FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.tableoid IS NULL OR y.tableoid IS NULL ORDER BY 1, 2
SELECT l.a, y.tableoid::regclass, y.id FROM loc l LEFT JOIN t2 y ON l.a = y.id AND y.tableoid = 't2'::regclass
SELECT x.id, y.tableoid::regclass FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3 FOR UPDATE OF x
# full and nested joins
\plan SELECT x.id, y.c FROM t1 x FULL JOIN t2 y ON x.id = y.a
SELECT x.id, y.c FROM t1 x FULL JOIN t2 y ON x.id = y.a
SELECT x.id, y.c FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.a > 1 OR y.a IS NULL
SELECT x.id, y.id FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.id IS NULL OR y.id IS NULL
\plan SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id
SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id
\plan SELECT x.id, y.c, z.d FROM t1 x FULL JOIN t2 y ON x.id = y.a LEFT JOIN t3 z ON z.id = y.id
SELECT x.id, y.c, z.d FROM t1 x FULL JOIN t2 y ON x.id = y.a LEFT JOIN t3 z ON z.id = y.id
SELECT x.id, y.id, z.id FROM t1 x FULL JOIN t2 y ON x.id = y.a FULL JOIN t3 z ON z.id = x.id
SELECT x, y.id FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.id < 3 OR x.id IS NULL
SELECT x.id, y.c FROM t1 x FULL JOIN t2 y ON x.id = y.a AND x.b = 'no'
SELECT x.id, s.c, s.d FROM t1 x LEFT JOIN (SELECT y.a, y.c, z.d FROM t2 y JOIN t3 z ON z.id = y.id) s ON x.id = s.a
SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT y.a, y.c FROM t2 y LEFT JOIN t3 z ON z.id = y.id) s ON x.id = s.a
SELECT x.id, l.a FROM t1 x FULL JOIN loc l ON x.id = l.a
SELECT id, x.a, y.c FROM t1 x FULL JOIN t2 y USING (id)
SELECT id, x.a FROM t1 x FULL JOIN t2 y USING (id) FULL JOIN t3 z USING (id) WHERE id > 5
SELECT x.id, s FROM t1 x LEFT JOIN (SELECT y.a, z.d FROM t2 y JOIN t3 z ON z.id = y.id) s ON x.id = s.a WHERE x.id < 4
SELECT r.id, s.id FROM (SELECT y.id FROM t2 y JOIN t3 z ON z.id = y.id WHERE y.a > 0) r FULL JOIN (SELECT y.id FROM t2 y LEFT JOIN t3 z ON z.id = y.a WHERE z.d IS NOT NULL) s ON r.id = s.id
# a condition that is checked twice needs its columns
SELECT x.id, z.id FROM t1 y FULL JOIN t2 x ON y.id = x.id, t3 z WHERE z.d IS NOT NULL AND x.a = z.a
SELECT x.id, y.v FROM t1 x LEFT JOIN t2 z ON x.id = z.id LEFT JOIN (SELECT a, min(v) AS v FROM t1 GROUP BY a) y ON y.a = z.a WHERE x.b <> 'b2'
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE EXISTS (SELECT 1 FROM t2 r LEFT JOIN t3 s ON r.a = s.id WHERE r.id = x.id AND s.a = 1)
CREATE VIEW w3 AS SELECT y.a, y.c, z.d FROM t2 y JOIN t3 z ON z.id = y.id
SELECT x.id, w3.c, w3.d FROM t1 x LEFT JOIN w3 ON x.id = w3.a
CREATE VIEW w4 WITH (security_barrier) AS SELECT id, a FROM t2 WHERE a > 0
SELECT x.id, w4.id FROM t1 x FULL JOIN w4 ON x.id = w4.a
# locks
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y
SELECT x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE OF x
SELECT x.id FROM t1 x WHERE x.id < 5 AND EXISTS (SELECT 1 FROM t2 y WHERE y.id = x.id) FOR UPDATE
SELECT l.a FROM loc l WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.id = l.a) FOR UPDATE
# parameters
SELECT l.a, (SELECT y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = l.a) FROM loc l
\ext SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = $1::int | 4
\ext SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = $1 | 4
PREPARE j(int) AS SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = $1
EXECUTE j(2)
EXECUTE j(4)
DEALLOCATE j
SELECT l.a, s.n FROM loc l CROSS JOIN LATERAL (SELECT x.id AS n FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = l.a OFFSET 0) s
ALTER SERVER s1 OPTIONS (ADD fetch_size '2')
SELECT l.a FROM loc l WHERE l.a = 9 OR NOT EXISTS (SELECT 1 FROM t1 x LEFT JOIN t2 y ON x.id <> y.a AND y.w > (SELECT min(a) FROM loc) WHERE l.a + x.id < 0)
ALTER SERVER s1 OPTIONS (DROP fetch_size)
# views and users
CREATE VIEW w1 AS SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id
\plan SELECT w1.c, z.d FROM w1 JOIN t3 z ON w1.id = z.id
SELECT w1.c, z.d FROM w1 JOIN t3 z ON w1.id = z.id
CREATE ROLE joiner
CREATE USER MAPPING FOR joiner SERVER s1 OPTIONS (user 'nobody', password_required 'false')
CREATE VIEW w2 AS SELECT * FROM t2
ALTER VIEW w2 OWNER TO joiner
GRANT SELECT ON t2 TO joiner
\plan SELECT x.id FROM t1 x JOIN w2 y ON x.id = y.id
REVOKE SELECT ON t2 FROM joiner
SET ROLE joiner
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id
RESET ROLE
# errors
SELECT x.id, y.n FROM t1 x JOIN bad y ON x.id = y.id
SELECT x.id, z.n FROM t1 x LEFT JOIN bad AS z(id, n) ON x.id = z.id
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id AND 1 / (x.id - y.id) > 0
# columns by relation, not by name
SELECT x.id, y.id FROM t1 x JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id
SELECT x.id, s.id, u.a FROM t1 x JOIN (SELECT id FROM t2 WHERE a > 0) s ON x.id = s.id JOIN (SELECT id AS a FROM t3 WHERE d > 'd') u ON u.a = s.id
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE EXISTS (SELECT 1 FROM loc a WHERE b = 'l' || y.w)
SELECT x.id, (SELECT max(b) FROM loc WHERE a = x.a) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT s.a, s.k FROM (SELECT x.id AS a, y.w AS k FROM t1 x JOIN t2 y ON x.id = y.a WHERE x.b <> y.c) s WHERE s.k > 1
SELECT x.id, z.d FROM t1 x JOIN t3 z ON x.id = z.id JOIN LATERAL (SELECT c, a FROM t2 WHERE t2.id = x.a) y ON y.a = z.a ORDER BY z.a
SELECT s.id FROM (SELECT q.id, q.a FROM (SELECT y.id, y.a FROM t2 y JOIN t3 z ON y.w = z.id WHERE y.c <> z.d OR z.a = y.a) q WHERE q.a > 0) s JOIN t1 x ON x.id = s.id
SELECT y.id AS a, x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY a
SELECT x.id, (SELECT count(*) FROM (SELECT 1 FROM loc GROUP BY GROUPING SETS ((x.a), ())) s) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT x.id, (SELECT y.a FROM (SELECT y.c AS a) q) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT x.id, (SELECT row(x) IS NULL) FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5
SELECT x.id, (SELECT count(s.v) FROM loc JOIN LATERAL (SELECT loc.a + x.a AS v) s ON true) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT x.id, (SELECT max(b) FROM loc ORDER BY max(b) || x.b) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT x.id, (SELECT sum(l.a) OVER (PARTITION BY x.a) FROM loc l LIMIT 1) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT count(*), (SELECT max(x.a) FROM loc LIMIT 1) FROM t1 x JOIN t2 y ON x.id = y.id
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.id HAVING (SELECT max(y.w) FROM loc LIMIT 1) > 2 ORDER BY 1
# the outputs of subqueries under an outer join
\plan SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2 y WHERE EXISTS (SELECT 1 FROM t3 z WHERE z.id = y.id)) s ON x.id = s.id
SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2 y WHERE EXISTS (SELECT 1 FROM t3 z WHERE z.id = y.id)) s ON x.id = s.id
SELECT s.w, x.id FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id AND s.a > 0 WHERE s.c IS NULL OR s.c < 'c1'
SELECT x.id, (SELECT max(l.b) FROM loc l WHERE l.a = s.w) FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id
SELECT x.id, s FROM t1 x LEFT JOIN (SELECT id, w FROM t2) s ON x.id = s.id WHERE x.id < 5
SELECT x.id FROM t1 x LEFT JOIN (SELECT id, w FROM t2) s ON x.id = s.id WHERE odd(s.w) OR s.w IS NULL
SELECT count(*), sum(w) FROM t1 x LEFT JOIN (SELECT id AS k, a AS l, w FROM t2) s ON x.id = s.k
SELECT x.id, s.w FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id ORDER BY s.w DESC, x.id
SELECT x.id, s.w FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id WHERE s.w IS NULL OR s.w > random() - 1 ORDER BY s.w NULLS FIRST, x.id
SELECT x.id, s.w FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id WHERE s.w IS NULL OR s.w > random() - 1 ORDER BY s.w, x.id OFFSET 1 LIMIT 4
# a semi join that a join above needs the inner columns of
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id IN (SELECT r.id FROM t2 r JOIN t3 s ON r.id = s.id) ORDER BY x.id LIMIT 5
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id IN (SELECT r.id FROM t2 r JOIN t3 s ON r.id = s.id) ORDER BY x.id LIMIT 5
# the value of an InitPlan is one parameter for both sides
\plan SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = (SELECT 7)
SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = (SELECT 7)
SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = (SELECT 7) AND y.id = (SELECT 8)
SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = (SELECT 7) AND y.a < (SELECT 100) AND x.id < (SELECT 8)
# the members of an equivalence class: the conditions of JOIN/ON come before those of WHERE
\plan SELECT 1 FROM t1 x, t2 y JOIN t3 z ON y.id = z.id WHERE x.id = y.id
\plan SELECT 1 FROM t1 x JOIN t2 y ON x.id = y.id JOIN t3 z ON y.id = z.id WHERE x.id = z.id
\plan SELECT 1 FROM t1 x, (t2 y JOIN t3 z ON y.id = z.id) JOIN t2 w ON w.id = y.id WHERE x.id = w.id
# two columns of one relation in a class
\plan SELECT 1 FROM t1 x, (SELECT y.id FROM t2 y JOIN t3 z ON y.id = z.id WHERE y.id = z.a) s WHERE x.id = s.id AND x.a = s.id
SELECT x.b FROM t1 x, (SELECT y.id FROM t2 y JOIN t3 z ON y.id = z.id WHERE y.id = z.a) s WHERE x.id = s.id AND x.a = s.id
\plan SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = x.id
SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = x.id
# LATERAL: the subquery is an item of the join search
\plan SELECT x.id, s.c FROM t1 x, LATERAL (SELECT c FROM t2 y WHERE y.id = x.id OFFSET 0) s WHERE x.a = 1
SELECT x.id, s.c FROM t1 x, LATERAL (SELECT c FROM t2 y WHERE y.id = x.id OFFSET 0) s WHERE x.a = 1
SELECT x.id, s.n, z.d FROM t1 x LEFT JOIN LATERAL (SELECT count(*) AS n FROM t2 y WHERE y.a = x.id) s ON s.n > 0 JOIN t3 z ON z.id = x.id WHERE x.id < 9
SELECT x.id, s.c FROM t1 x JOIN t3 z ON z.id = x.id, LATERAL (SELECT y.c FROM t2 y WHERE y.a = z.a ORDER BY y.id DESC LIMIT 1) s WHERE x.id < 9
SELECT x.id, g.k, y.c FROM t1 x, LATERAL generate_series(1, x.a) g(k), t2 y WHERE y.id = g.k AND x.id < 9
SELECT x.id, y.id FROM t1 x FULL JOIN (t2 y CROSS JOIN LATERAL (SELECT y.a + 1 AS k OFFSET 0) s) ON x.id = s.k WHERE x.id < 5 OR y.id < 5

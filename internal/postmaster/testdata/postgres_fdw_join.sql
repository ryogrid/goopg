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
# locks
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE
\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y
SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y
SELECT x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE OF x
# parameters
SELECT l.a, (SELECT y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = l.a) FROM loc l
\ext SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = $1::int | 4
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

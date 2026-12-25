-- Conditions that PostgreSQL derives from equivalence classes: between columns of one
-- relation (generate_base_implied_equalities), across the integer types, and from the
-- equalities of a semijoin.
CREATE TABLE ea (i int, j int, b bigint, s smallint);
CREATE TABLE eb (LIKE ea); CREATE TABLE ec (LIKE ea);
INSERT INTO ea SELECT g, g % 50, g % 30, g % 20 FROM generate_series(1, 1000) g;
INSERT INTO eb SELECT * FROM ea; INSERT INTO ec SELECT * FROM ea;
ANALYZE ea; ANALYZE eb; ANALYZE ec;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.j;
SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.j;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.b;
SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.b;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.j AND ea.i = eb.b AND ea.i = eb.s;
SELECT count(*) FROM ea, eb WHERE ea.i = eb.i AND ea.i = eb.j AND ea.i = eb.b AND ea.i = eb.s;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb WHERE ea.i = eb.b AND eb.b = 5;
SELECT count(*) FROM ea, eb WHERE ea.i = eb.b AND eb.b = 5;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb WHERE ea.i = eb.b AND eb.b = 5000000000;
SELECT count(*) FROM ea, eb WHERE ea.i = eb.b AND eb.b = 5000000000;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea LEFT JOIN eb ON ea.i = eb.b WHERE ea.i = 5;
SELECT count(*) FROM ea LEFT JOIN eb ON ea.i = eb.b WHERE ea.i = 5;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea, eb, ec WHERE ea.i = eb.b AND eb.b = ec.s AND ec.i = 7;
SELECT count(*) FROM ea, eb, ec WHERE ea.i = eb.b AND eb.b = ec.s AND ec.i = 7;
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea x WHERE x.i + 1 IN (SELECT i FROM eb WHERE i = x.j);
SELECT count(*) FROM ea x WHERE x.i + 1 IN (SELECT i FROM eb WHERE i = x.j);
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea x WHERE x.b IN (SELECT i FROM eb WHERE i = x.j);
SELECT count(*) FROM ea x WHERE x.b IN (SELECT i FROM eb WHERE i = x.j);
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea x WHERE x.i IN (SELECT i FROM eb WHERE j = x.i AND i > 3);
SELECT count(*) FROM ea x WHERE x.i IN (SELECT i FROM eb WHERE j = x.i AND i > 3);
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea x WHERE EXISTS (SELECT FROM eb WHERE eb.i = x.i AND eb.i + 0 = x.i);
SELECT count(*) FROM ea x WHERE EXISTS (SELECT FROM eb WHERE eb.i = x.i AND eb.i + 0 = x.i);
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea x WHERE NOT EXISTS (SELECT FROM eb WHERE eb.i = x.i AND eb.j = x.i);
SELECT count(*) FROM ea x WHERE NOT EXISTS (SELECT FROM eb WHERE eb.i = x.i AND eb.j = x.i);
EXPLAIN (COSTS OFF) SELECT count(*) FROM ea LEFT JOIN eb ON ea.i = eb.i AND ea.i = eb.j;
SELECT count(*) FROM ea LEFT JOIN eb ON ea.i = eb.i AND ea.i = eb.j;

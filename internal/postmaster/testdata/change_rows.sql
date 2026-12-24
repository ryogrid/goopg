CREATE TABLE ci (a int PRIMARY KEY, b int, c text)
INSERT INTO ci SELECT i, i % 10, 'v' || i FROM generate_series(1, 2000) i
CREATE INDEX ci_b ON ci (b, a)
ANALYZE ci
CREATE TABLE cs (k int, v text)
INSERT INTO cs VALUES (1, 'one'), (2, 'two'), (2, 'zwei')
ANALYZE cs
# the plan finds the rows
EXPLAIN (COSTS OFF, VERBOSE) UPDATE ci SET b = b + 1 WHERE a = 3 RETURNING a, b
EXPLAIN (COSTS OFF, VERBOSE) DELETE FROM ci x WHERE a = ANY ('{5,6}') RETURNING x.a
EXPLAIN (COSTS OFF, VERBOSE) DELETE FROM ci WHERE a BETWEEN 10 AND 12
EXPLAIN (COSTS OFF, VERBOSE) UPDATE ci SET b = (SELECT max(k) FROM cs) WHERE a < 3
EXPLAIN (COSTS OFF) DELETE FROM ci WHERE NOT EXISTS (SELECT FROM cs WHERE cs.k = ci.a)
PREPARE d (int) AS DELETE FROM ci WHERE a = $1 RETURNING c
PREPARE da (int[]) AS DELETE FROM ci WHERE a = ANY ($1) RETURNING a, c
PREPARE u (int) AS UPDATE ci SET b = b + 100 WHERE a = $1 RETURNING a, b, c, ctid = new.ctid, ctid = old.ctid
PREPARE ua (int[]) AS UPDATE ci SET b = b + 100 WHERE a = ANY ($1) RETURNING a, b, c
EXECUTE d (100)
EXECUTE d (100)
EXECUTE u (101)
EXECUTE u (101)
EXECUTE da ('{102,103,102,9999,NULL}')
EXECUTE ua ('{104,105,102}')
DELETE FROM ci WHERE a BETWEEN 110 AND 112 RETURNING a
# rows that the statement itself moves in the index it reads are changed once
SET enable_seqscan = off
SET enable_bitmapscan = off
UPDATE ci SET b = b + 1 WHERE b >= 9
SELECT count(*), sum(b) FROM ci
RESET enable_seqscan
RESET enable_bitmapscan
# joined rows
UPDATE ci SET c = v FROM cs WHERE k = a AND k = 1 RETURNING ci.*, cs.*, cs.ctid, ci.ctid = (SELECT ctid FROM ci WHERE a = 1)
UPDATE ci SET b = 0 FROM cs WHERE k = a AND k = 2 RETURNING a, b
DELETE FROM ci USING cs WHERE k = a RETURNING a
UPDATE ci SET (b, c) = (SELECT k, v FROM cs WHERE k = a - 2) WHERE a IN (3, 5) RETURNING *
UPDATE ci SET a = 4 WHERE a = 3
UPDATE ci SET b = 1 / (a - 5) WHERE a IN (5, 6)
UPDATE ci SET b = 1 WHERE false RETURNING a
DELETE FROM ci WHERE a > 1000 AND EXISTS (SELECT FROM ci y WHERE y.a = ci.a - 1000)
SELECT count(*), sum(a), sum(b) FROM ci

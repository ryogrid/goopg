-- a rewrite that keeps the rows does not check them for duplicates again: a
-- unique index that a failed concurrent build left invalid stays so
CREATE TABLE r (a int, b text, c int);
CREATE INDEX r_a ON r (a);
INSERT INTO r VALUES (2, 'x'), (1, 'x'), (3, 'y'), (4, 'z');
CREATE UNIQUE INDEX CONCURRENTLY r_b ON r (b);
CREATE UNIQUE INDEX CONCURRENTLY r_n ON r (c) NULLS NOT DISTINCT;
VACUUM FULL r;
CLUSTER r USING r_a;
SELECT indexrelid::regclass, indisvalid, indisready FROM pg_index WHERE indrelid = 'r'::regclass ORDER BY 1;
SELECT * FROM r;
REINDEX TABLE r;
-- one that makes new values does
ALTER TABLE r ALTER a TYPE bigint;
INSERT INTO r VALUES (5, 'y'); -- no entry, no check: it is not ready
UPDATE r SET b = 'z' WHERE a = 5;
INSERT INTO r VALUES (6, 'z') ON CONFLICT DO NOTHING;
SELECT a, b FROM r ORDER BY a;
DELETE FROM r WHERE a NOT IN (1, 3);
VACUUM FULL r;
SELECT indexrelid::regclass, indisvalid FROM pg_index WHERE indrelid = 'r'::regclass ORDER BY 1;
TRUNCATE r;
SELECT indexrelid::regclass, indisvalid FROM pg_index WHERE indrelid = 'r'::regclass ORDER BY 1;
INSERT INTO r VALUES (1, 'x');
INSERT INTO r VALUES (2, 'x');
REINDEX TABLE r;
DELETE FROM r WHERE a = 2;
REINDEX TABLE r;
-- a valid one stays valid and unique
VACUUM FULL r;
INSERT INTO r VALUES (2, 'x');
INSERT INTO r VALUES (2, 'y', 1);
SET enable_seqscan = off;
SELECT a FROM r WHERE b = 'x';
SELECT indexrelid::regclass, indisvalid, indisready FROM pg_index WHERE indrelid = 'r'::regclass ORDER BY 1;

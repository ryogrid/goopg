CREATE TABLE t1 (id int PRIMARY KEY, a int, b text, v numeric(8,2) DEFAULT 7);
CREATE TABLE t2 (id int PRIMARY KEY, a int, c text, w bigint);
CREATE TABLE t3 (id int PRIMARY KEY, a int, d varchar(8) CHECK (d <> 'no'));
CREATE TABLE nulls (x int, y text);
CREATE TABLE gen (a int, b int GENERATED ALWAYS AS (a * 2) STORED);
INSERT INTO t1 SELECT i, nullif(i % 5, 4), 'b' || i % 3, i / 2.0 FROM generate_series(1, 12) i;
INSERT INTO t2 SELECT i * 2, nullif(i % 4, 3), 'c' || i % 2, i FROM generate_series(1, 8) i;
INSERT INTO t3 SELECT i, i % 3, 'd' || i FROM generate_series(1, 5) i;
INSERT INTO t3 VALUES (99, NULL, NULL);
INSERT INTO nulls VALUES (NULL, NULL), (1, NULL), (3, 'three');
INSERT INTO gen VALUES (1), (2), (3);
ANALYZE;
-- What a statement has changed in the tables, and back to the start.
CREATE SCHEMA saved;
CREATE TABLE saved.t1 AS TABLE t1;
CREATE TABLE saved.t2 AS TABLE t2;
CREATE TABLE saved.t3 AS TABLE t3;
CREATE TABLE saved.nulls AS TABLE nulls;
CREATE TABLE saved.gen AS TABLE gen;
CREATE VIEW saved.now AS SELECT 't1' AS tab, x::text AS r FROM t1 x UNION ALL SELECT 't2', x::text FROM t2 x UNION ALL SELECT 't3', x::text FROM t3 x
  UNION ALL SELECT 'nulls', x::text FROM nulls x UNION ALL SELECT 'gen', x::text FROM gen x;
CREATE VIEW saved.old AS SELECT 't1' AS tab, x::text AS r FROM saved.t1 x UNION ALL SELECT 't2', x::text FROM saved.t2 x UNION ALL SELECT 't3', x::text FROM saved.t3 x
  UNION ALL SELECT 'nulls', x::text FROM saved.nulls x UNION ALL SELECT 'gen', x::text FROM saved.gen x;
CREATE FUNCTION saved.changes() RETURNS SETOF text LANGUAGE sql AS $$
  SELECT s || ' ' || tab || r FROM (
    (SELECT '-' AS s, tab, r FROM saved.old EXCEPT ALL SELECT '-', tab, r FROM saved.now) UNION ALL
    (SELECT '+', tab, r FROM saved.now EXCEPT ALL SELECT '+', tab, r FROM saved.old)) x ORDER BY tab, r, s $$;
CREATE FUNCTION saved.reset() RETURNS void LANGUAGE sql AS $$
  TRUNCATE t1, t2, t3, nulls, gen;
  INSERT INTO t1 TABLE saved.t1; INSERT INTO t2 TABLE saved.t2; INSERT INTO t3 TABLE saved.t3; INSERT INTO nulls TABLE saved.nulls;
  INSERT INTO gen SELECT a FROM saved.gen $$;

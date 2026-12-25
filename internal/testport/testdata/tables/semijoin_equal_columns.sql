-- The condition of an IN or EXISTS compares one column of the subquery with several
-- of the query around it: each of them is checked, also below a parameterized scan.
CREATE TABLE k (a int, b int);
INSERT INTO k SELECT g % 40, g % 7 FROM generate_series(1, 90) g;
INSERT INTO k VALUES (NULL, 1), (3, NULL);
CREATE TABLE t (i int, j int, s text);
INSERT INTO t SELECT g, CASE WHEN g % 5 = 0 THEN g + 1 ELSE g % 9 END, chr(97 + g % 4) FROM generate_series(1, 2000) g;
CREATE INDEX ON t ((i + 1));
CREATE INDEX ON t (i);
CREATE INDEX ON t (j);
CREATE TABLE u (i int PRIMARY KEY, j int);
INSERT INTO u SELECT g, g % 11 FROM generate_series(1, 2000) g;
CREATE INDEX ON u (j);
CREATE TABLE p (i int, j int) PARTITION BY RANGE (i);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (MINVALUE) TO (30);
CREATE TABLE p2 PARTITION OF p FOR VALUES FROM (30) TO (MAXVALUE);
INSERT INTO p SELECT i, j FROM t;
CREATE INDEX ON p ((i + 1));
CREATE INDEX ON p (i);
ANALYZE;
CREATE FUNCTION all_forms() RETURNS SETOF text LANGUAGE plpgsql AS $$
DECLARE q text; r text;
BEGIN
  FOR q IN SELECT unnest(ARRAY[
    'SELECT i, j FROM t WHERE i + 1 IN (SELECT a FROM k WHERE a = i)',
    'SELECT i, j FROM t WHERE i + 1 IN (SELECT a FROM k WHERE a = j)',
    'SELECT i, j FROM t WHERE EXISTS (SELECT FROM k WHERE a = i AND a = j)',
    'SELECT i, j FROM t WHERE (i, j) IN (SELECT a, a FROM k)',
    'SELECT i, j FROM t WHERE (i + 1, j) IN (SELECT a, a FROM k, generate_series(1, 2))',
    'SELECT i, j FROM p WHERE i + 1 IN (SELECT a FROM k WHERE a = j)',
    'SELECT i, j FROM p WHERE (i, j) IN (SELECT a, a FROM k)',
    'SELECT t.i, u.i FROM t, u WHERE (t.i, u.i) IN (SELECT a, a FROM k) AND t.j < 3',
    'SELECT t.i, u.i FROM t, u WHERE t.i = u.j AND (t.j, u.i) IN (SELECT a, a FROM k)',
    'SELECT t.i, u.i FROM t JOIN u ON t.i = u.i WHERE t.i IN (SELECT a FROM k WHERE a = u.j)',
    'SELECT t.i, u.i FROM t LEFT JOIN u ON t.i = u.i WHERE t.i IN (SELECT a FROM k WHERE a = t.j)',
    'SELECT i, j FROM t WHERE i IN (SELECT a FROM k WHERE a = j GROUP BY a HAVING count(*) > 2)',
    'SELECT i, j FROM t WHERE i < 60 AND NOT EXISTS (SELECT FROM k WHERE a = i AND a = j)']) LOOP
    EXECUTE 'SELECT count(*) || '' '' || coalesce(string_agg(x::text, '' '' ORDER BY x), '''') FROM (' || q || ') x' INTO r;
    RETURN NEXT left(r, 150);
  END LOOP;
END $$;
SELECT * FROM all_forms();
SET enable_hashjoin = off;
SET enable_mergejoin = off;
SELECT * FROM all_forms();
SET enable_seqscan = off;
SELECT * FROM all_forms();
SET enable_material = off;
SET enable_memoize = off;
SELECT * FROM all_forms();
SET enable_nestloop = off;
SET enable_mergejoin = on;
SELECT * FROM all_forms();

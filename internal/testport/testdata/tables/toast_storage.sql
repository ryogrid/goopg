-- How long values are stored: heap_toast_insert_or_update compresses the widest
-- column first and moves the widest out of line until the tuple is short enough.
CREATE FUNCTION noise(seed int, n int) RETURNS text LANGUAGE sql IMMUTABLE AS
  $$ SELECT left(string_agg(md5(seed::text || '/' || i::text), '' ORDER BY i), n) FROM generate_series(1, n / 32 + 1) i $$;
CREATE TABLE stored (id int PRIMARY KEY, a text, b text, c text, d bytea);
ALTER TABLE stored ALTER b SET STORAGE EXTERNAL, ALTER c SET STORAGE MAIN;
CREATE VIEW sizes AS SELECT id,
  pg_column_size(a) AS a, pg_column_compression(a) AS ac, pg_column_toast_chunk_id(a) IS NOT NULL AS ax,
  pg_column_size(b) AS b, pg_column_compression(b) AS bc, pg_column_toast_chunk_id(b) IS NOT NULL AS bx,
  pg_column_size(c) AS c, pg_column_compression(c) AS cc, pg_column_toast_chunk_id(c) IS NOT NULL AS cx,
  pg_column_size(d) AS d, pg_column_compression(d) AS dc, pg_column_toast_chunk_id(d) IS NOT NULL AS dx
  FROM stored;
INSERT INTO stored VALUES
  (1, 'short', 'short', 'short', 'short'),
  (2, repeat('x', 126), repeat('x', 127), NULL, ''),
  (3, repeat('compressible ', 200), NULL, NULL, NULL),
  (4, noise(4, 2000), NULL, NULL, NULL),
  (5, noise(5, 2004), NULL, NULL, NULL),
  (6, noise(6, 3000), NULL, NULL, NULL),
  (7, noise(7, 20000), NULL, NULL, NULL),
  (8, repeat(noise(8, 1500), 10), NULL, NULL, NULL),
  (9, NULL, repeat('external ', 1000), NULL, NULL),
  (10, NULL, NULL, repeat('main ', 1000), NULL),
  (11, NULL, NULL, noise(11, 7000), NULL),
  (12, NULL, NULL, noise(12, 14000), NULL),
  (13, noise(13, 1500), noise(14, 1000), noise(15, 900), noise(16, 800)::bytea),
  (14, noise(17, 900), noise(18, 1000), noise(19, 1500), NULL),
  (15, repeat('y', 5000), repeat('y', 5000), repeat('y', 5000), repeat('y', 5000)::bytea),
  (16, repeat('z', 1000000), NULL, NULL, noise(20, 300000)::bytea);
SELECT * FROM sizes ORDER BY id;
-- The numbers are those of the values.
SELECT id, md5(a) = md5(a || '') AS a, length(a), octet_length(a), octet_length(b), octet_length(c), length(d), octet_length(d) FROM stored ORDER BY id;
SELECT reltoastrelid::regclass AS toast FROM pg_class WHERE relname = 'stored' \gset
SELECT chunk_seq, count(*), min(length(chunk_data)), max(length(chunk_data)), min(pg_column_size(chunk_data)) FROM :toast GROUP BY 1 HAVING chunk_seq < 3 ORDER BY 1;
SELECT count(DISTINCT chunk_id), count(*), sum(length(chunk_data)) FROM :toast;
SELECT id FROM stored WHERE pg_column_toast_chunk_id(a) IN (SELECT chunk_id FROM :toast) ORDER BY id;
-- An unchanged value is not stored again.
CREATE TEMP TABLE before AS SELECT id, pg_column_toast_chunk_id(a) AS a, pg_column_toast_chunk_id(b) AS b FROM stored;
UPDATE stored SET c = 'other' WHERE id IN (7, 8, 9, 12, 16);
SELECT s.id, pg_column_toast_chunk_id(s.a) = o.a AS a, pg_column_toast_chunk_id(s.b) = o.b AS b FROM stored s JOIN before o USING (id) WHERE id IN (7, 8, 9, 16) ORDER BY id;
UPDATE stored SET a = a || '!' WHERE id = 7;
SELECT s.id, pg_column_toast_chunk_id(s.a) = o.a AS a, length(s.a) FROM stored s JOIN before o USING (id) WHERE id = 7;
-- A part of a value.
SELECT id, substr(a, 1, 5), substr(a, 1995, 6), substr(a, 19990, 100), substring(a FROM 3 FOR 4), substring(a FROM 'c[a-z]*b'), substr(a, -2, 6), substr(a, 999990) FROM stored WHERE id IN (1, 3, 4, 7, 8, 16) ORDER BY id;
SELECT id, substr(b, 8990), substr(b, 5, 10), substr(b, 100000, 3), substr(b, 3, 0) FROM stored WHERE id IN (1, 2, 9) ORDER BY id;
SELECT id, substr(d, 1995, 6), substr(d, 299990), substr(d, -5, 8), substr(d, 299999, 2147483647) FROM stored WHERE id IN (1, 2, 13, 15, 16) ORDER BY id;
SELECT id FROM stored WHERE octet_length(a) > 10000 AND substr(a, 2, 1) = 'z' ORDER BY id;
SELECT sum(octet_length(a)), max(substr(a, 3, 2)), count(a) FROM stored WHERE b IS NULL AND octet_length(a) > 5000;
SELECT substr(a, 1, -1) FROM stored WHERE id = 7;
SET enable_seqscan = off;
SELECT id, octet_length(a), substr(a, 6, 3) FROM stored WHERE id = 7;
SET enable_indexscan = off;
SELECT id, octet_length(a), substr(a, 6, 3) FROM stored WHERE id = 7;
RESET enable_seqscan;
RESET enable_indexscan;
SELECT t.id, u.n, u.p FROM stored t, LATERAL (SELECT octet_length(b) AS n, substr(b, 1, t.id - 5) AS p FROM stored s WHERE s.id = t.id) u WHERE t.id = 9;
CREATE TABLE wide_chars (id int, t text STORAGE EXTERNAL, v varchar(5000), f char(3000));
INSERT INTO wide_chars VALUES (1, repeat('äöü€', 1000), repeat('€', 3000), 'x'), (2, repeat('äöü€', 1000) || 'end', noise(1, 4000), noise(2, 3000));
SELECT id, octet_length(t), length(t), substr(t, 1995, 6), substr(t, 3999), octet_length(v), substr(v, 2, 3), octet_length(f), length(f), pg_column_size(t), pg_column_size(v), pg_column_size(f) FROM wide_chars ORDER BY id;
-- toast_tuple_target.
CREATE TABLE target (id int, a text) WITH (toast_tuple_target = 200);
INSERT INTO target VALUES (1, noise(1, 1900)), (2, noise(2, 2100)), (3, repeat('w', 2100));
SELECT id, pg_column_size(a), pg_column_compression(a), pg_column_toast_chunk_id(a) IS NOT NULL AS x FROM target ORDER BY id;
ALTER TABLE target SET (toast_tuple_target = 8000);
INSERT INTO target VALUES (4, noise(4, 2100)), (5, noise(5, 9000));
SELECT id, pg_column_size(a), pg_column_compression(a), pg_column_toast_chunk_id(a) IS NOT NULL AS x FROM target WHERE id > 3 ORDER BY id;
-- An ALTER TABLE that rewrites the table leaves the values where they are.
ALTER TABLE target ALTER id TYPE bigint;
SELECT id, pg_column_size(a), pg_column_compression(a), pg_column_toast_chunk_id(a) IS NOT NULL AS x FROM target WHERE id NOT IN (2, 3) ORDER BY id;
-- Other types.
CREATE TABLE others (n numeric, i int[], t text[]);
INSERT INTO others SELECT repeat('123456789', 1000)::numeric, array_agg(i), array_agg(md5(i::text)) FROM generate_series(1, 1000) i;
SELECT pg_column_size(n), pg_column_compression(n), pg_column_size(i), pg_column_compression(i), pg_column_size(t), pg_column_compression(t) FROM others;
SELECT n = repeat('123456789', 1000)::numeric, i[1000], t[1000] = md5('1000'), array_length(t, 1) FROM others;
-- What cannot be made shorter.
CREATE TABLE plain (a text STORAGE PLAIN, b text STORAGE PLAIN);
INSERT INTO plain VALUES (noise(1, 5000), noise(2, 5000));
INSERT INTO plain VALUES (noise(1, 5000), noise(2, 3000));
SELECT pg_column_size(a), pg_column_size(b), pg_column_compression(a) FROM plain;
-- Computed values and those of a constant.
SELECT pg_column_size(repeat('q', 5000)), pg_column_compression(repeat('q', 5000)), pg_column_toast_chunk_id(repeat('q', 5000)), pg_column_size('abc'::text);
SELECT id, pg_column_size(a || '') FROM stored WHERE id IN (1, 3, 7) ORDER BY id;
-- In a partition, a view, a CTE and a prepared statement.
CREATE TABLE part (id int, a text) PARTITION BY RANGE (id);
CREATE TABLE part1 PARTITION OF part FOR VALUES FROM (1) TO (10);
CREATE TABLE part2 (extra int, a text, id int);
ALTER TABLE part2 DROP extra;
ALTER TABLE part ATTACH PARTITION part2 FOR VALUES FROM (10) TO (20);
INSERT INTO part SELECT id, a FROM stored WHERE id IN (3, 7, 16);
SELECT id, octet_length(a), pg_column_size(a), substr(a, 4, 3) FROM part ORDER BY id;
WITH w AS MATERIALIZED (SELECT id, a FROM part) SELECT id, octet_length(a), substr(a, 4, 3) FROM w ORDER BY id;
PREPARE p(int, int) AS SELECT id, substr(a, $1, $2) FROM part ORDER BY id;
EXECUTE p(2, 3);
EXECUTE p(NULL, 3);
EXECUTE p(2, NULL);
-- Wherever the function stands.
CREATE TABLE sizes_of (how text, id int, len int, size int, comp text, x boolean, part text);
INSERT INTO sizes_of SELECT 'insert', id, length(a), pg_column_size(a), pg_column_compression(a), pg_column_toast_chunk_id(a) IS NOT NULL, substr(a, 1999, 4) FROM part;
CREATE MATERIALIZED VIEW mv AS SELECT 'matview' AS how, id, length(a), pg_column_size(a), pg_column_compression(a), pg_column_toast_chunk_id(a) IS NOT NULL AS x, substr(a, 1999, 4) FROM part;
INSERT INTO sizes_of SELECT * FROM mv;
INSERT INTO sizes_of SELECT 'update', id FROM part;
UPDATE sizes_of o SET len = length(p.a), size = pg_column_size(p.a), comp = pg_column_compression(p.a), x = pg_column_toast_chunk_id(p.a) IS NOT NULL, part = substr(p.a, 1999, 4) FROM part p WHERE p.id = o.id AND how = 'update';
MERGE INTO sizes_of o USING part p ON o.id = p.id AND how = 'merge' WHEN NOT MATCHED THEN INSERT VALUES ('merge', p.id, length(p.a), pg_column_size(p.a), pg_column_compression(p.a), pg_column_toast_chunk_id(p.a) IS NOT NULL, substr(p.a, 1999, 4));
CREATE FUNCTION size_of(i int) RETURNS int LANGUAGE sql AS 'SELECT pg_column_size(a) + length(a) FROM part WHERE id = i';
CREATE FUNCTION size_in(i int) RETURNS int LANGUAGE plpgsql AS 'DECLARE n int; BEGIN SELECT pg_column_size(a) + length(a) INTO n FROM part WHERE id = i; RETURN n; END';
INSERT INTO sizes_of SELECT 'function', id, size_of(id), size_in(id) FROM part;
SELECT * FROM sizes_of ORDER BY id, how;
UPDATE part SET a = left(a, 10) || pg_column_size(a) WHERE id = 7 RETURNING id, a, pg_column_size(a);
DELETE FROM part WHERE id = 16 RETURNING pg_column_size(a), pg_column_compression(a), length(a), substr(a, 5, 2);
SELECT max(pg_column_size(a)), min(length(a)), count(DISTINCT pg_column_size(a)) FROM part GROUP BY pg_column_compression(a) ORDER BY 1;
SELECT id, a, size FROM (SELECT id, left(a, 3) AS a, pg_column_size(a) AS size, row_number() OVER (ORDER BY a) FROM stored WHERE a IS NOT NULL) s ORDER BY id;
SELECT s.id, pg_column_size(s.a), pg_column_size(o.a), pg_column_compression(o.a) FROM stored s JOIN stored o ON s.a = o.a ORDER BY s.id;
DROP TABLE sizes_of;
DROP FUNCTION size_of, size_in;
DROP TABLE stored, wide_chars, target, others, plain, part CASCADE;
DROP FUNCTION noise;

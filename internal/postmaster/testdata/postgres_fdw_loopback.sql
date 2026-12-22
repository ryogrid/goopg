# setup
SET timezone = 'UTC'
CREATE SCHEMA r
CREATE TABLE r.t (id int PRIMARY KEY, code varchar(10), txt text, ch char(5), n numeric(10,2), f float8, r4 float4, d date, ts timestamp, tz timestamptz, iv interval, b bool, by bytea, j jsonb, ia int[], ta text[])
INSERT INTO r.t SELECT g, lpad(g::text, 5, '0'), 't' || g % 10, g % 3, g / 7.0, g / 3.0, g / 3.0, date '2020-01-01' + g, timestamp '2020-01-01' + g * interval '1 hour', timestamptz '2020-01-01 00:00+00' + g * interval '1.5 s', g * interval '1 min', g % 2 = 0, decode(lpad(to_hex(g % 256), 2, '0'), 'hex'), ('{"a": ' || g || '}')::jsonb, array[g, -g], array['0' || g, 'x,y'] FROM generate_series(1, 300) g
CREATE FOREIGN TABLE t (id int, code varchar(10), txt text, ch char(5), n numeric(10,2), f float8, r4 float4, d date, ts timestamp, tz timestamptz, iv interval, b bool, by bytea, j jsonb, ia int[], ta text[]) SERVER s1 OPTIONS (schema_name 'r', table_name 't')
CREATE TABLE l (id int, name text)
INSERT INTO l SELECT g, 'l' || g FROM generate_series(1, 20) g
# scan
SELECT * FROM t WHERE id IN (1, 2, 299) ORDER BY id
SELECT count(*), sum(id), min(code), max(d) FROM t
SELECT id FROM t WHERE code = '00012'
SELECT id FROM t WHERE code = '12'
SELECT id FROM t WHERE ch = '2' AND id < 9 ORDER BY id
SELECT id FROM t WHERE d = '2020-01-06' OR tz > '2020-01-01 00:07:29+00' ORDER BY id
SELECT id, code FROM t WHERE txt LIKE 't1%' AND id < 40 ORDER BY code DESC LIMIT 3
SELECT count(*) FROM t WHERE txt NOT LIKE 't1%' AND txt ILIKE 'T%' AND txt NOT ILIKE 'T2' AND txt ~ '^t' AND txt !~ '3$'
SELECT id FROM t WHERE upper(txt) = 'T7' AND length(code) = 5 AND id > 280 ORDER BY id
SELECT id FROM t WHERE txt = $1 AND code > $2 ORDER BY id LIMIT 2 | t3 | 00100
SELECT id FROM t WHERE code = $1 | 00012
# joins with local tables, with parameters and rescans
SELECT l.name, t.code FROM l JOIN t ON t.id = l.id WHERE l.id < 4 ORDER BY 1
SELECT l.id, (SELECT t.code FROM t WHERE t.id = l.id) FROM l WHERE l.id > 17 ORDER BY 1
SELECT l.id, (SELECT count(*) FROM t WHERE t.code < lpad(l.id::text, 5, '0')) FROM l WHERE l.id > 17 ORDER BY 1
SELECT count(*) FROM l, t WHERE l.id > t.id
SELECT a.id, b.code FROM t a JOIN t b ON a.id = b.id + 1 WHERE a.id < 4 ORDER BY 1
SELECT l.id FROM l WHERE EXISTS (SELECT 1 FROM t WHERE t.txt = 't' || l.id) ORDER BY 1
# modification
INSERT INTO t (id, code, txt) VALUES (1001, '02001', '1e3'), (1002, 'true', '2020-01-02') RETURNING id, code, txt
INSERT INTO t (id, code) VALUES ($1, $2) RETURNING * | 1003 | 007
INSERT INTO t (id, code) SELECT id + 2000, '0' || id FROM l
SELECT count(*), min(code), max(code) FROM t WHERE id > 2000
INSERT INTO t (id, code) VALUES (1, 'x')
INSERT INTO t (id, code) VALUES (1, 'x') ON CONFLICT DO NOTHING
INSERT INTO t (id, code) VALUES (5000, 'far too long')
UPDATE t SET code = '03001' WHERE id = 1001
UPDATE t SET code = $1, d = $2, n = $3 WHERE code = $4 RETURNING id, code, d, n | 0099 | 2021-02-03 | 01.50 | 03001
UPDATE t SET txt = l.name FROM l WHERE t.id = l.id AND l.id < 3 RETURNING t.id, t.txt, l.name
UPDATE t SET ia = array[7], ta = array['007', NULL], by = '\x00ff', j = '{"b": 1}', b = NULL, iv = '1 day' WHERE id = 1 RETURNING ia, ta, by, j, b, iv
UPDATE t SET code = code || 'x' WHERE id < 3 AND random() < 2 RETURNING code
DELETE FROM t WHERE id > 2000
DELETE FROM t USING l WHERE t.id = l.id AND l.id = 3 RETURNING t.id, l.name
DELETE FROM t WHERE code = '00004' RETURNING id
SELECT id, code, txt FROM r.t WHERE id < 6 OR id > 300 ORDER BY id
# transactions
BEGIN
INSERT INTO t (id, code) VALUES (3000, 'a')
SAVEPOINT s
INSERT INTO t (id, code) VALUES (3001, 'b')
ROLLBACK TO s
INSERT INTO t (id, code) VALUES (3002, 'c')
COMMIT
SELECT id FROM t WHERE id >= 3000 ORDER BY id
BEGIN
DELETE FROM t
SELECT count(*) FROM t
ROLLBACK
SELECT count(*) FROM t
BEGIN
DECLARE c CURSOR FOR SELECT id FROM t WHERE id < 200 ORDER BY id
FETCH 2 FROM c
FETCH 2 FROM c
COMMIT
# batches and remote estimates
ALTER FOREIGN TABLE t OPTIONS (ADD batch_size '7', ADD use_remote_estimate 'true')
INSERT INTO t (id, code, ta) SELECT g, '0' || g, array['0' || g] FROM generate_series(4000, 4019) g
SELECT id, code, ta FROM r.t WHERE id >= 4018 ORDER BY id
SELECT l.id, t.code FROM l JOIN t ON t.id = l.id WHERE t.txt ~~ any (array['t5', 't6']) ORDER BY 1
SELECT count(*) FROM r.t WHERE txt ~~ any ('{t5,t6}') OR txt OPERATOR(pg_catalog.~~) 't7'
DELETE FROM t WHERE id >= 4000 AND code LIKE '0%'
TRUNCATE t
SELECT count(*) FROM r.t

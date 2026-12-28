# setup
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')
CREATE DOMAIN posint AS int CHECK (VALUE > 0)
CREATE TABLE t (id int PRIMARY KEY, tx text, vc varchar(20), ch char(6), n numeric(10,3), i2 int2, i8 int8, f8 float8, b bool, d date, ts timestamp, tz timestamptz, iv interval, u uuid, j jsonb, by bytea, ia int[], ta text[], m mood, p posint, nm name)
SET timezone = 'UTC'
# values that look like another type stay what they are
INSERT INTO t (id, tx, vc, ch) VALUES ($1, $2, $3, $4) | 1 | 02001 | 02001 | 02001
INSERT INTO t (id, tx, vc, ch) VALUES ($1, $2, $3, $4) | 2 | 1e3 | 1.50 | +7
INSERT INTO t (id, tx, vc, ch) VALUES ($1, $2, $3, $4) | 3 | 2020-01-02 | true | t
INSERT INTO t (id, tx, vc, ch) VALUES ($1, $2, $3, $4) | 4 |  42  | 0x10 | NULL
INSERT INTO t (id, tx, vc) VALUES ($1, $2, $3), ($4, $5, $6) | 5 | 007 | -0 | 6 | 1_000 | 00
SELECT id, '[' || tx || ']', vc, ch FROM t ORDER BY id
# WHERE
SELECT id FROM t WHERE tx = $1 | 02001
SELECT id FROM t WHERE vc = $1 | 02001
SELECT id FROM t WHERE vc = $1 | 2001
SELECT id FROM t WHERE ch = $1 | 02001
SELECT id FROM t WHERE $1 = vc | 1.50
SELECT id FROM t WHERE vc IN ($1, $2) ORDER BY id | 02001 | true
SELECT id FROM t WHERE vc = ANY ($1) ORDER BY id | {02001,1.50}
SELECT id FROM t WHERE id = ANY ($1) ORDER BY id | {1,3}
SELECT id FROM t WHERE vc LIKE $1 | 02%
SELECT id FROM t WHERE vc LIKE $1 ESCAPE $2 | 1.!%% | !
SELECT id FROM t WHERE tx BETWEEN $1 AND $2 ORDER BY id | 00 | 03
SELECT id FROM t WHERE (id, vc) = ($1, $2) | 1 | 02001
SELECT id FROM t WHERE id = $1 OR vc = $2 ORDER BY id | 2 | true
SELECT id FROM t WHERE id > $1 ORDER BY id LIMIT $2 OFFSET $3 | 1 | 2 | 1
SELECT id FROM t WHERE $1 AND id = 1 | t
SELECT id FROM t WHERE vc IS DISTINCT FROM $1 ORDER BY id | 02001
SELECT id FROM t WHERE lower(vc) = $1 | 02001
SELECT id FROM t WHERE id = $1 | 01
SELECT id FROM t WHERE id = $1 | 1a
SELECT id FROM t WHERE id = $1 | 99999999999
SELECT count(*) FROM t WHERE vc = $1 GROUP BY vc HAVING count(*) = $2 | 02001 | 1
SELECT vc || $2 FROM t WHERE vc = $1 | 02001 | 02001
SELECT (SELECT vc FROM t WHERE vc = $1) | 02001
SELECT id FROM t WHERE vc IN (SELECT vc FROM t WHERE tx = $1) | 02001
SELECT x.id FROM t x JOIN t y ON x.id = y.id AND y.vc = $1 | 02001
SELECT id FROM (SELECT id, vc FROM t WHERE vc = $1) s | 02001
WITH c AS (SELECT id FROM t WHERE vc = $1) SELECT * FROM c | 02001
# expressions and functions
SELECT $1 | 02001
SELECT $1, $2 | true | 2020-01-02
SELECT $1 || 'x' | 02001
SELECT $1::int + 1, $1 | 02001
SELECT $1 + 1 | 02001
SELECT 1.5 * $1 | 02
SELECT length($1) | 02001
SELECT upper($1), md5($1) | 02001
SELECT concat($1::text, 'x') | 02001
SELECT coalesce($1, 'z') | 02001
SELECT coalesce($1, 0) | 02001
SELECT coalesce($1, '00000000-0000-0000-0000-000000000001'::uuid), ARRAY['10.0.0.1'::inet, $2] | NULL | 10.0.0.2
SELECT CASE WHEN id = 1 THEN $1 ELSE 'q' END FROM t WHERE id < 3 ORDER BY id | 02001
SELECT CASE WHEN id = 1 THEN $1 ELSE 2.5 END FROM t WHERE id < 3 ORDER BY id | 7
SELECT CASE WHEN id = 1 THEN 1 WHEN id = 2 THEN $1 END FROM t WHERE id < 3 ORDER BY id | 7
SELECT CASE WHEN id = 1 THEN $1 ELSE $2 END FROM t WHERE id < 3 ORDER BY id | 7 | 8
SELECT coalesce($1, 'q'), coalesce($2, $3), coalesce(NULL, $4) | 7 | 8 | 9 | 10
SELECT greatest($1, 'q'), least($2, $3) | 7 | 8 | 9
SELECT ARRAY[$1, 'q'], ARRAY[$2, $3] | 7 | 8 | 9
SELECT ARRAY[$1, 2.5], greatest($2, 3) | 7 | 8
VALUES ($1, 'a'), ('q', $2) | 7 | 8
VALUES ($1), ($2) | 7 | 8
VALUES (1), ($1) | 7
SELECT $1 UNION ALL SELECT 'q' | 7
SELECT $1 UNION ALL SELECT $2 | 7 | 8
SELECT 1 UNION ALL SELECT $1 | 7
SELECT $1 UNION ALL SELECT 1.5 | 7
SELECT 1 UNION ALL SELECT $1 UNION ALL SELECT 2.5 | 7
SELECT id FROM t WHERE id = 1 UNION ALL SELECT $1 | 7
SELECT * FROM (SELECT 1 AS x UNION ALL SELECT $1) s | 7
SELECT $1 EXCEPT SELECT id FROM t WHERE id = 1 | 7
SELECT $1, $2 UNION SELECT $3, NULL ORDER BY 1 | 7 | 8 | 9
SELECT x FROM (SELECT $1 AS x) s | 7
SELECT CASE $1 WHEN '02001' THEN 'y' ELSE 'n' END | 02001
SELECT nullif($1, '2001') | 02001
SELECT greatest(vc, $1) FROM t WHERE id = 1 | 03
SELECT date '2020-01-01' + $1 | 3
SELECT date '2020-01-05' - $1 | 2020-01-01
SELECT now() > $1 | 2020-01-01
SELECT substr($1, 2), substr('02001', $2) | 02001 | 3
SELECT array[$1, 'x'] | 02001
SELECT $1 IS NULL | 1
SELECT 'a $1 b', $1::text -- $2 | 02001
SELECT $1 UNION ALL SELECT 'x' | 02001
SELECT $1 UNION ALL SELECT 7 | 02
SELECT * FROM generate_series(1, $1) | 2
SELECT * FROM (VALUES ($1, 1), ('b', 2)) v(a, b) | 02001
# each type
UPDATE t SET n = $1, i2 = $2, i8 = $3, f8 = $4, b = $5 WHERE id = $6 | 010.5 | 007 | 0123456789012 | 1e3 | on | 1
UPDATE t SET d = $1, ts = $2, tz = $3, iv = $4 WHERE id = $5 | 20200102 | 2020-01-02 03:04:05 | 2020-01-02 03:04:05+02 | 90 min | 1
UPDATE t SET u = $1, j = $2, by = $3, ia = $4, ta = $5 WHERE id = $6 | A0EEBC999C0B4EF8BB6D6BB9BD380A11 | {"a": 01} | \x00ff | {01,2} | {02001,true} | 1
UPDATE t SET u = $1, j = $2, by = $3, ia = $4, ta = $5 WHERE id = $6 | A0EEBC999C0B4EF8BB6D6BB9BD380A11 | {"b":1, "a": 2} | \x00ff | {01,2} | {02001,true} | 1
UPDATE t SET (m, nm) = ($1, $2) WHERE vc = $3 | happy | 02001 | 02001
UPDATE t SET vc = $1 WHERE vc = $1 | 02001
UPDATE t SET vc = vc || $1 WHERE id = $2 RETURNING vc, $3 | 02 | 2 | 09
SELECT n, i2, i8, f8, b, d, ts, tz, iv, u, j, by, ia, ta, m, nm, vc FROM t WHERE id = 1
SELECT id FROM t WHERE n = $1 AND f8 = $2 AND b = $3 AND i8 = $4 | 10.50 | 1000 | yes | 0123456789012
SELECT id FROM t WHERE d = $1 AND ts > $2 AND tz = $3 AND iv = $4 | 2020-1-2 | 2020-01-01 | 2020-01-02 01:04:05Z | 1:30
SELECT id FROM t WHERE u = $1 AND j @> $2 AND by = $3 | a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11 | {"a":2} | \x00FF
SELECT id FROM t WHERE m = $1 AND nm = $2 | happy | 02001
SELECT id FROM t WHERE m = $1 | glad
SELECT j -> $1, j ->> $2 FROM t WHERE id = 1 | a | b
SELECT ia[$1], ta[$2] FROM t WHERE id = 1 | 1 | 1
UPDATE t SET p = $1 WHERE id = 1 | 5
UPDATE t SET p = $1 WHERE id = 1 | -5
INSERT INTO t (id, vc) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET vc = $3 WHERE t.tx = $4 RETURNING vc | 1 | 1 | 03001 | 02001
INSERT INTO t (id, vc) SELECT $1, $2 | 20 | 04001
INSERT INTO t (id, vc) SELECT id + $1, vc FROM t WHERE vc = $2 | 10 | 04001
MERGE INTO t USING (SELECT 20 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET vc = $1 | 05001
DELETE FROM t WHERE vc = $1 RETURNING id, vc | 05001
SELECT id, vc FROM t WHERE id IN (1, 30)
INSERT INTO t (id, d) VALUES ($1, $2) | 40 | 02001
INSERT INTO t (id, b) VALUES ($1, $2) | 40 | 2
INSERT INTO t (id, vc) VALUES ($1, $2) | 40 | 123456789012345678901
# binary parameters
\bin INSERT INTO t (id, tx, vc, i8, b, f8) VALUES ($1, $2, $3, $4, $5, $6) | 00000032 | 3032303031 | 3032303031 | 0000000000000007 | 01 | 3ff8000000000000
\bin SELECT id, tx, vc, i8, b, f8 FROM t WHERE id = $1 AND vc = $2 | 00000032 | 3032303031
\bin UPDATE t SET d = $1, ts = $2, u = $3, by = $4, n = $5 WHERE id = $6 | 00001c89 | 0002000000000000 | a0eebc999c0b4ef8bb6d6bb9bd380a11 | 00ff | 00020000000000020001138800 | 00000032
\bin UPDATE t SET d = $1, ts = $2, u = $3, by = $4, n = $5 WHERE id = $6 | 00001c89 | 0002000000000000 | a0eebc999c0b4ef8bb6d6bb9bd380a11 | 00ff | 000200000000000200011388 | 00000032
\bin UPDATE t SET ia = $1, m = $2 WHERE id = $3 | 0000000100000000000000170000000200000001000000040000000100000004000000ff | 6f6b | 00000032
SELECT d, ts, u, by, n, ia, m FROM t WHERE id = 50
\bin SELECT $1::int | 0001
\bin SELECT $1 | 3032303031

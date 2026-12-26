-- op ANY ('{...}'::type[]) uses an index for every type, not only for integers
-- and text: postgres_fdw sends every IN list in this form
CREATE TABLE a (id int, c char(5), v varchar(5), n numeric, d date, ts timestamp, u uuid);
INSERT INTO a SELECT i, chr(65 + i % 26) || ' x', chr(65 + i % 26), i, date '2020-01-01' + i, timestamp '2020-01-01' + i * interval '1 hour', lpad(i::text, 32, '0')::uuid FROM generate_series(1, 5000) i;
CREATE INDEX ON a (c); CREATE INDEX ON a (v); CREATE INDEX ON a (n); CREATE INDEX ON a (d); CREATE INDEX ON a (ts); CREATE INDEX ON a (u);
VACUUM ANALYZE a;
SET enable_bitmapscan = off;
EXPLAIN (COSTS OFF) SELECT id FROM a WHERE n = ANY ('{-1,3,7.0,NULL}'::numeric[]);
SELECT id FROM a WHERE n = ANY ('{-1,3,7.0,NULL}'::numeric[]);
EXPLAIN (COSTS OFF) SELECT id FROM a WHERE d = ANY ('{2020-01-02,2020-01-04}'::date[]);
SELECT id FROM a WHERE d = ANY ('{2020-01-02,2020-01-04}'::date[]);
EXPLAIN (COSTS OFF) SELECT id FROM a WHERE ts = ANY ('{"2020-01-01 03:00:00","2020-01-02 00:00:00"}'::timestamp[]);
SELECT id FROM a WHERE ts = ANY ('{"2020-01-01 03:00:00","2020-01-02 00:00:00"}'::timestamp[]);
EXPLAIN (COSTS OFF) SELECT id FROM a WHERE u = ANY ('{00000000-0000-0000-0000-000000000012}'::uuid[]);
SELECT id FROM a WHERE u = ANY ('{00000000-0000-0000-0000-000000000012}'::uuid[]);
SET enable_seqscan = off;
EXPLAIN (COSTS OFF) SELECT id FROM a WHERE c = ANY ('{"B x","C x"}'::bpchar[]) AND id < 30;
SELECT id FROM a WHERE c = ANY ('{"B x","C x"}'::bpchar[]) AND id < 30 ORDER BY id;
SELECT id FROM a WHERE v = ANY ('{B,"C"}'::text[]) AND id < 30 ORDER BY id;
RESET enable_seqscan;
RESET enable_bitmapscan;
-- the number of rows is that of the elements: the side with few rows is hashed
SET enable_nestloop = off; SET enable_mergejoin = off;
EXPLAIN (COSTS OFF) SELECT 1 FROM a x JOIN a y ON x.id = y.id WHERE x.v = ANY ('{B,C,D}'::text[]) AND y.id < 300;
EXPLAIN (COSTS OFF) SELECT 1 FROM a x JOIN a y ON x.id = y.id WHERE x.c = ANY ('{"B x","C x","D x"}'::bpchar[]) AND y.id < 300;

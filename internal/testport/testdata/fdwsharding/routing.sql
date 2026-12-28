-- Where rows go, second part (S-6): the coordinator of TestPort_PostgresFdwShardingRouting.
-- PORT1 to PORT3 are the shards, each a database of its own.
\pset format unaligned
\pset tuples_only on
CREATE EXTENSION postgres_fdw;
CREATE SERVER s1 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT1', dbname 'shard1', batch_size '3');
CREATE USER MAPPING FOR postgres SERVER s1 OPTIONS (user 'postgres');
CREATE SERVER s2 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT2', dbname 'shard2', batch_size '3');
CREATE USER MAPPING FOR postgres SERVER s2 OPTIONS (user 'postgres');
CREATE SERVER s3 FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port 'PORT3', dbname 'shard3', batch_size '3');
CREATE USER MAPPING FOR postgres SERVER s3 OPTIONS (user 'postgres');

-- The same hash for many values of each type, and for several keys
CREATE FUNCTION places(keys text[], vals text) RETURNS TABLE (counts text, sum text) LANGUAGE plpgsql AS $$
DECLARE cols text; ks text; row record;
BEGIN
  SELECT string_agg('k'||i||' '||t, ', ' ORDER BY i), string_agg('k'||i, ', ' ORDER BY i) INTO cols, ks FROM unnest(keys) WITH ORDINALITY u(t, i);
  EXECUTE format('CREATE TABLE hp (n int, %s) PARTITION BY HASH (%s)', cols, ks);
  FOR i IN 0..6 LOOP
    EXECUTE format('CREATE TABLE hp_%s PARTITION OF hp FOR VALUES WITH (MODULUS 7, REMAINDER %s)', i, i);
  END LOOP;
  EXECUTE format('INSERT INTO hp SELECT g, %s FROM generate_series(1, 300) g', vals);
  RETURN QUERY EXECUTE 'SELECT (SELECT string_agg(c::text, '' '' ORDER BY t) FROM (SELECT tableoid::regclass::text t, count(*) c FROM hp GROUP BY 1) x), md5(string_agg(tableoid::regclass::text, '','' ORDER BY n)) FROM hp';
  DROP TABLE hp;
EXCEPTION WHEN OTHERS THEN
  RETURN QUERY SELECT SQLSTATE::text, SQLERRM;
END $$;
CREATE TYPE pairt AS (a int, b text);
CREATE DOMAIN shorttext AS varchar(12);
CREATE TYPE frange AS RANGE (subtype = float8);
SELECT * FROM places('{int4,text}', 'g, ''t''||g');
SELECT * FROM places('{int4,int4}', 'g, NULLIF(g%5, 3)');
SELECT * FROM places('{text,uuid,date}', 'NULLIF(''a''||g%10, ''a3''), md5(g::text)::uuid, date ''2000-01-01''+g');
SELECT * FROM places('{int2,int4,int8,numeric}', 'g, -g, g*5000000000, g/7.0');
SELECT * FROM places('{bool,"char",name}', 'g%2=0, chr(33+g%90)::"char", (''n''||g)::name');
SELECT * FROM places('{int4,int4,int4,int4,int4,int4,int4,int4,int4,int4}', 'g,g,g,g,g,g,NULL,g,g,g');
SELECT * FROM places('{int8}', '(g-150)*4294967296+g');
SELECT * FROM places('{int8}', '-g');
SELECT * FROM places('{numeric}', '(g%20)::numeric(10,3)');
SELECT * FROM places('{numeric}', '(g%20)::numeric');
SELECT * FROM places('{numeric}', 'g*1e30+g*1e-20');
SELECT * FROM places('{numeric}', '(ARRAY[''NaN'',''Infinity'',''-Infinity'',''0.000'',''-0.0''])[1+g%5]::numeric');
SELECT * FROM places('{float8}', '(ARRAY[''NaN'',''Infinity'',''-Infinity'',''0'',''-0'',''1e300''])[1+g%6]::float8');
SELECT * FROM places('{float4}', '(ARRAY[''NaN'',''Infinity'',''-Infinity'',''0'',''-0'',''1.1''])[1+g%6]::float4');
SELECT * FROM places('{float4}', 'g/3.0');
SELECT * FROM places('{float8}', 'g/3.0');
SELECT * FROM places('{text}', 'repeat(''é漢x'', g)');
SELECT * FROM places('{text}', 'CASE WHEN g%9=0 THEN '''' ELSE repeat(''a'', g%40) END');
SELECT * FROM places('{"text COLLATE \"C\""}', 'repeat(''b'', g)');
SELECT * FROM places('{varchar(5)}', '(g*77)::text');
SELECT * FROM places('{char(12)}', '''q''||g');
SELECT * FROM places('{bpchar}', '''q''||g||''   ''');
SELECT * FROM places('{shorttext}', '''d''||g');
SELECT * FROM places('{bytea}', 'CASE WHEN g%9=0 THEN ''''::bytea ELSE decode(repeat(''00ff'', g), ''hex'') END');
SELECT * FROM places('{timestamptz}', '(ARRAY[''infinity'',''-infinity'',''epoch''])[1+g%3]::timestamptz');
SELECT * FROM places('{timestamp}', 'timestamp ''1900-01-01''+g*interval ''31 days 1.000001 seconds''');
SELECT * FROM places('{date}', 'date ''1900-01-01''-g*100');
SELECT * FROM places('{interval}', '(ARRAY[interval ''1 month'',''30 days'',''720 hours'',''-1 day'',''infinity''])[1+g%5]');
SELECT * FROM places('{timetz}', '(''10:00:00.00''||g%10||''-0''||g%8||'':30'')::timetz');
SELECT * FROM places('{inet}', '(''2001:db8::''||to_hex(g)||''/64'')::inet');
SELECT * FROM places('{cidr}', '(''10.''||g%200||''.0.0/16'')::cidr');
SELECT * FROM places('{oidvector}', '(g||'' ''||g+1)::oidvector');
SELECT * FROM places('{tid}', '(''(''||g||'',1)'')::tid');
SELECT * FROM places('{xid}', 'g::text::xid');
SELECT * FROM places('{cid}', 'g::text::cid');
SELECT * FROM places('{xid8}', '(g*5000000000)::text::xid8');
SELECT * FROM places('{jsonb}', '(ARRAY[''1.0'',''1.00'',''"a"'',''{}'',''[]'',''null'',''true'',''{"a":{"b":[1,2,{"c":null}]}}''])[1+g%8]::jsonb');
SELECT * FROM places('{numeric[]}', 'ARRAY[g, g/3.0, NULL]');
SELECT * FROM places('{text[]}', 'ARRAY[[''a''||g, ''b''],[NULL, ''c'']]');
SELECT * FROM places('{int[]}', 'CASE WHEN g%3=0 THEN ''{}''::int[] ELSE (''[0:1]={''||g||'',2}'')::int[] END');
SELECT * FROM places('{date[]}', 'ARRAY[date ''2020-01-01''+g]');
SELECT * FROM places('{pairt}', 'ROW(NULLIF(g%50, 7), ''z''||g)::pairt');
SELECT * FROM places('{pairt[]}', 'ARRAY[ROW(g, ''z'')::pairt]');
SELECT * FROM places('{numrange}', 'numrange(g, g+1.50, ''(]'')');
SELECT * FROM places('{int8range}', '(ARRAY[''empty'', ''(,)'', ''[1,5]'', ''[1,6)'', ''(,3]''])[1+g%5]::int8range');
SELECT * FROM places('{tstzrange}', 'tstzrange(''2020-01-01+00''::timestamptz+g*interval ''1 day'', NULL)');
SELECT * FROM places('{frange}', 'frange(g/4.0, g)');
SELECT * FROM places('{datemultirange}', 'datemultirange(daterange(date ''2020-01-01'', date ''2020-01-01''+g))');
SELECT * FROM places('{regclass}', '(g)::regclass');
SELECT * FROM places('{bit(8)}', 'g::bit(8)');
SELECT * FROM places('{json}', '''1''::json');
SELECT * FROM places('{point}', 'point(g,g)');
SELECT * FROM places('{xml}', 'NULL');
SELECT * FROM places('{tsvector}', '(''w''||g)::tsvector');

-- Errors in the middle of a batch, found by the shard
\shards CREATE TABLE e (k int, v int PRIMARY KEY, w text CHECK (w <> 'bad'))
CREATE TABLE e (k int, v int, w text) PARTITION BY LIST (k);
CREATE FOREIGN TABLE e_1 PARTITION OF e FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'e');
CREATE FOREIGN TABLE e_2 PARTITION OF e FOR VALUES IN (2) SERVER s2 OPTIONS (table_name 'e');
CREATE TABLE e_0 PARTITION OF e (v PRIMARY KEY) FOR VALUES IN (0);
INSERT INTO e VALUES (1, 1, 'a'), (2, 2, 'a'), (0, 3, 'a');
INSERT INTO e VALUES (1, 11, 'b'), (2, 12, 'b'), (1, 13, 'b'), (1, 14, 'bad'), (1, 15, 'b'), (2, 16, 'b');
INSERT INTO e SELECT 1+g%2, g, 'c' FROM generate_series(10, 1, -1) g;
INSERT INTO e VALUES (1, 21, 'd'), (2, 22, 'd'), (0, 3, 'dup');
INSERT INTO e SELECT 1, 30+g, CASE WHEN 1/(4-g) < 9 THEN 'x' END FROM generate_series(1, 6) g;
COPY e FROM stdin;
1	41	a
1	42	a
1	1	a
2	43	a
\.
COPY e FROM stdin;
1	41	a
2	42	a
1	43	a
1	x	a
\.
COPY e FROM stdin;
1	41	a
2	42	bad
0	43	a
0	43	a
\.
SELECT tableoid::regclass, * FROM e ORDER BY v;
BEGIN;
INSERT INTO e VALUES (1, 51, 's');
SAVEPOINT a;
INSERT INTO e VALUES (1, 52, 's'), (2, 53, 's'), (1, 54, 's'), (1, 51, 'dup');
ROLLBACK TO a;
INSERT INTO e VALUES (2, 55, 's'), (0, 56, 's');
COMMIT;
DO $$ BEGIN
  INSERT INTO e VALUES (1, 61, 'p'), (1, 62, 'p');
  BEGIN INSERT INTO e VALUES (1, 63, 'p'), (2, 61, 'p'), (1, 61, 'dup');
  EXCEPTION WHEN unique_violation THEN RAISE NOTICE 'caught %', SQLERRM; END;
  INSERT INTO e VALUES (2, 64, 'p');
END $$;
SELECT tableoid::regclass, * FROM e WHERE v > 50 ORDER BY v;
INSERT INTO e VALUES (1, 1, 'n'), (1, 71, 'n'), (2, 72, 'n'), (0, 3, 'n'), (0, 73, 'n') ON CONFLICT DO NOTHING;
INSERT INTO e VALUES (1, 1, 'n'), (1, 74, 'n') ON CONFLICT DO NOTHING RETURNING tableoid::regclass, *;
INSERT INTO e VALUES (1, 1, 'n') ON CONFLICT (v) DO NOTHING;
INSERT INTO e VALUES (1, 1, 'n') ON CONFLICT (v) DO UPDATE SET w = 'u';
INSERT INTO e VALUES (0, 3, 'n') ON CONFLICT (v) DO UPDATE SET w = 'u';
INSERT INTO e_1 VALUES (1, 1, 'n') ON CONFLICT (v) DO UPDATE SET w = 'u';
INSERT INTO e_1 VALUES (1, 1, 'n') ON CONFLICT (v) DO NOTHING;
INSERT INTO e_0 VALUES (0, 3, 'n') ON CONFLICT (v) DO UPDATE SET w = 'u' RETURNING *;
INSERT INTO e VALUES (1, 81, 'r'), (0, 82, 'r'), (2, 83, 'r') RETURNING v, w||'!' AS x, (SELECT count(*) FROM e_0), tableoid::regclass;
INSERT INTO e VALUES (1, 84, 'r'), (0, 85, 'r') RETURNING old.v, new.v, new.tableoid::regclass, ctid IS NULL;
INSERT INTO e VALUES (1, 86, 'r'), (1, 87, 'r'), (1, 88, 'r') RETURNING 1;
INSERT INTO e SELECT k, v+100, w FROM e WHERE v BETWEEN 81 AND 83;
WITH x AS (INSERT INTO e VALUES (1, 91, 'cte'), (2, 92, 'cte'), (1, 93, 'cte')) INSERT INTO e VALUES (2, 94, 'cte'), (1, 95, 'cte');
SELECT tableoid::regclass, * FROM e WHERE v > 70 ORDER BY v;
DELETE FROM e;

-- How batch_size is found and what turns it off
ALTER SERVER s1 OPTIONS (DROP batch_size);
INSERT INTO e SELECT 1, g, 'z' FROM generate_series(1, 4) g;
ALTER FOREIGN TABLE e_1 OPTIONS (ADD batch_size '2');
INSERT INTO e SELECT 1, g, 'z' FROM generate_series(5, 9) g;
ALTER FOREIGN TABLE e_1 OPTIONS (SET batch_size '0');
ALTER FOREIGN TABLE e_1 OPTIONS (SET batch_size 'x');
ALTER SERVER s1 OPTIONS (ADD batch_size '3');
CREATE FUNCTION pass() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % %', TG_WHEN, TG_TABLE_NAME, NEW; RETURN NEW; END $$;
CREATE TRIGGER bi BEFORE INSERT ON e_1 FOR EACH ROW EXECUTE FUNCTION pass();
INSERT INTO e SELECT 1, g, 'bi' FROM generate_series(11, 13) g;
DROP TRIGGER bi ON e_1;
CREATE TRIGGER ai AFTER INSERT ON e_1 FOR EACH ROW EXECUTE FUNCTION pass();
INSERT INTO e SELECT 1+g%2, g, 'ai' FROM generate_series(21, 24) g;
COPY e FROM stdin;
1	25	ai
1	26	ai
2	27	ai
2	28	ai
\.
ALTER TABLE e_1 DISABLE TRIGGER ai;
INSERT INTO e SELECT 1, g, 'off' FROM generate_series(31, 34) g;
DROP TRIGGER ai ON e_1;
INSERT INTO e (k, v) SELECT 1, g FROM generate_series(41, 43) g;
SELECT count(*), sum(v) FROM e;
DELETE FROM e;

-- Moves between a local partition and a shard
\shards CREATE TABLE m (k int, v text, n int)
CREATE TABLE m (k int, v text, n int) PARTITION BY RANGE (k);
CREATE FOREIGN TABLE m_1 PARTITION OF m FOR VALUES FROM (0) TO (10) SERVER s1 OPTIONS (table_name 'm');
CREATE TABLE m_l PARTITION OF m FOR VALUES FROM (10) TO (20);
CREATE FOREIGN TABLE m_2 PARTITION OF m FOR VALUES FROM (20) TO (30) SERVER s2 OPTIONS (table_name 'm');
CREATE TABLE m_l2 PARTITION OF m FOR VALUES FROM (30) TO (40);
INSERT INTO m SELECT g, 'v'||g, g FROM generate_series(1, 39, 2) g;
EXPLAIN (VERBOSE, COSTS OFF) UPDATE m SET k = k - 10 WHERE k BETWEEN 10 AND 12;
UPDATE m SET k = k - 10 WHERE k BETWEEN 10 AND 12 RETURNING tableoid::regclass, *;
UPDATE m SET k = k + 10 WHERE k BETWEEN 12 AND 19;
UPDATE m SET k = k + 10, v = v||'+' WHERE k >= 10 AND k < 20;
UPDATE m SET k = 25 WHERE k = 13;
UPDATE m SET k = 25 WHERE k IN (13, 33) RETURNING old.k, new.k, old.tableoid::regclass, new.tableoid::regclass;
UPDATE m SET k = 25 WHERE k IN (21, 31);
UPDATE m SET k = 15 WHERE k = 3;
UPDATE m SET k = 35 WHERE k = 23 RETURNING *;
UPDATE m SET k = 45 WHERE k = 35;
UPDATE m SET k = NULL WHERE k = 15;
UPDATE m_l2 SET k = 5 WHERE k = 35;
UPDATE m SET k = 5 FROM (VALUES (37), (39)) x(a) WHERE m.k = x.a AND m.k >= 30;
SELECT tableoid::regclass, * FROM m ORDER BY n;
CREATE FUNCTION noted() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE NOTICE '% % % %: % -> %', TG_NAME, TG_WHEN, TG_OP, TG_TABLE_NAME, CASE WHEN TG_OP <> 'INSERT' THEN OLD::text END, CASE WHEN TG_OP <> 'DELETE' THEN NEW::text END;
  RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END; END $$;
CREATE TRIGGER a1 AFTER INSERT OR UPDATE OR DELETE ON m FOR EACH ROW EXECUTE FUNCTION noted();
CREATE TRIGGER b1 BEFORE INSERT OR UPDATE OR DELETE ON m FOR EACH ROW EXECUTE FUNCTION noted();
INSERT INTO m VALUES (14, 'tr', 100), (16, 'tr', 101), (34, 'tr', 102);
UPDATE m SET k = 24 WHERE k = 14;
UPDATE m SET k = 4 WHERE k = 16 RETURNING tableoid::regclass, *;
UPDATE m SET k = 17 WHERE k = 34;
UPDATE m SET k = 36 WHERE k = 17 AND n = 102;
UPDATE m SET k = 18 WHERE k = 24;
UPDATE m SET v = 'same' WHERE k = 36;
CREATE FUNCTION nodelete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
CREATE TRIGGER c1 BEFORE DELETE ON m_l2 FOR EACH ROW EXECUTE FUNCTION nodelete();
UPDATE m SET k = 26 WHERE k = 36;
DROP TRIGGER c1 ON m_l2;
CREATE FUNCTION tocol() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.k := 27; RETURN NEW; END $$;
CREATE TRIGGER d1 BEFORE UPDATE ON m_l2 FOR EACH ROW EXECUTE FUNCTION tocol();
UPDATE m SET v = 'moved' WHERE k = 36;
DROP TRIGGER d1 ON m_l2;
DROP TRIGGER a1 ON m;
DROP TRIGGER b1 ON m;
SELECT tableoid::regclass, * FROM m WHERE n >= 100 ORDER BY n;
MERGE INTO m USING (VALUES (11, 'm'), (26, 'm')) s(a, b) ON m.k = s.a WHEN NOT MATCHED THEN INSERT VALUES (s.a, s.b, 200) WHEN MATCHED THEN UPDATE SET v = s.b;
MERGE INTO m USING (VALUES (12, 'm'), (26, 'm')) s(a, b) ON m.k = s.a AND m.k BETWEEN 10 AND 19 WHEN NOT MATCHED THEN INSERT VALUES (s.a, s.b, 200) WHEN MATCHED THEN UPDATE SET k = 28;
MERGE INTO m_l USING (VALUES (12, 'm'), (13, 'm')) s(a, b) ON m_l.k = s.a WHEN NOT MATCHED THEN INSERT VALUES (s.a, s.b, 201) WHEN MATCHED THEN DELETE;
SELECT tableoid::regclass, * FROM m WHERE n >= 200 ORDER BY n, k;

-- Partitions come and go: which rows are looked at
\shards CREATE TABLE p (k int, v text)
CREATE TABLE p (k int NOT NULL, v text) PARTITION BY RANGE (k);
CREATE TABLE p_d PARTITION OF p DEFAULT;
INSERT INTO p VALUES (1, 'd'), (11, 'd'), (21, 'd');
CREATE FOREIGN TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (10) SERVER s1 OPTIONS (table_name 'p');
DELETE FROM p WHERE k = 1;
CREATE FOREIGN TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (10) SERVER s1 OPTIONS (table_name 'p');
CREATE FOREIGN TABLE p_2 (k int, v text) SERVER s2 OPTIONS (table_name 'p');
INSERT INTO p_2 VALUES (99, 'outside');
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (10) TO (20);
DELETE FROM p_d WHERE k = 11;
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (10) TO (20);
ALTER FOREIGN TABLE p_2 ALTER k SET NOT NULL;
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (10) TO (20);
SELECT tableoid::regclass, * FROM p ORDER BY k;
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (10) TO (20);
ALTER TABLE p DETACH PARTITION p_2 CONCURRENTLY;
ALTER TABLE p DETACH PARTITION p_d;
ALTER TABLE p ATTACH PARTITION p_d FOR VALUES FROM (10) TO (15);
BEGIN;
ALTER TABLE p DETACH PARTITION p_2 CONCURRENTLY;
ROLLBACK;
ALTER TABLE p DETACH PARTITION p_2 FINALIZE;
ALTER TABLE p DETACH PARTITION p_2 CONCURRENTLY;
SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'p_2'::regclass ORDER BY 1;
SELECT relispartition, pg_get_expr(relpartbound, oid) FROM pg_class WHERE relname IN ('p_1', 'p_2') ORDER BY relname;
INSERT INTO p VALUES (12, 'none');
INSERT INTO p_2 VALUES (98, 'free');
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (5) TO (20);
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (10) TO (20);
ALTER TABLE p ATTACH PARTITION p_2 FOR VALUES FROM (30) TO (40);
ALTER TABLE p DETACH PARTITION p_2;
ALTER TABLE p ATTACH PARTITION p_2 DEFAULT;
INSERT INTO p VALUES (12, 'def'), (77, 'def');
CREATE TABLE p_3 PARTITION OF p FOR VALUES FROM (70) TO (80);
INSERT INTO p VALUES (77, 'p3');
ALTER TABLE p DETACH PARTITION p_1 CONCURRENTLY;
SELECT tableoid::regclass, * FROM p ORDER BY k, v;
CREATE TRIGGER pt AFTER INSERT ON p FOR EACH ROW EXECUTE FUNCTION noted();
ALTER TABLE p ATTACH PARTITION p_1 FOR VALUES FROM (0) TO (10);
INSERT INTO p VALUES (3, 'trig'), (13, 'trig');
ALTER TABLE p DETACH PARTITION p_1;
INSERT INTO p_1 VALUES (4, 'no trigger');
SELECT tgname, tgrelid::regclass FROM pg_trigger WHERE tgname = 'pt' ORDER BY 2;
CREATE TEMP TABLE pt (k int) PARTITION BY LIST (k);
CREATE FOREIGN TABLE pt_1 PARTITION OF pt FOR VALUES IN (1) SERVER s1;
CREATE FOREIGN TABLE bad PARTITION OF p_1 FOR VALUES IN (1) SERVER s1;
CREATE FOREIGN TABLE bad PARTITION OF p FOR VALUES FROM (0) TO (0) SERVER s1;
CREATE FOREIGN TABLE bad PARTITION OF p FOR VALUES IN (1) SERVER s1;
CREATE FOREIGN TABLE bad PARTITION OF p (k DEFAULT 5, v NOT NULL, CHECK (k > 0)) FOR VALUES FROM (0) TO (10) SERVER s1 OPTIONS (table_name 'p');
\d+ bad
INSERT INTO p VALUES (0, 'chk');
INSERT INTO p (v) VALUES ('nodef');
INSERT INTO bad (v) VALUES ('def');
ALTER TABLE p ADD COLUMN w int DEFAULT 5, DROP COLUMN v;
\d bad
DROP TABLE p;

-- Several levels: hash below range, other orders of columns
\shards CREATE TABLE l (a int, b text, c int)
CREATE TABLE l (a int, b text, c int) PARTITION BY RANGE (a);
CREATE TABLE l_1 (c int, a int, b text) PARTITION BY HASH (b);
CREATE FOREIGN TABLE l_1a PARTITION OF l_1 FOR VALUES WITH (MODULUS 2, REMAINDER 0) SERVER s1 OPTIONS (table_name 'l');
CREATE FOREIGN TABLE l_1b (b text, c int, a int) SERVER s2 OPTIONS (table_name 'l');
ALTER TABLE l_1 ATTACH PARTITION l_1b FOR VALUES WITH (MODULUS 2, REMAINDER 1);
ALTER TABLE l ATTACH PARTITION l_1 FOR VALUES FROM (0) TO (100);
CREATE TABLE l_2 PARTITION OF l FOR VALUES FROM (100) TO (200) PARTITION BY LIST (c);
CREATE FOREIGN TABLE l_2a PARTITION OF l_2 FOR VALUES IN (1, 2) SERVER s3 OPTIONS (table_name 'l');
CREATE TABLE l_2l PARTITION OF l_2 DEFAULT;
INSERT INTO l SELECT g*20, 'b'||g, g%4 FROM generate_series(0, 9) g;
SELECT tableoid::regclass, * FROM l ORDER BY a;
COPY l FROM stdin;
1	c1	1
2	c2	2
101	c3	3
102	c4	1
3	c5	1
4	c6	1
\.
COPY l_1 FROM stdin;
9	5	d1
9	6	d2
9	7	d3
\.
COPY l_1 FROM stdin;
9	500	d1
\.
INSERT INTO l_1 (a, b) VALUES (300, 'x');
UPDATE l SET a = 10 WHERE a = 101 RETURNING tableoid::regclass, *;
UPDATE l SET c = 2 WHERE a = 160;
UPDATE l_2l SET c = 2 WHERE a = 160;
UPDATE l_2l SET a = 7;
SELECT tableoid::regclass, * FROM l ORDER BY a, b;
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM l WHERE a = 5 AND b = 'd1';
EXPLAIN (VERBOSE, COSTS OFF) UPDATE l SET c = c + 1 WHERE a < 50 AND b = 'd1';
EXPLAIN (VERBOSE, COSTS OFF) DELETE FROM l WHERE c = 2 AND a > 100;
DELETE FROM l WHERE c = 2 AND a > 100;
TRUNCATE l_1;
ALTER TABLE l DETACH PARTITION l_1;
INSERT INTO l VALUES (5, 'gone', 1);
INSERT INTO l_1 VALUES (1, 500, 'free');
SELECT tableoid::regclass, * FROM l_1;
ALTER TABLE l ATTACH PARTITION l_1 FOR VALUES FROM (0) TO (100);
SELECT count(*) FROM l;
TRUNCATE l;
SELECT count(*) FROM l;

-- Defaults, sequences and generated columns
\shards CREATE TABLE g (k int, s int, d text DEFAULT 'remote', st int, vi int)
\shards CREATE TABLE g2 (k int, s int, d text DEFAULT 'remote', st int GENERATED ALWAYS AS (k * 3) STORED)
CREATE TABLE g (k int, s serial, d text DEFAULT 'parent', st int GENERATED ALWAYS AS (k * 3) STORED) PARTITION BY LIST (k);
CREATE FOREIGN TABLE g_1 PARTITION OF g (d DEFAULT 'part') FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'g');
CREATE FOREIGN TABLE g_2 PARTITION OF g FOR VALUES IN (2) SERVER s2 OPTIONS (table_name 'g2');
CREATE FOREIGN TABLE g_3 PARTITION OF g (st GENERATED ALWAYS AS (k * 5) STORED) FOR VALUES IN (3) SERVER s3 OPTIONS (table_name 'g');
INSERT INTO g (k) VALUES (1), (2), (1), (2);
INSERT INTO g (k) VALUES (3), (3) RETURNING *;
INSERT INTO g_1 (k) VALUES (1) RETURNING *;
INSERT INTO g (k, d) VALUES (1, DEFAULT), (1, NULL), (2, 'x');
INSERT INTO g (k, st) VALUES (1, 5);
INSERT INTO g (k, st) VALUES (1, DEFAULT);
COPY g (k, d) FROM stdin;
1	c
2	c
3	c
\.
COPY g (k, st) FROM stdin;
1	1
\.
COPY g (k, d) FROM stdin WITH (DEFAULT '\D');
1	\D
\.
UPDATE g SET d = 'upd' WHERE k = 1 AND s < 4;
UPDATE g SET k = 1 WHERE k = 1 RETURNING k, st;
SELECT tableoid::regclass, * FROM g ORDER BY s;
INSERT INTO g DEFAULT VALUES;
CREATE TABLE gv (k int, vi int GENERATED ALWAYS AS (k + 1) VIRTUAL) PARTITION BY LIST (k);
CREATE FOREIGN TABLE gv_1 PARTITION OF gv FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'g');
INSERT INTO gv VALUES (1), (1);
SELECT * FROM gv;
CREATE TABLE gk (k int, st int GENERATED ALWAYS AS (k * 3) STORED) PARTITION BY LIST (st);
CREATE TABLE gi (k int, i int GENERATED BY DEFAULT AS IDENTITY) PARTITION BY LIST (k);
CREATE FOREIGN TABLE gi_1 PARTITION OF gi FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'g');
ALTER FOREIGN TABLE gi_1 ALTER i OPTIONS (column_name 's');
INSERT INTO gi (k) VALUES (1), (1);
INSERT INTO gi VALUES (1, 77);
SELECT * FROM gi WHERE i IS NOT NULL ORDER BY i;

-- Prepared statements, with partitions that change between two executions
PREPARE ins (int, int) AS INSERT INTO e VALUES ($1, $2, 'p'), ($1, $2 + 1, 'p'), (1, $2 + 2, 'p'), (2, $2 + 3, 'p');
EXECUTE ins(1, 100);
EXECUTE ins(2, 110);
EXECUTE ins(0, 120);
EXECUTE ins(1, 130);
EXECUTE ins(1, 140);
EXECUTE ins(2, 150);
EXECUTE ins(2, 160);
EXECUTE ins(9, 170);
ALTER SERVER s1 OPTIONS (SET batch_size '1');
EXECUTE ins(1, 180);
ALTER SERVER s1 OPTIONS (SET batch_size '3');
CREATE FOREIGN TABLE e_9 PARTITION OF e FOR VALUES IN (9) SERVER s3 OPTIONS (table_name 'e');
EXECUTE ins(9, 190);
ALTER TABLE e DETACH PARTITION e_1;
EXECUTE ins(9, 200);
ALTER TABLE e ATTACH PARTITION e_1 FOR VALUES IN (1);
EXECUTE ins(1, 210);
PREPARE upd (int, text) AS UPDATE e SET w = $2 WHERE k = $1 AND v % 10 = 0;
EXECUTE upd(1, 'u1');
EXECUTE upd(2, 'u2');
EXECUTE upd(0, 'u3');
EXECUTE upd(1, 'u4');
EXECUTE upd(1, 'u5');
EXECUTE upd(1, 'u6');
EXECUTE upd(2, 'u7');
EXPLAIN (VERBOSE, COSTS OFF) EXECUTE upd(2, 'u8');
PREPARE sel (int) AS SELECT tableoid::regclass, count(*), min(w) FROM e WHERE k = $1 GROUP BY 1;
EXECUTE sel(1);
EXECUTE sel(1);
EXECUTE sel(1);
EXECUTE sel(1);
EXECUTE sel(1);
EXECUTE sel(2);
EXECUTE sel(9);
PREPARE mov (int, int) AS UPDATE m SET k = $2 WHERE k = $1;
SELECT count(*) FROM m WHERE k = 11;
EXECUTE mov(11, 13);
SELECT k, v, n FROM m WHERE k = 13 ORDER BY n;
DO $$ BEGIN FOR i IN 1..7 LOOP INSERT INTO e SELECT i%3, 300+i*10+g, 'loop' FROM generate_series(1, 2) g; END LOOP; END $$;
SELECT tableoid::regclass, count(*), sum(v) FROM e WHERE w = 'loop' GROUP BY 1 ORDER BY 1;
INSERT INTO e VALUES ($1, $2, $3), (2, 501, 'bind') \bind 1 500 'bind' \g
SELECT tableoid::regclass, * FROM e WHERE w = 'bind' ORDER BY v;
DEALLOCATE ALL;

-- Where rows go (S-6): the coordinator of TestPort_PostgresFdwShardingPlacement.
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

-- The same hash as PostgreSQL's for every type of key
\shards CREATE TABLE h (k text, n int)
CREATE FUNCTION hashed(name text, type text, val text) RETURNS TABLE (part text, n text) LANGUAGE plpgsql AS $$
BEGIN
  EXECUTE format('CREATE TABLE %I (k %s, n int) PARTITION BY HASH (k)', name, type);
  FOR i IN 1..3 LOOP
    EXECUTE format('CREATE FOREIGN TABLE %I PARTITION OF %I FOR VALUES WITH (MODULUS 3, REMAINDER %s) SERVER %I OPTIONS (table_name ''h'')', name||i, name, i-1, 's'||i);
  END LOOP;
  EXECUTE format('INSERT INTO %I SELECT %s, g FROM generate_series(1, 12) g', name, val);
  RETURN QUERY EXECUTE format('SELECT tableoid::regclass::text, string_agg(n::text, '' '' ORDER BY n) FROM %I GROUP BY 1 ORDER BY 1', name);
  EXECUTE format('DELETE FROM %I', name);
END $$;
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE TYPE two AS (a int, b text);
CREATE DOMAIN dom AS bigint;
SELECT * FROM hashed('h_int2', 'int2', 'g*1000-6000');
SELECT * FROM hashed('h_int4', 'int4', 'g*100000-600000');
SELECT * FROM hashed('h_int8', 'int8', 'g*10000000000-60000000000');
SELECT * FROM hashed('h_dom', 'dom', 'g');
SELECT * FROM hashed('h_numeric', 'numeric', 'g*1.50');
SELECT * FROM hashed('h_num102_', 'numeric(10,2)', '-g/3.0');
SELECT * FROM hashed('h_float4', 'float4', 'g*0.1');
SELECT * FROM hashed('h_float8', 'float8', 'g*0.1-0.6');
SELECT * FROM hashed('h_bool', 'bool', 'g%2 = 0');
SELECT * FROM hashed('h_text', 'text', 'repeat(chr(96+g), g)');
SELECT * FROM hashed('h_varchar', 'varchar(20)', '''é''||g');
SELECT * FROM hashed('h_char', 'char(9)', '''c''||g');
SELECT * FROM hashed('h_name', 'name', '(''n''||g)::name');
SELECT * FROM hashed('h_c', '"char"', 'chr(96+g)::"char"');
SELECT * FROM hashed('h_bytea', 'bytea', 'decode(md5(g::text), ''hex'')');
SELECT * FROM hashed('h_uuid', 'uuid', 'md5(g::text)::uuid');
SELECT * FROM hashed('h_date', 'date', 'date ''1999-12-28''+g');
SELECT * FROM hashed('h_time', 'time', 'time ''10:00''+g*interval ''7 minutes''');
SELECT * FROM hashed('h_timetz', 'timetz', '(''10:00+0''||g%10)::timetz');
SELECT * FROM hashed('h_timestamp', 'timestamp', 'timestamp ''1999-12-31 20:00''+g*interval ''1 hour''');
SELECT * FROM hashed('h_timestamptz', 'timestamptz', 'timestamptz ''1999-12-31 20:00+00''+g*interval ''1 hour''');
SELECT * FROM hashed('h_interval', 'interval', 'g*interval ''1 day 3 hours''');
SELECT * FROM hashed('h_inet', 'inet', '(''10.0.0.''||g||''/8'')::inet');
SELECT * FROM hashed('h_macaddr', 'macaddr', '(''08:00:2b:01:02:0''||g%10)::macaddr');
SELECT * FROM hashed('h_macaddr8', 'macaddr8', '(''08:00:2b:01:02:03:04:0''||g%10)::macaddr8');
SELECT * FROM hashed('h_oid', 'oid', 'g::oid');
SELECT * FROM hashed('h_jsonb', 'jsonb', '(''{"a": ''||g||'', "b": [''||g||'', null]}'')::jsonb');
SELECT * FROM hashed('h_intarray', 'int[]', 'array[g, null, g+1]');
SELECT * FROM hashed('h_textarray', 'text[]', 'array[g::text, ''x'']');
SELECT * FROM hashed('h_range', 'int4range', 'int4range(g, g+g, ''[]'')');
SELECT * FROM hashed('h_multirange', 'int4multirange', 'int4multirange(int4range(g, g+1), int4range(g+3, null))');
SELECT * FROM hashed('h_lsn', 'pg_lsn', '(''0/''||g||''A'')::pg_lsn');
SELECT * FROM hashed('h_two', 'two', 'row(g, ''t''||g)::two');
SELECT * FROM hashed('h_money', 'money', 'g::int::money');
SELECT * FROM hashed('h_null', 'int', 'null::int');
SELECT * FROM hashed('h_nocoll', 'text COLLATE "C"', '''A''||g');
SELECT g, satisfies_hash_partition('h_int4'::regclass, 3, 0, g), satisfies_hash_partition('h_int4'::regclass, 3, 1, g) FROM generate_series(1, 5) g;
SELECT satisfies_hash_partition('h_int4'::regclass, 3, 0, 1::int8);
SELECT satisfies_hash_partition('h_int4'::regclass, 3, 3, 1);

-- Moduli that differ, expressions as a key
\shards CREATE TABLE u (a int, b text)
CREATE TABLE u (a int, b text) PARTITION BY HASH (a, lower(b));
CREATE FOREIGN TABLE u_1 PARTITION OF u FOR VALUES WITH (MODULUS 2, REMAINDER 0) SERVER s1 OPTIONS (table_name 'u');
CREATE FOREIGN TABLE u_2 PARTITION OF u FOR VALUES WITH (MODULUS 4, REMAINDER 1) SERVER s2 OPTIONS (table_name 'u');
INSERT INTO u SELECT g, 'B'||g FROM generate_series(1, 30) g;
CREATE FOREIGN TABLE u_x PARTITION OF u FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s3 OPTIONS (table_name 'u');
CREATE FOREIGN TABLE u_x PARTITION OF u FOR VALUES WITH (MODULUS 8, REMAINDER 5) SERVER s3 OPTIONS (table_name 'u');
CREATE FOREIGN TABLE u_3 PARTITION OF u FOR VALUES WITH (MODULUS 4, REMAINDER 3) SERVER s3 OPTIONS (table_name 'u');
INSERT INTO u SELECT g, 'B'||g FROM generate_series(1, 30) g;
SELECT tableoid::regclass, count(*), sum(a), min(b), max(b) FROM u GROUP BY 1 ORDER BY 1;
SELECT tableoid::regclass, * FROM u WHERE a = 3 AND lower(b) = 'b3';
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM u WHERE a = 3 AND lower(b) = 'b3';

-- Batches: each shard gets those of its own rows
\shards CREATE TABLE b (k int, v text, w int DEFAULT 7)
CREATE TABLE b (k int, v text DEFAULT 'parent', w int) PARTITION BY LIST (k);
CREATE FOREIGN TABLE b_1 PARTITION OF b FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 'b');
CREATE FOREIGN TABLE b_2 PARTITION OF b FOR VALUES IN (2) SERVER s2 OPTIONS (table_name 'b', batch_size '1');
CREATE FOREIGN TABLE b_3 PARTITION OF b FOR VALUES IN (3) SERVER s3 OPTIONS (table_name 'b', batch_size '4');
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO b SELECT 1+g%3, 'v'||g, g FROM generate_series(1, 14) g;
INSERT INTO b SELECT 1+g%3, 'v'||g, g FROM generate_series(1, 14) g;
INSERT INTO b VALUES (1, 'a', 1), (2, 'a', 2), (1, 'a', 3), (3, 'a', 4), (1, 'a', 5), (1, 'a', 6);
INSERT INTO b (k) VALUES (1), (2), (3);
INSERT INTO b VALUES (1, 'r', 1), (3, 'r', 2), (1, 'r', 3) RETURNING tableoid::regclass, k, w;
INSERT INTO b SELECT 1+2*(g%2), 'c', g FROM generate_series(1, 5) g ON CONFLICT DO NOTHING;
INSERT INTO b VALUES (1, 'x', 1), (3, 'x', 2), (1, 'x', 3), (4, 'x', 4), (1, 'x', 5);
INSERT INTO b VALUES (NULL, 'x', 1);
SELECT tableoid::regclass, * FROM b ORDER BY k, v, w;
SELECT count(*) FROM b WHERE v = 'x';
COPY b FROM stdin;
1	copy	1
2	copy	2
3	copy	3
1	copy	4
1	copy	5
1	copy	6
3	copy	7
\.
COPY b (w, k) FROM stdin WITH (FORMAT csv);
1,1
2,2
3,3
4,1
\.
COPY b FROM stdin WHERE w > 2;
1	where	1
1	where	3
3	where	4
\.
COPY b FROM stdin;
1	bad	1
3	bad	2
1	bad	3
9	bad	4
\.
COPY b FROM stdin WITH (ON_ERROR ignore);
1	ign	1
1	ign	x
3	ign	3
\.
COPY b FROM stdin WITH (FREEZE);
1	frozen	1
\.
COPY b_1 FROM stdin;
1	direct	1
2	direct	2
\.
SELECT tableoid::regclass, * FROM b WHERE v IN ('copy', 'parent', 'where', 'bad', 'ign', 'direct', 'frozen') OR v IS NULL ORDER BY v, w, k, 1;
COPY b TO stdout;
COPY (SELECT * FROM b WHERE v = 'copy' ORDER BY w) TO stdout;
ALTER SERVER s1 OPTIONS (SET batch_size '70000');
INSERT INTO b_1 SELECT 1, 'big', g FROM generate_series(1, 30000) g;
ALTER SERVER s1 OPTIONS (SET batch_size '3');
SELECT count(*), sum(w) FROM b WHERE v = 'big';
DELETE FROM b;

-- Constraints and generated columns are those of the coordinator's tables
\shards CREATE TABLE c (v text, k int, g int, extra int DEFAULT 5)
CREATE TABLE c (k int NOT NULL, v text CHECK (v <> 'no'), g int GENERATED ALWAYS AS (k * 2) STORED, id int GENERATED ALWAYS AS IDENTITY) PARTITION BY RANGE (k);
CREATE FOREIGN TABLE c_1 (v text, k int NOT NULL, g int GENERATED ALWAYS AS (k * 2) STORED, id int OPTIONS (column_name 'extra') NOT NULL) SERVER s1 OPTIONS (table_name 'c');
ALTER TABLE c ATTACH PARTITION c_1 FOR VALUES FROM (0) TO (10);
ALTER FOREIGN TABLE c_1 ADD CONSTRAINT c_v_check CHECK (v <> 'no');
ALTER TABLE c ATTACH PARTITION c_1 FOR VALUES FROM (0) TO (10);
CREATE FOREIGN TABLE c_2 PARTITION OF c FOR VALUES FROM (10) TO (20) SERVER s2 OPTIONS (table_name 'c');
ALTER FOREIGN TABLE c_2 ALTER id OPTIONS (column_name 'extra');
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO c (k, v) VALUES (1, 'a'), (11, 'b'), (2, 'c');
INSERT INTO c (k, v) VALUES (1, 'a'), (11, 'b'), (2, 'c');
INSERT INTO c (k, v) VALUES (3, 'no');
INSERT INTO c (k, v) VALUES (13, 'no');
INSERT INTO c (k, v) VALUES (NULL, 'a');
INSERT INTO c (k, v) VALUES (20, 'a');
SELECT tableoid::regclass, * FROM c ORDER BY k;
COPY c (v, k) FROM stdin;
d	4
e	14
\.
UPDATE c SET k = k + 1 WHERE k = 4 RETURNING *;
UPDATE c SET k = 15 WHERE k = 5 RETURNING tableoid::regclass, *;
SELECT tableoid::regclass, * FROM c ORDER BY k;
INSERT INTO c_1 (k, v) VALUES (99, 'wrong');
SELECT * FROM c WHERE k = 99;
SELECT * FROM c WHERE v = 'wrong';

-- Triggers of the parent and of a partition, and tables of changes
\shards CREATE TABLE t (k int, v text)
CREATE TABLE t (k int, v text) PARTITION BY LIST (k);
CREATE FOREIGN TABLE t_1 PARTITION OF t FOR VALUES IN (1) SERVER s1 OPTIONS (table_name 't');
CREATE FOREIGN TABLE t_2 PARTITION OF t FOR VALUES IN (2) SERVER s2 OPTIONS (table_name 't');
CREATE TABLE t_l PARTITION OF t FOR VALUES IN (0, 5);
CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE NOTICE '% % % on %: % -> %', TG_NAME, TG_WHEN, TG_OP, TG_TABLE_NAME, CASE WHEN TG_OP <> 'INSERT' THEN OLD::text END, CASE WHEN TG_OP <> 'DELETE' THEN NEW::text END;
  IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END $$;
CREATE FUNCTION stmt() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE NOTICE '% % % on %', TG_NAME, TG_WHEN, TG_OP, TG_TABLE_NAME; RETURN NULL; END $$;
CREATE TRIGGER s BEFORE INSERT OR UPDATE OR DELETE ON t FOR EACH STATEMENT EXECUTE FUNCTION stmt();
CREATE TRIGGER s2 AFTER INSERT OR UPDATE OR DELETE ON t FOR EACH STATEMENT EXECUTE FUNCTION stmt();
CREATE TRIGGER r AFTER INSERT OR UPDATE OR DELETE ON t FOR EACH ROW EXECUTE FUNCTION note();
CREATE TRIGGER b BEFORE INSERT OR UPDATE OR DELETE ON t FOR EACH ROW EXECUTE FUNCTION note();
INSERT INTO t VALUES (1, 'a'), (2, 'b'), (1, 'c'), (0, 'd'), (0, 'e'), (5, 'f');
COPY t FROM stdin;
1	g
2	h
0	i
\.
UPDATE t SET v = v||'+' WHERE k = 1;
UPDATE t SET k = 1 WHERE v = 'd';
UPDATE t SET k = 2 WHERE v = 'e' RETURNING tableoid::regclass, *;
UPDATE t SET k = 5 WHERE v = 'i';
UPDATE t SET k = 1 WHERE k = 5;
UPDATE t SET k = 2 WHERE v = 'c+';
DELETE FROM t WHERE k = 2;
SELECT tableoid::regclass, * FROM t ORDER BY v;
DROP TRIGGER r ON t;
DROP TRIGGER b ON t;
CREATE FUNCTION other() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.k := 2; RETURN NEW; END $$;
CREATE TRIGGER o BEFORE INSERT ON t_1 FOR EACH ROW EXECUTE FUNCTION other();
INSERT INTO t VALUES (1, 'moved');
CREATE TRIGGER o BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION other();
DROP TRIGGER o ON t_1;
CREATE FUNCTION drop_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.v = 'skip' THEN RETURN NULL; END IF; NEW.v := NEW.v||'!'; RETURN NEW; END $$;
CREATE TRIGGER o2 BEFORE INSERT ON t_2 FOR EACH ROW EXECUTE FUNCTION drop_row();
INSERT INTO t VALUES (2, 'skip'), (2, 'kept'), (1, 'plain');
SELECT tableoid::regclass, * FROM t ORDER BY v;
CREATE FUNCTION changes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE NOTICE '% on %: % rows', TG_OP, TG_TABLE_NAME, (SELECT count(*) FROM new_rows);
  RETURN NULL;
END $$;
CREATE TRIGGER tt AFTER INSERT ON t REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION changes();
INSERT INTO t VALUES (0, 'l1'), (5, 'l2');
INSERT INTO t VALUES (0, 'l3'), (1, 'f1');
CREATE TRIGGER tt2 AFTER INSERT ON t_1 REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION changes();
DROP TRIGGER tt ON t;
SELECT tableoid::regclass, * FROM t ORDER BY v;

-- An updatable view with a check over the shards
CREATE VIEW low AS SELECT k, v FROM t WHERE v < 'm' WITH CHECK OPTION;
EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO low VALUES (1, 'a1'), (2, 'a2');
INSERT INTO low VALUES (1, 'a1'), (2, 'a2');
INSERT INTO low VALUES (1, 'z1');
UPDATE low SET v = 'z' WHERE v = 'a1';
UPDATE low SET v = 'b1' WHERE v = 'a1';
SELECT tableoid::regclass, * FROM t WHERE v LIKE '_1%' ORDER BY v;
-- WITH, INSERT from the table itself
WITH gone AS (DELETE FROM t WHERE k = 0 RETURNING *) INSERT INTO t SELECT 1, v FROM gone RETURNING tableoid::regclass, *;
WITH new AS (INSERT INTO b VALUES (1, 'w1', 1), (3, 'w3', 3) RETURNING k, v) SELECT * FROM new ORDER BY k;
INSERT INTO b SELECT k%3+1, v||'again', w FROM b;
SELECT tableoid::regclass, * FROM b ORDER BY v, k;

-- A partition by default, NULL, and one on several levels with other columns
\shards CREATE TABLE d (a text, b int, c int)
CREATE TABLE d (a text, b int, c int) PARTITION BY LIST (a);
CREATE FOREIGN TABLE d_n PARTITION OF d FOR VALUES IN (NULL, 'n') SERVER s1 OPTIONS (table_name 'd');
CREATE TABLE d_r (c int, gone int, b int, a text) PARTITION BY RANGE (b);
ALTER TABLE d_r DROP COLUMN gone;
ALTER TABLE d ATTACH PARTITION d_r FOR VALUES IN ('r');
CREATE FOREIGN TABLE d_r1 (b int, a text, c int) SERVER s2 OPTIONS (table_name 'd');
ALTER TABLE d_r ATTACH PARTITION d_r1 FOR VALUES FROM (MINVALUE) TO (10);
CREATE TABLE d_rl PARTITION OF d_r FOR VALUES FROM (10) TO (20);
CREATE FOREIGN TABLE d_x PARTITION OF d DEFAULT SERVER s3 OPTIONS (table_name 'd');
INSERT INTO d VALUES (NULL, 1, 1), ('n', 2, 2), ('r', 3, 3), ('r', 13, 4), ('z', 5, 5), ('r', -5, 6) RETURNING tableoid::regclass, *;
INSERT INTO d VALUES ('r', 20, 1);
INSERT INTO d_r VALUES (1, 2, 'r');
INSERT INTO d_r VALUES (1, 2, 'q');
COPY d FROM stdin;
r	4	40
\N	4	41
y	4	42
r	14	43
\.
UPDATE d SET b = 5 WHERE c = 43;
UPDATE d SET b = 5 WHERE b = 13 RETURNING tableoid::regclass, *;
UPDATE d_rl SET b = 6;
UPDATE d SET a = 'n' WHERE c = 4;
SELECT tableoid::regclass, * FROM d ORDER BY c, a;
CREATE TABLE d_bad PARTITION OF d FOR VALUES IN ('y');
DROP TABLE IF EXISTS d_bad;
ALTER TABLE d DETACH PARTITION d_x;
CREATE FOREIGN TABLE d_y PARTITION OF d FOR VALUES IN ('y', 'z') SERVER s3 OPTIONS (table_name 'd');
SELECT tableoid::regclass, * FROM d WHERE a IN ('y', 'z') ORDER BY c;
INSERT INTO d VALUES ('w', 1, 1);
ALTER TABLE d DETACH PARTITION d_y CONCURRENTLY;
SELECT count(*) FROM d;
INSERT INTO d VALUES ('y', 1, 1);
DROP FOREIGN TABLE d_n;
INSERT INTO d VALUES ('n', 1, 1);
SELECT * FROM d ORDER BY c;
DROP TABLE d_r;
SELECT * FROM d;

-- What a partition on a shard must not have, or be
CREATE TABLE k (a int PRIMARY KEY, b text) PARTITION BY RANGE (a);
CREATE FOREIGN TABLE k_1 PARTITION OF k FOR VALUES FROM (0) TO (10) SERVER s1;
CREATE FOREIGN TABLE k_1 (a int NOT NULL, b text) SERVER s1;
ALTER TABLE k ATTACH PARTITION k_1 FOR VALUES FROM (0) TO (10);
CREATE TABLE k2 (a int, b text) PARTITION BY RANGE (a);
CREATE INDEX k2_b ON k2 (b);
ALTER TABLE k2 ATTACH PARTITION k_1 FOR VALUES FROM (0) TO (10);
CREATE UNIQUE INDEX k2_a ON k2 (a);
CREATE INDEX k2_a ON k2 (a);
ALTER TABLE k2 DETACH PARTITION k_1;
ALTER FOREIGN TABLE k_1 ALTER a TYPE bigint;
ALTER TABLE k2 ATTACH PARTITION k_1 FOR VALUES FROM (0) TO (10);
ALTER FOREIGN TABLE k_1 ALTER a TYPE int, ADD COLUMN more int;
ALTER TABLE k2 ATTACH PARTITION k_1 FOR VALUES FROM (0) TO (10);
CREATE FOREIGN TABLE k_p (a int) PARTITION BY RANGE (a) SERVER s1;
ALTER TABLE k2 ADD COLUMN n int DEFAULT 3;
\d k2

-- A shard comes, and the rows move by hand
\shards CREATE TABLE mv (k int PRIMARY KEY, v text)
CREATE TABLE mv (k int, v text) PARTITION BY RANGE (k);
CREATE FOREIGN TABLE mv_1 PARTITION OF mv FOR VALUES FROM (0) TO (100) SERVER s1 OPTIONS (table_name 'mv');
INSERT INTO mv SELECT g, 'v'||g FROM generate_series(1, 9) g;
BEGIN;
ALTER TABLE mv DETACH PARTITION mv_1;
CREATE FOREIGN TABLE mv_2 PARTITION OF mv FOR VALUES FROM (5) TO (100) SERVER s2 OPTIONS (table_name 'mv');
WITH moved AS (DELETE FROM mv_1 WHERE k >= 5 RETURNING *) INSERT INTO mv SELECT * FROM moved;
ALTER TABLE mv ATTACH PARTITION mv_1 FOR VALUES FROM (0) TO (5);
COMMIT;
SELECT tableoid::regclass, * FROM mv ORDER BY k;
UPDATE mv SET k = 6 WHERE k = 2;
SELECT * FROM mv WHERE k = 6;
SELECT tableoid::regclass, * FROM mv WHERE v = 'v2';
UPDATE mv SET k = 1 WHERE k = 3;
SELECT count(*) FROM mv;

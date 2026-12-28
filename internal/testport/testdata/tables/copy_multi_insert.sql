-- COPY keeps rows of all partitions together and writes them when 1000 are there or at the end
CREATE TABLE p (k int, v text, w int DEFAULT 7) PARTITION BY LIST (k);
CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1);
CREATE TABLE p2 (w int DEFAULT 8, x int, v text, k int);
ALTER TABLE p2 DROP COLUMN x;
ALTER TABLE p ATTACH PARTITION p2 FOR VALUES IN (2);
CREATE TABLE p3 PARTITION OF p FOR VALUES IN (3) PARTITION BY RANGE (w);
CREATE TABLE p3a PARTITION OF p3 FOR VALUES FROM (0) TO (10);
CREATE TABLE p3b PARTITION OF p3 DEFAULT;
CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  RAISE NOTICE '% % % (% there)', TG_WHEN, TG_TABLE_NAME, NEW, (SELECT count(*) FROM p); RETURN NEW; END $$;
CREATE TRIGGER a AFTER INSERT ON p FOR EACH ROW EXECUTE FUNCTION note();
COPY p FROM stdin;
2	a	1
1	b	2
3	c	3
2	d	4
3	e	44
1	f	6
\.
SELECT tableoid::regclass, ctid, * FROM p ORDER BY 1, 2;
-- A BEFORE trigger of one partition sees the rows before it
CREATE TRIGGER b BEFORE INSERT ON p1 FOR EACH ROW EXECUTE FUNCTION note();
COPY p (v, k) FROM stdin;
g	2
h	1
i	3
j	1
\.
SELECT tableoid::regclass, ctid, * FROM p ORDER BY 1, 2;
DROP TRIGGER a ON p;
DROP TRIGGER b ON p1;
-- Errors: constraints when a row is read, indexes when the buffers are written
ALTER TABLE p2 ADD CONSTRAINT wide CHECK (w < 100);
CREATE UNIQUE INDEX ON p1 (v);
CREATE UNIQUE INDEX ON p2 (v);
COPY p FROM stdin;
1	b	1
2	x	200
\.
COPY p FROM stdin;
2	new	1
1	b	1
2	a	1
1	n	1
\.
COPY p FROM stdin;
1	new	1
2	a	1
1	b	1
\.
COPY p FROM stdin;
1	b	1
4	b	1
\.
COPY p1 FROM stdin;
1	n1	1
1	n2	1
1	n1	1
1	zz	z
\.
COPY p1 FROM stdin;
1	n1	1
1	n2	1
1	n1	1
1	zz	1
\.
SELECT count(*) FROM p;
-- More than 1000 rows, and more than 65535 bytes
\copy (SELECT 1 + g % 3, repeat(chr(97 + g % 26), g % 150) || g, g % 90 FROM generate_series(1, 5000) g) TO 'copy_multi_insert.data'
CREATE TABLE plain (k int, v text, w int);
\copy plain FROM 'copy_multi_insert.data'
\copy p FROM 'copy_multi_insert.data'
\! rm copy_multi_insert.data
SELECT count(*), max(ctid), sum(hashtext(ctid::text || v)) FROM plain;
SELECT tableoid::regclass, count(*), max(ctid), sum(hashtext(ctid::text || v)) FROM p GROUP BY 1 ORDER BY 1;
SELECT c.relname, pg_relation_size(c.oid) FROM pg_class c WHERE relname IN ('plain', 'p1', 'p2', 'p3a', 'p3b') ORDER BY 1;
-- Fillfactor, a row wider than it leaves, wide and compressed values, NULLs
CREATE TABLE ff (a int, b text, c text) WITH (fillfactor = 20);
ALTER TABLE ff ALTER b SET STORAGE PLAIN;
\copy ff FROM PROGRAM 'for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do printf "%d\\t%0*d\\t\\\\N\\n" $i $((i * 390)) $i; done';
SELECT ctid, a, length(b), c FROM ff;
CREATE TABLE toast (a int, b text);
\copy toast FROM PROGRAM 'for i in 1 2 3 4 5 6; do printf "%d\\t" $i; seq -s " " 1 $((i * 3000)) | tr -d "\\n"; echo; done';
SELECT ctid, a, length(b), md5(b) FROM toast;
-- A row that does not fit on a page
CREATE TABLE big (a int, b text, c text);
ALTER TABLE big ALTER b SET STORAGE PLAIN, ALTER c SET STORAGE PLAIN;
\copy big FROM PROGRAM 'printf "1\\ta\\tb\\n2\\t%05000d\\t%05000d\\n3\\ta\\tb\\n" 1 2';
SELECT count(*) FROM big;
-- Savepoints, and a table made in the same transaction
BEGIN;
CREATE TABLE fresh (a int);
COPY fresh FROM stdin;
1
2
\.
SAVEPOINT s;
COPY fresh FROM stdin;
3
\.
ROLLBACK TO s;
COPY fresh FROM stdin;
4
\.
COMMIT;
SELECT ctid, * FROM fresh;
-- A foreign key of the partitioned table, and one to it
CREATE TABLE parent (id int PRIMARY KEY);
INSERT INTO parent VALUES (1), (2);
CREATE TABLE child (k int, id int REFERENCES parent) PARTITION BY LIST (k);
CREATE TABLE child1 PARTITION OF child FOR VALUES IN (1);
CREATE TABLE child2 PARTITION OF child FOR VALUES IN (2);
COPY child FROM stdin;
2	1
1	2
\.
COPY child FROM stdin;
2	9
1	8
\.
SELECT * FROM child ORDER BY 1;

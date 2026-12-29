-- The DETAIL shows a row of a partition with the columns of the table that the statement names
CREATE TABLE p (k int, v text, w int) PARTITION BY LIST (k);
CREATE TABLE p1 (w int CHECK (w < 100), x int, v text NOT NULL, k int);
ALTER TABLE p1 DROP COLUMN x;
ALTER TABLE p ATTACH PARTITION p1 FOR VALUES IN (1);
CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2);
CREATE UNIQUE INDEX ON p (k, w);
INSERT INTO p VALUES (1, 'a', 200);
INSERT INTO p VALUES (1, NULL, 2);
INSERT INTO p1 VALUES (200, 'a', 1);
INSERT INTO p1 VALUES (1, 'a', 2);
INSERT INTO p VALUES (1, 'a', 2), (2, 'b', 300), (2, NULL, 5);
UPDATE p SET w = 100 WHERE k = 1;
UPDATE p SET v = NULL WHERE k = 1;
UPDATE p SET k = 1 WHERE v = 'b';
UPDATE p SET k = 1 WHERE w = 5;
UPDATE p1 SET w = 100;
INSERT INTO p VALUES (1, NULL, 2) ON CONFLICT (k, w) DO UPDATE SET w = 7;
INSERT INTO p VALUES (1, 'c', 2) ON CONFLICT (k, w) DO UPDATE SET w = 700;
MERGE INTO p USING (VALUES (1, 900)) s (k, w) ON p.k = s.k AND p.w = s.w WHEN NOT MATCHED THEN INSERT VALUES (s.k, 'm', s.w);
MERGE INTO p USING (VALUES (1, 2)) s (k, w) ON p.k = s.k AND p.w = s.w WHEN MATCHED THEN UPDATE SET v = NULL;
COPY p FROM stdin;
1	a	200
\.
COPY p FROM stdin;
1	\N	20
\.
SELECT tableoid::regclass, * FROM p ORDER BY 1, 2, 4;
-- The constraints are checked before the conflict
CREATE TABLE c (id int PRIMARY KEY, v text NOT NULL, w int CHECK (w < 10));
INSERT INTO c VALUES (1, 'a', 1);
INSERT INTO c VALUES (1, NULL, 1) ON CONFLICT DO NOTHING;
INSERT INTO c VALUES (1, 'b', 20) ON CONFLICT (id) DO NOTHING;
INSERT INTO c VALUES (1, 'b', 20) ON CONFLICT (id) DO UPDATE SET w = 2;
INSERT INTO c VALUES (1, 'b', 2) ON CONFLICT (id) DO UPDATE SET w = 20;
INSERT INTO c VALUES (1, 'b', 2) ON CONFLICT (id) DO UPDATE SET w = excluded.w RETURNING *;

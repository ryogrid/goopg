-- UPDATE and DELETE of trees and with FROM/USING: all levels of children, errors
-- of conditions, system columns of the joined relations
\set VERBOSITY verbose
\set SHOW_CONTEXT never
CREATE TABLE gp (a int, b int);
CREATE TABLE c1 () INHERITS (gp);
CREATE TABLE c2 (c int) INHERITS (gp);
CREATE TABLE c2p (d int) INHERITS (c2);
CREATE TABLE c3 (e int) INHERITS (c1, c2p);
INSERT INTO gp VALUES (1, 1);
INSERT INTO c1 VALUES (2, 1);
INSERT INTO c2 VALUES (3, 1, 3);
INSERT INTO c2p VALUES (4, 1, 4, 4);
INSERT INTO c3 VALUES (5, 1, 5, 5, 5);
UPDATE gp SET b = 2;
SELECT tableoid::regclass, * FROM gp ORDER BY a;
UPDATE gp SET b = b + 1 WHERE a >= 4 RETURNING tableoid::regclass, *;
UPDATE ONLY c2 SET b = 9;
SELECT tableoid::regclass, * FROM gp ORDER BY a;
CREATE TABLE us (a int, b int);
INSERT INTO us VALUES (4, 40), (5, 50), (1, 10);
WITH u AS (UPDATE gp SET b = us.b FROM us WHERE us.a = gp.a RETURNING gp.tableoid::regclass AS t, us.tableoid::regclass AS f, gp.*) SELECT * FROM u ORDER BY a;
DELETE FROM gp USING us WHERE us.a = gp.a AND us.a > 4 RETURNING gp.tableoid::regclass, us.tableoid::regclass, gp.*, us.*;
MERGE INTO gp USING us ON us.a = gp.a WHEN MATCHED THEN UPDATE SET b = -us.b WHEN NOT MATCHED THEN DO NOTHING RETURNING gp.*;
DELETE FROM c2 WHERE a = 4;
DELETE FROM gp;
SELECT count(*) FROM gp;
SELECT count(*) FROM c2p;

-- errors of the join condition
CREATE TABLE r (a int, b int);
INSERT INTO r VALUES (5, 1), (6, 2), (7, 3);
INSERT INTO us VALUES (6, 60);
UPDATE r SET b = us.b FROM us WHERE us.a = r.a AND 1/(us.a-5) > 0;
DELETE FROM r USING us WHERE us.a = r.a AND 1/(us.a-5) > 0;
UPDATE r SET b = us.b FROM us WHERE 1/(us.a-r.b) > -5 AND us.a = r.a;
SELECT * FROM r ORDER BY a;
UPDATE r SET b = 1/(us.a-5) FROM us WHERE us.a = r.a;
SELECT * FROM r ORDER BY a;
-- a pair that the join does not build is not looked at
UPDATE r SET b = us.a FROM us WHERE 1/(us.a - r.a + 1) > 0 AND us.a = r.a;
SELECT * FROM r ORDER BY a;
DELETE FROM r USING us WHERE 1/(us.a - r.a + 1) > 0 AND r.a = us.a AND us.a = 6;
SELECT * FROM r ORDER BY a;

-- system columns
CREATE TABLE p (a int, b int) PARTITION BY LIST (a);
CREATE TABLE p5 PARTITION OF p FOR VALUES IN (5);
CREATE TABLE p7 PARTITION OF p FOR VALUES IN (7);
INSERT INTO p VALUES (5, 1), (7, 2);
UPDATE r SET b = 0 FROM p WHERE p.a = r.a AND p.a > 5 RETURNING r.tableoid::regclass, p.tableoid::regclass, p.*, r.*;
UPDATE r SET b = 0 FROM p WHERE p.a = r.a AND p.a = 5 RETURNING r.tableoid::regclass, p.tableoid::regclass, p.*, r.*;
UPDATE r SET b = 1 FROM p WHERE p.a = r.a AND p.tableoid = 'p7'::regclass RETURNING r.*;
UPDATE p SET b = 5 FROM r WHERE p.a = r.a AND r.tableoid = 'r'::regclass RETURNING p.tableoid::regclass, r.tableoid::regclass, p.*;
UPDATE p SET b = 6 FROM p q WHERE p.a = 5 AND q.a = 7 RETURNING p.tableoid::regclass, q.tableoid::regclass, q.a;
DELETE FROM p USING p q WHERE p.a = 5 AND q.a = 7 RETURNING p.tableoid::regclass, q.tableoid::regclass, q.a;
UPDATE r SET b = v.b FROM (VALUES (5, 50)) v(a, b) WHERE v.a = r.a RETURNING tableoid::regclass, r.*;
UPDATE r SET b = v.b FROM (SELECT 7 AS a, 70 AS b) v WHERE v.a = r.a RETURNING tableoid::regclass, r.*;
UPDATE r SET b = g FROM generate_series(5, 5) g WHERE g = r.a RETURNING tableoid::regclass, r.*;
WITH w AS (SELECT 5 AS a) UPDATE r SET b = 3 FROM w WHERE w.a = r.a RETURNING tableoid::regclass, r.*;
UPDATE r SET b = v.b FROM (VALUES (5, 50)) v(a, b) WHERE v.a = r.a RETURNING v.tableoid;
UPDATE r SET b = us.b FROM us WHERE us.a = r.a RETURNING tableoid;
UPDATE r SET b = us.b FROM us WHERE us.a = r.a RETURNING ctid;
SELECT tableoid::regclass, v.* FROM r, (VALUES (5, 50)) v(a, b) WHERE v.a = r.a;
SELECT tableoid::regclass, g FROM r, generate_series(1, 1) g WHERE a = 5;
SELECT tableoid::regclass, s.x FROM r, (SELECT 1 AS x) s WHERE a = 5;
WITH w AS MATERIALIZED (SELECT 1 AS x) SELECT tableoid::regclass, x FROM r, w WHERE a = 5;
CREATE VIEW vw AS SELECT 1 AS x;
SELECT tableoid::regclass, x FROM r, vw WHERE a = 5;
SELECT tableoid FROM (VALUES (1)) v;
SELECT v.tableoid FROM (VALUES (1)) v;
SELECT tableoid FROM generate_series(1, 1) g;
SELECT g.tableoid FROM generate_series(1, 1) g;
SELECT tableoid FROM vw;
SELECT vw.tableoid FROM vw;
SELECT w.tableoid FROM (SELECT 1 AS x) w;
WITH w AS (SELECT 1 AS x) SELECT w.tableoid FROM w;
SELECT ctid FROM r, us;
SELECT s.tableoid FROM (SELECT tableoid::regclass AS tableoid, a FROM p) s;
SELECT (SELECT tableoid::regclass FROM (VALUES (1)) v) FROM r WHERE a = 5;
-- the target's tableoid in conditions and SET; ctid of the joined relations
CREATE TABLE q (a int PRIMARY KEY, b text);
CREATE TABLE q1 () INHERITS (q);
CREATE TABLE q2 (c int) INHERITS (q1);
INSERT INTO q VALUES (1);
INSERT INTO q1 VALUES (2);
INSERT INTO q2 VALUES (3);
UPDATE q SET b = tableoid::regclass::text;
SELECT * FROM q ORDER BY a;
UPDATE q SET b = 'x' WHERE tableoid = 'q2'::regclass RETURNING *;
UPDATE q SET b = us.b || q.tableoid::regclass::text FROM (VALUES (2, 'y'), (3, 'z')) us(a, b) WHERE us.a = q.a AND q.tableoid <> 'q'::regclass RETURNING q.*;
UPDATE q SET b = q.b || o.b FROM ONLY q o WHERE o.a = q.a - 1 RETURNING q.tableoid::regclass, o.tableoid::regclass, q.*;
UPDATE p SET b = 8 WHERE tableoid = 'p5'::regclass;
UPDATE p SET b = 8 WHERE tableoid = 'p7'::regclass RETURNING tableoid::regclass, *;
MERGE INTO q USING (VALUES (1), (2), (3)) v(a) ON v.a = q.a AND q.tableoid <> 'q1'::regclass WHEN MATCHED AND q.tableoid = 'q2'::regclass THEN UPDATE SET b = 'm' || q.tableoid::regclass WHEN MATCHED THEN DELETE RETURNING merge_action(), q.tableoid::regclass, q.*;
DELETE FROM q WHERE tableoid = 'q'::regclass RETURNING *;
DELETE FROM q WHERE tableoid = 'q2'::regclass RETURNING *;
SELECT * FROM q ORDER BY a;
CREATE TABLE n1 (a int, b int);
CREATE TABLE n2 (a int, b int);
INSERT INTO n1 VALUES (0, 0), (1, 1);
INSERT INTO n2 VALUES (0, 0), (0, 0), (1, 2);
UPDATE n1 SET b = 5 FROM n2 WHERE n2.a = n1.a AND n1.a = 1 RETURNING n1.ctid, n2.ctid, n2.tableoid::regclass;
DELETE FROM n1 USING n2 WHERE n2.a = n1.a AND n2.ctid = '(0,3)' RETURNING n1.ctid, n2.ctid, n2.*;
UPDATE n1 SET b = 6 FROM n2 JOIN p ON p.a = n2.b + 5 WHERE n2.a = n1.a + 1 RETURNING n1.a, n2.ctid, p.tableoid::regclass, n2.tableoid::regclass, p.*;
UPDATE n1 SET b = 7 FROM n2 LEFT JOIN q ON q.a = n2.b + 50 WHERE n2.a = n1.a + 1 RETURNING n1.a, n2.ctid, q.tableoid, q.ctid;
INSERT INTO p VALUES (5, 5);
UPDATE n1 SET b = 8 FROM p WHERE p.a = 5 RETURNING n1.ctid, p.ctid, p.tableoid::regclass;
-- each condition is evaluated once for each row of the relation it reads
CREATE FUNCTION f(int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'f(%)', $1; RETURN $1; END $$;
CREATE FUNCTION g(int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'g(%)', $1; RETURN $1; END $$;
UPDATE n1 SET b = 9 FROM n2 WHERE f(n2.a) = 0 AND n1.a = n2.a;
DELETE FROM n1 USING n2 WHERE g(n1.a) = 1 AND n1.a = n2.a;
-- old and new, excluded
CREATE TABLE o (a int PRIMARY KEY, b int);
INSERT INTO o VALUES (1, 1);
UPDATE o SET b = 2 RETURNING old.tableoid::regclass, new.tableoid::regclass, old.ctid, new.ctid;
INSERT INTO o VALUES (1, 1) ON CONFLICT (a) DO UPDATE SET b = o.tableoid::regclass::oid::int * 0 + 5 RETURNING tableoid::regclass, *;
INSERT INTO o VALUES (1, 1) ON CONFLICT (a) DO UPDATE SET b = excluded.tableoid::int;
INSERT INTO o VALUES (1, 1) ON CONFLICT (a) DO UPDATE SET b = 5 WHERE excluded.ctid IS NULL;
CREATE VIEW ov AS SELECT * FROM o;
UPDATE ov SET b = 3 RETURNING tableoid;
-- MERGE: conditions of WHEN NOT MATCHED see the source only
CREATE TABLE wt (tid int, balance int DEFAULT -1);
CREATE TABLE ws (balance int, sid int);
INSERT INTO ws VALUES (100, 1), (200, 2);
MERGE INTO wt t USING ws s ON t.tid = s.sid WHEN NOT MATCHED AND s.balance <> 100 THEN INSERT (tid) VALUES (s.sid) RETURNING t.*;
MERGE INTO wt t USING ws s ON t.tid = s.sid WHEN NOT MATCHED AND t.balance = 100 THEN INSERT (tid) VALUES (s.sid);
MERGE INTO wt t USING ws s ON t.tid = s.sid WHEN NOT MATCHED THEN INSERT (tid) VALUES (t.tid);
MERGE INTO wt t USING ws s ON t.tid = s.sid WHEN NOT MATCHED AND s.sid = 1 AND balance = 100 THEN INSERT VALUES (sid, balance) WHEN MATCHED AND s.balance > 1 THEN UPDATE SET balance = 7;
MERGE INTO wt t USING ws s ON t.tid = s.sid AND s.sid > 1 WHEN NOT MATCHED BY SOURCE AND t.balance > 50 THEN DELETE WHEN NOT MATCHED AND s.tableoid = 'ws'::regclass THEN INSERT VALUES (9, 9);
SELECT * FROM wt ORDER BY tid;

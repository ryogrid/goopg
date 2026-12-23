# UPDATE ... FROM, DELETE ... USING, MERGE and ON CONFLICT meet a row that another
# transaction has changed: they wait, look at its newest version and check their
# condition again. Also for inheritance children, partitions and foreign keys.

setup
{
  CREATE TABLE t (a int PRIMARY KEY, b int);
  CREATE TABLE c () INHERITS (t);
  CREATE TABLE s (x int, y int);
  CREATE TABLE p (a int, b int) PARTITION BY LIST (a);
  CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1, 3);
  CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2);
  CREATE FUNCTION again(int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN UPDATE t SET b = $1 WHERE a = 1; RETURN $1; END $$;
  CREATE TABLE pk (a int PRIMARY KEY, b int);
  CREATE TABLE fk (a int REFERENCES pk ON UPDATE CASCADE ON DELETE CASCADE, b int);
  INSERT INTO t VALUES (1, 10), (2, 20);
  INSERT INTO c VALUES (3, 30);
  INSERT INTO s VALUES (1, 100), (1, 101), (2, 200), (3, 300);
  INSERT INTO p VALUES (1, 10), (2, 20);
  INSERT INTO pk VALUES (1, 1), (2, 2);
  INSERT INTO fk VALUES (1, 1);
}

teardown { DROP TABLE t, c, s, p, pk, fk; DROP FUNCTION again; }

session s1
setup { BEGIN; }
step u1 { UPDATE t SET b = b + 1; }
step k1 { UPDATE t SET a = 7 WHERE a = 1; }
step d1 { DELETE FROM t WHERE a <> 2; }
step n1 { UPDATE t SET b = 99 WHERE a = 1; }
step p1u { UPDATE p SET b = b + 1; }
step p1m { UPDATE p SET a = 2 WHERE a = 1; }
step p1d { DELETE FROM p; }
step f1 { INSERT INTO fk VALUES (2, 2); }
step f1k { UPDATE pk SET a = 5 WHERE a = 1; }
step f1u { UPDATE fk SET b = 8; }
step c1 { COMMIT; }
step r1 { ROLLBACK; }

session s2
setup { SET client_min_messages = warning; }
step b2 { BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT 1 AS one; }
step uf2 { UPDATE t SET b = t.b + s.y FROM s WHERE s.x = t.a AND t.b < 50 RETURNING *; }
step du2 { DELETE FROM t USING s WHERE s.x = t.a AND t.b < 50 RETURNING *; }
step m2 { MERGE INTO t USING (SELECT DISTINCT ON (x) * FROM s ORDER BY x, y) s ON t.a = s.x WHEN MATCHED AND t.b > 50 THEN DELETE WHEN MATCHED THEN UPDATE SET b = t.b + y WHEN NOT MATCHED THEN INSERT VALUES (x, y) WHEN NOT MATCHED BY SOURCE THEN UPDATE SET b = -1 RETURNING merge_action(), t.*; }
step o2 { INSERT INTO t VALUES (1, 5) ON CONFLICT (a) DO UPDATE SET b = t.b + excluded.b RETURNING *; }
step pu2 { UPDATE p SET b = p.b + s.y FROM s WHERE s.x = p.a AND s.y <> 101 RETURNING p.*; }
step pm2 { UPDATE p SET a = 3 - a RETURNING *; }
step pd2 { DELETE FROM p USING s WHERE s.x = p.a AND s.y <> 101 RETURNING p.*; }
step fd2 { DELETE FROM pk; }
step fk2 { UPDATE pk SET a = a + 10; }
step fi2 { INSERT INTO fk VALUES (1, 3); }
step w2 { WITH w AS (UPDATE t SET b = b + 1000 WHERE a = 1 RETURNING *) UPDATE t SET b = w.b + 1 FROM w WHERE t.a < 3 RETURNING *; }
step w2f { WITH w AS (UPDATE t SET b = b + 1000 WHERE a = 1 RETURNING *, again(5)) DELETE FROM t USING w WHERE t.a < 3 RETURNING *; }
step w2d { WITH w AS (DELETE FROM t WHERE a = 1 RETURNING *) UPDATE t SET b = w.b + 1 FROM w WHERE t.a < 3 RETURNING *; }
step t2 { UPDATE t SET b = b * 2 WHERE ctid = '(0,1)' RETURNING *; }
step c2 { COMMIT; }
step sel { SELECT tableoid::regclass, * FROM t ORDER BY a, b; }
step psel { SELECT tableoid::regclass, * FROM p ORDER BY a, b; }
step fsel { SELECT pk.a, fk.a AS fa, fk.b FROM pk FULL JOIN fk USING (a) ORDER BY 1, 2, 3; }

permutation u1 uf2 c1 sel
permutation u1 uf2 r1 sel
permutation k1 uf2 c1 sel
permutation n1 uf2 c1 sel
permutation d1 uf2 c1 sel
permutation u1 du2 c1 sel
permutation n1 du2 c1 sel
permutation d1 du2 c1 sel
permutation u1 m2 c1 sel
permutation n1 m2 c1 sel
permutation k1 m2 c1 sel
permutation d1 m2 c1 sel
permutation u1 o2 c1 sel
permutation k1 o2 c1 sel
permutation d1 o2 c1 sel
permutation b2 u1 uf2 c1 c2 sel
permutation b2 d1 du2 c1 c2 sel
permutation b2 u1 m2 c1 c2 sel
permutation p1u pu2 c1 psel
permutation p1m pu2 c1 psel
permutation p1d pu2 c1 psel
permutation p1u pm2 c1 psel
permutation p1m pm2 c1 psel
permutation p1u pd2 c1 psel
permutation p1m pd2 c1 psel
permutation f1 fd2 c1 fsel
permutation f1 fk2 c1 fsel
permutation f1 fk2 r1 fsel
permutation f1k fi2 c1 fsel
permutation f1k fi2 r1 fsel
permutation f1u fk2 c1 fsel
permutation f1u fd2 c1 fsel
permutation u1 w2 c1 sel
permutation u1 w2f c1 sel
permutation u1 w2d c1 sel
permutation u1 t2 c1 sel
permutation u1 t2 r1 sel

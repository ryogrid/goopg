# Those that write or lock a row while a subtransaction of another transaction holds
# it, or has a row with the same key.

setup
{
CREATE TABLE sp (id int PRIMARY KEY, n int);
CREATE TABLE sc (id int PRIMARY KEY, p int REFERENCES sp ON DELETE CASCADE);
INSERT INTO sp SELECT g, 0 FROM generate_series(1, 5) g;
INSERT INTO sc VALUES (5, 5);
}
teardown { DROP TABLE sc, sp; }

session w
step wb { BEGIN; }
step wu { UPDATE sp SET n = 1 WHERE id = 1; }
step wsp { SAVEPOINT a; }
step wupd { UPDATE sp SET n = 7 WHERE id = 2; }
step wdel { DELETE FROM sp WHERE id = 3; }
step wins { INSERT INTO sp VALUES (9, 9); }
step wchild { INSERT INTO sc VALUES (4, 4); }
step wlock { SELECT id FROM sp WHERE id = 2 FOR UPDATE; }
step wrel { RELEASE a; }
step wrb { ROLLBACK TO a; }
step wc { COMMIT; }
step wr { ROLLBACK; }

session o
setup { SET enable_seqscan = off; SET enable_bitmapscan = off; }
step bump { SELECT pg_current_xact_id() IS NOT NULL AS bump; }
step upd { UPDATE sp SET n = n + 100 WHERE id = 2 RETURNING id, n; }
step updall { UPDATE sp SET n = n + 100 RETURNING id, n; }
step upd3 { UPDATE sp SET n = n + 100 WHERE id = 3 RETURNING id, n; }
step del { DELETE FROM sp WHERE id = 2 RETURNING id, n; }
step delp { DELETE FROM sp WHERE id = 4 RETURNING id, n; }
step ins { INSERT INTO sp VALUES (9, 100); }
step ins3 { INSERT INTO sp VALUES (3, 100); }
step dn { INSERT INTO sp VALUES (9, 100) ON CONFLICT DO NOTHING RETURNING id, n; }
step du { INSERT INTO sp VALUES (9, 100) ON CONFLICT (id) DO UPDATE SET n = sp.n + excluded.n RETURNING id, n; }
step du2 { INSERT INTO sp VALUES (2, 100) ON CONFLICT (id) DO UPDATE SET n = sp.n + excluded.n RETURNING id, n; }
step du3 { INSERT INTO sp VALUES (3, 100) ON CONFLICT (id) DO UPDATE SET n = sp.n + excluded.n RETURNING id, n; }
step mrg { MERGE INTO sp USING (VALUES (2), (3), (9)) v (i) ON id = i WHEN MATCHED THEN UPDATE SET n = n + 100 WHEN NOT MATCHED THEN INSERT VALUES (i, 100) RETURNING merge_action(), id, n; }
step lck { SELECT * FROM sp WHERE id = 2 FOR UPDATE; }
step lcks { SELECT * FROM sp WHERE id = 2 FOR KEY SHARE; }
step lck3 { SELECT * FROM sp WHERE id = 3 FOR KEY SHARE; }
step skip { SELECT * FROM sp ORDER BY id FOR UPDATE SKIP LOCKED; }
step nowait { SELECT * FROM sp WHERE id = 2 FOR UPDATE NOWAIT; }
step fk { INSERT INTO sc VALUES (3, 3); }
step fk9 { INSERT INTO sc VALUES (9, 9); }
step rrb { BEGIN ISOLATION LEVEL REPEATABLE READ; }
step rrs { SELECT count(*) FROM sc; }
step oc { COMMIT; }

session r
step r { SELECT * FROM sp ORDER BY id; }
step ri { SET enable_seqscan = off; SELECT * FROM sp WHERE id > 0 ORDER BY id; }
step rc { SELECT * FROM sc ORDER BY id; }

permutation wb wu wsp wupd wdel wins bump upd wc r ri rc
permutation wb wu wsp wupd wdel wins bump upd wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump upd wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump updall wc r ri rc
permutation wb wu wsp wupd wdel wins bump updall wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump updall wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump upd3 wc r ri rc
permutation wb wu wsp wupd wdel wins bump upd3 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump upd3 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump del wc r ri rc
permutation wb wu wsp wupd wdel wins bump del wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump del wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump ins wc r ri rc
permutation wb wu wsp wupd wdel wins bump ins wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump ins wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump ins3 wc r ri rc
permutation wb wu wsp wupd wdel wins bump ins3 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump ins3 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump dn wc r ri rc
permutation wb wu wsp wupd wdel wins bump dn wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump dn wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump du wc r ri rc
permutation wb wu wsp wupd wdel wins bump du wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump du wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump du2 wc r ri rc
permutation wb wu wsp wupd wdel wins bump du2 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump du2 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump du3 wc r ri rc
permutation wb wu wsp wupd wdel wins bump du3 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump du3 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump mrg wc r ri rc
permutation wb wu wsp wupd wdel wins bump mrg wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump mrg wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump lck wc r ri rc
permutation wb wu wsp wupd wdel wins bump lck wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump lck wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump lcks wc r ri rc
permutation wb wu wsp wupd wdel wins bump lcks wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump lcks wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump lck3 wc r ri rc
permutation wb wu wsp wupd wdel wins bump lck3 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump lck3 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump fk wc r ri rc
permutation wb wu wsp wupd wdel wins bump fk wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump fk wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump fk9 wc r ri rc
permutation wb wu wsp wupd wdel wins bump fk9 wrb wc r ri rc
permutation wb wu wsp wupd wdel wins bump fk9 wrel wr r ri rc
permutation wb wu wsp wupd wdel wins bump skip wrel skip wc skip r
permutation wb wu wsp wupd wdel wins bump wrb skip wc r
permutation wb wu wsp wupd wdel wins bump nowait wrel nowait wc nowait r
permutation wb wu wsp wupd wdel wins bump wrb nowait wc r
permutation wb wsp wlock bump skip wrb skip wc
permutation wb wsp wlock bump upd wrb wc r
permutation wb wsp wlock wupd bump upd wc r
permutation wb wsp wchild bump delp wc r rc
permutation wb wsp wchild bump delp wrb wc r rc
permutation wb wsp wchild bump delp wrel wr r rc
# in REPEATABLE READ
permutation rrb rrs wb wsp wupd wdel wins upd wc oc r
permutation rrb rrs wb wsp wupd wdel wins upd wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins upd3 wc oc r
permutation rrb rrs wb wsp wupd wdel wins upd3 wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins dn wc oc r
permutation rrb rrs wb wsp wupd wdel wins dn wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins du wc oc r
permutation rrb rrs wb wsp wupd wdel wins du wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins ins wc oc r
permutation rrb rrs wb wsp wupd wdel wins ins wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins fk wc oc r
permutation rrb rrs wb wsp wupd wdel wins fk wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins lck wc oc r
permutation rrb rrs wb wsp wupd wdel wins lck wrb wc oc r
permutation rrb rrs wb wsp wupd wdel wins lck3 wc oc r
permutation rrb rrs wb wsp wupd wdel wins lck3 wrb wc oc r

# The check of an insertion into a unique index against rows that another transaction
# wrote in a savepoint or in a block with EXCEPTION, and against those of failed
# statements, which stay in the heap.

setup
{
CREATE TABLE us (id int PRIMARY KEY, k int UNIQUE, n int);
CREATE TABLE ud (id int, d int UNIQUE DEFERRABLE INITIALLY DEFERRED);
CREATE TABLE un (a int, b int, UNIQUE NULLS NOT DISTINCT (a, b));
INSERT INTO us VALUES (1, 1, 0), (2, 2, 0);
CREATE FUNCTION caught(int, fail boolean) RETURNS text LANGUAGE plpgsql AS $$
BEGIN
  BEGIN
    INSERT INTO us VALUES ($1, $1, -1);
    IF fail THEN RAISE division_by_zero; END IF;
  EXCEPTION WHEN division_by_zero OR unique_violation THEN RETURN sqlstate;
  END;
  RETURN 'inserted';
END $$;
}
teardown { DROP FUNCTION caught; DROP TABLE us, ud, un; }

session w
step wb { BEGIN; }
step wsp { SAVEPOINT a; }
step wsp2 { SAVEPOINT b; }
step wi { INSERT INTO us VALUES (9, 9, 9); INSERT INTO ud VALUES (9, 9); }
step wk { UPDATE us SET k = 9 WHERE id = 1; }
step wh { UPDATE us SET n = 5 WHERE id = 2; }
step wd { DELETE FROM us WHERE id = 2; }
step wn { INSERT INTO un VALUES (1, NULL); }
step wf { INSERT INTO us VALUES (9, 1, 9); }
step wcf { SELECT caught(9, true); }
step wcs { SELECT caught(9, false); }
step wcd { SELECT caught(1, false); }
step wrel { RELEASE a; }
step wrb { ROLLBACK TO a; }
step wrb2 { ROLLBACK TO b; }
step wc { COMMIT; }
step wr { ROLLBACK; }

session o
step ob { BEGIN; }
step osp { INSERT INTO un VALUES (0, 0); SAVEPOINT x; }
step oi { INSERT INTO us VALUES (9, 90, 1); }
step ok { INSERT INTO us VALUES (90, 9, 1); }
step od { INSERT INTO ud VALUES (90, 9); }
step oi2 { INSERT INTO us VALUES (2, 90, 1); }
step ok2 { INSERT INTO us VALUES (90, 2, 1); }
step ok1 { INSERT INTO us VALUES (90, 1, 1); }
step oup { UPDATE us SET k = 9 WHERE id = 2; }
step on { INSERT INTO un VALUES (1, NULL); }
step oca { SELECT caught(9, false); }
step odn { INSERT INTO us VALUES (9, 90, 1) ON CONFLICT DO NOTHING RETURNING *; }
step odu { INSERT INTO us VALUES (9, 90, 1) ON CONFLICT (id) DO UPDATE SET n = us.n + 100 RETURNING *; }
step oduk { INSERT INTO us VALUES (90, 9, 1) ON CONFLICT (k) DO UPDATE SET n = us.n + 100 RETURNING *; }
step odu2 { INSERT INTO us VALUES (2, 90, 1) ON CONFLICT (id) DO UPDATE SET n = us.n + 100 RETURNING *; }
step odnn { INSERT INTO un VALUES (1, NULL) ON CONFLICT DO NOTHING RETURNING *; }
step orb { ROLLBACK TO x; }
step oc { COMMIT; }

session r
step r { SELECT * FROM us ORDER BY id; }
step ri { SET enable_seqscan = off; SELECT * FROM us WHERE k > 0 ORDER BY k; RESET enable_seqscan; }
step rd { SELECT * FROM ud ORDER BY id; }
step rn { SELECT * FROM un ORDER BY a; }

permutation wb wsp wi oi wc r ri
permutation wb wsp wi oi wrb wc r ri
permutation wb wsp wi oi wrel wc r ri
permutation wb wsp wi oi wrel wr r ri
permutation wb wsp wi oi wr r ri
permutation wb wsp wi ok wc r ri
permutation wb wsp wi ok wrb wc r ri
permutation wb wsp wi ok wrel wc r ri
permutation wb wsp wi ok wrel wr r ri
permutation wb wsp wi ok wr r ri
permutation wb wsp wi od wc rd
permutation wb wsp wi od wrb wc rd
permutation wb wsp wi od wrel wc rd
permutation wb wsp wi od wrel wr rd
permutation wb wsp wi od wr rd
permutation wb wsp wi odn wc r ri
permutation wb wsp wi odn wrb wc r ri
permutation wb wsp wi odn wrel wc r ri
permutation wb wsp wi odn wrel wr r ri
permutation wb wsp wi odn wr r ri
permutation wb wsp wi odu wc r ri
permutation wb wsp wi odu wrb wc r ri
permutation wb wsp wi odu wrel wc r ri
permutation wb wsp wi odu wrel wr r ri
permutation wb wsp wi odu wr r ri
permutation wb wsp wi oduk wc r ri
permutation wb wsp wi oduk wrb wc r ri
permutation wb wsp wi oduk wrel wc r ri
permutation wb wsp wi oduk wrel wr r ri
permutation wb wsp wi oduk wr r ri
permutation wb wsp wi oca wc r ri
permutation wb wsp wi oca wrb wc r ri
permutation wb wsp wi oca wrel wc r ri
permutation wb wsp wi oca wrel wr r ri
permutation wb wsp wi oca wr r ri
permutation wb wsp wi oup wc r ri
permutation wb wsp wi oup wrb wc r ri
permutation wb wsp wi oup wrel wc r ri
permutation wb wsp wi oup wrel wr r ri
permutation wb wsp wi oup wr r ri
permutation wb wsp wk ok wc r ri
permutation wb wsp wk ok wrb wc r ri
permutation wb wsp wk ok wrel wc r ri
permutation wb wsp wk ok wrel wr r ri
permutation wb wsp wk ok1 wc r ri
permutation wb wsp wk ok1 wrb wc r ri
permutation wb wsp wk ok1 wrel wc r ri
permutation wb wsp wk ok1 wrel wr r ri
permutation wb wsp wk oduk wc r ri
permutation wb wsp wk oduk wrb wc r ri
permutation wb wsp wk oduk wrel wc r ri
permutation wb wsp wk oduk wrel wr r ri
permutation wb wsp wk oup wc r ri
permutation wb wsp wk oup wrb wc r ri
permutation wb wsp wk oup wrel wc r ri
permutation wb wsp wk oup wrel wr r ri
permutation wb wsp wh oi2 wc r ri
permutation wb wsp wh oi2 wrb wc r ri
permutation wb wsp wh oi2 wrel wc r ri
permutation wb wsp wh oi2 wrel wr r ri
permutation wb wsp wh ok2 wc r ri
permutation wb wsp wh ok2 wrb wc r ri
permutation wb wsp wh ok2 wrel wc r ri
permutation wb wsp wh ok2 wrel wr r ri
permutation wb wsp wh odu2 wc r ri
permutation wb wsp wh odu2 wrb wc r ri
permutation wb wsp wh odu2 wrel wc r ri
permutation wb wsp wh odu2 wrel wr r ri
permutation wb wsp wd oi2 wc r ri
permutation wb wsp wd oi2 wrb wc r ri
permutation wb wsp wd oi2 wrel wc r ri
permutation wb wsp wd oi2 wrel wr r ri
permutation wb wsp wd ok2 wc r ri
permutation wb wsp wd ok2 wrb wc r ri
permutation wb wsp wd ok2 wrel wc r ri
permutation wb wsp wd ok2 wrel wr r ri
permutation wb wsp wd odu2 wc r ri
permutation wb wsp wd odu2 wrb wc r ri
permutation wb wsp wd odu2 wrel wc r ri
permutation wb wsp wd odu2 wrel wr r ri
permutation wb wsp wn on wc rn
permutation wb wsp wn on wrb wc rn
permutation wb wsp wn on wrel wc rn
permutation wb wsp wn on wrel wr rn
permutation wb wsp wn odnn wc rn
permutation wb wsp wn odnn wrb wc rn
permutation wb wsp wn odnn wrel wc rn
permutation wb wsp wn odnn wrel wr rn
permutation wb wsp wsp2 wi oi wrb2 wc r ri
permutation wb wsp wi wsp2 wh odu wrb2 wc r ri
permutation wb wsp wsp2 wi oi wrb wc r ri
permutation wb wsp wi wsp2 wh odu wrb wc r ri
permutation wb wsp wsp2 wi oi wrel wc r ri
permutation wb wsp wi wsp2 wh odu wrel wc r ri
permutation wb wsp wf oi wrb wc r ri
permutation wb wsp wf oi wr r ri
permutation wf oi r ri
permutation wb wcf oi wc r ri
permutation wb wcs oi wc r ri
permutation wb wcs oi wr r ri
permutation wcf oi r ri
permutation wb wsp wf ok wrb wc r ri
permutation wb wsp wf ok wr r ri
permutation wf ok r ri
permutation wb wcf ok wc r ri
permutation wb wcs ok wc r ri
permutation wb wcs ok wr r ri
permutation wcf ok r ri
permutation wb wsp wf odn wrb wc r ri
permutation wb wsp wf odn wr r ri
permutation wf odn r ri
permutation wb wcf odn wc r ri
permutation wb wcs odn wc r ri
permutation wb wcs odn wr r ri
permutation wcf odn r ri
permutation wb wsp wf odu wrb wc r ri
permutation wb wsp wf odu wr r ri
permutation wf odu r ri
permutation wb wcf odu wc r ri
permutation wb wcs odu wc r ri
permutation wb wcs odu wr r ri
permutation wcf odu r ri
permutation wb wsp wf oduk wrb wc r ri
permutation wb wsp wf oduk wr r ri
permutation wf oduk r ri
permutation wb wcf oduk wc r ri
permutation wb wcs oduk wc r ri
permutation wb wcs oduk wr r ri
permutation wcf oduk r ri
permutation wb wsp wf oca wrb wc r ri
permutation wb wsp wf oca wr r ri
permutation wf oca r ri
permutation wb wcf oca wc r ri
permutation wb wcs oca wc r ri
permutation wb wcs oca wr r ri
permutation wcf oca r ri
permutation wb wcd oi ok1 wc r ri
permutation wb wsp wf wrb wi oi wc r ri
permutation wb wsp wi wrb wi oi wc r ri
permutation wb wsp wi wrb oi wi wc r ri
permutation ob osp wb wsp wi oi wc orb oc r ri
permutation ob osp wb wsp wi oi wrb wc orb oc r ri
permutation ob osp wb wsp wi oi wrel wc orb oc r ri
permutation ob osp wb wsp wi oi wrel wr orb oc r ri
permutation ob osp wb wsp wi oi wrel wr oc r ri
permutation ob osp wb wsp wi ok wc orb oc r ri
permutation ob osp wb wsp wi ok wrb wc orb oc r ri
permutation ob osp wb wsp wi ok wrel wc orb oc r ri
permutation ob osp wb wsp wi ok wrel wr orb oc r ri
permutation ob osp wb wsp wi ok wrel wr oc r ri
permutation ob osp wb wsp wi odu wc orb oc r ri
permutation ob osp wb wsp wi odu wrb wc orb oc r ri
permutation ob osp wb wsp wi odu wrel wc orb oc r ri
permutation ob osp wb wsp wi odu wrel wr orb oc r ri
permutation ob osp wb wsp wi odu wrel wr oc r ri
permutation ob osp wb wsp wi oca wc orb oc r ri
permutation ob osp wb wsp wi oca wrb wc orb oc r ri
permutation ob osp wb wsp wi oca wrel wc orb oc r ri
permutation ob osp wb wsp wi oca wrel wr orb oc r ri
permutation ob osp wb wsp wi oca wrel wr oc r ri
permutation wb wf oi wr r ri
permutation wb wf ok wr r ri
permutation wb wf odn wr r ri
permutation wb wf odu wr r ri
permutation wb wf oduk wr r ri
permutation wb wf oca wr r ri
permutation wb wh wf odu2 wr r ri
permutation wb wsp wh wf odu2 wrb wc r ri
permutation wb wh wsp wf odu2 wrb wc r ri
permutation wb wsp wh wrel wsp wf odu2 wrb wc r ri
permutation wb wd wf oi2 wc r ri
permutation wb wsp wi wrel wf oi wc r ri
permutation wb wsp wsp2 wi wf oi wrb2 wrb wc r ri

# What the other sessions see of a transaction with subtransactions, by each kind of
# scan. A subtransaction has an xid of its own, which no snapshot has while it is open.

setup
{
CREATE TABLE sx (id int PRIMARY KEY, n int) WITH (fillfactor = 50);
INSERT INTO sx SELECT g, 0 FROM generate_series(1, 600) g;
CREATE FUNCTION sx_block(fails bool) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  UPDATE sx SET n = 1 WHERE id = 1;
  BEGIN
    UPDATE sx SET n = 7 WHERE id = 2; DELETE FROM sx WHERE id = 3;
    UPDATE sx SET id = 604 WHERE id = 4; INSERT INTO sx VALUES (610, 10);
    IF fails THEN RAISE EXCEPTION 'back'; END IF;
  EXCEPTION WHEN raise_exception THEN NULL;
  END;
END $$;
CREATE FUNCTION sx_deep(depth int) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  UPDATE sx SET n = n + 1 WHERE id = depth;
  IF depth > 0 THEN PERFORM sx_deep(depth - 1); END IF;
EXCEPTION WHEN raise_exception THEN NULL;
END $$;
}
setup { VACUUM ANALYZE sx; }

teardown { DROP TABLE sx; DROP FUNCTION sx_block, sx_deep; }

session w
step wb { BEGIN; }
step wu { UPDATE sx SET n = 1 WHERE id = 1; }
step wsp { SAVEPOINT a; }
step w1 { UPDATE sx SET n = 7 WHERE id = 2; }
step w2 { DELETE FROM sx WHERE id = 3; }
step w3 { UPDATE sx SET id = 604 WHERE id = 4; }
step w4 { INSERT INTO sx VALUES (610, 10); }
step wdo { SELECT sx_block(false); }
step wdofail { SELECT sx_block(true); }
step wdeep { SELECT sx_deep(80); }
step wrel { RELEASE a; }
step wrb { ROLLBACK TO a; }
step wc { COMMIT; }
step wr { ROLLBACK; }
step wprep { PREPARE TRANSACTION 'sx'; }
step wcp { COMMIT PREPARED 'sx'; }

# the xid counter goes on, so that the subtransaction is no future one
session other
step bump { SELECT pg_current_xact_id() IS NOT NULL AS bump; }

session seq
setup { SET enable_indexscan=off; SET enable_bitmapscan=off; SET enable_indexonlyscan=off; }
step seq { SELECT id, n FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }

session idx
setup { SET enable_seqscan=off; SET enable_bitmapscan=off; SET enable_indexonlyscan=off; }
step idx { SELECT id, n FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }

session bmp
setup { SET enable_seqscan=off; SET enable_indexscan=off; SET enable_indexonlyscan=off; }
step bmp { SELECT id, n FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }

session ios
setup { SET enable_seqscan=off; SET enable_bitmapscan=off; }
step ios { SELECT id FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }

session par
setup { SET min_parallel_table_scan_size=0; SET parallel_setup_cost=0; SET parallel_tuple_cost=0; SET max_parallel_workers_per_gather=2; SET enable_indexscan=off; SET enable_bitmapscan=off; SET enable_indexonlyscan=off; }
step par { SELECT count(*), sum(n), sum(id) FROM sx; }

session tid
step tid { SELECT id, n FROM sx WHERE ctid >= '(0,1)' AND ctid < '(1000,1)' AND (id < 5 OR id > 600) ORDER BY id; }
step tids { SELECT id, n FROM sx WHERE ctid = ANY (ARRAY(SELECT ('(' || b || ',' || l || ')')::tid FROM generate_series(0, 6) b, generate_series(1, 230) l)) AND (id < 5 OR id > 600) ORDER BY id; }

# snapshots that are older than the end of the transaction
session old
setup { SET enable_seqscan=off; SET enable_bitmapscan=off; SET enable_indexonlyscan=off; }
step ob { BEGIN ISOLATION LEVEL REPEATABLE READ; }
step oi { SELECT id, n FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }
step oseq { SET enable_seqscan=on; SET enable_indexscan=off; SELECT id, n FROM sx WHERE id IN (1, 2, 3, 4, 604, 610) ORDER BY id; }
step oc { COMMIT; }

session vac
step vac { VACUUM sx; }
step ana { ANALYZE sx; }
step tuples { SELECT reltuples FROM pg_class WHERE relname = 'sx'; }

# an open savepoint, one released, and both ends
permutation wb wu wsp w1 w2 w3 w4 bump seq idx bmp ios par tid tids wrel seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
permutation wb wu wsp w1 w2 w3 w4 bump seq idx bmp ios par tid tids wrb bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
permutation wb wu wsp w1 w2 w3 w4 bump wrel wr seq idx bmp ios par tid tids
# nothing written before the savepoint
permutation wb wsp w1 w2 w3 w4 bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
permutation wb wsp w1 w2 w3 w4 bump wrb seq idx bmp ios par tid tids wu bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
# blocks with EXCEPTION
permutation wb wdo bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
permutation wb wdofail bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
# more subtransactions than a backend lists
permutation wb wdeep bump seq idx bmp ios par tid tids wc seq idx bmp ios par tid tids
# old snapshots, also when the others have set hint bits
permutation wb wu wsp w1 w2 w3 w4 bump ob oi wrel wc seq idx vac oi oseq oc oi
permutation wb wsp w1 w2 w3 w4 bump ob oi wrb wu wc seq idx vac oi oseq oc oi
# VACUUM and ANALYZE while it is open
permutation wb wsp w1 w2 w3 w4 bump vac ana tuples seq idx bmp ios par tid tids wc vac seq idx bmp ios par tid tids
permutation wb wsp w1 w2 w3 w4 bump vac wrb vac seq idx bmp ios par tid tids wc vac seq idx bmp ios par tid tids
# a prepared transaction
permutation wb wu wsp w1 w2 w3 w4 wprep bump seq idx bmp ios par tid tids vac wcp seq idx bmp ios par tid tids

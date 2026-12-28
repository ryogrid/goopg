# SERIALIZABLE: what a subtransaction writes is written by its transaction.

setup
{
CREATE TABLE ss (id int PRIMARY KEY, n int);
INSERT INTO ss VALUES (1, 0), (2, 0);
}
teardown { DROP TABLE ss; }

session a
step ab { BEGIN ISOLATION LEVEL SERIALIZABLE; }
step ar { SELECT sum(n) FROM ss; }
step asp { SAVEPOINT s; }
step aw { UPDATE ss SET n = 1 WHERE id = 1; }
step ai { INSERT INTO ss VALUES (3, 1); }
step arel { RELEASE s; }
step arb { ROLLBACK TO s; }
step ac { COMMIT; }

session b
step bb { BEGIN ISOLATION LEVEL SERIALIZABLE; }
step br { SELECT sum(n) FROM ss; }
step bri { SET LOCAL enable_seqscan = off; SELECT n FROM ss WHERE id = 1; }
step bsp { SAVEPOINT s; }
step bw { UPDATE ss SET n = 1 WHERE id = 2; }
step bc { COMMIT; }

session r
step r { SELECT * FROM ss ORDER BY id; }

permutation ab ar asp aw bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp aw ac bc r
permutation ab ar bb bsp bw asp aw ac br bc r
permutation ab ar asp aw bb br bw bc ac r
permutation ab bb ar br bw asp aw ac bc r
permutation ab ar bb bw asp aw ac br bc r
permutation ab ar asp aw bb bri bsp bw bc ac r
permutation ab bb ar bri bsp bw asp aw ac bc r
permutation ab ar bb bsp bw asp aw ac bri bc r
permutation ab ar asp aw bb bri bw bc ac r
permutation ab bb ar bri bw asp aw ac bc r
permutation ab ar bb bw asp aw ac bri bc r
permutation ab ar asp aw arel bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp aw arel ac bc r
permutation ab ar bb bsp bw asp aw arel ac br bc r
permutation ab ar asp aw arel bb br bw bc ac r
permutation ab bb ar br bw asp aw arel ac bc r
permutation ab ar bb bw asp aw arel ac br bc r
permutation ab ar asp aw arel bb bri bsp bw bc ac r
permutation ab bb ar bri bsp bw asp aw arel ac bc r
permutation ab ar bb bsp bw asp aw arel ac bri bc r
permutation ab ar asp aw arel bb bri bw bc ac r
permutation ab bb ar bri bw asp aw arel ac bc r
permutation ab ar bb bw asp aw arel ac bri bc r
permutation ab ar asp aw arb bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp aw arb ac bc r
permutation ab ar bb bsp bw asp aw arb ac br bc r
permutation ab ar asp aw arb bb br bw bc ac r
permutation ab bb ar br bw asp aw arb ac bc r
permutation ab ar bb bw asp aw arb ac br bc r
permutation ab ar asp aw arb bb bri bsp bw bc ac r
permutation ab bb ar bri bsp bw asp aw arb ac bc r
permutation ab ar bb bsp bw asp aw arb ac bri bc r
permutation ab ar asp aw arb bb bri bw bc ac r
permutation ab bb ar bri bw asp aw arb ac bc r
permutation ab ar bb bw asp aw arb ac bri bc r
permutation ab ar asp ai bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp ai ac bc r
permutation ab ar bb bsp bw asp ai ac br bc r
permutation ab ar asp ai bb br bw bc ac r
permutation ab bb ar br bw asp ai ac bc r
permutation ab ar bb bw asp ai ac br bc r
permutation ab ar asp ai arel bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp ai arel ac bc r
permutation ab ar bb bsp bw asp ai arel ac br bc r
permutation ab ar asp ai arel bb br bw bc ac r
permutation ab bb ar br bw asp ai arel ac bc r
permutation ab ar bb bw asp ai arel ac br bc r
permutation ab ar asp ai arb bb br bsp bw bc ac r
permutation ab bb ar br bsp bw asp ai arb ac bc r
permutation ab ar asp ai arb bb br bw bc ac r
permutation ab bb ar br bw asp ai arb ac bc r

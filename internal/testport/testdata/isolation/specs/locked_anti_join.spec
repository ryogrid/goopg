# SELECT FOR UPDATE and UPDATE over an outer join that IS NULL makes an anti
# join, whose outer row another session changes: the join is not checked again.

setup
{
 CREATE TABLE aj_l (a int, b text);
 CREATE TABLE aj_r (id int, c text);
 INSERT INTO aj_l SELECT i, 'x' FROM generate_series(1, 4) i;
 INSERT INTO aj_r SELECT i % 2 + 1, 'y' FROM generate_series(1, 100) i;
 CREATE INDEX ON aj_r (id);
 ANALYZE aj_l, aj_r;
}

teardown { DROP TABLE aj_l, aj_r; }

session s1
setup		{ BEGIN; }
step u2		{ UPDATE aj_l SET a = 2, b = 'moved' WHERE a = 3; }
step ub		{ UPDATE aj_l SET b = 'new' WHERE a = 3; }
step d		{ DELETE FROM aj_l WHERE a = 3; }
step c1		{ COMMIT; }

session s2
setup		{ BEGIN; }
step hj		{ SET LOCAL enable_mergejoin = off; SET LOCAL enable_nestloop = off; }
step mj		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_nestloop = off; }
step nl		{ SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; }
step ix		{ SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; }
step lj		{ SELECT * FROM aj_l LEFT JOIN aj_r ON a = id WHERE id IS NULL ORDER BY a FOR UPDATE OF aj_l; }
step rj		{ SELECT aj_r.*, a, b FROM aj_r RIGHT JOIN aj_l ON a = id AND c > 'x' WHERE id IS NULL ORDER BY a FOR UPDATE OF aj_l; }
step up		{ UPDATE aj_l SET b = aj_l.b || coalesce(c, '-') FROM aj_l x LEFT JOIN aj_r ON x.a = id WHERE id IS NULL AND aj_l.a = x.a; }
step r		{ SELECT * FROM aj_l ORDER BY a, b; }
step c2		{ COMMIT; }

permutation u2 lj c1 c2
permutation ub lj c1 c2
permutation d lj c1 c2
permutation hj u2 lj c1 c2
permutation mj u2 lj c1 c2
permutation nl u2 lj c1 c2
permutation nl ix u2 lj c1 c2
permutation u2 rj c1 c2
permutation hj u2 rj c1 c2
permutation mj ub rj c1 c2
permutation nl u2 rj c1 c2
permutation ub up c1 r c2
permutation u2 up c1 r c2
permutation nl ix ub up c1 r c2

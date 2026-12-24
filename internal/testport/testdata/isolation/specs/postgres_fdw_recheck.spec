# Rows that were updated while a FOR UPDATE query with foreign tables waited for
# them: what contrib/postgres_fdw/specs/eval_plan_qual.spec leaves out. The
# expected output is PostgreSQL 18's.

setup
{
    DO $d$
        BEGIN
            EXECUTE $$CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw
                OPTIONS (dbname '$$||current_database()||$$',
                         port '$$||current_setting('port')||$$',
                         use_remote_estimate 'true'
                )$$;
        END;
    $d$;
    CREATE USER MAPPING FOR PUBLIC SERVER loopback;

    CREATE TABLE l (i int, v text);
    CREATE TABLE m (i int, w text);
    CREATE TABLE t (i int, v text);
    CREATE TABLE u (i int, v text);
    CREATE FOREIGN TABLE ft (i int, v text) SERVER loopback OPTIONS (table_name 't');
    CREATE FOREIGN TABLE fu (i int, v text) SERVER loopback OPTIONS (table_name 'u');
    INSERT INTO l VALUES (1, 'one');
    INSERT INTO m VALUES (1, 'uno');
    INSERT INTO t VALUES (1, 't1'), (2, NULL);
    INSERT INTO u VALUES (1, 'u1'), (2, 'u2');
    ANALYZE l, m, t, u;
}

teardown
{
    DROP TABLE l, m, t, u;
    DROP SERVER loopback CASCADE;
}

session s0
setup { BEGIN ISOLATION LEVEL READ COMMITTED; }
step s0_v { UPDATE l SET v = 'new'; }
step s0_i { UPDATE l SET i = 2; }
step s0_m { UPDATE m SET w = 'dos'; }
step s0_mi { UPDATE m SET i = 7; }
step s0_del { DELETE FROM l; }
step s0_commit { COMMIT; }

session s1
setup { BEGIN ISOLATION LEVEL READ COMMITTED; }
# the target list is computed from the new row
step s1_expr { SELECT l.i + 10 AS n, upper(l.v), ft.v FROM l, ft WHERE l.i <= ft.i AND ft.i = 1 FOR UPDATE OF l; }
# a row that still matches keeps the row of the foreign table
step s1_whole { SELECT l, ft FROM l, ft WHERE l.i <> ft.i + 5 AND ft.i = 2 FOR UPDATE OF l; }
# both tables are locked
step s1_both { SELECT l.v, m.w, ft.v FROM l, m, ft WHERE l.i = m.i AND ft.i = 1 FOR UPDATE OF l, m; }
# outer joins: the row is extended with NULLs if it does not match any more
step s1_left { SELECT l.*, ft.* FROM l LEFT JOIN ft ON l.i = ft.i FOR UPDATE OF l; }
step s1_leftjoin { SELECT l.*, ft.*, fu.* FROM l LEFT JOIN (ft JOIN fu ON ft.i = fu.i) ON l.i = ft.i FOR UPDATE OF l; }
# a foreign outer join, whose row has only NULLs on one side
step s1_fleft { SELECT l.v, ft, fu FROM l, ft LEFT JOIN fu ON ft.i = fu.i AND fu.v = 'none' WHERE l.i <> ft.i + 5 AND ft.i = 2 FOR UPDATE OF l; }
# conditions on the new row only
step s1_filter { SELECT l.* FROM l, ft WHERE l.i = ft.i AND l.v <> 'new' FOR UPDATE OF l; }
step s1_cross { SELECT l.v, ft.v FROM l, ft WHERE l.v || ft.v <> 'newt1' AND ft.i = 1 FOR UPDATE OF l; }
# sorted
step s1_sort { SELECT l.v, ft.i FROM l, ft WHERE l.i <= ft.i ORDER BY ft.i DESC FOR UPDATE OF l; }
# semi and anti joins: the row of the inner side is kept
step s1_exists { SELECT l.* FROM l WHERE EXISTS (SELECT FROM ft WHERE ft.i = l.i AND ft.v IS NOT NULL) FOR UPDATE; }
step s1_notexists { SELECT l.* FROM l WHERE NOT EXISTS (SELECT FROM ft WHERE ft.i = l.i + 1) FOR UPDATE; }
step s1_in { SELECT l.* FROM l WHERE l.i IN (SELECT i FROM fu) FOR UPDATE; }
step s1_commit { COMMIT; }

permutation s0_v s1_expr s0_commit s1_commit
permutation s0_i s1_expr s0_commit s1_commit
permutation s0_v s1_whole s0_commit s1_commit
permutation s0_m s1_both s0_commit s1_commit
permutation s0_mi s1_both s0_commit s1_commit
permutation s0_v s0_m s1_both s0_commit s1_commit
permutation s0_i s1_left s0_commit s1_commit
permutation s0_i s1_leftjoin s0_commit s1_commit
permutation s0_v s1_leftjoin s0_commit s1_commit
permutation s0_v s1_fleft s0_commit s1_commit
permutation s0_v s1_filter s0_commit s1_commit
permutation s0_v s1_cross s0_commit s1_commit
permutation s0_v s1_sort s0_commit s1_commit
permutation s0_i s1_exists s0_commit s1_commit
permutation s0_v s1_exists s0_commit s1_commit
permutation s0_i s1_notexists s0_commit s1_commit
permutation s0_del s1_left s0_commit s1_commit
permutation s0_i s1_in s0_commit s1_commit
permutation s0_v s1_in s0_commit s1_commit

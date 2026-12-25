# Rows that were updated while a FOR UPDATE query waited for them whose subqueries,
# with computed outputs, are joined with the other tables. The expected output is
# PostgreSQL 18's.

setup
{
    DO $d$
        BEGIN
            EXECUTE $$CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw
                OPTIONS (dbname '$$||current_database()||$$',
                         port '$$||current_setting('port')||$$'
                )$$;
        END;
    $d$;
    CREATE USER MAPPING FOR PUBLIC SERVER loopback;

    CREATE TABLE l (i int, v int);
    CREATE TABLE t (i int, v int, w text);
    CREATE TABLE u (i int, v int, w text);
    CREATE FOREIGN TABLE ft (i int, v int, w text) SERVER loopback OPTIONS (table_name 't');
    CREATE FOREIGN TABLE fu (i int, v int, w text) SERVER loopback OPTIONS (table_name 'u');
    INSERT INTO l VALUES (1, 1), (2, 2), (3, 3);
    INSERT INTO t VALUES (1, 1, 't1'), (2, 2, NULL), (3, 3, 't3');
    INSERT INTO u VALUES (1, 1, 'u1'), (2, 2, 'u2'), (3, 3, 'u3');
    ANALYZE l, t, u;
}

teardown
{
    DROP TABLE l, t, u;
    DROP SERVER loopback CASCADE;
}

session s0
setup { BEGIN ISOLATION LEVEL READ COMMITTED; }
step s0_v { UPDATE l SET v = 3 WHERE i < 3; }
step s0_none { UPDATE l SET v = 100 WHERE i < 3; }
step s0_commit { COMMIT; }

session s1
setup { BEGIN ISOLATION LEVEL READ COMMITTED; }
# a constant is NULL again when the row does not match any more
step s1_local { SELECT l.*, ss.* FROM l LEFT JOIN (SELECT 13 k, t.v, coalesce(t.w, 'x') c FROM t WHERE t.i > 0) ss ON l.v = ss.v ORDER BY l.i FOR UPDATE OF l; }
step s1_foreign { SELECT l.*, ss.* FROM l LEFT JOIN (SELECT 13 k, t.v, coalesce(t.w, 'x') c FROM ft t WHERE t.i > 0) ss ON l.v = ss.v ORDER BY l.i FOR UPDATE OF l; }
# the subquery is a join of the server
step s1_join { SELECT l.*, ss.* FROM l LEFT JOIN (SELECT 13 k, t.v, coalesce(t.w || u.w, 'x') c FROM ft t JOIN fu u ON t.i = u.i) ss ON l.v = ss.v ORDER BY l.i FOR UPDATE OF l; }
# an outer join inside the subquery
step s1_nested { SELECT l.*, ss.* FROM l LEFT JOIN (SELECT 13 k, t.v, b.w FROM t LEFT JOIN (SELECT i, 'q' w FROM u) b ON t.i = b.i AND b.i > 1) ss ON l.v = ss.v ORDER BY l.i FOR UPDATE OF l; }
# the locked table is in a subquery itself
step s1_inside { SELECT * FROM (SELECT 14 n, l.i, l.v FROM l) a LEFT JOIN (SELECT 13 k, t.v, coalesce(t.w, 'x') c FROM ft t) ss ON a.v = ss.v ORDER BY a.i FOR UPDATE OF a; }
step s1_commit { COMMIT; }

permutation s0_v s1_local s0_commit s1_commit
permutation s0_none s1_local s0_commit s1_commit
permutation s0_none s1_foreign s0_commit s1_commit
permutation s0_none s1_join s0_commit s1_commit
permutation s0_none s1_nested s0_commit s1_commit
permutation s0_none s1_inside s0_commit s1_commit

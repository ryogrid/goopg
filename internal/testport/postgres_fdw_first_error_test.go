package testport

import (
	"fmt"
	"strings"
	"testing"
)

// TestPort_PostgresFdwFirstError: the first remote error ends planning. goopg took it for
// a failed join search, planned the statement in another way and reported what the server
// said to the next EXPLAIN in the failed transaction (25P02). The errors of PostgreSQL are
// the oracle.
func TestPort_PostgresFdwFirstError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")
	remote := startUpstreamPG(t, bin, "remote")
	start := func(port string) *fdwPsql {
		c := openFdwPsql(t, bin, port)
		if out := c.run(fmt.Sprintf(`create extension postgres_fdw;
create server x foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%[1]s', dbname 'postgres', use_remote_estimate 'true');
create server y foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%[1]s', dbname 'postgres', use_remote_estimate 'true');
create user mapping for postgres server x options (user 'postgres');
create user mapping for postgres server y options (user 'postgres');
create foreign table t0 (a int, b int, p int) server x;
create foreign table s1 (a int, c int) server x;
create foreign table y1 (a int, d int) server y;
create foreign table y2 (a int, d int) server y;`, remote)); strings.Contains(out, "ERROR") {
			t.Fatal(out)
		}
		return c
	}
	pg, goopg := start(startUpstreamPG(t, bin, "local")), start(startUpstreamGoopg(t, repo))
	for _, refused := range []string{"", "x", "y", "xy"} {
		both := func(sql string) (string, string) { return pg.run(sql), goopg.run(sql) }
		for _, s := range refused {
			both(fmt.Sprintf("alter server %c options (set dbname 'none_%[1]c');", s))
		}
		for _, q := range []string{
			"select * from t0",
			"select * from t0 join s1 using (a)",
			"select * from t0, s1 where t0.a = s1.a",
			"select * from y1 join t0 using (a) join s1 using (a) join y2 using (a)",
			"select * from t0 left join s1 using (a)",
			"select * from t0 full join s1 using (a)",
			"select a from t0 union all select a from s1",
			"select a from t0 union select a from s1",
			"select * from (select a from t0 offset 0) x, s1",
			"select count(*) from t0 join s1 using (a) group by b",
			"with q as materialized (select * from s1) select * from t0, q",
			"update t0 set b = 1 from s1 where t0.a = s1.a",
			"delete from t0 using s1 where t0.a = s1.a",
			"insert into t0 select a from s1",
			"begin; savepoint a; select * from t0 join s1 using (a); rollback to a; select * from s1 join t0 using (a)",
		} {
			want, got := both("select 1 from postgres_fdw_disconnect_all(); " + q + "; rollback;")
			if got != want {
				t.Errorf("refused %q: %s\n%s", refused, q, strings.Join(fdwLineDiff(want, got), "\n"))
			}
		}
		for _, s := range refused {
			both(fmt.Sprintf("alter server %c options (set dbname 'postgres');", s))
		}
	}
}

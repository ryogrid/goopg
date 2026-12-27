package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPort_PostgresFdwConnects compares what a statement does that connects to several
// servers, of which some refuse, with PostgreSQL: goopg makes the connections at the same
// time (docs/design/postgres-fdw/16-sharding.md §10b), but the error and the connections
// that are left must be those of one after the other.
func TestPort_PostgresFdwConnects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")
	shards := startUpstreamPG(t, bin, "shards")
	const n = 4
	for i := range n {
		for _, args := range [][]string{
			{"postgres", fmt.Sprintf("create database d%d", i)},
			{fmt.Sprintf("d%d", i), fmt.Sprintf("create table t (k int, v int); insert into t select %d, i from generate_series(1, 20) i; analyze t", i)},
		} {
			if out, err := exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-v", "ON_ERROR_STOP=1", "-p", shards, "-d", args[0], "-c", args[1]).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		}
	}

	type coordinator struct {
		*fdwPsql
		proxies [n]*pgProxy
	}
	start := func(port string) *coordinator {
		c := &coordinator{fdwPsql: openFdwPsql(t, bin, port)}
		c.run("create extension postgres_fdw; create table t (k int, v int) partition by list (k); create role joe;")
		for i := range n {
			c.proxies[i] = startPGProxy(t, "127.0.0.1:"+shards)
			if out := c.run(fmt.Sprintf(`create server s%d foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%s', dbname 'd%[1]d', async_capable 'true', use_remote_estimate 'false');
				create user mapping for postgres server s%[1]d options (user 'postgres');
				create foreign table t%[1]d partition of t for values in (%[1]d) server s%[1]d options (table_name 't');`, i, c.proxies[i].port)); strings.Contains(out, "ERROR") {
				t.Fatal(out)
			}
		}
		return c
	}
	pg, goopg := start(startUpstreamPG(t, bin, "coordinator")), start(startUpstreamGoopg(t, repo))

	// Whether a server refuses: its database does not exist.
	refuse := func(servers ...int) (sql, undo string) {
		for _, i := range servers {
			sql += fmt.Sprintf("alter server s%d options (set dbname 'none%d');", i, i)
			undo += fmt.Sprintf("alter server s%d options (set dbname 'd%d');", i, i)
		}
		return sql, undo
	}
	const query = "select k, sum(v) from t group by k order by k;"
	for _, tc := range []struct {
		name            string
		refuse          []int
		before, sql     string
		after           string
		notAsked, asked []int
	}{
		{name: "all", sql: query, asked: []int{0, 1, 2, 3}},
		{name: "one refuses", refuse: []int{1}, sql: query},
		{name: "two refuse", refuse: []int{2, 1}, sql: query},
		{name: "first and last refuse", refuse: []int{0, 3}, sql: query},
		{name: "no mapping", before: "drop user mapping for postgres server s2;", sql: query, after: "create user mapping for postgres server s2 options (user 'postgres');"},
		{name: "refused before a missing mapping", refuse: []int{1}, before: "drop user mapping for postgres server s2;", sql: query, after: "create user mapping for postgres server s2 options (user 'postgres');"},
		{name: "refused after a missing mapping", refuse: []int{2}, before: "drop user mapping for postgres server s1;", sql: query, after: "create user mapping for postgres server s1 options (user 'postgres');"},
		{name: "pruned", refuse: []int{0, 3}, sql: "select k, sum(v) from t where k in (1, 2) group by k order by k;", asked: []int{1, 2}, notAsked: []int{0, 3}},
		{name: "pruned when it starts", refuse: []int{0, 3}, before: "set plan_cache_mode = force_generic_plan; prepare p(int, int) as select k, sum(v) from t where k in ($1, $2) group by k order by k;",
			sql: "execute p(1, 2);", after: "deallocate p; reset plan_cache_mode;", asked: []int{1, 2}, notAsked: []int{0, 3}},
		{name: "explain", refuse: []int{0, 1, 2, 3}, sql: "explain (costs off) select * from t;", notAsked: []int{0, 1, 2, 3}},
		{name: "savepoint", refuse: []int{2}, sql: "begin; savepoint a; " + query + " rollback to a; select count(*) from t1; select server_name from postgres_fdw_get_connections() order by 1; commit;"},
		{name: "used first in a savepoint", sql: "begin; savepoint a; savepoint b; " + query + " release b; rollback to a; " + query + " commit;", asked: []int{0, 1, 2, 3}},
		{name: "cursor", refuse: []int{3, 2}, sql: "begin; declare c cursor for select * from t; commit;"},
		{name: "cursor that is read", sql: "begin; declare c cursor for select k, v from t where v = 1 order by k; fetch all from c; commit;", asked: []int{0, 1, 2, 3}},
		{name: "no table", before: "alter foreign table t2 options (set table_name 'nonesuch');", sql: query, after: "alter foreign table t2 options (set table_name 't');"},
		{name: "no table in a savepoint", before: "alter foreign table t1 options (set table_name 'nonesuch');",
			sql:   "begin; select count(*) from t0; savepoint a; " + query + " rollback to a; select server_name from postgres_fdw_get_connections() order by 1; " + "select count(*) from t3; commit;",
			after: "alter foreign table t1 options (set table_name 't');"},
		{name: "second table of the first server is missing",
			before: "create foreign table t10 partition of t for values in (-2) server s0 options (table_name 't'); create foreign table t11 partition of t for values in (-1) server s0 options (table_name 'nonesuch');",
			sql:    query, after: "drop foreign table t10, t11;"},
		{name: "second table of the third server is missing",
			before: "create foreign table t10 partition of t for values in (-3) server s2 options (table_name 't'); create foreign table t11 partition of t for values in (-2) server s1 options (table_name 't'); create foreign table t12 partition of t for values in (-1) server s2 options (table_name 'nonesuch');",
			sql:    query, after: "drop foreign table t10, t11, t12;"},
		{name: "wrong option", before: "alter server s2 options (add keep_connections 'false', add parallel_abort 'true');", refuse: []int{3}, sql: query, after: "alter server s2 options (drop keep_connections, drop parallel_abort);"},
	} {
		for _, estimate := range []string{"false", "true"} {
			t.Run(tc.name+"/estimate "+estimate, func(t *testing.T) {
				bad, good := refuse(tc.refuse...)
				run := func(c *coordinator) string {
					for i := range n {
						c.run(fmt.Sprintf("alter server s%d options (set use_remote_estimate '%s');", i, estimate))
					}
					c.run("select 1 from postgres_fdw_disconnect_all();" + bad + tc.before)
					for _, p := range c.proxies {
						p.take()
					}
					out := c.run(tc.sql) + "\nleft:\n" + c.run("select server_name from postgres_fdw_get_connections() order by 1;")
					for i, p := range c.proxies {
						sent := 0
						for _, m := range p.take() {
							if !strings.HasPrefix(m, "EXPLAIN ") {
								sent++
							}
						}
						for _, a := range tc.asked {
							if a == i && sent == 0 && (estimate == "false" || tc.refuse == nil) {
								t.Errorf("s%d is not asked", i)
							}
						}
						for _, a := range tc.notAsked {
							if a == i && sent != 0 && estimate == "false" {
								t.Errorf("s%d is asked %d times", i, sent)
							}
						}
						out = strings.ReplaceAll(out, "port "+p.port, fmt.Sprintf("port P%d", i))
					}
					c.run("rollback;" + good + tc.after)
					return out
				}
				if want, got := run(pg), run(goopg); got != want {
					t.Errorf("%s\n%s", tc.sql, strings.Join(fdwLineDiff(want, got), "\n"))
				} else {
					t.Logf("%s", got)
				}
			})
		}
	}
}

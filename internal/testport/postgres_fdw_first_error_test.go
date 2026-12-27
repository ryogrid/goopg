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
	both := func(sql string) (string, string) { return pg.run(sql), goopg.run(sql) }
	for _, refused := range []string{"", "x", "y", "xy"} {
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

	// Statements that plan a query in an expression or for its errors only: the session
	// goes on after the error, and where upstream only analyzes no server is asked.
	const query = "(select count(*)::int from t0 join s1 using (a))"
	const two = "create function f(int) returns setof int language sql as 'select 1'; create function f(text) returns int language sql as 'select 1'; "
	const drop = "drop function f(int); drop function f(text)"
	for _, c := range []struct {
		sql     string
		refused bool // upstream refuses the subquery itself, with another message
	}{
		{sql: "create policy p on l using (a = " + query + ") with check (b > " + query + "); alter table l drop column c; drop policy p on l"},
		{sql: "create view v as select * from t0 join s1 using (a); alter table l drop column c; drop view v"},
		{sql: "create view v as select l.c, x.n from l, lateral (select count(*) n from t0 join s1 using (a)) x; alter table l drop column c; drop view v"},
		{sql: "create function fs() returns bigint language sql as 'select count(*) from t0 join s1 using (a)'; select fs(); drop function fs()"},
		{sql: "create function fs() returns bigint language sql as 'select nope from t0 join s1 using (a)'"},
		{sql: "create rule r as on insert to l where new.a > " + query + " do also select * from t0 join s1 using (a); drop rule r on l"},
		// Which of the functions is meant is found out before the planning.
		{sql: two + "select f(" + query + "); " + drop},
		{sql: two + "create function fs() returns int language sql as 'select f(" + query + ")'; select fs(); drop function fs(); " + drop},
		{sql: "do $$ declare x int := " + query + "; begin end $$"},
		{sql: "do $$ begin perform 1 from t0 join s1 using (a); exception when others then raise exception 'caught %', sqlerrm; end $$"},
		{sql: "copy (select * from t0 join s1 using (a)) to stdout"},
		{sql: "prepare q as select * from t0 join s1 using (a); execute q; deallocate q"},
		{sql: "create index on l (a) where a > " + query, refused: true},
		{sql: "create index on l ((a + " + query + "))", refused: true},
		{sql: "alter table l alter b type bigint using " + query, refused: true},
	} {
		want, got := both("create table l (a int, b int, c int); insert into l values (1, 2, 3); " + c.sql +
			"; select 'the session lives'; drop table l;")
		if c.refused {
			if !strings.Contains(got, "ERROR") || !strings.Contains(got, "the session lives") {
				t.Errorf("%s:\n%s", c.sql, got)
			}
		} else if got != want {
			t.Errorf("%s:\n%s", c.sql, strings.Join(fdwLineDiff(want, got), "\n"))
		}
	}
}

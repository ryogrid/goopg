package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestPort_PostgresFdwEstimates checks that the EXPLAINs of remote estimates run on several
// servers at the same time (design 16 §10b), and what an error, a cancel and a savepoint do
// then. A lock on the shards makes an EXPLAIN wait, so nothing depends on how fast the host is.
func TestPort_PostgresFdwEstimates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	pg, goopg := startUpstreamPG(t, bin, "shards"), startUpstreamGoopg(t, repo)
	command := func(port, db, sql string) *exec.Cmd {
		return exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-At", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", db, "-c", sql)
	}
	try := func(port, db, sql string) string {
		out, _ := command(port, db, sql).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	do := func(port, db, sql string) string {
		t.Helper()
		out := try(port, db, sql)
		if strings.Contains(out, "ERROR") {
			t.Fatalf("%s\n%s", sql, out)
		}
		return out
	}

	// Six partitions: three servers with two each in schema many, one with all in schema one.
	do(pg, "postgres", "create role other superuser login")
	many, one := "create schema many;", "create schema one; create server s_one foreign data wrapper postgres_fdw options (host '127.0.0.1', port '"+pg+"', dbname 'shard', use_remote_estimate 'true'); create user mapping for current_user server s_one options (user 'postgres');"
	tables := func(db string, parts ...int) {
		sql := ""
		for _, p := range parts {
			sql += fmt.Sprintf(`create table a%d (k int primary key, v int, w text); create table b%d (k int, n int, v int, primary key (k, n));
				insert into a%d select k, k %% 7, 'w' || k from generate_series(%d, %d) k; insert into b%d select k, n, k * n from generate_series(%d, %d) k, generate_series(1, 3) n;`,
				p, p, p, p*100, p*100+99, p, p*100, p*100+99)
		}
		do(pg, db, sql+" analyze;")
	}
	parent := func(schema string) string {
		return fmt.Sprintf("create table %s.a (k int, v int, w text) partition by range (k); create table %s.b (k int, n int, v int) partition by range (k);", schema, schema)
	}
	partition := func(schema, server string, p int) (sql string) {
		for _, t := range []string{"a", "b"} {
			sql += fmt.Sprintf("create foreign table %s.%s%d partition of %s.%s for values from (%d) to (%d) server %s options (schema_name 'public');", schema, t, p, schema, t, p*100, p*100+100, server)
		}
		return sql
	}
	do(pg, "postgres", "create database shard")
	tables("shard", 0, 1, 2, 3, 4, 5)
	many, one = many+parent("many"), one+parent("one")
	for i := range 3 {
		db := fmt.Sprintf("shard%d", i)
		do(pg, "postgres", "create database "+db)
		tables(db, i, i+3)
		many += fmt.Sprintf("create server s%d foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%s', dbname '%s', use_remote_estimate 'true'); create user mapping for current_user server s%d options (user 'postgres');", i, pg, db, i)
	}
	for p := range 6 {
		many += partition("many", fmt.Sprintf("s%d", p%3), p)
		one += partition("one", "s_one", p)
	}
	do(goopg, "postgres", "create extension postgres_fdw;"+many+one+"analyze;")

	// The plans and the statements are those of partitions that are planned one after the
	// other, which a single server gives.
	settings := "set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on;"
	width := regexp.MustCompile(`width=\d+`)
	for _, q := range []string{
		"select * from a where v = 3 order by w limit 5",
		"select count(*) from a join b using (k) where a.v = 2",
		"select a.k, sum(b.v) from a join b using (k) group by a.k order by 2",
		"select * from (select * from a where v < 3) x full join (select * from b where n = 2) y on x.k = y.k",
		"select * from a where not exists (select from b where b.k = a.k and b.v % 5 = 0)",
		"select * from (select * from a where v < 3) x full join (select * from b where n = 2) y on x.k = y.k full join (select k, w from a where v > 1) z on z.k = x.k",
		"select * from a join b using (k) where a.v = 1 for update of a",
		"select k from a where v = 1 union all select k from b where n = 1",
		"update a set w = 'x' from b where a.k = b.k and b.v = 10",
	} {
		plan := map[string]string{}
		for _, schema := range []string{"many", "one"} {
			out := do(goopg, "postgres", settings+"set search_path = "+schema+"; explain (verbose) "+q)
			plan[schema] = width.ReplaceAllString(strings.ReplaceAll(out, schema+".", ""), "")
			if !strings.Contains(out, "Remote SQL") {
				t.Errorf("%s: no remote SQL\n%s", q, out)
			}
		}
		if plan["many"] != plan["one"] {
			t.Errorf("%s: three servers:\n%s\none server:\n%s", q, plan["many"], plan["one"])
		}
		rows := func(schema string) string {
			return do(goopg, "postgres", settings+"set search_path = "+schema+"; begin; with q as ("+strings.TrimSuffix(q, " for update of a")+") select count(*), sum(k) from q; rollback")
		}
		if strings.HasPrefix(q, "select k") || strings.HasPrefix(q, "select a.k") {
			if m, o := rows("many"), rows("one"); m != o {
				t.Errorf("%s: %s and %s", q, m, o)
			}
		}
	}

	// lock holds the tables of partitions until the function returned is called, which runs
	// sql before it commits.
	lock := func(db, table string) func(sql string) {
		t.Helper()
		s := attachFdwPsql(t, bin, pg, db)
		s.run("begin; lock table " + table + " in access exclusive mode;")
		return func(sql string) {
			t.Helper()
			s.run(sql + " commit;")
		}
	}
	waiting := func(want int) {
		t.Helper()
		const q = "select count(*) from pg_stat_activity where query like 'EXPLAIN%' and wait_event_type = 'Lock'"
		got := ""
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if got = do(pg, "postgres", q); got == fmt.Sprint(want) {
				return
			}
		}
		t.Errorf("%s estimates wait at the same time, want %d", got, want)
	}
	begin := func(sql string) (result func() string) {
		done := make(chan string, 1)
		go func() { done <- try(goopg, "postgres", "set search_path = many;"+sql) }()
		return func() string {
			select {
			case out := <-done:
				return out
			case <-time.After(90 * time.Second):
				t.Fatal("the statement does not end: " + sql)
			}
			return ""
		}
	}
	const all = "select count(*) from a"

	var unlock [3]func(string)
	for i := range unlock {
		unlock[i] = lock(fmt.Sprintf("shard%d", i), fmt.Sprintf("a%d", i))
	}
	result := begin(all)
	waiting(3)
	for _, u := range unlock {
		u("")
	}
	if out := result(); out != "600" {
		t.Errorf("after the locks: %s", out)
	}

	// In a savepoint.
	free := lock("shard1", "a1")
	result = begin("set statement_timeout = '3s'; do $$ begin begin perform count(*) from a; exception when query_canceled then raise notice 'caught'; end; perform count(*) from b; end $$; " + "select count(*) from b")
	waiting(1)
	if out := result(); !strings.Contains(out, "caught") || !strings.HasSuffix(out, "1800") {
		t.Errorf("a cancel in a savepoint: %s", out)
	}

	// A cancel of the statement while three servers have been asked and one answers late.
	result = begin("set statement_timeout = '2s'; " + "begin; " + all + "; rollback")
	waiting(1)
	if out := result(); !strings.Contains(out, "canceling statement due to statement timeout") {
		t.Errorf("statement_timeout: %s", out)
	}
	waiting(0)
	free("")

	// The error is that of the first partition, no matter which server is faster.
	free = lock("shard1", "a1")
	do(pg, "shard2", "alter table a2 rename to gone2")
	result = begin(all)
	waiting(1)
	free("alter table a1 rename to gone1;")
	if out := result(); !strings.Contains(out, `relation "public.a1" does not exist`) || strings.Contains(out, "a2") {
		t.Errorf("two servers fail: %s", out)
	}
	s := attachFdwPsql(t, bin, goopg, "postgres")
	out := s.run("set search_path = many; begin; savepoint x; " + all + "; rollback to x; select count(*) from b; commit; select count(*) from b;")
	if !strings.Contains(out, `relation "public.a1" does not exist`) || strings.Count(out, "1800") != 2 {
		t.Errorf("after an error in a savepoint: %s", out)
	}
}

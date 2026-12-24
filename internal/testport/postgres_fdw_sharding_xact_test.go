package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPort_PostgresFdwShardingTransactions runs the scenarios of
// testdata/fdwsharding/transactions.sql, transactions over three shards that
// fail in every phase, with goopg and with PostgreSQL as the coordinator. The
// answers, the statements that each shard receives and what is left on the
// shards must be the same (docs/design/postgres-fdw/16-sharding.md §5).
//
// The order of the remote COMMITs depends on the OIDs of the user mappings. So
// each coordinator is asked for its order first, and the partitions are placed
// so that f1 is on the shard with the first COMMIT.
func TestPort_PostgresFdwShardingTransactions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	text, err := os.ReadFile("testdata/fdwsharding/transactions.sql")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")
	scenarios := strings.Split(string(text), "\n== ")[1:]

	pg := newFdwShardCluster(t, bin, startUpstreamPG(t, bin, "coordinator"), startUpstreamPG(t, bin, "shards"))
	goopg := newFdwShardCluster(t, bin, startUpstreamGoopg(t, repo), startUpstreamPG(t, bin, "shards2"))
	for _, parallel := range []string{"false", "true"} {
		mode := map[string]string{"false": "serial", "true": "parallel"}[parallel]
		for _, c := range []*fdwShardCluster{pg, goopg} {
			for i := 1; i <= 3; i++ {
				c.a.run(fmt.Sprintf("ALTER SERVER shard%d OPTIONS (SET parallel_commit '%s', SET parallel_abort '%s');", i, parallel, parallel))
			}
		}
		for _, sc := range scenarios {
			name, script, _ := strings.Cut(sc, "\n")
			t.Run(mode+"/"+name, func(t *testing.T) {
				want := pg.scenario(t, script)
				got := goopg.scenario(t, script)
				if os.Getenv("GOOPG_FDW_SHARDING_OUT") != "" {
					t.Logf("PostgreSQL:\n%s", want)
				}
				if got != want {
					t.Errorf("another outcome than PostgreSQL's:\n%s", strings.Join(fdwLineDiff(want, got), "\n"))
				}
			})
		}
	}
}

type fdwShardCluster struct {
	a, b    *fdwPsql // two sessions of the coordinator
	pid     string   // of a
	shards  [3]*fdwPsql
	proxies [3]*pgProxy
	order   [3]int // the shards in the order of the remote COMMITs, from 0
}

func newFdwShardCluster(t *testing.T, bin, coordinator, shards string) *fdwShardCluster {
	c := &fdwShardCluster{a: openFdwPsql(t, bin, coordinator)}
	psql := func(db, sql string) {
		out, err := exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-v", "ON_ERROR_STOP=1", "-p", shards, "-d", db, "-c", sql).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", sql, err, out)
		}
	}
	must := func(sql string) {
		if out := c.a.run(sql); strings.Contains(out, "ERROR") {
			t.Fatalf("%s\n%s", sql, out)
		}
	}
	must("CREATE EXTENSION postgres_fdw;")
	must("CREATE TABLE d (s int, k int) PARTITION BY LIST (s);")
	must("CREATE TABLE local (k int UNIQUE DEFERRABLE INITIALLY DEFERRED);")
	must("CREATE TABLE ser1 (k int); CREATE TABLE ser2 (k int);")
	c.proxies = [3]*pgProxy{}
	for i := range c.proxies {
		db := fmt.Sprintf("shard%d", i+1)
		psql("postgres", "CREATE DATABASE "+db)
		psql(db, "CREATE TABLE t (s int, k int CHECK (k > 0), UNIQUE (k) DEFERRABLE INITIALLY DEFERRED);"+
			"CREATE VIEW slow AS SELECT 1 AS a FROM pg_sleep(20)")
		c.proxies[i] = startPGProxy(t, "127.0.0.1:"+shards)
		c.shards[i] = attachFdwPsql(t, bin, shards, db)
		must(fmt.Sprintf(`CREATE SERVER %s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '%s', dbname '%[1]s',
			parallel_commit 'false', parallel_abort 'false');`, db, c.proxies[i].port))
		must("CREATE USER MAPPING FOR postgres SERVER " + db + " OPTIONS (user 'postgres');")
		must(fmt.Sprintf("CREATE FOREIGN TABLE probe%d (oid oid) SERVER %s OPTIONS (schema_name 'pg_catalog', table_name 'pg_class');", i+1, db))
		must(fmt.Sprintf("SELECT count(*) FROM probe%d;", i+1))
	}
	c.b = attachFdwPsql(t, bin, coordinator, fdwUpstreamDB)
	c.pid = strings.TrimSpace(c.a.run("\\t on\nSELECT pg_backend_pid();\n\\t off"))
	names := strings.Fields(c.a.run(`\t on
SELECT server_name FROM postgres_fdw_get_connections();
\t off`))
	if len(names) != 3 {
		t.Fatalf("connections: %q", names)
	}
	for i, n := range names {
		c.order[i] = int(n[len(n)-1] - '1')
		must(fmt.Sprintf("CREATE FOREIGN TABLE f%d PARTITION OF d FOR VALUES IN (%[1]d) SERVER %s OPTIONS (table_name 't');", i+1, n))
		must(fmt.Sprintf("CREATE FOREIGN TABLE slow%d (a int) SERVER %s OPTIONS (table_name 'slow');", i+1, n))
	}
	return c
}

var fdwShardNameRE = regexp.MustCompile(`\bshard[123]\b`)

// scenario returns all that can be seen of the script.
func (c *fdwShardCluster) scenario(t *testing.T, script string) string {
	var b strings.Builder
	place := func(shard byte) int { return slices.Index(c.order[:], int(shard-'1')) + 1 }
	hide := func(s string) string {
		s = fdwShardNameRE.ReplaceAllStringFunc(s, func(n string) string {
			return fmt.Sprintf("shard{%d}", place(n[len(n)-1]))
		})
		for i, p := range c.proxies {
			s = strings.ReplaceAll(s, p.port, fmt.Sprintf("PORT{%d}", place(byte('1'+i))))
		}
		return s
	}
	// Whether the servers were connected before must not matter.
	c.a.run("SELECT 1 FROM postgres_fdw_disconnect_all();")
	c.b.run("SELECT 1 FROM postgres_fdw_disconnect_all();")
	c.take()
	open := false // the first session is in a transaction block
	for _, line := range strings.Split(script, "\n") {
		if line == "" {
			continue
		}
		b.WriteString(line + "\n")
		for i, shard := range c.order {
			line = strings.ReplaceAll(line, fmt.Sprintf("PORT{%d}", i+1), c.proxies[shard].port)
			line = strings.ReplaceAll(line, fmt.Sprintf("shard{%d}", i+1), fmt.Sprintf("shard%d", shard+1))
		}
		word, rest, _ := strings.Cut(line, " ")
		shard := 0
		switch word {
		case `\shard`, `\cut`, `\lose`, `\break`, `\cancel`:
			var n string
			n, rest, _ = strings.Cut(rest, " ")
			shard = c.order[n[0]-'1']
		}
		switch word {
		case `\b`:
			b.WriteString(hide(c.b.run(rest)) + "\n")
		case `\shard`:
			b.WriteString(c.shards[shard].run(rest+";") + "\n")
		case `\cut`, `\lose`:
			c.proxies[shard].breakAtNext(rest, word == `\lose`)
		case `\cancel`:
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.wait(t, shard, "no sleep to cancel", "SELECT count(*) = 1 FROM pg_stat_activity WHERE wait_event = 'PgSleep';")
				c.b.run("SELECT pg_cancel_backend(" + c.pid + ");")
			}()
			reply := c.a.run(rest)
			<-done
			b.WriteString(hide(warningsLast(reply)) + "\n")
		case `\break`:
			c.proxies[shard].cut()
			c.idle(t, shard)
		default:
			b.WriteString(hide(warningsLast(c.a.run(line))) + "\n")
		}
		if verb, _, _ := strings.Cut(strings.TrimSuffix(line, ";"), " "); verb == "BEGIN" {
			open = true
		} else if verb == "COMMIT" || verb == "PREPARE" || line == "ROLLBACK;" {
			open = false
		}
		if !open {
			// With parallel_commit an error comes back while the COMMITs to the
			// other shards are still on their way.
			for shard := range c.shards {
				c.idle(t, shard)
			}
		}
		received := c.take()
		for i, shard := range c.order {
			for _, m := range received[shard] {
				fmt.Fprintf(&b, "{%d} < %s\n", i+1, m)
			}
		}
	}
	for i, shard := range c.order {
		c.idle(t, shard)
		fmt.Fprintf(&b, "left on {%d}: %s\n", i+1, strings.Join(strings.Fields(c.shards[shard].run("\\t on\nSELECT k FROM t ORDER BY k;\n\\t off")), " "))
		c.shards[shard].run("TRUNCATE t;")
		c.proxies[shard].breakAtNext("", false)
	}
	fmt.Fprintf(&b, "left at the coordinator: %s\n", strings.Join(strings.Fields(c.b.run("\\t on\nSELECT k FROM local;\n\\t off")), " "))
	for _, tab := range []string{"local", "ser1", "ser2"} {
		if out := c.b.run("TRUNCATE " + tab + ";"); out != "" {
			t.Fatalf("the scenario has left something open: %s", out)
		}
	}
	// Whether libpq adds this line depends on when it sees the end of the connection.
	return renameFdwStatements(strings.ReplaceAll(b.String(), "\ninvalid socket\n", "\n"))
}

// warningsLast moves the warnings of an abort behind the error. The server sends
// them in that order, but psql shows a warning first if both arrive together.
func warningsLast(reply string) string {
	var first, last []string
	warning := false
	for _, l := range strings.Split(reply, "\n") {
		if !strings.HasPrefix(l, "\t") {
			warning = strings.HasPrefix(l, "WARNING:")
		}
		if warning {
			last = append(last, l)
		} else {
			first = append(first, l)
		}
	}
	return strings.Join(append(first, last...), "\n")
}

func (c *fdwShardCluster) take() (r [3][]string) {
	for i, p := range c.proxies {
		r[i] = p.take()
	}
	return r
}

// idle waits until no transaction of the coordinator is open on a shard: a
// backend takes a moment to see that its client has gone.
func (c *fdwShardCluster) idle(t *testing.T, shard int) {
	c.wait(t, shard, "a transaction is still open", "SELECT count(*) = 0 FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND xact_start IS NOT NULL;")
}

// wait waits until sql gives true on a shard.
func (c *fdwShardCluster) wait(t *testing.T, shard int, what, sql string) {
	for end := time.Now().Add(time.Minute); strings.TrimSpace(c.shards[shard].run("\\t on\n"+sql+"\n\\t off")) != "t"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("shard %d: %s", shard+1, what)
			return
		}
	}
}

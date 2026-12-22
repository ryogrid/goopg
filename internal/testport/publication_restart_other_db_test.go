package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PublicationInCreatedDatabaseSurvivesRestart: publications of every
// form, made in a database from CREATE DATABASE, describe the same tables after
// a clean restart and after a crash, and subscriptions in a created database go
// on replicating through them, also when the subscriber restarts. The postgres
// database holds a publication of the same name on other tables, which must not
// be mixed up with them. The PG 18.3 publisher is the oracle. M0149-0115.
func TestPort_PublicationInCreatedDatabaseSurvivesRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	const pubs = `SELECT string_agg(concat_ws(' ', pubname, pubowner::regrole, puballtables, pubinsert, pubupdate, pubdelete, pubtruncate, pubviaroot, pubgencols), E'\n' ORDER BY pubname) FROM pg_publication`
	const wantPubs = `p_all postgres t t t t t f n
p_mixed postgres f t t t t f s
p_owned pub_owner f t f f f f n
p_root postgres f t t t t t n
p_schema postgres f t t t t f n`
	const members = `SELECT string_agg(concat_ws(' ', pubname, schemaname || '.' || tablename, attnames, rowfilter), E'\n' ORDER BY pubname, schemaname, tablename) FROM pg_publication_tables WHERE pubname <> 'p_all'`
	const wantMembers = `p_mixed public.t1 {a,b} (a > 0)
p_mixed public.t3 {a,g}
p_owned public.t2 {a}
p_root public.part {a}
p_schema s1.t {a}`
	const raw = `SELECT (SELECT count(DISTINCT oid) FROM pg_publication_rel), (SELECT count(DISTINCT oid) FROM pg_publication_namespace)`
	const wantDump = `ALTER PUBLICATION p_root ADD TABLE ONLY public.part;
ALTER PUBLICATION p_mixed ADD TABLE ONLY public.t1 (a, b) WHERE ((a > 0));
ALTER PUBLICATION p_owned ADD TABLE ONLY public.t2;
ALTER PUBLICATION p_mixed ADD TABLE ONLY public.t3;
ALTER PUBLICATION p_schema ADD TABLES IN SCHEMA s1;`

	// part is partitioned on the publisher only: its rows arrive under the
	// root's name only when publish_via_partition_root was kept. They go into
	// the partition itself: INSERT into a partitioned table in a created
	// database fails (M0150-0001).
	const common = `CREATE TABLE t1 (a int PRIMARY KEY, b text, c text);
CREATE TABLE t2 (a int PRIMARY KEY);
CREATE SCHEMA s1; CREATE TABLE s1.t (a int PRIMARY KEY);`

	for _, tc := range []struct {
		name string
		pub  *tapnode.Node
	}{{"pg18-publisher", tapnode.NewPG(t, repo, "pg")}, {"goopg-publisher", tapnode.NewGoopg(t, repo, "goopg")}} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tc.pub, tapnode.NewGoopg(t, repo, "sub")
			pub.AppendConf("wal_level = logical")
			pub.Start()
			sub.Start()
			pub.SafePSQL("postgres", "CREATE DATABASE pub2")
			pub.SafePSQL("postgres", "CREATE ROLE pub_owner; CREATE TABLE other (a int); CREATE PUBLICATION p_mixed FOR TABLE other")
			sub.SafePSQL("postgres", "CREATE DATABASE sub2")

			pub.SafePSQL("pub2", common+`
CREATE TABLE t3 (a int PRIMARY KEY, g int GENERATED ALWAYS AS (a * 2) STORED);
CREATE TABLE gone (a int);
CREATE TABLE part (a int PRIMARY KEY) PARTITION BY RANGE (a);
CREATE TABLE part_1 PARTITION OF part FOR VALUES FROM (0) TO (1000);`)
			for _, q := range []string{
				"CREATE PUBLICATION p_mixed FOR TABLE t1 (a, b) WHERE (a > 0), gone",
				"ALTER PUBLICATION p_mixed ADD TABLE t3",
				"ALTER PUBLICATION p_mixed DROP TABLE gone",
				"ALTER PUBLICATION p_mixed SET (publish_generated_columns = stored)",
				"CREATE PUBLICATION p_schema FOR TABLES IN SCHEMA s1",
				"CREATE PUBLICATION p_tmp FOR TABLE t2 WITH (publish = 'insert')",
				"ALTER PUBLICATION p_tmp RENAME TO p_owned",
				"ALTER PUBLICATION p_owned OWNER TO pub_owner",
				"CREATE PUBLICATION p_root FOR TABLE part WITH (publish_via_partition_root)",
				"CREATE PUBLICATION p_all FOR ALL TABLES",
				"CREATE PUBLICATION p_dropped FOR ALL TABLES",
				"DROP PUBLICATION p_dropped",
			} {
				pub.SafePSQL("pub2", q)
			}
			sub.SafePSQL("sub2", common+"CREATE TABLE t3 (a int PRIMARY KEY, g int); CREATE TABLE part (a int PRIMARY KEY)")
			sub.SafePSQL("sub2", fmt.Sprintf("CREATE SUBSCRIPTION s CONNECTION '%s' PUBLICATION p_mixed, p_schema, p_owned, p_root", pub.ConnStr()+" dbname=pub2"))

			next := 0
			check := func(what string) {
				t.Helper()
				if got := pub.SafePSQL("pub2", pubs); got != wantPubs {
					t.Errorf("%s: publications\n%s\nwant\n%s", what, got, wantPubs)
				}
				if got := pub.SafePSQL("pub2", members); got != wantMembers {
					t.Errorf("%s: published tables\n%s\nwant\n%s", what, got, wantMembers)
				}
				if got := pub.SafePSQL("pub2", raw); got != "4|1" {
					t.Errorf("%s: pg_publication_rel and pg_publication_namespace rows = %s, want 4|1", what, got)
				}
				if got := pub.SafePSQL("postgres", "SELECT string_agg(pubname || ' ' || tablename, ',') FROM pg_publication_tables"); got != "p_mixed other" {
					t.Errorf("%s: publications of postgres = %q, want p_mixed other", what, got)
				}
				dump, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "-s", "-d", pub.ConnStr()+" dbname=pub2").CombinedOutput()
				if err != nil {
					t.Errorf("%s: pg_dump: %v\n%s", what, err, dump)
				}
				var gotDump []string
				for line := range strings.Lines(string(dump)) {
					if strings.HasPrefix(line, "ALTER PUBLICATION") && strings.Contains(line, " ADD ") {
						gotDump = append(gotDump, strings.TrimSpace(line))
					}
				}
				if got := strings.Join(gotDump, "\n"); got != wantDump {
					t.Errorf("%s: pg_dump members\n%s\nwant\n%s", what, got, wantDump)
				}
				next++
				pub.SafePSQL("pub2", fmt.Sprintf(`INSERT INTO t1 VALUES (%[1]d, 'b', 'c'), (-%[1]d, 'b', 'c');
INSERT INTO t2 VALUES (%[1]d); INSERT INTO t3 VALUES (%[1]d); INSERT INTO s1.t VALUES (%[1]d); INSERT INTO part_1 VALUES (%[1]d)`, next))
				const q = `SELECT concat_ws(' ', (SELECT string_agg(concat_ws(',', a, b, c), ';' ORDER BY a) FROM t1), (SELECT max(a) FROM t2), (SELECT max(g) FROM t3), (SELECT max(a) FROM s1.t), (SELECT max(a) FROM part))`
				t1 := ""
				for i := 1; i <= next; i++ {
					if i > 1 {
						t1 += ";"
					}
					t1 += fmt.Sprintf("%d,b", i)
				}
				want := fmt.Sprintf("%s %d %d %d %d", t1, next, 2*next, next, next)
				if !sub.PollQueryUntil("sub2", q, want) {
					t.Fatalf("%s: subscriber has %q, want %q", what, sub.SafePSQL("sub2", q), want)
				}
			}
			if !sub.PollQueryUntil("sub2", "SELECT count(*) = 5 FROM pg_subscription_rel WHERE srsubstate = 'r'", "t") {
				t.Fatalf("table sync: %s", sub.SafePSQL("sub2", "SELECT string_agg(srrelid::regclass || ' ' || srsubstate, ',') FROM pg_subscription_rel"))
			}
			check("before")
			pub.Restart()
			check("publisher restart")
			sub.Restart()
			check("subscriber restart")
			pub.Crash()
			pub.Start()
			check("publisher crash")
			sub.SafePSQL("sub2", "DROP SUBSCRIPTION s")
		})
	}
}

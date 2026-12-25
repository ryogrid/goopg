package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RowSecurityAndClusterSurviveRestart: the clustering index, the row
// security flags and the policies of a table are the same after a restart, in
// postgres and in a created database, and follow ALTER, DROP and ROLLBACK. A
// PG 18.3 standby can open every such table and lets a policy's rows through,
// or none when goopg cannot write the expression as PG does. M0149-0122.
func TestPort_RowSecurityAndClusterSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	node := tapnode.NewGoopg(t, repo, "primary")
	node.Start()
	node.SafePSQL("postgres", "CREATE ROLE alice LOGIN; CREATE ROLE bob LOGIN; CREATE DATABASE rs_db")
	dbs := []string{"postgres", "rs_db"}
	standby := tapnode.InitFromBackupPG(t, repo, "pg_standby", node, node.Backup("bkp"), true)
	standby.Start()

	for _, db := range dbs {
		for _, q := range []string{
			"CREATE TABLE c (a int PRIMARY KEY, b int); CREATE INDEX c_b ON c (b); CREATE INDEX c_ab ON c (a, b)",
			"CLUSTER c USING c_b",
			"CREATE TABLE c2 (a int PRIMARY KEY); ALTER TABLE c2 CLUSTER ON c2_pkey; ALTER TABLE c2 SET WITHOUT CLUSTER",
			"CREATE TABLE r (id int, owner text, n numeric(10,2), gone int); INSERT INTO r VALUES (1, 'alice', 5), (2, 'bob', 50); GRANT ALL ON r TO PUBLIC",
			"ALTER TABLE r ENABLE ROW LEVEL SECURITY",
			"CREATE POLICY p_small ON r FOR SELECT TO bob USING (id < 2)",
			"CREATE POLICY p_dropped ON r USING (true)",
			"DROP POLICY p_dropped ON r",
			"CREATE TABLE o (id int, owner text); INSERT INTO o VALUES (1, 'bob'); GRANT ALL ON o TO PUBLIC",
			"ALTER TABLE o ENABLE ROW LEVEL SECURITY; ALTER TABLE o FORCE ROW LEVEL SECURITY",
			"CREATE POLICY p_owner ON o USING (owner = current_user) WITH CHECK (owner = current_user AND id > 0)",
			`CREATE POLICY "P mixed" ON o AS RESTRICTIVE FOR UPDATE TO alice, bob USING (id IN (1, 2, 3)) WITH CHECK (owner LIKE 'a''%')`,
			"CREATE POLICY p_ins ON o FOR INSERT WITH CHECK (length(owner) > 1 OR id = -1)",
			"CREATE POLICY p_long ON o FOR DELETE USING (owner <> '" + strings.Repeat("x", 3000) + "')",
			"CREATE POLICY p_sub ON o FOR SELECT USING (EXISTS (SELECT 1 FROM r WHERE r.owner = o.owner) OR owner IN (SELECT owner FROM r WHERE n::numeric(5,1) > 1)) /* c */",
			"CREATE TABLE i (id int); INSERT INTO i VALUES (1); GRANT ALL ON i TO PUBLIC; ALTER TABLE i ENABLE ROW LEVEL SECURITY; CREATE POLICY p_in ON i USING (id IN (1, 2))",
			"CREATE TABLE f (id int); ALTER TABLE f ENABLE ROW LEVEL SECURITY; ALTER TABLE f FORCE ROW LEVEL SECURITY; ALTER TABLE f NO FORCE ROW LEVEL SECURITY; ALTER TABLE f DISABLE ROW LEVEL SECURITY",
			"CREATE TABLE d (id int); ALTER TABLE d ENABLE ROW LEVEL SECURITY; CREATE POLICY p_d ON d USING (id = 1); DROP TABLE d",
			"ALTER TABLE r RENAME COLUMN n TO n2; ALTER TABLE r DROP COLUMN gone",
		} {
			node.SafePSQL(db, q)
		}
	}

	const flags = `SELECT string_agg(relname || ' ' || relrowsecurity::text || ' ' || relforcerowsecurity::text, ',' ORDER BY relname) FROM pg_class WHERE relname IN ('r', 'o', 'f')`
	const wantFlags = "f false false,o true true,r true false"
	const clustered = `SELECT string_agg(indexrelid::regclass::text, ',') FROM pg_index WHERE indisclustered`
	const policies = `SELECT string_agg(polname || ' ' || polrelid::regclass::text || ' ' || polcmd::text || ' ' || polpermissive::text, ',' ORDER BY polname) FROM pg_policy`
	const wantPolicies = "P mixed o w false,p_in i * true,p_ins o a true,p_long o d true,p_owner o * true,p_small r r true,p_sub o r true"
	dump := func(db string) string {
		t.Helper()
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "-s", "-d", node.ConnStr()+" dbname="+db).CombinedOutput()
		if err != nil {
			t.Fatalf("pg_dump %s: %v\n%s", db, err, out)
		}
		var kept []string
		for line := range strings.Lines(string(out)) {
			if strings.Contains(line, "POLICY") || strings.Contains(line, "ROW LEVEL") || strings.Contains(line, "CLUSTER ON") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "")
	}
	before := map[string]string{}
	for _, db := range dbs {
		before[db] = dump(db)
	}
	check := func(what string) {
		t.Helper()
		for _, db := range dbs {
			for _, c := range [][2]string{{flags, wantFlags}, {clustered, "c_b"}, {policies, wantPolicies}} {
				if got := node.SafePSQL(db, c[0]); got != c[1] {
					t.Errorf("%s, database %s: %q, want %q", what, db, got, c[1])
				}
			}
			if got := dump(db); got != before[db] {
				t.Errorf("%s, database %s: pg_dump\n%s\nbefore\n%s", what, db, got, before[db])
			}
		}
	}
	check("before")
	for _, want := range []string{
		`USING ((id = ANY (ARRAY[1, 2, 3]))) WITH CHECK ((owner ~~ 'a''%'::text))`,
		`USING ((EXISTS (SELECT 1 FROM public.r AS r(id, owner, n) WHERE r.owner = o.owner) OR owner IN (SELECT owner FROM public.r AS r(id, owner, n) WHERE n::numeric(5,1) > 1)))`,
	} {
		if !strings.Contains(before["postgres"], want) {
			t.Errorf("pg_dump lacks %s", want)
		}
	}

	lsn := node.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	if !node.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_stat_replication WHERE '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
		t.Fatalf("the standby did not replay %s", lsn)
	}
	for _, db := range dbs {
		for _, c := range [][2]string{
			{flags, wantFlags}, {clustered, "c_b"}, {policies, wantPolicies},
			{"SELECT count(*) FROM r", "2"},
			// goopg wrote this policy as PG does, so PG applies it.
			{"SET ROLE bob; SELECT string_agg(id::text, ',') FROM r", "SET\n1"},
			{"SET ROLE alice; SELECT count(*) FROM r", "SET\n0"},
			{"SET ROLE bob; SELECT count(*) FROM o", "SET\n1"},
			{"SET ROLE alice; SELECT count(*) FROM o", "SET\n0"},
			// An IN list is not covered yet: the table opens, but the policy
			// shows no row.
			{"SELECT count(*) FROM i", "1"},
			{"SET ROLE bob; SELECT count(*) FROM i", "SET\n0"},
			{"SELECT count(*) FROM o", "1"},
			// The index on (polrelid, polname) finds the rows.
			{"SET enable_seqscan = off; SELECT polname FROM pg_policy WHERE polrelid = 'r'::regclass", "SET\np_small"},
		} {
			if got := standby.SafePSQL(db, c[0]); got != c[1] && "SET\n"+got != c[1] {
				t.Errorf("PG 18.3 standby, database %s: %s = %q, want %q", db, c[0], got, c[1])
			}
		}
	}

	// A rolled-back change leaves everything as it was. After the standby's
	// checks: it loses catalog rows on any rolled-back DDL (M0150-0047).
	for _, db := range dbs {
		node.SafePSQL(db, "BEGIN; DROP POLICY p_ins ON o; CREATE POLICY p_rolled ON o USING (true); CLUSTER c USING c_ab; ALTER TABLE f ENABLE ROW LEVEL SECURITY; ROLLBACK")
	}
	check("rollback")

	for _, what := range []string{"first restart", "second restart"} {
		node.Restart()
		check(what)
	}
	// Changes after a restart find the rows they replace.
	for _, db := range dbs {
		node.SafePSQL(db, "ALTER TABLE c SET WITHOUT CLUSTER; DROP POLICY p_small ON r; ALTER TABLE o NO FORCE ROW LEVEL SECURITY; DROP POLICY p_long ON o; ALTER TABLE o RENAME TO o2")
	}
	node.Restart()
	for _, db := range dbs {
		for _, c := range [][2]string{
			{clustered, ""}, {policies, "P mixed o2 w false,p_in i * true,p_ins o2 a true,p_owner o2 * true,p_sub o2 r true"},
			{"SELECT relforcerowsecurity FROM pg_class WHERE relname = 'o2'", "f"},
		} {
			if got := node.SafePSQL(db, c[0]); got != c[1] {
				t.Errorf("after changes and a restart, database %s: %q, want %q", db, got, c[1])
			}
		}
	}
}

// TestPort_ApplyWorkerRefusesRowSecurityAfterRestart: the apply worker does not
// write into a table whose row security applies to the role it runs as, also
// after the subscriber restarted (TargetPrivilegesCheck, worker.c). The PG 18.3
// subscriber is the oracle. M0149-0122.
func TestPort_ApplyWorkerRefusesRowSecurityAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		new  func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
	}{{"pg18-subscriber", tapnode.NewPG}, {"goopg-subscriber", tapnode.NewGoopg}} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tapnode.NewPG(t, repo, "pub"), tc.new(t, repo, "sub")
			pub.AppendConf("wal_level = logical")
			pub.Start()
			sub.Start()
			pub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY); CREATE PUBLICATION p FOR TABLE t")
			sub.SafePSQL("postgres", "CREATE ROLE alice; CREATE TABLE t (a int PRIMARY KEY); ALTER TABLE t OWNER TO alice")
			sub.SafePSQL("postgres", fmt.Sprintf("CREATE SUBSCRIPTION s CONNECTION '%s' PUBLICATION p", pub.ConnStr()+" dbname=postgres"))
			pub.SafePSQL("postgres", "INSERT INTO t VALUES (1)")
			if !sub.PollQueryUntil("postgres", "SELECT count(*) FROM t", "1") {
				t.Fatal("the first row did not arrive")
			}
			sub.SafePSQL("postgres", "ALTER TABLE t ENABLE ROW LEVEL SECURITY; ALTER TABLE t FORCE ROW LEVEL SECURITY")
			sub.Restart()
			log, err := os.ReadFile(sub.LogPath())
			if err != nil {
				t.Fatal(err)
			}
			pub.SafePSQL("postgres", "INSERT INTO t VALUES (2)")
			const want = `cannot replicate into relation with row-level security enabled`
			if !sub.PollQueryUntil("postgres", "SELECT apply_error_count > 0 FROM pg_stat_subscription_stats", "t") {
				t.Errorf("the apply worker reported no error; rows: %s", sub.SafePSQL("postgres", "SELECT count(*) FROM t"))
			}
			now, err := os.ReadFile(sub.LogPath())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(now[min(len(log), len(now)):]), want) {
				t.Errorf("no %q in the log after the restart", want)
			}
			if got := sub.SafePSQL("postgres", "SELECT count(*) FROM t"); got != "1" {
				t.Errorf("%s rows after the refused insert, want 1", got)
			}
			sub.SafePSQL("postgres", "ALTER TABLE t NO FORCE ROW LEVEL SECURITY")
			if !sub.PollQueryUntil("postgres", "SELECT count(*) FROM t", "2") {
				t.Errorf("the row did not arrive after NO FORCE")
			}
		})
	}
}

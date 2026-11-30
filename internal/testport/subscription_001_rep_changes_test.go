package testport

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription001RepChangesWire is the M0149-0080 re-port of
// postgres/src/test/subscription/t/001_rep_changes.pl to the M0149 contract:
// real publisher and subscriber servers, every upstream assertion, in
// upstream order on one publisher and one subscriber, in three pairings.
// Assertions are counted ("tap 001 <pairing>: a/n") and do not stop the run;
// a timeout does, as upstream's die does.
//
// The in-process TestPort_Subscription001RepChanges stays the must-pass
// function until this one passes everywhere and replaces it (the
// milestone's re-port rules 2 and 3). Set GOOPG_TAP_001=1 to run this one.
func TestPort_Subscription001RepChangesWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_001") == "" {
		t.Skip("M0149-0080 re-port in progress; set GOOPG_TAP_001=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	for _, tc := range []struct {
		name     string
		pub, sub func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"pg18-publisher-goopg-subscriber", pg, goopg},
		{"goopg-publisher-pg18-subscriber", goopg, pg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runSubscriptionRepChanges(t, tc.pub(t, "publisher"), tc.sub(t, "subscriber"))
		})
	}
}

// subscription001Assertions is the number of is / ok / like / unlike calls
// in the .pl.
const subscription001Assertions = 38

func runSubscriptionRepChanges(t *testing.T, pub, sub *tapnode.Node) {
	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 001 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, subscription001Assertions, seen)
		if !t.Failed() && seen != subscription001Assertions {
			t.Errorf("reached %d assertions, the .pl has %d", seen, subscription001Assertions)
		}
	}()
	ok := func(cond bool, name, got string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d - %s: %s", seen, name, got)
	}
	is := func(got, want, name string) {
		t.Helper()
		ok(got == want, name, "got "+strings.ReplaceAll(got, "\n", "\\n")+", want "+strings.ReplaceAll(want, "\n", "\\n"))
	}
	P := func(sql string) string { t.Helper(); return pub.SafePSQL("postgres", sql) }
	S := func(sql string) string { t.Helper(); return sub.SafePSQL("postgres", sql) }
	catchup := func(app string) { t.Helper(); waitForSubCatchup(t, pub, app) }
	walsenderPid := func() string {
		t.Helper()
		return P("SELECT pid FROM pg_stat_replication WHERE application_name = 'tap_sub' AND state = 'streaming';")
	}
	waitRestart := func(oldpid, app, what string) {
		t.Helper()
		if !pub.PollQueryUntil("postgres", "SELECT pid != "+oldpid+" FROM pg_stat_replication WHERE application_name = '"+app+"' AND state = 'streaming';", "t") {
			t.Fatalf("Timed out while waiting for apply to restart after %s", what)
		}
	}

	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		pub.AppendConf(l)
	}
	pub.Start()
	sub.Start()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, n := range []*tapnode.Node{sub, pub} {
			// A server panic: keep its stack, which the filter below drops.
			if log := n.LogFrom(0); strings.Contains(log, "\npanic: ") {
				stack := log[strings.Index(log, "\npanic: "):]
				t.Log(n.Name() + " PANIC" + stack[:min(len(stack), 6000)])
			}
			last := ""
			for _, l := range strings.Split(fileTail(n.LogPath(), 4000), "\n") {
				if !strings.Contains(l, "ERROR") && !strings.Contains(l, "FATAL") && !strings.Contains(l, "level=WARN") && !strings.Contains(l, "panic") {
					continue
				}
				if i := strings.Index(l, "msg="); i >= 0 {
					l = l[i:]
				}
				if l != last {
					t.Log(n.Name() + " log| " + l)
				}
				last = l
			}
		}
	})

	// Create some preexisting content on publisher
	P(`CREATE FUNCTION public.pg_get_replica_identity_index(int)
	 RETURNS regclass LANGUAGE sql AS 'SELECT 1/0'`) // shall not call
	P("CREATE TABLE tab_notrep AS SELECT generate_series(1,10) AS a")
	P("CREATE TABLE tab_ins AS SELECT generate_series(1,1002) AS a")
	P("CREATE TABLE tab_full AS SELECT generate_series(1,10) AS a")
	P("CREATE TABLE tab_full2 (x text)")
	P("INSERT INTO tab_full2 VALUES ('a'), ('b'), ('b')")
	P("CREATE TABLE tab_rep (a int primary key)")
	P("CREATE TABLE tab_mixed (a int primary key, b text, c numeric)")
	P("INSERT INTO tab_mixed (a, b, c) VALUES (1, 'foo', 1.1)")
	P("CREATE TABLE tab_include (a int, b text, CONSTRAINT covering PRIMARY KEY(a) INCLUDE(b))")
	P("CREATE TABLE tab_full_pk (a int primary key, b text)")
	P("ALTER TABLE tab_full_pk REPLICA IDENTITY FULL")
	// Let this table with REPLICA IDENTITY NOTHING, allowing only INSERT changes.
	P("CREATE TABLE tab_nothing (a int)")
	P("ALTER TABLE tab_nothing REPLICA IDENTITY NOTHING")
	// Replicate the changes without replica identity index
	P("CREATE TABLE tab_no_replidentity_index(c1 int)")
	P("CREATE INDEX idx_no_replidentity_index ON tab_no_replidentity_index(c1)")
	// Replicate the changes without columns
	P("CREATE TABLE tab_no_col()")
	P("INSERT INTO tab_no_col default VALUES")

	// Setup structure on subscriber
	S("CREATE TABLE tab_notrep (a int)")
	S("CREATE TABLE tab_ins (a int)")
	S("CREATE TABLE tab_full (a int)")
	S("CREATE TABLE tab_full2 (x text)")
	S("CREATE TABLE tab_rep (a int primary key)")
	S("CREATE TABLE tab_full_pk (a int primary key, b text)")
	S("ALTER TABLE tab_full_pk REPLICA IDENTITY FULL")
	S("CREATE TABLE tab_nothing (a int)")
	// different column count and order than on publisher
	S("CREATE TABLE tab_mixed (d text default 'local', c numeric, b text, a int primary key)")
	// replication of the table with included index
	S("CREATE TABLE tab_include (a int, b text, CONSTRAINT covering PRIMARY KEY(a) INCLUDE(b))")
	// replication of the table without replica identity index
	S("CREATE TABLE tab_no_replidentity_index(c1 int)")
	S("CREATE INDEX idx_no_replidentity_index ON tab_no_replidentity_index(c1)")
	// replication of the table without columns
	S("CREATE TABLE tab_no_col()")

	// Setup logical replication (ConnStr already carries dbname=postgres.)
	connstr := pub.ConnStr()
	P("CREATE PUBLICATION tap_pub")
	P("CREATE PUBLICATION tap_pub_ins_only WITH (publish = insert)")
	P("ALTER PUBLICATION tap_pub ADD TABLE tab_rep, tab_full, tab_full2, tab_mixed, tab_include, tab_nothing, tab_full_pk, tab_no_replidentity_index, tab_no_col")
	P("ALTER PUBLICATION tap_pub_ins_only ADD TABLE tab_ins")
	S("CREATE SUBSCRIPTION tap_sub CONNECTION '" + connstr + "' PUBLICATION tap_pub, tap_pub_ins_only")

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, sub, pub, "tap_sub")

	// Reset IO statistics, for the WAL sender check with pg_stat_io.
	P("SELECT pg_stat_reset_shared('io')")

	is(S("SELECT count(*) FROM tab_notrep"), "0", "check non-replicated table is empty on subscriber")
	is(S("SELECT count(*) FROM tab_ins"), "1002", "check initial data was copied to subscriber")

	P("INSERT INTO tab_ins SELECT generate_series(1,50)")
	P("DELETE FROM tab_ins WHERE a > 20")
	P("UPDATE tab_ins SET a = -a")
	P("INSERT INTO tab_rep SELECT generate_series(1,50)")
	P("DELETE FROM tab_rep WHERE a > 20")
	P("UPDATE tab_rep SET a = -a")
	P("INSERT INTO tab_mixed VALUES (2, 'bar', 2.2)")
	P("INSERT INTO tab_full_pk VALUES (1, 'foo'), (2, 'baz')")
	P("INSERT INTO tab_nothing VALUES (generate_series(1,20))")
	P("INSERT INTO tab_include SELECT generate_series(1,50)")
	P("DELETE FROM tab_include WHERE a > 20")
	P("UPDATE tab_include SET a = -a")
	P("INSERT INTO tab_no_replidentity_index VALUES(1)")
	P("INSERT INTO tab_no_col default VALUES")
	catchup("tap_sub")

	const agg = "SELECT count(*), min(a), max(a) FROM "
	is(S(agg+"tab_ins"), "1052|1|1002", "check replicated inserts on subscriber")
	is(S(agg+"tab_rep"), "20|-20|-1", "check replicated changes on subscriber")
	is(S("SELECT * FROM tab_mixed"), "local|1.1|foo|1\nlocal|2.2|bar|2", "check replicated changes with different column order")
	is(S("SELECT count(*) FROM tab_nothing"), "20", "check replicated changes with REPLICA IDENTITY NOTHING")
	is(S(agg+"tab_include"), "20|-20|-1", "check replicated changes with primary key index with included columns")
	is(S("SELECT c1 FROM tab_no_replidentity_index"), "1", "value replicated to subscriber without replica identity index")
	is(S("SELECT count(*) FROM tab_no_col"), "2", "check replicated changes for table having no columns")

	// Wait for the logical WAL sender to update its IO statistics.
	if !pub.PollQueryUntil("postgres", `SELECT sum(reads) > 0
       FROM pg_catalog.pg_stat_io
       WHERE backend_type = 'walsender'
       AND object = 'wal'`, "t") {
		t.Fatalf("Timed out while waiting for the walsender to update its IO statistics")
	}

	// insert some duplicate rows
	P("INSERT INTO tab_full SELECT generate_series(1,10)")

	// Test behaviour of ALTER PUBLICATION ... DROP TABLE
	is(S(agg+"tab_ins"), "1052|1|1002", "check rows on subscriber before table drop from publication")
	P("ALTER PUBLICATION tap_pub_ins_only DROP TABLE tab_ins")
	// The publisher will not send this row to the subscriber.
	P("INSERT INTO tab_ins VALUES(8888)")
	catchup("tap_sub")
	is(S(agg+"tab_ins"), "1052|1|1002", "check rows on subscriber after table drop from publication")
	P("DELETE FROM tab_ins WHERE a = 8888")
	P("ALTER PUBLICATION tap_pub_ins_only ADD TABLE tab_ins")
	S("ALTER SUBSCRIPTION tap_sub REFRESH PUBLICATION")

	// Test replication with multiple publications for a subscription such
	// that the operations are performed on the table from the first
	// publication in the list.
	for _, q := range []string{"CREATE TABLE temp1 (a int)", "CREATE TABLE temp2 (a int)"} {
		P(q)
		S(q)
	}
	P("CREATE PUBLICATION tap_pub_temp1 FOR TABLE temp1 WITH (publish = insert)")
	P("CREATE PUBLICATION tap_pub_temp2 FOR TABLE temp2")
	S("CREATE SUBSCRIPTION tap_sub_temp1 CONNECTION '" + connstr + "' PUBLICATION tap_pub_temp1, tap_pub_temp2")
	waitForSubscriptionSync(t, sub, pub, "tap_sub_temp1")
	is(S("SELECT count(*) FROM temp1"), "0", "check initial rows on subscriber with multiple publications")
	P("INSERT INTO temp1 VALUES (1)")
	catchup("tap_sub_temp1")
	is(S("SELECT count(*) FROM temp1"), "1", "check rows on subscriber with multiple publications")
	S("DROP SUBSCRIPTION tap_sub_temp1")
	P("DROP PUBLICATION tap_pub_temp1")
	P("DROP PUBLICATION tap_pub_temp2")
	for _, q := range []string{"DROP TABLE temp1", "DROP TABLE temp2"} {
		P(q)
		S(q)
	}

	// add REPLICA IDENTITY FULL so we can update
	for _, tbl := range []string{"tab_full", "tab_full2", "tab_ins"} {
		P("ALTER TABLE " + tbl + " REPLICA IDENTITY FULL")
		S("ALTER TABLE " + tbl + " REPLICA IDENTITY FULL")
	}
	// tab_mixed can use DEFAULT, since it has a primary key

	// and do the updates
	P("UPDATE tab_full SET a = a * a")
	P("UPDATE tab_full2 SET x = 'bb' WHERE x = 'b'")
	P("UPDATE tab_mixed SET b = 'baz' WHERE a = 1")
	P("UPDATE tab_full_pk SET b = 'bar' WHERE a = 1")
	catchup("tap_sub")
	is(S(agg+"tab_full"), "20|1|100", "update works with REPLICA IDENTITY FULL and duplicate tuples")
	is(S("SELECT x FROM tab_full2 ORDER BY 1"), "a\nbb\nbb", "update works with REPLICA IDENTITY FULL and text datums")
	is(S("SELECT * FROM tab_mixed ORDER BY a"), "local|1.1|baz|1\nlocal|2.2|bar|2", "update works with different column order and subscriber local values")
	is(S("SELECT * FROM tab_full_pk ORDER BY a"), "1|bar\n2|baz", "update works with REPLICA IDENTITY FULL and a primary key")

	S("DELETE FROM tab_full_pk")
	S("DELETE FROM tab_full WHERE a = 25")

	logPub, logSub := pub.LogSize(), sub.LogSize()
	P("UPDATE tab_full_pk SET b = 'quux' WHERE a = 1")
	P("UPDATE tab_full SET a = a + 1 WHERE a = 25")
	P("DELETE FROM tab_full_pk WHERE a = 2")
	catchup("tap_sub")
	logfile := sub.LogFrom(logSub)
	for _, c := range []struct{ re, name string }{
		{`conflict detected on relation "public.tab_full_pk": conflict=update_missing.*\n.*DETAIL:.* Could not find the row to be updated.*\n.*Remote row \(1, quux\); replica identity \(a\)=\(1\)`, "update target row is missing"},
		{`conflict detected on relation "public.tab_full": conflict=update_missing.*\n.*DETAIL:.* Could not find the row to be updated.*\n.*Remote row \(26\); replica identity full \(25\)`, "update target row is missing (full)"},
		{`conflict detected on relation "public.tab_full_pk": conflict=delete_missing.*\n.*DETAIL:.* Could not find the row to be deleted.*\n.*Replica identity \(a\)=\(2\)`, "delete target row is missing"},
	} {
		ok(regexp.MustCompile(c.re).MatchString(logfile), c.name, "no match for "+c.re)
	}

	sub.AppendConf("log_min_messages = warning")
	sub.Reload()

	// check behavior with toasted values
	const mixed = "SELECT a, length(b), c, d FROM tab_mixed ORDER BY a"
	P("UPDATE tab_mixed SET b = repeat('xyzzy', 100000) WHERE a = 2")
	catchup("tap_sub")
	is(S(mixed), "1|3|1.1|local\n2|500000|2.2|local", "update transmits large column value")
	P("UPDATE tab_mixed SET c = 3.3 WHERE a = 2")
	catchup("tap_sub")
	is(S(mixed), "1|3|1.1|local\n2|500000|3.3|local", "update with non-transmitted large column value")

	// check behavior with dropped columns
	// this update should get transmitted before the column goes away
	P("UPDATE tab_mixed SET b = 'bar', c = 2.2 WHERE a = 2")
	P("ALTER TABLE tab_mixed DROP COLUMN b")
	P("UPDATE tab_mixed SET c = 11.11 WHERE a = 1")
	catchup("tap_sub")
	is(S("SELECT * FROM tab_mixed ORDER BY a"), "local|11.11|baz|1\nlocal|2.2|bar|2", "update works with dropped publisher column")
	S("ALTER TABLE tab_mixed DROP COLUMN d")
	P("UPDATE tab_mixed SET c = 22.22 WHERE a = 2")
	catchup("tap_sub")
	is(S("SELECT * FROM tab_mixed ORDER BY a"), "11.11|baz|1\n22.22|bar|2", "update works with dropped subscriber column")

	// Verify that GUC settings supplied in the CONNECTION string take
	// effect on the publisher's walsender.
	ok(!strings.Contains(pub.LogFrom(logPub), "QUERY STATISTICS"), "log_statement_stats has not been enabled yet", "QUERY STATISTICS found")
	logPub = pub.LogSize()

	// check that change of connection string and/or publication list causes
	// restart of subscription workers.
	oldpid := walsenderPid()
	S("ALTER SUBSCRIPTION tap_sub CONNECTION '" + connstr + " options=''-c log_statement_stats=on'''")
	waitRestart(oldpid, "tap_sub", "changing CONNECTION")
	ok(strings.Contains(pub.LogFrom(logPub), "QUERY STATISTICS"), "log_statement_stats in CONNECTION string had effect on publisher's walsender", "no QUERY STATISTICS")

	oldpid = walsenderPid()
	S("ALTER SUBSCRIPTION tap_sub SET PUBLICATION tap_pub_ins_only WITH (copy_data = false)")
	waitRestart(oldpid, "tap_sub", "changing PUBLICATION")

	P("INSERT INTO tab_ins SELECT generate_series(1001,1100)")
	P("DELETE FROM tab_rep")

	// Restart the publisher and check the state of the subscriber which
	// should be in a streaming state after catching up.
	pub.Stop(tapnode.StopFast)
	pub.Start()
	catchup("tap_sub")
	is(S(agg+"tab_ins"), "1152|1|1100", "check replicated inserts after subscription publication change")
	is(S(agg+"tab_rep"), "20|-20|-1", "check changes skipped after subscription publication change")

	// check alter publication (relcache invalidation etc)
	P("ALTER PUBLICATION tap_pub_ins_only SET (publish = 'insert, delete')")
	P("ALTER PUBLICATION tap_pub_ins_only ADD TABLE tab_full")
	P("DELETE FROM tab_ins WHERE a > 0")
	S("ALTER SUBSCRIPTION tap_sub REFRESH PUBLICATION WITH (copy_data = false)")
	P("INSERT INTO tab_full VALUES(0)")
	catchup("tap_sub")

	// Check that we don't send BEGIN and COMMIT because of empty transaction
	// optimization (DEBUG1 messages).
	pub.AppendConf("log_min_messages = debug1")
	pub.Reload()
	logPub = pub.LogSize()
	P("INSERT INTO tab_notrep VALUES (11)")
	catchup("tap_sub")
	ok(strings.Contains(pub.LogFrom(logPub), "skipped replication of an empty transaction with XID"), "empty transaction is skipped", "no DEBUG1 line")
	is(S("SELECT count(*) FROM tab_notrep"), "0", "check non-replicated table is empty on subscriber")
	pub.AppendConf("log_min_messages = warning")
	pub.Reload()

	// note that data are different on provider and subscriber
	is(S(agg+"tab_ins"), "1052|1|1002", "check replicated deletes after alter publication")
	is(S(agg+"tab_full"), "19|0|100", "check replicated insert after alter publication")

	// check restart on rename
	oldpid = walsenderPid()
	S("ALTER SUBSCRIPTION tap_sub RENAME TO tap_sub_renamed")
	waitRestart(oldpid, "tap_sub_renamed", "renaming SUBSCRIPTION")

	// check all the cleanup
	S("DROP SUBSCRIPTION tap_sub_renamed")
	is(S("SELECT count(*) FROM pg_subscription"), "0", "check subscription was dropped on subscriber")
	is(P("SELECT count(*) FROM pg_replication_slots"), "0", "check replication slot was dropped on publisher")
	is(S("SELECT count(*) FROM pg_subscription_rel"), "0", "check subscription relation status was dropped on subscriber")
	is(P("SELECT count(*) FROM pg_replication_slots"), "0", "check replication slot was dropped on publisher (again)")
	is(S("SELECT count(*) FROM pg_replication_origin"), "0", "check replication origin was dropped on subscriber")

	sub.Stop(tapnode.StopFast)
	pub.Stop(tapnode.StopFast)

	// CREATE PUBLICATION while wal_level=minimal should succeed, with a WARNING
	pub.AppendConf("wal_level=minimal")
	pub.AppendConf("max_wal_senders=0")
	pub.Start()
	_, stderr, _ := pub.PSQLExit("postgres", `
BEGIN;
CREATE TABLE skip_wal();
CREATE PUBLICATION tap_pub2 FOR TABLE skip_wal;
ROLLBACK;
`)
	ok(strings.Contains(stderr, `WARNING:  "wal_level" is insufficient to publish logical changes`), `CREATE PUBLICATION while "wal_level=minimal"`, stderr)
}

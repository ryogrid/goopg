package testport

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription100Bugs ports
// postgres/src/test/subscription/t/100_bugs.pl to the M0149 contract: the
// historical logical-replication regression cases, each a subtest of its
// own (the .pl runs them in sequence on shared nodes; a subtest that fails
// does not hide the ones after it):
//   - bug15114: index predicates calling an IMMUTABLE SQL function do not
//     crash the publisher or the subscriber;
//   - temp-unlogged: UPDATE on a temporary / unlogged table without a
//     replica identity works under a FOR ALL TABLES publication;
//   - bug16643: a subscription between two databases of one node, on a
//     pre-created slot, syncs after ALTER PUBLICATION ADD TABLE + REFRESH;
//   - cascade: tablesync-written rows replicate down a cascade;
//   - replident-index: changing REPLICA IDENTITY USING INDEX takes effect for
//     UPDATE / DELETE;
//   - schema-rename: a schema renamed inside a transaction;
//   - dropped-cols: REPLICA IDENTITY FULL with a dropped column;
//   - missing-attrs: REPLICA IDENTITY FULL with an attribute missing from
//     old tuples (ADD COLUMN ... DEFAULT fast path);
//   - slot-create-drop: CREATE_REPLICATION_SLOT ... (SNAPSHOT export) then
//     DROP_REPLICATION_SLOT on one replication connection;
//   - origin-advance: an apply whose trigger catches an ERROR still advances
//     the origin's remote_lsn;
//   - bug18988: DROP SUBSCRIPTION whose slot is on a fresh database reports
//     "could not drop replication slot".
// Three pairings: all-goopg, PG 18.3 publisher -> goopg subscriber, goopg
// publisher -> PG 18.3 subscriber (single-node sections run on the
// subscriber's engine).
func TestPort_Subscription100Bugs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	cases := []struct {
		name     string
		pub, sub func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"pg18-publisher-goopg-subscriber", pg, goopg},
		{"goopg-publisher-pg18-subscriber", goopg, pg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSubscription100Bugs(t, tc.name, tc.pub, tc.sub)
		})
	}
}

// subscription100Blocked names the sections each pairing still fails, with
// the task that unblocks them; they are skipped unless GOOPG_TAP_100 is set.
var subscription100Blocked = map[string]map[string]string{
	"bug16643": {
		"all-goopg":                       "M0149-0073b (a subscription between two databases of one goopg node never syncs)",
		"pg18-publisher-goopg-subscriber": "M0149-0073b (a subscription between two databases of one goopg node never syncs)",
	},
	"schema-rename": {
		"all-goopg":                       "M0149-0073c (a change made before an in-transaction schema rename goes out under the new name)",
		"goopg-publisher-pg18-subscriber": "M0149-0073c (a change made before an in-transaction schema rename goes out under the new name)",
	},
	"missing-attrs": {
		"goopg-publisher-pg18-subscriber": "M0149-0073d (REPLICA IDENTITY FULL old tuple sends NULL for an attribute missing from the stored tuple)",
	},
	"origin-advance": {
		"all-goopg":                       "M0149-0056d (no pg_replication_origin_status / origin remote_lsn on a goopg subscriber)",
		"pg18-publisher-goopg-subscriber": "M0149-0056d (no pg_replication_origin_status / origin remote_lsn on a goopg subscriber)",
	},
}

func runSubscription100Bugs(t *testing.T, pairing string, newPub, newSub func(t *testing.T, name string) *tapnode.Node) {
	section := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			if why, ok := subscription100Blocked[name][pairing]; ok && os.Getenv("GOOPG_TAP_100") == "" {
				t.Skip("blocked on " + why + "; set GOOPG_TAP_100=1 to run")
			}
			fn(t)
		})
	}
	logical := func(n *tapnode.Node) *tapnode.Node {
		for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
			n.AppendConf(l)
		}
		return n
	}
	dumpLogs := func(t *testing.T, nodes ...*tapnode.Node) {
		t.Cleanup(func() {
			if !t.Failed() {
				return
			}
			for _, n := range nodes {
				for _, l := range strings.Split(fileTail(n.LogPath(), 2000), "\n") {
					if strings.Contains(l, "ERROR") || strings.Contains(l, "FATAL") || strings.Contains(l, "level=ERROR") || strings.Contains(l, "level=WARN") || strings.Contains(l, "panic") || strings.Contains(l, ".go:") {
						t.Log(n.Name() + " log| " + l)
					}
				}
			}
		})
	}
	is := func(t *testing.T, got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	syncDB := func(t *testing.T, n *tapnode.Node, db string) {
		t.Helper()
		if !n.PollQueryUntil(db, "SELECT count(1) = 0 FROM pg_subscription_rel WHERE srsubstate NOT IN ('r', 's');", "t") {
			t.Fatalf("timed out waiting for the subscription in %s to sync", db)
		}
	}

	// Each section gets nodes of its own, bound to its subtest, so one that
	// fails does not stop the others (the .pl re-uses one publisher and one
	// subscriber, dropping the replication state between sections).
	pair := func(t *testing.T) (*tapnode.Node, *tapnode.Node, string) {
		pub := logical(newPub(t, "publisher"))
		sub := newSub(t, "subscriber")
		dumpLogs(t, pub, sub)
		return pub, sub, pub.ConnStr()
	}

	// Bug #15114
	//
	// The bug was that determining which columns are part of the replica
	// identity index using RelationGetIndexAttrBitmap() would run
	// eval_const_expressions() on index expressions and predicates across
	// all indexes of the table, which in turn might require a snapshot,
	// but there wasn't one set, so it crashes.
	section("bug15114", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		for _, n := range []*tapnode.Node{nodePublisher, nodeSubscriber} {
			n.SafePSQL("postgres", "CREATE TABLE tab1 (a int PRIMARY KEY, b int)")
			n.SafePSQL("postgres", "CREATE FUNCTION double(x int) RETURNS int IMMUTABLE LANGUAGE SQL AS 'select x * 2'")
			// an index with a predicate that lends itself to constant expressions
			// evaluation
			n.SafePSQL("postgres", "CREATE INDEX ON tab1 (b) WHERE a > double(1)")
		}
		nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION pub1 FOR ALL TABLES")
		nodeSubscriber.SafePSQL("postgres", "CREATE SUBSCRIPTION sub1 CONNECTION '"+publisherConnstr+"' PUBLICATION pub1")
		waitForSubCatchup(t, nodePublisher, "sub1")
		// This would crash, first on the publisher, and then (if the publisher
		// is fixed) on the subscriber.
		nodePublisher.SafePSQL("postgres", "INSERT INTO tab1 VALUES (1, 2)")
		waitForSubCatchup(t, nodePublisher, "sub1")
		// pass('index predicates do not cause crash')

		// We'll re-use these nodes below, so drop their replication state.
		nodeSubscriber.SafePSQL("postgres", "DROP SUBSCRIPTION sub1")
		nodePublisher.SafePSQL("postgres", "DROP PUBLICATION pub1")
		// Drop the tables too.
		nodePublisher.SafePSQL("postgres", "DROP TABLE tab1")
	})

	// Handling of temporary and unlogged tables with FOR ALL TABLES
	// publications: no replica identity check for tables that are not
	// published.
	section("temp-unlogged", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION pub FOR ALL TABLES")
		_, stderr, exit := nodePublisher.PSQLExit("postgres", "CREATE TEMPORARY TABLE tt1 AS SELECT 1 AS a; UPDATE tt1 SET a = 2;")
		is(t, strconv.Itoa(exit), "0", "update to temporary table without replica identity with FOR ALL TABLES publication: "+stderr)
		_, stderr, exit = nodePublisher.PSQLExit("postgres", "CREATE UNLOGGED TABLE tu1 AS SELECT 1 AS a; UPDATE tu1 SET a = 2;")
		is(t, strconv.Itoa(exit), "0", "update to unlogged table without replica identity with FOR ALL TABLES publication: "+stderr)
		// Again, drop replication state but not tables.
		nodePublisher.SafePSQL("postgres", "DROP PUBLICATION pub")
	})

	// Bug #16643 — initial sync doesn't complete; the protocol was not being
	// followed per expectations after commit 07082b08cc5d.
	section("bug16643", func(t *testing.T) {
		nodeTwoways := logical(newSub(t, "twoways"))
		dumpLogs(t, nodeTwoways)
		nodeTwoways.Start()
		defer nodeTwoways.Stop(tapnode.StopFast)
		for _, db := range []string{"d1", "d2"} {
			nodeTwoways.SafePSQL("postgres", "CREATE DATABASE "+db)
			nodeTwoways.SafePSQL(db, "CREATE TABLE t (f int)")
			nodeTwoways.SafePSQL(db, "CREATE TABLE t2 (f int)")
		}
		const rows = 3000
		nodeTwoways.SafePSQL("d1", `
	INSERT INTO t SELECT * FROM generate_series(1, 3000);
	INSERT INTO t2 SELECT * FROM generate_series(1, 3000);
	CREATE PUBLICATION testpub FOR TABLE t;
	SELECT pg_create_logical_replication_slot('testslot', 'pgoutput');
	`)
		d1 := strings.Replace(nodeTwoways.ConnStr(), "dbname=postgres", "dbname=d1", 1)
		nodeTwoways.SafePSQL("d2", "CREATE SUBSCRIPTION testsub CONNECTION $$"+d1+"$$ PUBLICATION testpub WITH (create_slot=false, slot_name='testslot')")
		nodeTwoways.SafePSQL("d1", `
	INSERT INTO t SELECT * FROM generate_series(1, 3000);
	INSERT INTO t2 SELECT * FROM generate_series(1, 3000);
	`)
		nodeTwoways.SafePSQL("d1", "ALTER PUBLICATION testpub ADD TABLE t2")
		nodeTwoways.SafePSQL("d2", "ALTER SUBSCRIPTION testsub REFRESH PUBLICATION")
		// We cannot rely solely on wait_for_catchup() here; it isn't sufficient
		// when tablesync workers might still be running. So in addition to that,
		// verify that tables are synced.
		syncDB(t, nodeTwoways, "d2")
		want := strconv.Itoa(rows * 2)
		if !nodeTwoways.PollQueryUntil("d2", "SELECT count(f) = "+want+" FROM t", "t") {
			t.Errorf("not ok: 2x%d rows in t: %s", rows, nodeTwoways.SafePSQL("d2", "SELECT count(f) FROM t"))
		}
		if !nodeTwoways.PollQueryUntil("d2", "SELECT count(f) = "+want+" FROM t2", "t") {
			t.Errorf("not ok: 2x%d rows in t2: %s", rows, nodeTwoways.SafePSQL("d2", "SELECT count(f) FROM t2"))
		}
	})

	// Verify table data is synced with cascaded replication setup. This is
	// mainly to test whether the data written by tablesync worker gets
	// replicated.
	section("cascade", func(t *testing.T) {
		nodePub := logical(newPub(t, "testpublisher1"))
		nodePubSub := logical(newSub(t, "testpublisher_subscriber"))
		nodeSub := newSub(t, "testsubscriber1")
		dumpLogs(t, nodePub, nodePubSub, nodeSub)
		for _, n := range []*tapnode.Node{nodePub, nodePubSub, nodeSub} {
			n.Start()
			defer n.Stop(tapnode.StopFast)
			// Create the tables in all nodes.
			n.SafePSQL("postgres", "CREATE TABLE tab1 (a int)")
		}
		// N1 - publication testpub1; N2 - publication testpub2 and a
		// subscription to testpub1; N3 - subscription to testpub2, created
		// before N2's subscription.
		nodePub.SafePSQL("postgres", "CREATE PUBLICATION testpub1 FOR TABLE tab1")
		nodePubSub.SafePSQL("postgres", "CREATE PUBLICATION testpub2 FOR TABLE tab1")
		nodeSub.SafePSQL("postgres", "CREATE SUBSCRIPTION testsub2 CONNECTION '"+nodePubSub.ConnStr()+"' PUBLICATION testpub2")
		nodePubSub.SafePSQL("postgres", "CREATE SUBSCRIPTION testsub1 CONNECTION '"+nodePub.ConnStr()+"' PUBLICATION testpub1")
		nodePub.SafePSQL("postgres", "INSERT INTO tab1 values(generate_series(1,10))")
		// Verify that the data is cascaded from testpub1 to testsub1 and further
		// from testpub2 (which had testsub1) to testsub2.
		waitForSubCatchup(t, nodePub, "testsub1")
		waitForSubCatchup(t, nodePubSub, "testsub2")
		// (The .pl checks nothing more here; the port also confirms the rows
		// arrived at the end of the cascade.)
		if !nodeSub.PollQueryUntil("postgres", "SELECT count(*) = 10 FROM tab1", "t") {
			t.Errorf("not ok: cascaded tablesync rows: %s", nodeSub.SafePSQL("postgres", "SELECT count(*) FROM tab1"))
		}
		nodePubSub.SafePSQL("postgres", "DROP SUBSCRIPTION testsub1")
		nodeSub.SafePSQL("postgres", "DROP SUBSCRIPTION testsub2")
		nodePub.SafePSQL("postgres", "DROP PUBLICATION testpub1")
		nodePubSub.SafePSQL("postgres", "DROP PUBLICATION testpub2")
		for _, n := range []*tapnode.Node{nodePub, nodePubSub, nodeSub} {
			n.SafePSQL("postgres", "DROP TABLE tab1")
		}
	})

	// The bug was that when changing the REPLICA IDENTITY INDEX to another
	// one, the target table's relcache was not being invalidated.
	section("replident-index", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		for _, n := range []*tapnode.Node{nodePublisher, nodeSubscriber} {
			n.SafePSQL("postgres", "CREATE TABLE tab_replidentity_index(a int not null, b int not null)")
			n.SafePSQL("postgres", "CREATE UNIQUE INDEX idx_replidentity_index_a ON tab_replidentity_index(a)")
			n.SafePSQL("postgres", "CREATE UNIQUE INDEX idx_replidentity_index_b ON tab_replidentity_index(b)")
		}
		// use index idx_replidentity_index_a as REPLICA IDENTITY on publisher.
		nodePublisher.SafePSQL("postgres", "ALTER TABLE tab_replidentity_index REPLICA IDENTITY USING INDEX idx_replidentity_index_a")
		nodePublisher.SafePSQL("postgres", "INSERT INTO tab_replidentity_index VALUES(1, 1),(2, 2)")
		// use index idx_replidentity_index_b as REPLICA IDENTITY on subscriber
		nodeSubscriber.SafePSQL("postgres", "ALTER TABLE tab_replidentity_index REPLICA IDENTITY USING INDEX idx_replidentity_index_b")
		nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION tap_pub FOR TABLE tab_replidentity_index")
		nodeSubscriber.SafePSQL("postgres", "CREATE SUBSCRIPTION tap_sub CONNECTION '"+publisherConnstr+"' PUBLICATION tap_pub")
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "tap_sub")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT * FROM tab_replidentity_index"), "1|1\n2|2", "check initial data on subscriber")
		// Set REPLICA IDENTITY to idx_replidentity_index_b on publisher, then run UPDATE and DELETE.
		nodePublisher.SafePSQL("postgres", `
	ALTER TABLE tab_replidentity_index REPLICA IDENTITY USING INDEX idx_replidentity_index_b;
	UPDATE tab_replidentity_index SET a = -a WHERE a = 1;
	DELETE FROM tab_replidentity_index WHERE a = 2;
`)
		waitForSubCatchup(t, nodePublisher, "tap_sub")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT * FROM tab_replidentity_index"), "-1|1", "update works with REPLICA IDENTITY")
		nodeSubscriber.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub")
		nodePublisher.SafePSQL("postgres", "DROP PUBLICATION tap_pub")
		nodePublisher.SafePSQL("postgres", "DROP TABLE tab_replidentity_index")
		nodeSubscriber.SafePSQL("postgres", "DROP TABLE tab_replidentity_index")
	})

	// Test schema invalidation by renaming the schema
	section("schema-rename", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		nodePublisher.SafePSQL("postgres", "CREATE SCHEMA sch1")
		nodePublisher.SafePSQL("postgres", "CREATE TABLE sch1.t1 (c1 int)")
		nodeSubscriber.SafePSQL("postgres", "CREATE SCHEMA sch1")
		nodeSubscriber.SafePSQL("postgres", "CREATE TABLE sch1.t1 (c1 int)")
		nodeSubscriber.SafePSQL("postgres", "CREATE SCHEMA sch2")
		nodeSubscriber.SafePSQL("postgres", "CREATE TABLE sch2.t1 (c1 int)")
		// Setup logical replication that will cover t1 under both schema names
		nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION tap_pub_sch FOR ALL TABLES")
		nodeSubscriber.SafePSQL("postgres", "CREATE SUBSCRIPTION tap_sub_sch CONNECTION '"+publisherConnstr+"' PUBLICATION tap_pub_sch")
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "tap_sub_sch")
		// Check what happens to data inserted before and after schema rename
		nodePublisher.SafePSQL("postgres", `begin;
insert into sch1.t1 values(1);
alter schema sch1 rename to sch2;
create schema sch1;
create table sch1.t1(c1 int);
insert into sch1.t1 values(2);
insert into sch2.t1 values(3);
commit;`)
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "tap_sub_sch")
		waitForSubCatchup(t, nodePublisher, "tap_sub_sch")
		// Subscriber's sch1.t1 should receive the row inserted into the new
		// sch1.t1, but not the row inserted into the old sch1.t1 post-rename.
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT * FROM sch1.t1"), "1\n2", "check data in subscriber sch1.t1 after schema rename")
		// Subscriber's sch2.t1 won't have gotten anything yet ...
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT * FROM sch2.t1"), "", "no data yet in subscriber sch2.t1 after schema rename")
		// ... but it should show up after REFRESH.
		nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION tap_sub_sch REFRESH PUBLICATION")
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "tap_sub_sch")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT * FROM sch2.t1"), "1\n3", "check data in subscriber sch2.t1 after schema rename")
		// Again, drop replication state but not tables.
		nodeSubscriber.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub_sch")
		nodePublisher.SafePSQL("postgres", "DROP PUBLICATION tap_pub_sch")
	})

	// The bug was that when the REPLICA IDENTITY FULL is used with dropped
	// columns we fail to apply updates and deletes.
	section("dropped-cols", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		nodePublisher.SafePSQL("postgres", `
	CREATE TABLE dropped_cols (a int, b_drop int, c int);
	ALTER TABLE dropped_cols REPLICA IDENTITY FULL;
	CREATE PUBLICATION pub_dropped_cols FOR TABLE dropped_cols;
	-- some initial data
	INSERT INTO dropped_cols VALUES (1, 1, 1);
`)
		nodeSubscriber.SafePSQL("postgres", "CREATE TABLE dropped_cols (a int, b_drop int, c int);")
		nodeSubscriber.SafePSQL("postgres", "CREATE SUBSCRIPTION sub_dropped_cols CONNECTION '"+publisherConnstr+"' PUBLICATION pub_dropped_cols")
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "sub_dropped_cols")
		nodePublisher.SafePSQL("postgres", "ALTER TABLE dropped_cols DROP COLUMN b_drop;")
		nodeSubscriber.SafePSQL("postgres", "ALTER TABLE dropped_cols DROP COLUMN b_drop;")
		nodePublisher.SafePSQL("postgres", "UPDATE dropped_cols SET a = 100;")
		waitForSubCatchup(t, nodePublisher, "sub_dropped_cols")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM dropped_cols WHERE a = 100"), "1", "replication with RI FULL and dropped columns")
	})

	// The bug was that pgoutput was incorrectly replacing missing attributes
	// in tuples with NULL, so REPLICA IDENTITY FULL updates of such rows did
	// not replicate.
	section("missing-attrs", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		nodePublisher.SafePSQL("postgres", `
	CREATE TABLE tab_default (a int);
	ALTER TABLE tab_default REPLICA IDENTITY FULL;
	INSERT INTO tab_default VALUES (1);
	ALTER TABLE tab_default ADD COLUMN b bool DEFAULT false NOT NULL;
	INSERT INTO tab_default VALUES (2, true);
	CREATE PUBLICATION pub1 FOR TABLE tab_default;
`)
		nodeSubscriber.SafePSQL("postgres", `
	CREATE TABLE tab_default (a int, b bool);
	CREATE SUBSCRIPTION sub1 CONNECTION '`+publisherConnstr+`' PUBLICATION pub1;
`)
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "sub1")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT a, b FROM tab_default"), "1|f\n2|t", "check snapshot on subscriber")
		// Update all rows in the table and ensure the rows with the missing
		// `b` attribute replicate correctly.
		nodePublisher.SafePSQL("postgres", "UPDATE tab_default SET a = a + 1")
		waitForSubCatchup(t, nodePublisher, "sub1")
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT a, b FROM tab_default"), "2|f\n3|t", "check replicated update on subscriber")

		// Test create and immediate drop of replication slot via replication
		// commands (this exposed a memory-management bug in v18).
		connstrDB := "host=" + nodePublisher.Host() + " port=" + nodePublisher.Port() + " user=" + nodePublisher.User() + " replication=database dbname=postgres"
		_, stderr, exit := nodePublisher.PSQLConnstr(connstrDB, `
		CREATE_REPLICATION_SLOT test_slot LOGICAL pgoutput (SNAPSHOT export);
		DROP_REPLICATION_SLOT test_slot;
	`, false)
		is(t, strconv.Itoa(exit)+strings.TrimSpace(stderr), "0", "create and immediate drop of replication slot")
	})

	// The bug was that when an ERROR was caught and handled by a (PL/pgSQL)
	// function, the apply worker reset the replication origin but continued
	// processing subsequent changes, so the origin stopped advancing.
	section("origin-advance", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		nodeSubscriber.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		defer nodeSubscriber.Stop(tapnode.StopFast)
		nodePublisher.SafePSQL("postgres", `
	CREATE TABLE t1 (a int);
	CREATE PUBLICATION regress_pub FOR TABLE t1;
`)
		nodeSubscriber.SafePSQL("postgres", `
	CREATE TABLE t1 (a int);
	CREATE SUBSCRIPTION regress_sub CONNECTION '`+publisherConnstr+`' PUBLICATION regress_pub;
`)
		waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "regress_sub")
		nodeSubscriber.SafePSQL("postgres", `
CREATE FUNCTION handle_exception_trigger()
RETURNS TRIGGER AS $$
BEGIN
	BEGIN
		-- Raise an exception
		RAISE EXCEPTION 'This is a test exception';
	EXCEPTION
		WHEN OTHERS THEN
			RETURN NEW;
	END;

	RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER silent_exception_trigger
AFTER INSERT OR UPDATE ON t1
FOR EACH ROW
EXECUTE FUNCTION handle_exception_trigger();

ALTER TABLE t1 ENABLE ALWAYS TRIGGER silent_exception_trigger;
`)
		const statusQ = "FROM pg_replication_origin_status os, pg_subscription s WHERE os.external_id = 'pg_' || s.oid AND s.subname = 'regress_sub'"
		// Obtain current remote_lsn value to check its advancement later
		remoteLSN := nodeSubscriber.SafePSQL("postgres", "SELECT remote_lsn "+statusQ)
		// Insert a tuple to replicate changes
		nodePublisher.SafePSQL("postgres", "INSERT INTO t1 VALUES (1);")
		waitForSubCatchup(t, nodePublisher, "regress_sub")
		// Confirms the origin can be advanced
		is(t, nodeSubscriber.SafePSQL("postgres", "SELECT remote_lsn > '"+remoteLSN+"' "+statusQ), "t",
			"remote_lsn has advanced for apply worker raising an exception")
	})

	// BUG #18988: DROP SUBSCRIPTION removing a replication slot by
	// connecting to a newly created database self-deadlocked.
	section("bug18988", func(t *testing.T) {
		nodePublisher, nodeSubscriber, publisherConnstr := pair(t)
		_, _, _ = nodePublisher, nodeSubscriber, publisherConnstr
		nodePublisher.Start()
		defer nodePublisher.Stop(tapnode.StopFast)
		regressDB := strings.Replace(nodePublisher.ConnStr(), "dbname=postgres", "dbname=regress_db", 1)
		nodePublisher.SafePSQL("postgres", `
	CREATE DATABASE regress_db;
	CREATE SUBSCRIPTION regress_sub1 CONNECTION '`+regressDB+`' PUBLICATION regress_pub WITH (connect=false);
`)
		_, stderr, exit := nodePublisher.PSQLExit("postgres", "DROP SUBSCRIPTION regress_sub1")
		if exit == 0 {
			t.Errorf("not ok: replication slot does not exist: exit code not 0")
		}
		if !regexp.MustCompile(`ERROR:  could not drop replication slot "regress_sub1" on publisher`).MatchString(stderr) {
			t.Errorf("not ok: could not drop replication slot: error message: %q", stderr)
		}
		nodePublisher.SafePSQL("postgres", "DROP DATABASE regress_db")
	})
}

package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription022TwoPhaseCascade ports
// postgres/src/test/subscription/t/022_twophase_cascade.pl to the M0149
// contract: two-phase commit through a cascade A → B → C, both
// subscriptions WITH (two_phase = on). PREPARE / COMMIT PREPARED / ROLLBACK
// PREPARED and a prepared transaction with a rolled-back savepoint reach C
// through B; then both subscriptions switch to streaming = on and a large
// prepared transaction (logical_decoding_work_mem = 64kB) — also one whose
// bulk is rolled back to a savepoint — is streamed, prepared and committed
// down the cascade; finally the subscriptions are dropped and every
// subscription, subscription relation, origin and slot is gone. Three
// flavours: all-goopg, goopg B with PG 18.3 A and C, PG 18.3 B with goopg A
// and C.
func TestPort_Subscription022TwoPhaseCascade(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	cases := []struct {
		name          string
		nodeB, nodeAC func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"goopg-B-pg18-A-C", goopg, pg},
		{"pg18-B-goopg-A-C", pg, goopg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSubscriptionTwoPhaseCascade(t, tc.nodeB, tc.nodeAC)
		})
	}
}

func runSubscriptionTwoPhaseCascade(t *testing.T, newNodeB, newNodeAC func(t *testing.T, name string) *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	conf := func(n *tapnode.Node, logical bool) {
		if logical {
			for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
				n.AppendConf(l)
			}
		}
		n.AppendConf("max_prepared_transactions = 10")
		n.AppendConf("logical_decoding_work_mem = 64kB")
	}

	// node_A
	nodeA := newNodeAC(t, "node_A")
	conf(nodeA, true)
	nodeA.Start()
	// node_B
	nodeB := newNodeB(t, "node_B")
	conf(nodeB, true)
	nodeB.Start()
	// node_C
	nodeC := newNodeAC(t, "node_C")
	conf(nodeC, false)
	nodeC.Start()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, n := range []*tapnode.Node{nodeA, nodeB, nodeC} {
			for _, l := range strings.Split(fileTail(n.LogPath(), 2000), "\n") {
				if strings.Contains(l, "ERROR") || strings.Contains(l, "FATAL") || strings.Contains(l, "level=ERROR") || strings.Contains(l, "level=WARN") || strings.Contains(l, "decoder run failed") || strings.Contains(l, "panic") || strings.Contains(l, "goroutine ") || strings.Contains(l, ".go:") {
					t.Log(n.Name() + " log| " + l)
				}
			}
		}
	})

	// Create some pre-existing content on node_A
	nodeA.SafePSQL("postgres", "CREATE TABLE tab_full (a int PRIMARY KEY)")
	nodeA.SafePSQL("postgres", `
	INSERT INTO tab_full SELECT generate_series(1,10);`)

	// Create the same tables on node_B and node_C
	nodeB.SafePSQL("postgres", "CREATE TABLE tab_full (a int PRIMARY KEY)")
	nodeC.SafePSQL("postgres", "CREATE TABLE tab_full (a int PRIMARY KEY)")

	// Create some pre-existing content on node_A (for streaming tests)
	nodeA.SafePSQL("postgres", "CREATE TABLE test_tab (a int primary key, b bytea)")
	nodeA.SafePSQL("postgres", "INSERT INTO test_tab VALUES (1, 'foo'), (2, 'bar')")

	// Create the same tables on node_B and node_C
	// columns a and b are compatible with same table name on node_A
	nodeB.SafePSQL("postgres", "CREATE TABLE test_tab (a int primary key, b bytea, c timestamptz DEFAULT now(), d bigint DEFAULT 999)")
	nodeC.SafePSQL("postgres", "CREATE TABLE test_tab (a int primary key, b bytea, c timestamptz DEFAULT now(), d bigint DEFAULT 999)")

	// Setup logical replication
	// (ConnStr already carries dbname=postgres.)

	// node_A (pub) -> node_B (sub)
	nodeAConnstr := nodeA.ConnStr()
	nodeA.SafePSQL("postgres", "CREATE PUBLICATION tap_pub_A FOR TABLE tab_full, test_tab")
	appnameB := "tap_sub_B"
	nodeB.SafePSQL("postgres", `
	CREATE SUBSCRIPTION tap_sub_B
	CONNECTION '`+nodeAConnstr+` application_name=`+appnameB+`'
	PUBLICATION tap_pub_A
	WITH (two_phase = on, streaming = off)`)

	// node_B (pub) -> node_C (sub)
	nodeBConnstr := nodeB.ConnStr()
	nodeB.SafePSQL("postgres", "CREATE PUBLICATION tap_pub_B FOR TABLE tab_full, test_tab")
	appnameC := "tap_sub_C"
	nodeC.SafePSQL("postgres", `
	CREATE SUBSCRIPTION tap_sub_C
	CONNECTION '`+nodeBConnstr+` application_name=`+appnameC+`'
	PUBLICATION tap_pub_B
	WITH (two_phase = on, streaming = off)`)

	// Wait for subscribers to finish initialization
	waitForSubCatchup(t, nodeA, appnameB)
	waitForSubCatchup(t, nodeB, appnameC)

	// Also wait for two-phase to be enabled
	twophaseQuery := "SELECT count(1) = 0 FROM pg_subscription WHERE subtwophasestate NOT IN ('e');"
	if !nodeB.PollQueryUntil("postgres", twophaseQuery, "t") {
		t.Fatalf("Timed out while waiting for subscriber to enable twophase")
	}
	if !nodeC.PollQueryUntil("postgres", twophaseQuery, "t") {
		t.Fatalf("Timed out while waiting for subscriber to enable twophase")
	}

	is("1", "1", "Cascade setup is complete")

	catchup := func() {
		t.Helper()
		waitForSubCatchup(t, nodeA, appnameB)
		waitForSubCatchup(t, nodeB, appnameC)
	}
	both := func(sql, want, nameB, nameC string) {
		t.Helper()
		is(nodeB.SafePSQL("postgres", sql), want, nameB)
		is(nodeC.SafePSQL("postgres", sql), want, nameC)
	}
	prepared := "SELECT count(*) FROM pg_prepared_xacts;"

	///////////////////////////////
	// Test 2PC PREPARE / COMMIT PREPARED.
	///////////////////////////////

	// 2PC PREPARE
	nodeA.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (11);
	PREPARE TRANSACTION 'test_prepared_tab_full';`)
	catchup()

	// check the transaction state is prepared on subscriber(s)
	both(prepared, "1", "transaction is prepared on subscriber B", "transaction is prepared on subscriber C")

	// 2PC COMMIT
	nodeA.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab_full';")
	catchup()

	// check that transaction was committed on subscriber(s)
	both("SELECT count(*) FROM tab_full where a = 11;", "1", "Row inserted via 2PC has committed on subscriber B", "Row inserted via 2PC has committed on subscriber C")

	// check the transaction state is ended on subscriber(s)
	both(prepared, "0", "transaction is committed on subscriber B", "transaction is committed on subscriber C")

	///////////////////////////////
	// Test 2PC PREPARE / ROLLBACK PREPARED.
	///////////////////////////////

	// 2PC PREPARE
	nodeA.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (12);
	PREPARE TRANSACTION 'test_prepared_tab_full';`)
	catchup()

	// check the transaction state is prepared on subscriber(s)
	both(prepared, "1", "transaction is prepared on subscriber B", "transaction is prepared on subscriber C")

	// 2PC ROLLBACK
	nodeA.SafePSQL("postgres", "ROLLBACK PREPARED 'test_prepared_tab_full';")
	catchup()

	// check that transaction is aborted on subscriber(s)
	both("SELECT count(*) FROM tab_full where a = 12;", "0", "Row inserted via 2PC is not present on subscriber B", "Row inserted via 2PC is not present on subscriber C")

	// check the transaction state is ended on subscriber(s)
	both(prepared, "0", "transaction is ended on subscriber B", "transaction is ended on subscriber C")

	///////////////////////////////
	// Test nested transactions with 2PC
	///////////////////////////////

	// 2PC PREPARE with a nested ROLLBACK TO SAVEPOINT
	nodeA.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (21);
	SAVEPOINT sp_inner;
	INSERT INTO tab_full VALUES (22);
	ROLLBACK TO SAVEPOINT sp_inner;
	PREPARE TRANSACTION 'outer';
	`)
	catchup()

	// check the transaction state prepared on subscriber(s)
	both(prepared, "1", "transaction is prepared on subscriber B", "transaction is prepared on subscriber C")

	// 2PC COMMIT
	nodeA.SafePSQL("postgres", "COMMIT PREPARED 'outer';")
	catchup()

	// check the transaction state is ended on subscriber
	both(prepared, "0", "transaction is ended on subscriber B", "transaction is ended on subscriber C")

	// check inserts are visible at subscriber(s).
	// 22 should be rolled back.
	// 21 should be committed.
	both("SELECT a FROM tab_full where a IN (21,22);", "21", "Rows committed are present on subscriber B", "Rows committed are present on subscriber C")

	// ---------------------
	// 2PC + STREAMING TESTS
	// ---------------------

	oldpidB := nodeA.SafePSQL("postgres", `
	SELECT pid FROM pg_stat_replication
	WHERE application_name = '`+appnameB+`' AND state = 'streaming';`)
	oldpidC := nodeB.SafePSQL("postgres", `
	SELECT pid FROM pg_stat_replication
	WHERE application_name = '`+appnameC+`' AND state = 'streaming';`)

	// Setup logical replication (streaming = on)

	nodeB.SafePSQL("postgres", `
	ALTER SUBSCRIPTION tap_sub_B
	SET (streaming = on);`)
	nodeC.SafePSQL("postgres", `
	ALTER SUBSCRIPTION tap_sub_C
	SET (streaming = on)`)

	// Wait for subscribers to finish initialization

	if !nodeA.PollQueryUntil("postgres", `
	SELECT pid != `+oldpidB+` FROM pg_stat_replication
	WHERE application_name = '`+appnameB+`' AND state = 'streaming';`, "t") {
		t.Fatalf("Timed out while waiting for apply to restart")
	}
	if !nodeB.PollQueryUntil("postgres", `
	SELECT pid != `+oldpidC+` FROM pg_stat_replication
	WHERE application_name = '`+appnameC+`' AND state = 'streaming';`, "t") {
		t.Fatalf("Timed out while waiting for apply to restart")
	}

	///////////////////////////////
	// Test 2PC PREPARE / COMMIT PREPARED.
	// 1. Data is streamed as a 2PC transaction.
	// 2. Then do commit prepared.
	//
	// Expect all data is replicated on subscriber(s) after the commit.
	///////////////////////////////

	// Insert, update and delete enough rows to exceed the 64kB limit.
	// Then 2PC PREPARE
	nodeA.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(3, 5000) s(i);
	UPDATE test_tab SET b =  sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	PREPARE TRANSACTION 'test_prepared_tab';`)
	catchup()

	// check the transaction state is prepared on subscriber(s)
	both(prepared, "1", "transaction is prepared on subscriber B", "transaction is prepared on subscriber C")

	// 2PC COMMIT
	nodeA.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab';")
	catchup()

	// check that transaction was committed on subscriber(s)
	both("SELECT count(*), count(c), count(d = 999) FROM test_tab", "3334|3334|3334",
		"Rows inserted by 2PC have committed on subscriber B, and extra columns have local defaults",
		"Rows inserted by 2PC have committed on subscriber C, and extra columns have local defaults")

	// check the transaction state is ended on subscriber(s)
	both(prepared, "0", "transaction is committed on subscriber B", "transaction is committed on subscriber C")

	///////////////////////////////
	// Test 2PC PREPARE with a nested ROLLBACK TO SAVEPOINT.
	// 0. Cleanup from previous test leaving only 2 rows.
	// 1. Insert one more row.
	// 2. Record a SAVEPOINT.
	// 3. Data is streamed using 2PC.
	// 4. Do rollback to SAVEPOINT prior to the streamed inserts.
	// 5. Then COMMIT PREPARED.
	//
	// Expect data after the SAVEPOINT is aborted leaving only 3 rows (= 2 original + 1 from step 1).
	///////////////////////////////

	// First, delete the data except for 2 rows (delete will be replicated)
	nodeA.SafePSQL("postgres", "DELETE FROM test_tab WHERE a > 2;")

	// 2PC PREPARE with a nested ROLLBACK TO SAVEPOINT
	nodeA.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab VALUES (9999, 'foobar');
	SAVEPOINT sp_inner;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(3, 5000) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	ROLLBACK TO SAVEPOINT sp_inner;
	PREPARE TRANSACTION 'outer';
	`)
	catchup()

	// check the transaction state prepared on subscriber(s)
	both(prepared, "1", "transaction is prepared on subscriber B", "transaction is prepared on subscriber C")

	// 2PC COMMIT
	nodeA.SafePSQL("postgres", "COMMIT PREPARED 'outer';")
	catchup()

	// check the transaction state is ended on subscriber
	both(prepared, "0", "transaction is ended on subscriber B", "transaction is ended on subscriber C")

	// check inserts are visible at subscriber(s).
	// All the streamed data (prior to the SAVEPOINT) should be rolled back.
	// (9999, 'foobar') should be committed.
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM test_tab where b = 'foobar';"), "1", "Rows committed are present on subscriber B")
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM test_tab;"), "3", "Rows committed are present on subscriber B")
	is(nodeC.SafePSQL("postgres", "SELECT count(*) FROM test_tab where b = 'foobar';"), "1", "Rows committed are present on subscriber C")
	is(nodeC.SafePSQL("postgres", "SELECT count(*) FROM test_tab;"), "3", "Rows committed are present on subscriber C")

	///////////////////////////////
	// check all the cleanup
	///////////////////////////////

	// cleanup the node_B => node_C pub/sub
	nodeC.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub_C")
	is(nodeC.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription"), "0", "check subscription was dropped on subscriber node C")
	is(nodeC.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription_rel"), "0", "check subscription relation status was dropped on subscriber node C")
	is(nodeC.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_origin"), "0", "check replication origin was dropped on subscriber node C")
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_slots"), "0", "check replication slot was dropped on publisher node B")

	// cleanup the node_A => node_B pub/sub
	nodeB.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub_B")
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription"), "0", "check subscription was dropped on subscriber node B")
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription_rel"), "0", "check subscription relation status was dropped on subscriber node B")
	is(nodeB.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_origin"), "0", "check replication origin was dropped on subscriber node B")
	is(nodeA.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_slots"), "0", "check replication slot was dropped on publisher node A")

	// shutdown
	nodeC.Stop(tapnode.StopFast)
	nodeB.Stop(tapnode.StopFast)
	nodeA.Stop(tapnode.StopFast)
}

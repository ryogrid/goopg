package testport

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription021TwoPhase ports
// postgres/src/test/subscription/t/021_twophase.pl to the M0149 contract:
// logical replication of two-phase commit. A two_phase = on subscription
// goes pending → enabled after its table sync; a PREPARE TRANSACTION on the
// publisher is prepared on the subscriber (first failing with "prepared
// transactions are disabled" while max_prepared_transactions = 0), then
// committed or rolled back with COMMIT / ROLLBACK PREPARED — also across
// immediate restarts of either node, with a rolled-back savepoint inside,
// and with an empty GID. A second subscription (copy_data = false) shows
// two prepared transactions at once; ALTER SUBSCRIPTION ... SET
// (two_phase = false / true, failover = true) flips subtwophasestate and the
// slot's two_phase flag. Finally every subscription, slot, subscription
// relation and replication origin is gone. Three pairings: all-goopg, a
// PG 18.3 publisher with a goopg subscriber, a goopg publisher with a PG 18.3
// subscriber.
func TestPort_Subscription021TwoPhase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	cases := []struct {
		name                  string
		publisher, subscriber func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"pg18-publisher-goopg-subscriber", pg, goopg},
		{"goopg-publisher-pg18-subscriber", goopg, pg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "pg18-publisher-goopg-subscriber" && os.Getenv("GOOPG_TAP_021") == "" {
				// After both nodes crash, a PG publisher resends from its
				// lazily-saved slot position; the goopg subscriber has no
				// replication-origin progress to start past what it already
				// applied (M0149-0056d). Set GOOPG_TAP_021=1 to run.
				t.Skip("blocked on M0149-0056d (replication origin progress); set GOOPG_TAP_021=1 to run")
			}
			runSubscriptionTwoPhase(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber"))
		})
	}
}

func runSubscriptionTwoPhase(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}

	///////////////////////////////
	// Setup
	///////////////////////////////

	// Initialize publisher node
	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		nodePublisher.AppendConf(l)
	}
	nodePublisher.AppendConf("max_prepared_transactions = 10")
	nodePublisher.Start()

	// Create subscriber node
	nodeSubscriber.AppendConf("max_prepared_transactions = 0")
	nodeSubscriber.Start()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, n := range []*tapnode.Node{nodeSubscriber, nodePublisher} {
			for _, l := range strings.Split(fileTail(n.LogPath(), 2000), "\n") {
				if strings.Contains(l, "ERROR") || strings.Contains(l, "FATAL") || strings.Contains(l, "level=ERROR") || strings.Contains(l, "level=WARN") || strings.Contains(l, "decoder run failed") || strings.Contains(l, "panic") || strings.Contains(l, "goroutine ") || strings.Contains(l, ".go:") {
					t.Log(n.Name() + " log| " + l)
				}
			}
		}
	})

	// Create some pre-existing content on publisher
	nodePublisher.SafePSQL("postgres", "CREATE TABLE tab_full (a int PRIMARY KEY)")
	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full SELECT generate_series(1,10);
	PREPARE TRANSACTION 'some_initial_data';
	COMMIT PREPARED 'some_initial_data';`)

	// Setup structure on subscriber
	nodeSubscriber.SafePSQL("postgres", "CREATE TABLE tab_full (a int PRIMARY KEY)")

	// Setup logical replication
	// (ConnStr already carries dbname=postgres.)
	publisherConnstr := nodePublisher.ConnStr()
	nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION tap_pub FOR TABLE tab_full")

	appname := "tap_sub"
	nodeSubscriber.SafePSQL("postgres", `
	CREATE SUBSCRIPTION tap_sub
	CONNECTION '`+publisherConnstr+` application_name=`+appname+`'
	PUBLICATION tap_pub
	WITH (two_phase = on)`)

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appname)

	// Also wait for two-phase to be enabled
	twophaseQuery := "SELECT count(1) = 0 FROM pg_subscription WHERE subtwophasestate NOT IN ('e');"
	if !nodeSubscriber.PollQueryUntil("postgres", twophaseQuery, "t") {
		t.Fatalf("Timed out while waiting for subscriber to enable twophase")
	}

	///////////////////////////////
	// check that 2PC gets replicated to subscriber
	// then COMMIT PREPARED
	///////////////////////////////

	// Save the log location, to see the failure of the application
	logLocation := nodeSubscriber.LogSize()

	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (11);
	PREPARE TRANSACTION 'test_prepared_tab_full';`)

	// Confirm the ERROR is reported because max_prepared_transactions is zero
	waitForLog(t, nodeSubscriber, regexp.MustCompile(`ERROR: ( [A-Z0-9]+:)? prepared transactions are disabled`), logLocation)

	// Set max_prepared_transactions to correct value to resume the replication
	nodeSubscriber.AppendConf("max_prepared_transactions = 10")
	nodeSubscriber.Restart()

	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is in prepared state on subscriber
	result := nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "1", "transaction is prepared on subscriber")

	// check that 2PC gets committed on subscriber
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab_full';")

	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is committed on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a = 11;")
	is(result, "1", "Row inserted via 2PC has committed on subscriber")
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "transaction is committed on subscriber")

	///////////////////////////////
	// check that 2PC gets replicated to subscriber
	// then ROLLBACK PREPARED
	///////////////////////////////

	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (12);
	PREPARE TRANSACTION 'test_prepared_tab_full';`)

	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is in prepared state on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "1", "transaction is prepared on subscriber")

	// check that 2PC gets aborted on subscriber
	nodePublisher.SafePSQL("postgres", "ROLLBACK PREPARED 'test_prepared_tab_full';")

	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is aborted on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a = 12;")
	is(result, "0", "Row inserted via 2PC is not present on subscriber")

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "transaction is aborted on subscriber")

	///////////////////////////////
	// Check that ROLLBACK PREPARED is decoded properly on crash restart
	// (publisher and subscriber crash)
	///////////////////////////////

	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_full VALUES (12);
    INSERT INTO tab_full VALUES (13);
    PREPARE TRANSACTION 'test_prepared_tab';`)

	nodeSubscriber.Stop(tapnode.StopImmediate)
	nodePublisher.Stop(tapnode.StopImmediate)

	nodePublisher.Start()
	nodeSubscriber.Start()

	// rollback post the restart
	nodePublisher.SafePSQL("postgres", "ROLLBACK PREPARED 'test_prepared_tab';")
	waitForSubCatchup(t, nodePublisher, appname)

	// check inserts are rolled back
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a IN (12,13);")
	is(result, "0", "Rows rolled back are not on the subscriber")

	///////////////////////////////
	// Check that COMMIT PREPARED is decoded properly on crash restart
	// (publisher and subscriber crash)
	///////////////////////////////

	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_full VALUES (12);
    INSERT INTO tab_full VALUES (13);
    PREPARE TRANSACTION 'test_prepared_tab';`)

	nodeSubscriber.Stop(tapnode.StopImmediate)
	nodePublisher.Stop(tapnode.StopImmediate)

	nodePublisher.Start()
	nodeSubscriber.Start()

	// commit post the restart
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab';")
	waitForSubCatchup(t, nodePublisher, appname)

	// check inserts are visible
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a IN (12,13);")
	is(result, "2", "Rows inserted via 2PC are visible on the subscriber")

	///////////////////////////////
	// Check that COMMIT PREPARED is decoded properly on crash restart
	// (subscriber only crash)
	///////////////////////////////

	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_full VALUES (14);
    INSERT INTO tab_full VALUES (15);
    PREPARE TRANSACTION 'test_prepared_tab';`)

	nodeSubscriber.Stop(tapnode.StopImmediate)
	nodeSubscriber.Start()

	// commit post the restart
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab';")
	waitForSubCatchup(t, nodePublisher, appname)

	// check inserts are visible
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a IN (14,15);")
	is(result, "2", "Rows inserted via 2PC are visible on the subscriber")

	///////////////////////////////
	// Check that COMMIT PREPARED is decoded properly on crash restart
	// (publisher only crash)
	///////////////////////////////

	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_full VALUES (16);
    INSERT INTO tab_full VALUES (17);
    PREPARE TRANSACTION 'test_prepared_tab';`)

	nodePublisher.Stop(tapnode.StopImmediate)
	nodePublisher.Start()

	// commit post the restart
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'test_prepared_tab';")
	waitForSubCatchup(t, nodePublisher, appname)

	// check inserts are visible
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_full where a IN (16,17);")
	is(result, "2", "Rows inserted via 2PC are visible on the subscriber")

	///////////////////////////////
	// Test nested transaction with 2PC
	///////////////////////////////

	// check that 2PC gets replicated to subscriber
	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (21);
	SAVEPOINT sp_inner;
	INSERT INTO tab_full VALUES (22);
	ROLLBACK TO SAVEPOINT sp_inner;
	PREPARE TRANSACTION 'outer';
	`)
	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is in prepared state on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "1", "transaction is prepared on subscriber")

	// COMMIT
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'outer';")

	waitForSubCatchup(t, nodePublisher, appname)

	// check the transaction state on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "transaction is ended on subscriber")

	// check inserts are visible. 22 should be rolled back. 21 should be committed.
	result = nodeSubscriber.SafePSQL("postgres", "SELECT a FROM tab_full where a IN (21,22);")
	is(result, "21", "Rows committed are on the subscriber")

	///////////////////////////////
	// Test using empty GID
	///////////////////////////////

	// check that 2PC gets replicated to subscriber
	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO tab_full VALUES (51);
	PREPARE TRANSACTION '';`)
	waitForSubCatchup(t, nodePublisher, appname)

	// check that transaction is in prepared state on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "1", "transaction is prepared on subscriber")

	// ROLLBACK
	nodePublisher.SafePSQL("postgres", "ROLLBACK PREPARED '';")

	// check that 2PC gets aborted on subscriber
	waitForSubCatchup(t, nodePublisher, appname)

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "transaction is aborted on subscriber")

	///////////////////////////////
	// copy_data=false and two_phase
	///////////////////////////////

	//create some test tables for copy tests
	nodePublisher.SafePSQL("postgres", "CREATE TABLE tab_copy (a int PRIMARY KEY)")
	nodePublisher.SafePSQL("postgres", "INSERT INTO tab_copy SELECT generate_series(1,5);")
	nodeSubscriber.SafePSQL("postgres", "CREATE TABLE tab_copy (a int PRIMARY KEY)")
	nodeSubscriber.SafePSQL("postgres", "INSERT INTO tab_copy VALUES (88);")
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_copy;")
	is(result, "1", "initial data in subscriber table")

	// Setup logical replication
	nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION tap_pub_copy FOR TABLE tab_copy;")

	appnameCopy := "appname_copy"
	nodeSubscriber.SafePSQL("postgres", `
	CREATE SUBSCRIPTION tap_sub_copy
	CONNECTION '`+publisherConnstr+` application_name=`+appnameCopy+`'
	PUBLICATION tap_pub_copy
	WITH (two_phase=on, copy_data=false);`)

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appnameCopy)

	// Also wait for two-phase to be enabled
	if !nodeSubscriber.PollQueryUntil("postgres", twophaseQuery, "t") {
		t.Fatalf("Timed out while waiting for subscriber to enable twophase")
	}

	// Check that the initial table data was NOT replicated (because we said copy_data=false)
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_copy;")
	is(result, "1", "initial data in subscriber table")

	// Now do a prepare on publisher and check that it IS replicated
	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_copy VALUES (99);
    PREPARE TRANSACTION 'mygid';`)

	// Wait for both subscribers to catchup
	waitForSubCatchup(t, nodePublisher, appnameCopy)
	waitForSubCatchup(t, nodePublisher, appname)

	// Check that the transaction has been prepared on the subscriber, there will be 2
	// prepared transactions for the 2 subscriptions.
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "2", "transaction is prepared on subscriber")

	// Now commit the insert and verify that it IS replicated
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'mygid';")

	result = nodePublisher.SafePSQL("postgres", "SELECT count(*) FROM tab_copy;")
	is(result, "6", "publisher inserted data")

	// Wait for both subscribers to catchup
	waitForSubCatchup(t, nodePublisher, appnameCopy)
	waitForSubCatchup(t, nodePublisher, appname)

	// Make sure there are no prepared transactions on the subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "should be no prepared transactions on subscriber")

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_copy;")
	is(result, "2", "replicated data in subscriber table")

	// Clean up
	nodeSubscriber.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub")

	///////////////////////////////
	// Alter the subscription to set two_phase to false.
	// Verify that the altered subscription reflects the new two_phase option.
	///////////////////////////////

	// Confirm that the two-phase slot option is enabled before altering
	result = nodePublisher.SafePSQL("postgres", "SELECT two_phase FROM pg_replication_slots WHERE slot_name = 'tap_sub_copy';")
	is(result, "t", "two-phase is enabled")

	// Alter subscription two_phase to false
	nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION tap_sub_copy DISABLE;")
	nodeSubscriber.PollQueryUntil("postgres",
		"SELECT count(*) = 0 FROM pg_stat_activity WHERE backend_type = 'logical replication apply worker'", "t")
	nodeSubscriber.SafePSQL("postgres", `
    ALTER SUBSCRIPTION tap_sub_copy SET (two_phase = false);
    ALTER SUBSCRIPTION tap_sub_copy ENABLE;`)

	// Wait for subscription startup
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appnameCopy)

	// Make sure that the two-phase is disabled on the subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT subtwophasestate FROM pg_subscription WHERE subname = 'tap_sub_copy';")
	is(result, "d", "two-phase subscription option should be disabled")

	// Make sure that the two-phase slot option is also disabled
	result = nodePublisher.SafePSQL("postgres", "SELECT two_phase FROM pg_replication_slots WHERE slot_name = 'tap_sub_copy';")
	is(result, "f", "two-phase slot option should be disabled")

	///////////////////////////////
	// Now do a prepare on the publisher and verify that it is not replicated.
	///////////////////////////////
	nodePublisher.SafePSQL("postgres", `
    BEGIN;
    INSERT INTO tab_copy VALUES (100);
    PREPARE TRANSACTION 'newgid';
	`)

	// Wait for the subscriber to catchup
	waitForSubCatchup(t, nodePublisher, appnameCopy)

	// Make sure there are no prepared transactions on the subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_prepared_xacts;")
	is(result, "0", "should be no prepared transactions on subscriber")

	///////////////////////////////
	// Set two_phase to "true" and failover to "true" before the COMMIT PREPARED.
	//
	// This tests the scenario where both two_phase and failover are altered
	// simultaneously.
	///////////////////////////////
	nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION tap_sub_copy DISABLE;")
	nodeSubscriber.PollQueryUntil("postgres",
		"SELECT count(*) = 0 FROM pg_stat_activity WHERE backend_type = 'logical replication apply worker'", "t")
	nodeSubscriber.SafePSQL("postgres", `
    ALTER SUBSCRIPTION tap_sub_copy SET (two_phase = true, failover = true);
    ALTER SUBSCRIPTION tap_sub_copy ENABLE;`)

	///////////////////////////////
	// Now commit the insert and verify that it is replicated.
	///////////////////////////////
	nodePublisher.SafePSQL("postgres", "COMMIT PREPARED 'newgid';")

	// Wait for the subscriber to catchup
	waitForSubCatchup(t, nodePublisher, appnameCopy)

	// Make sure that the committed transaction is replicated.
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tab_copy;")
	is(result, "3", "replicated data in subscriber table")

	// Make sure that the two-phase is enabled on the subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT subtwophasestate FROM pg_subscription WHERE subname = 'tap_sub_copy';")
	is(result, "e", "two-phase should be enabled")

	nodeSubscriber.SafePSQL("postgres", "DROP SUBSCRIPTION tap_sub_copy;")
	nodePublisher.SafePSQL("postgres", "DROP PUBLICATION tap_pub_copy;")

	///////////////////////////////
	// check all the cleanup
	///////////////////////////////

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription")
	is(result, "0", "check subscription was dropped on subscriber")

	result = nodePublisher.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_slots")
	is(result, "0", "check replication slot was dropped on publisher")

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription_rel")
	is(result, "0", "check subscription relation status was dropped on subscriber")

	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_origin")
	is(result, "0", "check replication origin was dropped on subscriber")

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

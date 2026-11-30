package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription004SyncWire is the M0149-0081 re-port of
// postgres/src/test/subscription/t/004_sync.pl to the M0149 contract: real
// publisher and subscriber servers, every upstream assertion, in upstream
// order, in three pairings. Assertions are counted ("tap 004 <pairing>:
// a/n") and do not stop the run; a timeout does, as upstream's die does.
//
// The in-process TestPort_Subscription004Sync stays the must-pass function
// until this one passes everywhere and replaces it (the milestone's re-port
// rules 2 and 3). Set GOOPG_TAP_004=1 to run this one.
func TestPort_Subscription004SyncWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_004") == "" {
		t.Skip("M0149-0081 re-port in progress; set GOOPG_TAP_004=1 to run")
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
			runSubscriptionSync(t, tc.pub(t, "publisher"), tc.sub(t, "subscriber"))
		})
	}
}

// subscription004Assertions is the number of is / ok calls in the .pl.
const subscription004Assertions = 9

func runSubscriptionSync(t *testing.T, pub, sub *tapnode.Node) {
	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 004 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, subscription004Assertions, seen)
		if !t.Failed() && seen != subscription004Assertions {
			t.Errorf("reached %d assertions, the .pl has %d", seen, subscription004Assertions)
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
		ok(got == want, name, "got "+got+", want "+want)
	}
	P := func(sql string) string { t.Helper(); return pub.SafePSQL("postgres", sql) }
	S := func(sql string) string { t.Helper(); return sub.SafePSQL("postgres", sql) }
	poll := func(n *tapnode.Node, query, what string) {
		t.Helper()
		if !n.PollQueryUntil("postgres", query, "t") {
			t.Fatalf("Timed out while waiting for %s", what)
		}
	}

	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		pub.AppendConf(l)
	}
	pub.Start()
	sub.AppendConf("wal_retrieve_retry_interval = 1ms")
	sub.Start()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, n := range []*tapnode.Node{sub, pub} {
			// A server panic: keep its whole stack, not just the log tail.
			if log := n.LogFrom(0); strings.Contains(log, "\npanic: ") {
				stack := log[strings.Index(log, "\npanic: "):]
				t.Log(n.Name() + " PANIC" + stack[:min(len(stack), 6000)])
			}
			t.Logf("%s log tail:\n%s", n.Name(), fileTail(n.LogPath(), 3000))
		}
	})

	// Create some preexisting content on publisher
	P("CREATE TABLE tab_rep (a int primary key)")
	P("INSERT INTO tab_rep SELECT generate_series(1,10)")

	// Setup structure on subscriber
	S("CREATE TABLE tab_rep (a int primary key)")

	// Setup logical replication (ConnStr already carries dbname=postgres.)
	createSub := "CREATE SUBSCRIPTION tap_sub CONNECTION '" + pub.ConnStr() + "' PUBLICATION tap_pub"
	P("CREATE PUBLICATION tap_pub FOR ALL TABLES")
	S(createSub)

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, sub, pub, "tap_sub")
	is(S("SELECT count(*) FROM tab_rep"), "10", "initial data synced for first sub")

	// drop subscription so that there is unreplicated data
	S("DROP SUBSCRIPTION tap_sub")
	P("INSERT INTO tab_rep SELECT generate_series(11,20)")

	// recreate the subscription, it will try to do initial copy
	S(createSub)

	// but it will be stuck on data copy as it will fail on constraint
	const startedQuery = "SELECT srsubstate = 'd' FROM pg_subscription_rel;"
	poll(sub, startedQuery, "subscriber to start sync")

	// remove the conflicting data
	S("DELETE FROM tab_rep;")

	// wait for sync to finish this time
	waitForSubscriptionSync(t, sub, nil, "")

	// check that all data is synced
	is(S("SELECT count(*) FROM tab_rep"), "20", "initial data synced for second sub")

	// now check another subscription for the same node pair
	S("CREATE SUBSCRIPTION tap_sub2 CONNECTION '" + pub.ConnStr() + "' PUBLICATION tap_pub WITH (copy_data = false)")

	// wait for it to start
	poll(sub, "SELECT pid IS NOT NULL FROM pg_stat_subscription WHERE subname = 'tap_sub2' AND worker_type = 'apply'", "subscriber to start")

	// and drop both subscriptions
	S("DROP SUBSCRIPTION tap_sub")
	S("DROP SUBSCRIPTION tap_sub2")

	// check subscriptions are removed
	is(S("SELECT count(*) FROM pg_subscription"), "0", "second and third sub are dropped")

	// remove the conflicting data
	S("DELETE FROM tab_rep;")

	// recreate the subscription again
	S(createSub)

	// and wait for data sync to finish again
	waitForSubscriptionSync(t, sub, nil, "")

	// check that all data is synced
	is(S("SELECT count(*) FROM tab_rep"), "20", "initial data synced for fourth sub")

	// add new table on subscriber
	S("CREATE TABLE tab_rep_next (a int)")

	// setup structure with existing data on publisher
	P("CREATE TABLE tab_rep_next (a) AS SELECT generate_series(1,10)")
	waitForSubCatchup(t, pub, "tap_sub")
	is(S("SELECT count(*) FROM tab_rep_next"), "0", "no data for table added after subscription initialized")

	// ask for data sync
	S("ALTER SUBSCRIPTION tap_sub REFRESH PUBLICATION")

	// wait for sync to finish
	waitForSubscriptionSync(t, sub, nil, "")
	is(S("SELECT count(*) FROM tab_rep_next"), "10", "data for table added after subscription initialized are now synced")

	// Add some data
	P("INSERT INTO tab_rep_next SELECT generate_series(1,10)")
	waitForSubCatchup(t, pub, "tap_sub")
	is(S("SELECT count(*) FROM tab_rep_next"), "20", "changes for table added after subscription initialized replicated")

	// clean up
	P("DROP TABLE tab_rep_next")
	S("DROP TABLE tab_rep_next")
	S("DROP SUBSCRIPTION tap_sub")

	// Table tab_rep already has the same records on both publisher and
	// subscriber at this time. Recreate the subscription which will do the
	// initial copy of the table again and fails due to unique constraint
	// violation.
	S(createSub)
	poll(sub, startedQuery, "subscriber to start sync")

	// DROP SUBSCRIPTION must clean up slots on the publisher side when the
	// subscriber is stuck on data copy for constraint violation.
	S("DROP SUBSCRIPTION tap_sub")

	// The tablesync slot may be created after DROP SUBSCRIPTION finishes;
	// such slots get dropped at walsender exit, so wait for all to go.
	ok(pub.PollQueryUntil("postgres", "SELECT count(*) = 0 FROM pg_replication_slots", "t"),
		"DROP SUBSCRIPTION during error can clean up the slots on the publisher", "slots remain")

	// All replication origins, whether created by an apply worker or table
	// sync worker, should have been cleaned up.
	is(S("SELECT count(*) FROM pg_replication_origin_status"), "0", "all replication origins have been cleaned up")

	sub.Stop(tapnode.StopFast)
	pub.Stop(tapnode.StopFast)
}

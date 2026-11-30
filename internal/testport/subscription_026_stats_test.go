package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription026StatsWire is the M0149-0082 re-port of
// postgres/src/test/subscription/t/026_stats.pl to the M0149 contract: real
// publisher and subscriber servers, every upstream assertion, in upstream
// order, in three pairings. Assertions are counted ("tap 026 <pairing>:
// a/n") and do not stop the run; a timeout does, as upstream's die does.
//
// The in-process TestPort_Subscription026Stats stays the must-pass function
// until this one passes everywhere and replaces it (the milestone's re-port
// rules 2 and 3). Set GOOPG_TAP_026=1 to run this one.
func TestPort_Subscription026StatsWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_026") == "" {
		t.Skip("M0149-0082 re-port in progress; set GOOPG_TAP_026=1 to run")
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
			runSubscriptionStats(t, tc.pub(t, "publisher"), tc.sub(t, "subscriber"))
		})
	}
}

// subscription026Assertions is the number of is calls the .pl makes: 12 in
// the file, one of which is in create_sub_pub_w_errors, which runs twice.
const subscription026Assertions = 13

func runSubscriptionStats(t *testing.T, pub, sub *tapnode.Node) {
	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 026 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, subscription026Assertions, seen)
		if !t.Failed() && seen != subscription026Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, subscription026Assertions)
		}
	}()
	is := func(got, want, name string) {
		t.Helper()
		seen++
		if got == want {
			passed++
			return
		}
		t.Errorf("not ok %d - %s: got %s, want %s", seen, name, got, want)
	}
	P := func(sql string) string { t.Helper(); return pub.SafePSQL("postgres", sql) }
	S := func(sql string) string { t.Helper(); return sub.SafePSQL("postgres", sql) }
	poll := func(n *tapnode.Node, query, what string) {
		t.Helper()
		if !n.PollQueryUntil("postgres", query, "t") {
			t.Fatalf("Timed out while waiting for %s", what)
		}
	}

	// Create publisher node.
	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		pub.AppendConf(l)
	}
	pub.Start()
	// Create subscriber node.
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
			last := ""
			for _, l := range strings.Split(n.LogFrom(0), "\n") {
				if !strings.Contains(l, "ERROR") && !strings.Contains(l, "level=WARN") {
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

	createSubPubWithErrors := func(table string) (pubName, subName string) {
		t.Helper()
		// Initial table setup on both publisher and subscriber. On
		// subscriber we create the same tables but with primary keys. Also,
		// insert some data that will conflict with the data replicated from
		// publisher later.
		P(`
	BEGIN;
	CREATE TABLE ` + table + `(a int);
	ALTER TABLE ` + table + ` REPLICA IDENTITY FULL;
	INSERT INTO ` + table + ` VALUES (1);
	COMMIT;
	`)
		S(`
	BEGIN;
	CREATE TABLE ` + table + `(a int primary key);
	INSERT INTO ` + table + ` VALUES (1);
	COMMIT;
	`)

		// Set up publication. (ConnStr already carries dbname=postgres.)
		pubName = table + "_pub"
		P("CREATE PUBLICATION " + pubName + " FOR TABLE " + table)

		// Create subscription. The tablesync for table on subscription will
		// enter into infinite error loop due to violating the unique
		// constraint.
		subName = table + "_sub"
		S("CREATE SUBSCRIPTION " + subName + " CONNECTION '" + pub.ConnStr() + "' PUBLICATION " + pubName)
		waitForSubCatchup(t, pub, subName)

		// Wait for the tablesync error to be reported.
		poll(sub, `
	SELECT sync_error_count > 0
	FROM pg_stat_subscription_stats
	WHERE subname = '`+subName+`'
	`, "tablesync errors for subscription '"+subName+"'")

		// Truncate test_tab1 so that tablesync worker can continue.
		S("TRUNCATE " + table)

		// Wait for initial tablesync to finish.
		poll(sub, `
	SELECT count(1) = 1 FROM pg_subscription_rel
	WHERE srrelid = '`+table+`'::regclass AND srsubstate in ('r', 's')
	`, "subscriber to synchronize data for table '"+table+"'.")

		// Check test table on the subscriber has one row.
		is(S("SELECT a FROM "+table), "1", "Check that table '"+table+"' now has 1 row.")

		// Insert data to test table on the publisher, raising an error on
		// the subscriber due to violation of the unique constraint on test
		// table.
		P("INSERT INTO " + table + " VALUES (1)")

		// Wait for the subscriber to report both an apply error and an
		// insert_exists conflict.
		poll(sub, `
	SELECT apply_error_count > 0 AND confl_insert_exists > 0
	FROM pg_stat_subscription_stats
	WHERE subname = '`+subName+`'
	`, "apply error and insert_exists conflict for subscription '"+subName+"'")

		// Truncate test table so that apply worker can continue.
		S("TRUNCATE " + table)

		// Delete data from the test table on the publisher. This delete
		// operation should be skipped on the subscriber since the table is
		// already empty.
		P("DELETE FROM " + table + ";")

		// Wait for the subscriber to report a delete_missing conflict.
		poll(sub, `
	SELECT confl_delete_missing > 0
	FROM pg_stat_subscription_stats
	WHERE subname = '`+subName+`'
	`, "delete_missing conflict for subscription '"+subName+"'")
		return pubName, subName
	}

	const haveErrors = `SELECT apply_error_count > 0,
	sync_error_count > 0,
	confl_insert_exists > 0,
	confl_delete_missing > 0,
	stats_reset IS NULL
	FROM pg_stat_subscription_stats
	WHERE subname = '`
	const wasReset = `SELECT apply_error_count = 0,
	sync_error_count = 0,
	confl_insert_exists = 0,
	confl_delete_missing = 0,
	stats_reset IS NOT NULL
	FROM pg_stat_subscription_stats
	WHERE subname = '`
	resetOne := func(name string) {
		t.Helper()
		S("SELECT pg_stat_reset_subscription_stats((SELECT subid FROM pg_stat_subscription_stats WHERE subname = '" + name + "'))")
	}
	resetTime := func(name string) string {
		t.Helper()
		return S("SELECT stats_reset FROM pg_stat_subscription_stats WHERE subname = '" + name + "'")
	}
	newer := func(name, than string) string {
		t.Helper()
		return S("SELECT stats_reset > '" + than + "'::timestamptz FROM pg_stat_subscription_stats WHERE subname = '" + name + "'")
	}

	// There shouldn't be any subscription errors before starting logical
	// replication.
	is(S("SELECT count(1) FROM pg_stat_subscription_stats"), "0",
		"Check that there are no subscription errors before starting logical replication.")

	// Create the publication and subscription with sync and apply errors
	_, sub1 := createSubPubWithErrors("test_tab1")

	// Apply errors, sync errors, and conflicts are > 0 and stats_reset
	// timestamp is NULL
	is(S(haveErrors+sub1+"'"), "t|t|t|t|t",
		"Check that apply errors, sync errors, and conflicts are > 0 and stats_reset is NULL for subscription '"+sub1+"'.")

	// Reset a single subscription
	resetOne(sub1)

	// Apply errors, sync errors, and conflicts are 0 and stats_reset
	// timestamp is not NULL
	is(S(wasReset+sub1+"'"), "t|t|t|t|t",
		"Confirm that apply errors, sync errors, and conflicts are 0 and stats_reset is not NULL after reset for subscription '"+sub1+"'.")

	// Get reset timestamp
	resetTime1 := resetTime(sub1)

	// Reset single sub again
	resetOne(sub1)

	// check reset timestamp is newer after reset
	is(newer(sub1, resetTime1), "t", "Check reset timestamp for '"+sub1+"' is newer after second reset.")

	// Make second subscription and publication
	_, sub2 := createSubPubWithErrors("test_tab2")

	// Apply errors, sync errors, and conflicts are > 0 and stats_reset
	// timestamp is NULL
	is(S(haveErrors+sub2+"'"), "t|t|t|t|t",
		"Confirm that apply errors, sync errors, and conflicts are > 0 and stats_reset is NULL for sub '"+sub2+"'.")

	// Reset all subscriptions
	S("SELECT pg_stat_reset_subscription_stats(NULL)")

	// Apply errors, sync errors, and conflicts are 0 and stats_reset
	// timestamp is not NULL
	for _, name := range []string{sub1, sub2} {
		is(S(wasReset+name+"'"), "t|t|t|t|t",
			"Confirm that apply errors, sync errors, and conflicts are 0 and stats_reset is not NULL for sub '"+name+"' after reset.")
	}
	resetTime1 = resetTime(sub1)
	resetTime2 := resetTime(sub2)

	// Reset all subscriptions
	S("SELECT pg_stat_reset_subscription_stats(NULL)")

	// check reset timestamps for sub1 and sub2 are newer after reset
	is(newer(sub1, resetTime1), "t", "Confirm that reset timestamp for '"+sub1+"' is newer after second reset.")
	is(newer(sub2, resetTime2), "t", "Confirm that reset timestamp for '"+sub2+"' is newer after second reset.")

	// Get subscription 1 oid
	sub1OID := S("SELECT oid FROM pg_subscription WHERE subname = '" + sub1 + "'")

	// Drop subscription 1
	S("DROP SUBSCRIPTION " + sub1)

	// Subscription stats for sub1 should be gone
	is(S("SELECT pg_stat_have_stats('subscription', 0, "+sub1OID+")"), "f",
		"Subscription stats for subscription '"+sub1+"' should be removed.")

	// Get subscription 2 oid
	sub2OID := S("SELECT oid FROM pg_subscription WHERE subname = '" + sub2 + "'")

	// Disassociate the subscription 2 from its replication slot and drop it
	S(`
ALTER SUBSCRIPTION ` + sub2 + ` DISABLE;
ALTER SUBSCRIPTION ` + sub2 + ` SET (slot_name = NONE);
DROP SUBSCRIPTION ` + sub2 + `;
`)

	// Subscription stats for sub2 should be gone
	is(S("SELECT pg_stat_have_stats('subscription', 0, "+sub2OID+")"), "f",
		"Subscription stats for subscription '"+sub2+"' should be removed.")

	// Since disabling subscription doesn't wait for walsender to release the
	// replication slot and exit, wait for the slot to become inactive.
	poll(pub, "SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = '"+sub2+"' AND active_pid IS NULL)",
		"the slot to become inactive")
	P("SELECT pg_drop_replication_slot('" + sub2 + "')")

	sub.Stop(tapnode.StopFast)
	pub.Stop(tapnode.StopFast)
}

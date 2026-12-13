package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription018StreamSubxactAbort ports
// postgres/src/test/subscription/t/018_stream_subxact_abort.pl to the M0149
// contract: streaming (debug_logical_replication_streaming = immediate on
// the publisher) of transactions that roll back to savepoints — nested
// ROLLBACK TO, a RELEASEd child rolled back with its parent, and a full
// ROLLBACK — with streaming = on and then streaming = parallel (DEBUG1
// "finished processing the STREAM COMMIT/ABORT command"), and finally the
// subscriber's own debug_logical_replication_streaming = immediate, where
// the leader serializes the remaining changes to a file ("will serialize
// the remaining changes of remote transaction %u to a file") and the
// parallel worker replays them, rollbacks included. Three pairings:
// all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg publisher
// with a PG 18.3 subscriber.
func TestPort_Subscription018StreamSubxactAbort(t *testing.T) {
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
			runSubscriptionStreamSubxactAbort(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber"))
		})
	}
}

func runSubscriptionStreamSubxactAbort(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}

	// Check that the parallel apply worker has finished applying the streaming
	// transaction.
	checkParallelLog := func(nodeSubscriber *tapnode.Node, offset int64, isParallel bool, typ string) {
		t.Helper()
		if isParallel {
			waitForLog(t, nodeSubscriber,
				regexp.MustCompile(`DEBUG: ( [A-Z0-9]+:)? finished processing the STREAM `+typ+` command`),
				offset)
		}
	}

	// Common test steps for both the streaming=on and streaming=parallel cases.
	testStreaming := func(nodePublisher, nodeSubscriber *tapnode.Node, appname string, isParallel bool) {
		t.Helper()
		// Check the subscriber log from now on.
		offset := nodeSubscriber.LogSize()

		// streamed transaction with DDL, DML and ROLLBACKs
		nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab VALUES (3, sha256(3::text::bytea));
	SAVEPOINT s1;
	INSERT INTO test_tab VALUES (4, sha256(4::text::bytea));
	SAVEPOINT s2;
	INSERT INTO test_tab VALUES (5, sha256(5::text::bytea));
	SAVEPOINT s3;
	INSERT INTO test_tab VALUES (6, sha256(6::text::bytea));
	ROLLBACK TO s2;
	INSERT INTO test_tab VALUES (7, sha256(7::text::bytea));
	ROLLBACK TO s1;
	INSERT INTO test_tab VALUES (8, sha256(8::text::bytea));
	SAVEPOINT s4;
	INSERT INTO test_tab VALUES (9, sha256(9::text::bytea));
	SAVEPOINT s5;
	INSERT INTO test_tab VALUES (10, sha256(10::text::bytea));
	COMMIT;
	`)

		waitForSubCatchup(t, nodePublisher, appname)

		checkParallelLog(nodeSubscriber, offset, isParallel, "COMMIT")

		result := nodeSubscriber.SafePSQL("postgres",
			"SELECT count(*), count(c) FROM test_tab")
		is(result, "6|0",
			"check rollback to savepoint was reflected on subscriber and extra columns contain local defaults")

		// Check the subscriber log from now on.
		offset = nodeSubscriber.LogSize()

		// streamed transaction with subscriber receiving out of order
		// subtransaction ROLLBACKs
		nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab VALUES (11, sha256(11::text::bytea));
	SAVEPOINT s1;
	INSERT INTO test_tab VALUES (12, sha256(12::text::bytea));
	SAVEPOINT s2;
	INSERT INTO test_tab VALUES (13, sha256(13::text::bytea));
	SAVEPOINT s3;
	INSERT INTO test_tab VALUES (14, sha256(14::text::bytea));
	RELEASE s2;
	INSERT INTO test_tab VALUES (15, sha256(15::text::bytea));
	ROLLBACK TO s1;
	COMMIT;
	`)

		waitForSubCatchup(t, nodePublisher, appname)

		checkParallelLog(nodeSubscriber, offset, isParallel, "COMMIT")

		result = nodeSubscriber.SafePSQL("postgres",
			"SELECT count(*), count(c) FROM test_tab")
		is(result, "7|0",
			"check rollback to savepoint was reflected on subscriber")

		// Check the subscriber log from now on.
		offset = nodeSubscriber.LogSize()

		// streamed transaction with subscriber receiving rollback
		nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab VALUES (16, sha256(16::text::bytea));
	SAVEPOINT s1;
	INSERT INTO test_tab VALUES (17, sha256(17::text::bytea));
	SAVEPOINT s2;
	INSERT INTO test_tab VALUES (18, sha256(18::text::bytea));
	ROLLBACK;
	`)

		waitForSubCatchup(t, nodePublisher, appname)

		checkParallelLog(nodeSubscriber, offset, isParallel, "ABORT")

		result = nodeSubscriber.SafePSQL("postgres",
			"SELECT count(*), count(c) FROM test_tab")
		is(result, "7|0", "check rollback was reflected on subscriber")

		// Cleanup the test data
		nodePublisher.SafePSQL("postgres",
			"DELETE FROM test_tab WHERE (a > 2)")
		waitForSubCatchup(t, nodePublisher, appname)
	}

	// Create publisher node
	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		nodePublisher.AppendConf(l)
	}
	nodePublisher.AppendConf("debug_logical_replication_streaming = immediate")
	nodePublisher.Start()

	// Create subscriber node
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

	// Create some preexisting content on publisher
	nodePublisher.SafePSQL("postgres",
		"CREATE TABLE test_tab (a int primary key, b bytea)")
	nodePublisher.SafePSQL("postgres",
		"INSERT INTO test_tab VALUES (1, 'foo'), (2, 'bar')")
	nodePublisher.SafePSQL("postgres", "CREATE TABLE test_tab_2 (a int)")

	// Setup structure on subscriber
	nodeSubscriber.SafePSQL("postgres",
		"CREATE TABLE test_tab (a int primary key, b text, c INT, d INT, e INT)")
	nodeSubscriber.SafePSQL("postgres", "CREATE TABLE test_tab_2 (a int)")

	// Setup logical replication
	// (ConnStr already carries dbname=postgres.)
	publisherConnstr := nodePublisher.ConnStr()
	nodePublisher.SafePSQL("postgres",
		"CREATE PUBLICATION tap_pub FOR TABLE test_tab, test_tab_2")

	appname := "tap_sub"

	////////////////////////////////
	// Test using streaming mode 'on'
	////////////////////////////////
	nodeSubscriber.SafePSQL("postgres",
		"CREATE SUBSCRIPTION tap_sub CONNECTION '"+publisherConnstr+" application_name="+appname+"' PUBLICATION tap_pub WITH (streaming = on)")

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appname)

	result := nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c) FROM test_tab")
	is(result, "2|0", "check initial data was copied to subscriber")

	testStreaming(nodePublisher, nodeSubscriber, appname, false)

	//////////////////////////////////////
	// Test using streaming mode 'parallel'
	//////////////////////////////////////
	oldpid := nodePublisher.SafePSQL("postgres",
		"SELECT pid FROM pg_stat_replication WHERE application_name = '"+appname+"' AND state = 'streaming';")

	nodeSubscriber.SafePSQL("postgres",
		"ALTER SUBSCRIPTION tap_sub SET(streaming = parallel)")

	if !nodePublisher.PollQueryUntil("postgres",
		"SELECT pid != "+oldpid+" FROM pg_stat_replication WHERE application_name = '"+appname+"' AND state = 'streaming';", "t") {
		t.Fatalf("Timed out while waiting for apply to restart after changing SUBSCRIPTION")
	}

	// We need to check DEBUG logs to ensure that the parallel apply worker has
	// applied the transaction. So, bump up the log verbosity.
	nodeSubscriber.AppendConf("log_min_messages = debug1")
	nodeSubscriber.Reload()

	// Run a query to make sure that the reload has taken effect.
	nodeSubscriber.SafePSQL("postgres", `SELECT 1`)

	testStreaming(nodePublisher, nodeSubscriber, appname, true)

	// Test serializing changes to files and notify the parallel apply worker to
	// apply them at the end of the transaction.
	nodeSubscriber.AppendConf("debug_logical_replication_streaming = immediate")
	// Reset the log_min_messages to default.
	nodeSubscriber.AppendConf("log_min_messages = warning")
	nodeSubscriber.Reload()

	// Run a query to make sure that the reload has taken effect.
	nodeSubscriber.SafePSQL("postgres", `SELECT 1`)

	offset := nodeSubscriber.LogSize()

	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab_2 values(1);
	ROLLBACK;
	`)

	// Ensure that the changes are serialized.
	waitForLog(t, nodeSubscriber,
		regexp.MustCompile(`LOG: ( [A-Z0-9]+:)? logical replication apply worker will serialize the remaining changes of remote transaction \d+ to a file`),
		offset)

	waitForSubCatchup(t, nodePublisher, appname)

	// Check that transaction is aborted on subscriber
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM test_tab_2")
	is(result, "0", "check rollback was reflected on subscriber")

	// Serialize the ABORT sub-transaction.
	offset = nodeSubscriber.LogSize()

	nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab_2 values(1);
	SAVEPOINT sp;
	INSERT INTO test_tab_2 values(1);
	ROLLBACK TO sp;
	COMMIT;
	`)

	// Ensure that the changes are serialized.
	waitForLog(t, nodeSubscriber,
		regexp.MustCompile(`LOG: ( [A-Z0-9]+:)? logical replication apply worker will serialize the remaining changes of remote transaction \d+ to a file`),
		offset)

	waitForSubCatchup(t, nodePublisher, appname)

	// Check that only sub-transaction is aborted on subscriber.
	result = nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM test_tab_2")
	is(result, "1", "check rollback to savepoint was reflected on subscriber")

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

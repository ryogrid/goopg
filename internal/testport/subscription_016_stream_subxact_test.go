package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription016StreamSubxact ports
// postgres/src/test/subscription/t/016_stream_subxact.pl to the M0149
// contract: streaming of a transaction containing subtransactions. The
// publisher runs with debug_logical_replication_streaming = immediate, so
// every change is streamed at once; one transaction inserts, updates and
// deletes rows across four nested SAVEPOINTs and commits. With streaming =
// on the subscriber spools and applies it at stream commit; after ALTER
// SUBSCRIPTION ... SET (streaming = parallel) restarts the apply worker the
// same transaction goes through a parallel apply worker, checked via the
// DEBUG1 "finished processing the STREAM COMMIT command" log line. The
// subscriber's extra columns keep their local defaults. Three pairings:
// all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg publisher
// with a PG 18.3 subscriber.
func TestPort_Subscription016StreamSubxact(t *testing.T) {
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
			runSubscriptionStreamSubxact(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber"))
		})
	}
}

func runSubscriptionStreamSubxact(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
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

		// Insert, update and delete some rows.
		nodePublisher.SafePSQL("postgres", `
	BEGIN;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(3, 5) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	SAVEPOINT s1;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(6, 8) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	SAVEPOINT s2;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(9, 11) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	SAVEPOINT s3;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(12, 14) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	SAVEPOINT s4;
	INSERT INTO test_tab SELECT i, sha256(i::text::bytea) FROM generate_series(15, 17) s(i);
	UPDATE test_tab SET b = sha256(b) WHERE mod(a,2) = 0;
	DELETE FROM test_tab WHERE mod(a,3) = 0;
	COMMIT;
	`)

		waitForSubCatchup(t, nodePublisher, appname)

		checkParallelLog(nodeSubscriber, offset, isParallel, "COMMIT")

		result := nodeSubscriber.SafePSQL("postgres",
			"SELECT count(*), count(c), count(d = 999) FROM test_tab")
		is(result, "12|12|12",
			"check data was copied to subscriber in streaming mode and extra columns contain local defaults")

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

	// Setup structure on subscriber
	nodeSubscriber.SafePSQL("postgres",
		"CREATE TABLE test_tab (a int primary key, b bytea, c timestamptz DEFAULT now(), d bigint DEFAULT 999)")

	// Setup logical replication
	// (ConnStr already carries dbname=postgres.)
	publisherConnstr := nodePublisher.ConnStr()
	nodePublisher.SafePSQL("postgres",
		"CREATE PUBLICATION tap_pub FOR TABLE test_tab")

	appname := "tap_sub"

	////////////////////////////////
	// Test using streaming mode 'on'
	////////////////////////////////
	nodeSubscriber.SafePSQL("postgres",
		"CREATE SUBSCRIPTION tap_sub CONNECTION '"+publisherConnstr+" application_name="+appname+"' PUBLICATION tap_pub WITH (streaming = on)")

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appname)

	result := nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c), count(d = 999) FROM test_tab")
	is(result, "2|2|2", "check initial data was copied to subscriber")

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

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

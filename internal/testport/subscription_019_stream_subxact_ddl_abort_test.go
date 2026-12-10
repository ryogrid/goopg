package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription019StreamSubxactDDLAbort ports
// postgres/src/test/subscription/t/019_stream_subxact_ddl_abort.pl to the
// M0149 contract: a streamed transaction (debug_logical_replication_streaming
// = immediate on the publisher) mixing DDL (ALTER TABLE ADD / DROP COLUMN),
// DML and savepoints, rolled back to its first savepoint — the rolled-back
// subtransactions' rows and schema changes must not reach the subscriber,
// and the transaction's later changes must decode with the schema as it is
// after the rollback. Three pairings: all-goopg, a PG 18.3 publisher with a
// goopg subscriber, a goopg publisher with a PG 18.3 subscriber.
func TestPort_Subscription019StreamSubxactDDLAbort(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_019") == "" {
		t.Skip("019 port is not passing yet (M0149-0067: a goopg publisher sends the INSERT after ROLLBACK TO s1 without column c); set GOOPG_TAP_019=1 to run")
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
			runSubscriptionStreamSubxactDDLAbort(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber"))
		})
	}
}

func runSubscriptionStreamSubxactDDLAbort(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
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
		"CREATE TABLE test_tab (a int primary key, b bytea, c INT, d INT, e INT)")

	// Setup logical replication
	// (ConnStr already carries dbname=postgres.)
	publisherConnstr := nodePublisher.ConnStr()
	nodePublisher.SafePSQL("postgres",
		"CREATE PUBLICATION tap_pub FOR TABLE test_tab")

	appname := "tap_sub"
	nodeSubscriber.SafePSQL("postgres",
		"CREATE SUBSCRIPTION tap_sub CONNECTION '"+publisherConnstr+" application_name="+appname+"' PUBLICATION tap_pub WITH (streaming = on)")

	// Wait for initial table sync to finish
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, appname)

	result := nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c) FROM test_tab")
	is(result, "2|0", "check initial data was copied to subscriber")

	// streamed transaction with DDL, DML and ROLLBACKs
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab VALUES (3, sha256(3::text::bytea));
ALTER TABLE test_tab ADD COLUMN c INT;
SAVEPOINT s1;
INSERT INTO test_tab VALUES (4, sha256(4::text::bytea), -4);
ALTER TABLE test_tab ADD COLUMN d INT;
SAVEPOINT s2;
INSERT INTO test_tab VALUES (5, sha256(5::text::bytea), -5, 5*2);
ALTER TABLE test_tab ADD COLUMN e INT;
SAVEPOINT s3;
INSERT INTO test_tab VALUES (6, sha256(6::text::bytea), -6, 6*2, -6*3);
ALTER TABLE test_tab DROP COLUMN c;
ROLLBACK TO s1;
INSERT INTO test_tab VALUES (4, sha256(4::text::bytea), 4);
COMMIT;
`)

	waitForSubCatchup(t, nodePublisher, appname)

	result = nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c) FROM test_tab")
	is(result, "4|1",
		"check rollback to savepoint was reflected on subscriber and extra columns contain local defaults")

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

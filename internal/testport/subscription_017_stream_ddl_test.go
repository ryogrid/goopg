package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription017StreamDDL ports
// postgres/src/test/subscription/t/017_stream_ddl.pl to the M0149
// contract: streaming of large transactions mixing DDL (ALTER TABLE ADD
// COLUMN), DML and subtransactions (logical_decoding_work_mem = 64kB on the
// publisher). Small transactions with DDL decode at commit, large ones
// stream; the schema sent for test_tab must be invalidated by DDL inside a
// streamed transaction so the next transaction sends it again. The
// subscriber's extra columns stay NULL where the publisher had none. Three
// pairings: all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg
// publisher with a PG 18.3 subscriber.
func TestPort_Subscription017StreamDDL(t *testing.T) {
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
			runSubscriptionStreamDDL(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber"))
		})
	}
}

func runSubscriptionStreamDDL(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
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
	nodePublisher.AppendConf("logical_decoding_work_mem = 64kB")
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
		"CREATE TABLE test_tab (a int primary key, b varchar)")
	nodePublisher.SafePSQL("postgres",
		"INSERT INTO test_tab VALUES (1, 'foo'), (2, 'bar')")

	// Setup structure on subscriber
	nodeSubscriber.SafePSQL("postgres",
		"CREATE TABLE test_tab (a int primary key, b bytea, c INT, d INT, e INT, f INT)")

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
		"SELECT count(*), count(c), count(d = 999) FROM test_tab")
	is(result, "2|0|0", "check initial data was copied to subscriber")

	// a small (non-streamed) transaction with DDL and DML
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab VALUES (3, sha256(3::text::bytea));
ALTER TABLE test_tab ADD COLUMN c INT;
SAVEPOINT s1;
INSERT INTO test_tab VALUES (4, sha256(4::text::bytea), -4);
COMMIT;
`)

	// large (streamed) transaction with DDL and DML
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab SELECT i, sha256(i::text::bytea), -i FROM generate_series(5, 1000) s(i);
ALTER TABLE test_tab ADD COLUMN d INT;
SAVEPOINT s1;
INSERT INTO test_tab SELECT i, sha256(i::text::bytea), -i, 2*i FROM generate_series(1001, 2000) s(i);
COMMIT;
`)

	// a small (non-streamed) transaction with DDL and DML
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab VALUES (2001, sha256(2001::text::bytea), -2001, 2*2001);
ALTER TABLE test_tab ADD COLUMN e INT;
SAVEPOINT s1;
INSERT INTO test_tab VALUES (2002, sha256(2002::text::bytea), -2002, 2*2002, -3*2002);
COMMIT;
`)

	waitForSubCatchup(t, nodePublisher, appname)

	result = nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c), count(d), count(e) FROM test_tab")
	is(result, "2002|1999|1002|1",
		"check data was copied to subscriber in streaming mode and extra columns contain local defaults")

	// A large (streamed) transaction with DDL and DML. One of the DDL is performed
	// after DML to ensure that we invalidate the schema sent for test_tab so that
	// the next transaction has to send the schema again.
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab SELECT i, sha256(i::text::bytea), -i, 2*i, -3*i FROM generate_series(2003,5000) s(i);
ALTER TABLE test_tab ADD COLUMN f INT;
COMMIT;
`)

	// A small transaction that won't get streamed. This is just to ensure that we
	// send the schema again to reflect the last column added in the previous test.
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO test_tab SELECT i, sha256(i::text::bytea), -i, 2*i, -3*i, 4*i FROM generate_series(5001,5005) s(i);
COMMIT;
`)

	waitForSubCatchup(t, nodePublisher, appname)

	result = nodeSubscriber.SafePSQL("postgres",
		"SELECT count(*), count(c), count(d), count(e), count(f) FROM test_tab")
	is(result, "5005|5002|4005|3004|5",
		"check data was copied to subscriber for both streaming and non-streaming transactions")

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

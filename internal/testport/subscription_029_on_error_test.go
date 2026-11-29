package testport

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Subscription029OnError ports
// postgres/src/test/subscription/t/029_on_error.pl to the M0149 contract:
// disable_on_error and ALTER SUBSCRIPTION ... SKIP. A subscription WITH
// (disable_on_error = true, streaming = on, two_phase = on) is disabled by
// a unique violation during its initial table sync and again by each
// conflicting transaction — a plain one, a PREPARE / COMMIT PREPARED pair
// and a streamed one. Each time the transaction's finish LSN is read from
// the conflict's CONTEXT in the subscriber log, ALTER SUBSCRIPTION ... SKIP
// (lsn = ...) skips it after ENABLE ("logical replication completed
// skipping transaction at LSN ..."), subskiplsn returns to 0/0, and later
// changes replicate. Three pairings: all-goopg, PG 18.3 publisher -> goopg
// subscriber, goopg publisher -> PG 18.3 subscriber.
func TestPort_Subscription029OnError(t *testing.T) {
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
			if tc.name != "goopg-publisher-pg18-subscriber" && os.Getenv("GOOPG_TAP_029") == "" {
				// A goopg subscriber is disabled by the initial-sync and
				// apply errors (M0149-0071a) but has no ALTER SUBSCRIPTION
				// ... SKIP / subskiplsn yet, and its conflict CONTEXT does
				// not name the transaction's finish LSN (M0149-0071b). Set
				// GOOPG_TAP_029=1 to run.
				t.Skip("blocked on M0149-0071b (ALTER SUBSCRIPTION ... SKIP); set GOOPG_TAP_029=1 to run")
			}
			runSubscriptionOnError(t, tc.pub(t, "publisher"), tc.sub(t, "subscriber"))
		})
	}
}

func runSubscriptionOnError(t *testing.T, nodePublisher, nodeSubscriber *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	var offset int64

	errLSN := regexp.MustCompile(`conflict detected on relation "public.tbl".*\n.*DETAIL:.* Key already exists in unique index "tbl_pkey", modified by .*origin.* transaction \d+ at .*\n.*Key \(i\)=\(\d+\); existing local row .*; remote row .*\n.*CONTEXT:.* for replication target relation "public.tbl" in transaction \d+, finished at ([[:xdigit:]]+/[[:xdigit:]]+)`)

	// Test skipping the transaction. This function must be called after the caller
	// has inserted data that conflicts with the subscriber.  The finish LSN of the
	// error transaction that is used to specify to ALTER SUBSCRIPTION ... SKIP is
	// fetched from the server logs. After executing ALTER SUBSCRIPTION ... SKIP, we
	// check if logical replication can continue working by inserting $nonconflict_data
	// on the publisher.
	testSkipLSN := func(nonconflictData, expected, msg string) {
		t.Helper()
		// Wait until a conflict occurs on the subscriber.
		if !nodeSubscriber.PollQueryUntil("postgres",
			"SELECT subenabled = FALSE FROM pg_subscription WHERE subname = 'sub'", "t") {
			t.Fatalf("timed out waiting for the subscription to be disabled")
		}

		// Get the finish LSN of the error transaction, mapping the expected
		// ERROR with its CONTEXT when retrieving this information.
		contents := nodeSubscriber.LogFrom(offset)
		m := errLSN.FindStringSubmatch(contents)
		if m == nil {
			t.Fatalf("could not get error-LSN; log since offset:\n%s", contents)
		}
		lsn := m[1]

		// Set skip lsn.
		nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION sub SKIP (lsn = '"+lsn+"')")

		// Re-enable the subscription.
		nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")

		// Wait for the failed transaction to be skipped
		if !nodeSubscriber.PollQueryUntil("postgres",
			"SELECT subskiplsn = '0/0' FROM pg_subscription WHERE subname = 'sub'", "t") {
			t.Fatalf("timed out waiting for subskiplsn to be reset")
		}

		// Check the log to ensure that the transaction is skipped, and advance the
		// offset of the log file for the next test.
		offset = waitForLogOffset(t, nodeSubscriber,
			regexp.MustCompile(`LOG: ( [A-Z0-9]+:)? logical replication completed skipping transaction at LSN `+regexp.QuoteMeta(lsn)),
			offset)

		// Insert non-conflict data
		nodePublisher.SafePSQL("postgres", "INSERT INTO tbl VALUES "+nonconflictData)

		waitForSubCatchup(t, nodePublisher, "sub")

		// Check replicated data
		is(nodeSubscriber.SafePSQL("postgres", "SELECT count(*) FROM tbl"), expected, msg)
	}

	// Create publisher node. Set a low value of logical_decoding_work_mem to test
	// streaming cases.
	for _, l := range []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10"} {
		nodePublisher.AppendConf(l)
	}
	nodePublisher.AppendConf("logical_decoding_work_mem = 64kB")
	nodePublisher.AppendConf("max_prepared_transactions = 10")
	nodePublisher.Start()

	// Create subscriber node
	nodeSubscriber.AppendConf("max_prepared_transactions = 10")
	nodeSubscriber.AppendConf("track_commit_timestamp = on")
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

	// Initial table setup on both publisher and subscriber. On the subscriber, we
	// create the same tables but with a primary key. Also, insert some data that
	// will conflict with the data replicated from publisher later.
	nodePublisher.SafePSQL("postgres", `
CREATE TABLE tbl (i INT, t BYTEA);
ALTER TABLE tbl REPLICA IDENTITY FULL;
INSERT INTO tbl VALUES (1, NULL);
`)
	nodeSubscriber.SafePSQL("postgres", `
CREATE TABLE tbl (i INT PRIMARY KEY, t BYTEA);
INSERT INTO tbl VALUES (1, NULL);
`)

	// Create a pub/sub to set up logical replication. This tests that the
	// uniqueness violation will cause the subscription to fail during initial
	// synchronization and make it disabled.
	// (ConnStr already carries dbname=postgres.)
	publisherConnstr := nodePublisher.ConnStr()
	nodePublisher.SafePSQL("postgres", "CREATE PUBLICATION pub FOR TABLE tbl")
	nodeSubscriber.SafePSQL("postgres",
		"CREATE SUBSCRIPTION sub CONNECTION '"+publisherConnstr+"' PUBLICATION pub WITH (disable_on_error = true, streaming = on, two_phase = on)")

	// Initial synchronization failure causes the subscription to be disabled.
	if !nodeSubscriber.PollQueryUntil("postgres",
		"SELECT subenabled = false FROM pg_catalog.pg_subscription WHERE subname = 'sub'", "t") {
		t.Fatalf("Timed out while waiting for subscriber to be disabled")
	}

	// Truncate the table on the subscriber which caused the subscription to be
	// disabled.
	nodeSubscriber.SafePSQL("postgres", "TRUNCATE tbl")

	// Re-enable the subscription "sub".
	nodeSubscriber.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")

	// Wait for the data to replicate.
	waitForSubscriptionSync(t, nodeSubscriber, nodePublisher, "sub")

	// Confirm that we have finished the table sync.
	is(nodeSubscriber.SafePSQL("postgres", "SELECT COUNT(*) FROM tbl"), "1", "subscription sub replicated data")

	// Insert data to tbl, raising an error on the subscriber due to violation
	// of the unique constraint on tbl. Then skip the transaction.
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO tbl VALUES (1, NULL);
COMMIT;
`)
	testSkipLSN("(2, NULL)", "2", "test skipping transaction")

	// Test for PREPARE and COMMIT PREPARED. Update the data and PREPARE the
	// transaction, raising an error on the subscriber due to violation of the
	// unique constraint on tbl. Then skip the transaction.
	nodePublisher.SafePSQL("postgres", `
BEGIN;
UPDATE tbl SET i = 2;
PREPARE TRANSACTION 'gtx';
COMMIT PREPARED 'gtx';
`)
	testSkipLSN("(3, NULL)", "3", "test skipping prepare and commit prepared ")

	// Test for STREAM COMMIT. Insert enough rows to tbl to exceed the 64kB
	// limit, also raising an error on the subscriber during applying spooled
	// changes for the same reason. Then skip the transaction.
	nodePublisher.SafePSQL("postgres", `
BEGIN;
INSERT INTO tbl SELECT i, sha256(i::text::bytea) FROM generate_series(1, 10000) s(i);
COMMIT;
`)
	testSkipLSN("(4, sha256(4::text::bytea))", "4", "test skipping stream-commit")

	is(nodeSubscriber.SafePSQL("postgres", "SELECT COUNT(*) FROM pg_prepared_xacts"), "0",
		"check all prepared transactions are resolved on the subscriber")

	nodeSubscriber.Stop(tapnode.StopFast)
	nodePublisher.Stop(tapnode.StopFast)
}

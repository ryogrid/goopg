package testport

import (
	"fmt"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SQLDecodingKeepsOpenTransaction: pg_logical_slot_get_changes called
// while a transaction is open returns what committed, and the open
// transaction's changes come with a later call, once it commits. The slot's
// restart_lsn stays at that transaction's first record
// (LogicalConfirmReceivedLocation). The PG 18.3 arm is the oracle. M0149-0127.
func TestPort_SQLDecodingKeepsOpenTransaction(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping decoding test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.AppendConf("wal_level = logical")
			n.Start()
			n.SafePSQL("postgres", "CREATE TABLE t (a int); CREATE PUBLICATION pu FOR TABLE t")
			n.SafePSQL("postgres", "SELECT 1 FROM pg_create_logical_replication_slot('s', 'pgoutput')")
			// The rows of the inserts, in the order they are returned.
			get := func(fn string) string {
				t.Helper()
				return n.SafePSQL("postgres", fmt.Sprintf("SELECT string_agg(get_byte(data, 0)::text, ',') FROM pg_logical_slot_%s_binary_changes('s', NULL, NULL, 'proto_version', '1', 'publication_names', 'pu') WHERE get_byte(data, 0) = ascii('I')", fn))
			}

			// A transaction begins, inserts and stays open while another one
			// commits.
			done := make(chan error, 1)
			go func() {
				_, err := n.PSQL("postgres", "BEGIN; INSERT INTO t VALUES (100); SELECT pg_sleep(6); COMMIT;")
				done <- err
			}()
			if !n.PollQueryUntil("postgres", "SELECT count(*) > 0 FROM pg_stat_activity WHERE query = 'SELECT pg_sleep(6);' AND state = 'active'", "t") {
				t.Fatal("the open transaction did not start")
			}
			n.SafePSQL("postgres", "INSERT INTO t VALUES (1)")
			if got := get("get"); got != "73" {
				t.Errorf("one transaction open: %q, want one insert", got)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			if got := get("peek"); got != "73" {
				t.Errorf("peek after the open transaction committed: %q, want its insert", got)
			}
			if got := get("get"); got != "73" {
				t.Errorf("get after the open transaction committed: %q, want its insert", got)
			}
			if got := get("get"); got != "" {
				t.Errorf("nothing new: %q, want nothing", got)
			}
			// Nothing is open now: restart_lsn may move on, and a restart
			// returns nothing again.
			n.Restart()
			if got := get("get"); got != "" {
				t.Errorf("after a restart: %q, want nothing", got)
			}
		})
	}
}

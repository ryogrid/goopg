package testport

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery046CheckpointLogicalSlot ports the first half of
// postgres/src/test/recovery/t/046_checkpoint_logical_slot.pl (M0149-0038):
// a logical slot advanced while a checkpoint is held just before it removes
// old WAL (injection point checkpoint-before-old-wal-removal), with the
// slot's SQL decoding itself held when its restart_lsn moves to the next WAL
// segment (injection point logical-replication-slot-advance-segment), must
// still be usable after an immediate stop and restart ("Logical slot still
// valid"). 046 is single-node here: it runs on a goopg node and, as the
// reference for the port, on a PG 18.3 node with the test-module toolchain.
//
// The script's second half (a failover slot synchronized to a standby by
// sync_replication_slots while the standby's restartpoint waits at
// restartpoint-before-slot-invalidation) needs the slot sync worker, which
// goopg does not have; it is recorded in the deferral ledger under
// M0149-0038 and is not ported here.
func TestPort_Recovery046CheckpointLogicalSlot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	t.Run("goopg", func(t *testing.T) { run046(t, tapnode.NewGoopg(t, repo, "mike")) })
	t.Run("pg18", func(t *testing.T) { run046(t, tapnode.NewPGModules(t, repo, "mike")) })
}

func run046(t *testing.T, node *tapnode.Node) {
	// init(allows_streaming => 'logical')
	for _, l := range []string{
		"wal_level = logical",
		"max_wal_senders = 10",
		"max_replication_slots = 10",
	} {
		node.AppendConf(l)
	}
	node.Start()

	node.SafePSQL("postgres", `CREATE EXTENSION injection_points`)

	// Create the two slots we'll need.
	node.SafePSQL("postgres", `select pg_create_logical_replication_slot('slot_logical', 'test_decoding')`)
	node.SafePSQL("postgres", `select pg_create_physical_replication_slot('slot_physical', true)`)

	// Advance both slots to the current position just to have everything "valid".
	node.SafePSQL("postgres", `select count(*) from pg_logical_slot_get_changes('slot_logical', null, null)`)
	node.SafePSQL("postgres", `select pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`)

	// Run checkpoint to flush current state to disk and set a baseline.
	node.SafePSQL("postgres", `checkpoint`)

	// Generate some transactions to get RUNNING_XACTS.
	xacts := node.BackgroundPSQL("postgres", false)
	xacts.Send("SELECT 1 \\watch 0.1\n")

	node.AdvanceWAL(20)

	// Run another checkpoint to set a new restore LSN.
	node.SafePSQL("postgres", `checkpoint`)

	node.AdvanceWAL(20)

	// Run another checkpoint, this time in the background, and make it wait
	// on the injection point so that the checkpoint stops right before
	// removing old WAL segments.
	t.Log("starting checkpoint")
	checkpoint := node.BackgroundPSQL("postgres", false)
	checkpoint.QuerySafe(`select injection_points_attach('checkpoint-before-old-wal-removal','wait')`)
	checkpoint.Send("checkpoint;\n")

	// Wait until the checkpoint stops right before removing WAL segments.
	t.Log("waiting for injection_point")
	waitForEvent(t, node, "checkpointer", "checkpoint-before-old-wal-removal")
	t.Log("injection_point is reached")

	// Try to advance the logical slot, but make it stop when it moves to the
	// next WAL segment (this has to happen in the background, too).
	logical := node.BackgroundPSQL("postgres", false)
	logical.QuerySafe(`select injection_points_attach('logical-replication-slot-advance-segment','wait');`)
	logical.Send("select count(*) from pg_logical_slot_get_changes('slot_logical', null, null) \\watch 1\n")

	// Wait until the slot's restart_lsn points to the next WAL segment.
	t.Log("waiting for injection_point")
	waitForEvent(t, node, "client backend", "logical-replication-slot-advance-segment")
	t.Log("injection_point is reached")

	// OK, we're in the right situation: time to advance the physical slot,
	// which recalculates the required LSN, and then unblock the checkpoint,
	// which removes the WAL still needed by the logical slot.
	node.SafePSQL("postgres", `select pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`)

	// Generate a long WAL record, spawning at least two pages for the
	// follow-up post-recovery check.
	node.SafePSQL("postgres", `select pg_logical_emit_message(false, '', repeat('123456789', 1000))`)

	// Continue the checkpoint and wait for its completion.
	logOffset := node.LogSize()
	node.SafePSQL("postgres", `select injection_points_wakeup('checkpoint-before-old-wal-removal')`)
	deadline := time.Now().Add(tapnode.TimeoutDefault())
	for !strings.Contains(node.LogFrom(logOffset), "checkpoint complete") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for \"checkpoint complete\" in the log; log since wakeup:\n%s", node.LogFrom(logOffset))
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Abruptly stop the server.
	node.Stop(tapnode.StopImmediate)

	node.Start()

	out, stderr, code := node.PSQLExit("postgres",
		`select count(*) from pg_logical_slot_get_changes('slot_logical', null, null);`)
	if code != 0 {
		t.Errorf("not ok: Logical slot still valid (%s): exit %d, stdout %q, stderr %q", node.Flavor(), code, out, stderr)
	}

	// The background sessions lost their server in the immediate stop.
	_ = xacts.Quit()
	_ = checkpoint.Quit()
	_ = logical.Quit()
}

// waitForEvent is Cluster.pm wait_for_event: poll pg_stat_activity until a
// backend of backendType waits on the wait event eventName.
func waitForEvent(t *testing.T, n *tapnode.Node, backendType, eventName string) {
	t.Helper()
	if !n.PollQueryUntil("postgres", `SELECT count(*) > 0 FROM pg_stat_activity
		WHERE backend_type = '`+backendType+`' AND wait_event = '`+eventName+`'`, "t") {
		t.Fatalf("timed out waiting for %s to wait on %s", backendType, eventName)
	}
}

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
// valid"). The second half makes that node a primary with a failover
// logical slot, starts a standby from a backup of it and holds the
// standby's restartpoint at restartpoint-before-slot-invalidation while
// sync_replication_slots lets the slot sync worker copy the slot: the
// synced slot must not be invalidated by the held restartpoint. The test
// runs all-goopg and, as the reference for the port, all-PG 18.3 with the
// test-module toolchain.
func TestPort_Recovery046CheckpointLogicalSlot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	t.Run("goopg", func(t *testing.T) {
		run046(t, tapnode.NewGoopg(t, repo, "mike"), func(root *tapnode.Node, backup string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", root, backup, true)
		})
	})
	t.Run("pg18", func(t *testing.T) {
		run046(t, tapnode.NewPGModules(t, repo, "mike"), func(root *tapnode.Node, backup string) *tapnode.Node {
			return tapnode.InitFromBackupPGModules(t, repo, "standby", root, backup, true)
		})
	})
}

func run046(t *testing.T, node *tapnode.Node, initStandby func(root *tapnode.Node, backup string) *tapnode.Node) {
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

	// Verify that the synchronized slots won't be invalidated immediately
	// after synchronization in the presence of a concurrent checkpoint.
	primary := node
	primary.AppendConf("autovacuum = off")
	primary.Reload()

	backup := primary.Backup("backup")

	// Create a standby.
	standby := initStandby(primary, backup)
	standby.AppendConf("hot_standby_feedback = on")
	standby.AppendConf("primary_slot_name = 'phys_slot'")
	standby.AppendConf("primary_conninfo = '" + primary.ConnStr() + " dbname=postgres'")

	primary.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('failover_slot', 'test_decoding', false, false, true);
	 SELECT pg_create_physical_replication_slot('phys_slot');`)

	standby.Start()

	// Generate some activity and switch WAL file on the primary.
	primary.AdvanceWAL(1)
	primary.SafePSQL("postgres", "CHECKPOINT")
	waitForReplayOf(t, primary, standby)

	// Checkpoint on the standby and make it wait on the injection point so
	// that the checkpoint stops right before invalidating replication slots.
	t.Log("starting checkpoint")
	checkpoint = standby.BackgroundPSQL("postgres", false)
	checkpoint.QuerySafe(`select injection_points_attach('restartpoint-before-slot-invalidation','wait')`)
	checkpoint.Send("checkpoint;\n")

	// Wait until the checkpoint stops right before invalidating slots.
	t.Log("waiting for injection_point")
	waitForEvent(t, standby, "checkpointer", "restartpoint-before-slot-invalidation")
	t.Log("injection_point is reached")

	// Enable slot sync worker to synchronize the failover slot to the standby.
	standby.AppendConf("sync_replication_slots = on")
	standby.Reload()

	// Wait for the slot to be synced.
	if !standby.PollQueryUntil("postgres",
		"SELECT COUNT(*) > 0 FROM pg_replication_slots WHERE slot_name = 'failover_slot'", "t") {
		t.Fatalf("timed out waiting for failover_slot to be synced (%s)", standby.Flavor())
	}

	// Release the checkpointer.
	standby.SafePSQL("postgres", `select injection_points_wakeup('restartpoint-before-slot-invalidation');
	  select injection_points_detach('restartpoint-before-slot-invalidation')`)

	if err := checkpoint.Quit(); err != nil {
		t.Errorf("background checkpoint session: %v", err)
	}

	// Not a .pl assertion: the synced slot's state, for comparing the
	// goopg and PG 18.3 runs.
	t.Logf("%s: standby failover_slot: %s", standby.Flavor(), standby.SafePSQL("postgres",
		`SELECT restart_lsn, confirmed_flush_lsn, temporary, synced, failover FROM pg_replication_slots WHERE slot_name = 'failover_slot'`))
	t.Logf("%s: primary failover_slot: %s", primary.Flavor(), primary.SafePSQL("postgres",
		`SELECT restart_lsn, confirmed_flush_lsn, temporary, synced, failover FROM pg_replication_slots WHERE slot_name = 'failover_slot'`))

	// Confirm that the slot is not invalidated.
	if got := standby.SafePSQL("postgres",
		`SELECT invalidation_reason IS NULL AND synced FROM pg_replication_slots WHERE slot_name = 'failover_slot';`); got != "t" {
		t.Errorf("not ok: logical slot is not invalidated (%s): got %q, want \"t\"", standby.Flavor(), got)
	}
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

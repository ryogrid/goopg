package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery047CheckpointPhysicalSlot ports
// postgres/src/test/recovery/t/047_checkpoint_physical_slot.pl to the M0149
// contract (M0149-0079): a physical slot advanced while a checkpoint is held
// just before it removes old WAL (injection point
// checkpoint-before-old-wal-removal) must still find the WAL segment of its
// restart_lsn after an immediate stop and restart. The test is single-node,
// so its C3 cross-check is a PG 18.3 server cold-started on a copy of the
// goopg data directory after the immediate stop: it must report the same
// restart_lsn and find the same segment.
func TestPort_Recovery047CheckpointPhysicalSlot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	node := tapnode.NewGoopg(t, repo, "mike")
	node.AppendConf("wal_level = 'replica'")
	node.Start()

	node.SafePSQL("postgres", `CREATE EXTENSION injection_points`)

	// Create a physical replication slot.
	node.SafePSQL("postgres", `select pg_create_physical_replication_slot('slot_physical', true)`)

	// Advance slot to the current position, just to have everything "valid".
	node.SafePSQL("postgres", `select pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`)

	// Run checkpoint to flush current state to disk and set a baseline.
	node.SafePSQL("postgres", `checkpoint`)

	// Insert 2M rows; that's about 260MB (~20 segments) worth of WAL.
	node.AdvanceWAL(20)

	// Advance slot to the current position, just to have everything "valid".
	node.SafePSQL("postgres", `select pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`)

	// Run another checkpoint to set a new restore LSN.
	node.SafePSQL("postgres", `checkpoint`)

	// Another 2M rows; that's about 260MB (~20 segments) worth of WAL.
	node.AdvanceWAL(20)

	restartLSN := func(n *tapnode.Node) string {
		return n.SafePSQL("postgres", `select restart_lsn from pg_replication_slots where slot_name = 'slot_physical'`)
	}
	t.Logf("restart lsn before checkpoint: %s", restartLSN(node))

	// Run another checkpoint, this time in the background, and make it wait
	// on the injection point) so that the checkpoint stops right before
	// removing old WAL segments.
	t.Log("starting checkpoint")
	checkpoint := node.BackgroundPSQL("postgres", false)
	checkpoint.QuerySafe(`select injection_points_attach('checkpoint-before-old-wal-removal','wait')`)
	checkpoint.Send("checkpoint;\n")

	// Wait until the checkpoint stops right before removing WAL segments
	// (Cluster.pm wait_for_event).
	t.Log("waiting for injection_point")
	if !node.PollQueryUntil("postgres", `SELECT count(*) > 0 FROM pg_stat_activity
		WHERE backend_type = 'checkpointer' AND wait_event = 'checkpoint-before-old-wal-removal'`, "t") {
		t.Fatal("timed out waiting for the checkpointer to reach checkpoint-before-old-wal-removal")
	}
	t.Log("injection_point is reached")

	// OK, we're in the right situation: time to advance the physical slot,
	// which recalculates the required LSN and then unblock the checkpoint,
	// which removes the WAL still needed by the physical slot.
	node.SafePSQL("postgres", `select pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`)

	// Continue the checkpoint and wait for its completion.
	logOffset := node.LogSize()
	node.SafePSQL("postgres", `select injection_points_wakeup('checkpoint-before-old-wal-removal')`)
	deadline := time.Now().Add(180 * time.Second)
	for !strings.Contains(node.LogFrom(logOffset), "checkpoint complete") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for \"checkpoint complete\" in the log; log since wakeup:\n%s", node.LogFrom(logOffset))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := checkpoint.Quit(); err != nil {
		t.Fatalf("background checkpoint session: %v", err)
	}

	restartLSNOld := restartLSN(node)
	t.Logf("restart lsn before stop: %s", restartLSNOld)

	// Abruptly stop the server.
	node.Stop(tapnode.StopImmediate)

	// segmentExists is the test's final assertion, against one node.
	segmentExists := func(t *testing.T, n *tapnode.Node) string {
		t.Helper()
		rl := restartLSN(n)
		t.Logf("%s: restart lsn: %s", n.Flavor(), rl)
		seg := n.SafePSQL("postgres", "SELECT pg_walfile_name('"+rl+"'::pg_lsn)")
		t.Logf("%s: required by slot segment name: %s", n.Flavor(), seg)
		if _, err := os.Stat(filepath.Join(n.DataDir(), "pg_wal", seg)); err != nil {
			t.Errorf("not ok: WAL segment %s for physical slot's restart_lsn %s exists (%s): %v", seg, rl, n.Flavor(), err)
		}
		return rl
	}

	// C3: a PG 18.3 server started on a copy of the crashed goopg data
	// directory recovers to the same slot state.
	var pgRestart string
	t.Run("pg18-cold-start", func(t *testing.T) {
		pg := tapnode.ColdStartPG(t, node, "pg-on-goopg-copy")
		pgRestart = segmentExists(t, pg)
		pg.Stop(tapnode.StopFast)
	})

	node.Start()
	// Get the restart_lsn of the slot right after restarting, and check the
	// required WAL segment exists.
	goopgRestart := segmentExists(t, node)
	if pgRestart != "" && pgRestart != goopgRestart {
		t.Errorf("restart_lsn after recovery: goopg %s, PG 18.3 on the same files %s", goopgRestart, pgRestart)
	}
}

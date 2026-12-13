package testport

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery044InvalidateInactiveSlots ports
// postgres/src/test/recovery/t/044_invalidate_inactive_slots.pl to the
// M0149 contract: with idle_replication_slot_timeout set and the
// "slot-timeout-inval" injection point attached (error mode), a CHECKPOINT
// invalidates an idle physical slot and an idle logical slot. The log says
// "invalidating obsolete replication slot", pg_replication_slots shows
// invalidation_reason = 'idle_timeout', and acquiring the invalidated
// logical slot fails with "can no longer access replication slot". 044 has
// a single node: it runs on a goopg node and, as the reference for the
// port, on a PG 18.3 node with the test-module toolchain (injection_points,
// test_decoding). M0149-0037.
func TestPort_Recovery044InvalidateInactiveSlots(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	t.Run("goopg", func(t *testing.T) { run044(t, tapnode.NewGoopg(t, repo, "node")) })
	t.Run("pg18", func(t *testing.T) { run044(t, tapnode.NewPGModules(t, repo, "node")) })
}

func run044(t *testing.T, n *tapnode.Node) {
	// init(allows_streaming => 'logical')
	for _, l := range []string{
		"wal_level = logical",
		"max_wal_senders = 10",
		"max_replication_slots = 10",
		"checkpoint_timeout = 1h",
		"idle_replication_slot_timeout = 1min",
	} {
		n.AppendConf(l)
	}
	n.Start()
	n.SafePSQL("postgres", `SELECT pg_create_physical_replication_slot(slot_name := 'physical_slot', immediately_reserve := true);
SELECT pg_create_logical_replication_slot('logical_slot', 'test_decoding');`)

	logOffset := n.LogSize()
	n.SafePSQL("postgres", `CREATE EXTENSION injection_points;`)
	n.SafePSQL("postgres", `SELECT injection_points_attach('slot-timeout-inval', 'error');`)
	n.SafePSQL("postgres", "CHECKPOINT")

	for _, slot := range []string{"physical_slot", "logical_slot"} {
		re := regexp.MustCompile(`invalidating obsolete replication slot "` + slot + `"`)
		deadline := time.Now().Add(tapnode.TimeoutDefault())
		for !re.MatchString(n.LogFrom(logOffset)) {
			if time.Now().After(deadline) {
				t.Fatalf("no invalidation log line for %s", slot)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !n.PollQueryUntil("postgres", `SELECT COUNT(slot_name) = 1 FROM pg_replication_slots WHERE slot_name = '`+slot+`' AND invalidation_reason = 'idle_timeout'`, "t") {
			t.Fatalf("Timed out while waiting for invalidation reason of slot %s to be set", slot)
		}
	}

	_, stderr, _ := n.PSQLExit("postgres", `SELECT pg_replication_slot_advance('logical_slot', '0/1');`)
	if !strings.Contains(stderr, `can no longer access replication slot "logical_slot"`) {
		t.Errorf("detected error upon trying to acquire invalidated slot on node: stderr %q", stderr)
	}
}

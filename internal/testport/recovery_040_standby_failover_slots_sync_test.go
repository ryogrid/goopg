package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery040StandbyFailoverSlotsSync ports
// postgres/src/test/recovery/t/040_standby_failover_slots_sync.pl
// (M0149-0072): failover logical slots synchronized to a standby and used
// after promotion. The owner split the port by section (0072a..0072f).
//
// Ported so far:
//   - 0072a (lines 11-107): CREATE SUBSCRIPTION ... (failover = true) sets
//     the publisher slot's failover flag; ALTER SUBSCRIPTION ... SET
//     (failover) toggles it; an enabled subscription refuses the change.
//
// Pairings: all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg
// publisher with a PG 18.3 subscriber, and all-PG 18.3 as the port's own
// reference. PG nodes use the test-module toolchain (test_decoding).
//
// Gated by GOOPG_TAP_040=1 until it passes (M0149-0072).
func TestPort_Recovery040StandbyFailoverSlotsSync(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_040") == "" {
		t.Skip("040 port is not passing yet (M0149-0072); set GOOPG_TAP_040=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPGModules(t, repo, name) }
	for _, tc := range []struct {
		name                  string
		publisher, subscriber func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"pg18-publisher-goopg-subscriber", pg, goopg},
		{"goopg-publisher-pg18-subscriber", goopg, pg},
		{"all-pg18-reference", pg, pg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run040(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber1"))
		})
	}
}

func run040(t *testing.T, publisher, subscriber1 *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}

	// Test that when a subscription with failover enabled is created, it
	// will alter the failover property of the corresponding slot on the
	// publisher.
	for _, l := range []string{
		"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10",
		"autovacuum = off", "max_prepared_transactions = 1",
	} {
		publisher.AppendConf(l)
	}
	publisher.Start()
	publisher.SafePSQL("postgres", "CREATE ROLE repl_role REPLICATION LOGIN;")
	publisher.SafePSQL("postgres", "CREATE PUBLICATION regress_mypub FOR ALL TABLES;")
	publisherConnstr := publisher.ConnStr()

	subscriber1.AppendConf("max_prepared_transactions = 1")
	subscriber1.Start()

	// Create a subscription that enables failover.
	subscriber1.SafePSQL("postgres", "CREATE SUBSCRIPTION regress_mysub1 CONNECTION '"+publisherConnstr+
		"' PUBLICATION regress_mypub WITH (slot_name = lsub1_slot, copy_data = false, failover = true, enabled = false);")
	failover := func() string {
		return publisher.SafePSQL("postgres", "SELECT failover from pg_replication_slots WHERE slot_name = 'lsub1_slot';")
	}
	is(failover(), "t", "logical slot has failover true on the publisher")

	// Test that changing the failover property of a subscription updates
	// the corresponding failover property of the slot.
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 SET (failover = false)")
	is(failover(), "f", "logical slot has failover false on the publisher")
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 SET (failover = true)")
	is(failover(), "t", "logical slot has failover true on the publisher")

	// Test that the failover option cannot be changed for enabled
	// subscriptions.
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 ENABLE")
	_, stderr, _ := subscriber1.PSQLExit("postgres", "ALTER SUBSCRIPTION regress_mysub1 SET (failover = false)")
	if !strings.Contains(stderr, `ERROR:  cannot set option "failover" for enabled subscription`) {
		t.Errorf("altering failover is not allowed for enabled subscription: stderr %q", stderr)
	}
}

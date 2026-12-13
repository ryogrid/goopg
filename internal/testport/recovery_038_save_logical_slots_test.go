package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery038SaveLogicalSlotsWire is the M0149-0083 re-port of
// postgres/src/test/recovery/t/038_save_logical_slots_shutdown.pl to the
// M0149 contract: real publisher and subscriber servers, every upstream
// assertion, in upstream order, in three pairings. Assertions are counted
// ("tap 038 <pairing>: a/n") and do not stop the run; a timeout does, as
// upstream's die does.
//
// TestPort_Recovery038SaveLogicalSlots stays the must-pass function until
// this one passes everywhere and replaces it (the milestone's re-port rules
// 2 and 3). Set GOOPG_TAP_038=1 to run this one.
func TestPort_Recovery038SaveLogicalSlotsWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_038") == "" {
		t.Skip("M0149-0083 re-port in progress; set GOOPG_TAP_038=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	for _, tc := range []struct {
		name     string
		pub, sub func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg},
		{"pg18-publisher-goopg-subscriber", pg, goopg},
		{"goopg-publisher-pg18-subscriber", goopg, pg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runSaveLogicalSlots(t, repo, tc.pub(t, "pub"), tc.sub(t, "sub"))
		})
	}
}

// recovery038Assertions is the number of assertions the .pl makes: one is
// and one ok.
const recovery038Assertions = 2

func runSaveLogicalSlots(t *testing.T, repo string, pub, sub *tapnode.Node) {
	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 038 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, recovery038Assertions, seen)
		if !t.Failed() && seen != recovery038Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, recovery038Assertions)
		}
	}()
	is := func(got, want, name string) {
		t.Helper()
		seen++
		if got == want {
			passed++
			return
		}
		t.Errorf("not ok %d - %s: got %s, want %s", seen, name, got, want)
	}

	// compareConfirmedFlush is compare_confirmed_flush: the latest checkpoint
	// location, read by PG's own pg_controldata on either flavour, must be
	// the confirmed_flush LSN from the log.
	latestCheckpoint := regexp.MustCompile(`(?m)^Latest checkpoint location:\s*(.*)$`)
	compareConfirmedFlush := func(node *tapnode.Node, confirmedFlushFromLog string) {
		t.Helper()
		// Fetch Latest checkpoint location from the control file
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_controldata"), node.DataDir()).CombinedOutput()
		if err != nil {
			t.Fatalf("pg_controldata: %v\n%s", err, out)
		}
		m := latestCheckpoint.FindStringSubmatch(string(out))
		if m == nil {
			t.Fatalf("Latest checkpoint location not found in control file\n%s", out)
		}
		// Is it same as the value read from log?
		is(confirmedFlushFromLog, m[1],
			"Check that the slot's confirmed_flush LSN is the same as the latest_checkpoint location")
	}

	// Initialize publisher node (allows_streaming => 'logical')
	for _, l := range []string{
		"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10",
		// Avoid checkpoint during the test, otherwise, the latest
		// checkpoint location will change.
		"checkpoint_timeout = 1h", "autovacuum = off",
	} {
		pub.AppendConf(l)
	}
	pub.Start()

	// Create subscriber node
	sub.Start()

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		slots, _, _ := pub.PSQLExit("postgres", "SELECT slot_name, active, restart_lsn, confirmed_flush_lsn FROM pg_replication_slots")
		cur, _, _ := pub.PSQLExit("postgres", "SELECT pg_current_wal_lsn()")
		t.Logf("pub slots=%q current=%q", slots, cur)
		for _, n := range []*tapnode.Node{pub, sub} {
			// A server panic: keep its whole stack, not just the log tail.
			log := n.LogFrom(0)
			if i := strings.Index(log, "\npanic: "); i >= 0 {
				t.Log(n.Name() + " PANIC" + log[i:min(len(log), i+6000)])
			}
			for _, l := range strings.Split(log, "\n") {
				if strings.Contains(l, "ERROR") || strings.Contains(l, "FATAL") || strings.Contains(l, "ecoding") {
					t.Log(n.Name() + " log| " + l)
				}
			}
		}
	})

	// Create tables
	pub.SafePSQL("postgres", "CREATE TABLE test_tbl (id int)")
	sub.SafePSQL("postgres", "CREATE TABLE test_tbl (id int)")

	// To avoid a shutdown checkpoint WAL record (that gets generated as part
	// of the publisher restart below) falling into a new page, advance the
	// WAL segment. Otherwise, the confirmed_flush_lsn and
	// shutdown_checkpoint location won't match.
	pub.AdvanceWAL(1)

	// Insert some data
	pub.SafePSQL("postgres", "INSERT INTO test_tbl VALUES (generate_series(1, 5));")

	// Setup logical replication. (ConnStr already carries dbname=postgres.)
	pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR ALL TABLES")
	sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub")

	waitForSubscriptionSync(t, sub, pub, "sub")

	is(sub.SafePSQL("postgres", "SELECT count(*) FROM test_tbl"), "5", "check initial copy was done")

	offset := pub.LogSize()

	// Note: Don't insert any data on the publisher that may cause the
	// shutdown checkpoint to fall into a new WAL file. See the comments atop
	// advance_wal() above.

	// Restart the publisher to ensure that the slot will be flushed if
	// required
	pub.Restart()

	// Wait until the walsender creates decoding context
	streaming := regexp.MustCompile(`Streaming transactions committing after ([A-F0-9]+/[A-F0-9]+), reading WAL from ([A-F0-9]+/[A-F0-9]+).`)
	waitForLog(t, pub, streaming, offset)

	// Extract confirmed_flush from the logfile
	m := streaming.FindStringSubmatch(pub.LogFrom(offset))
	if m == nil {
		t.Fatal("could not get confirmed_flush_lsn")
	}

	// Ensure that the slot's confirmed_flush LSN is the same as the
	// latest_checkpoint location.
	compareConfirmedFlush(pub, m[1])
}

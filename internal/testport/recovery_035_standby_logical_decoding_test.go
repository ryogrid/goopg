package testport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery035StandbyLogicalDecoding ports
// postgres/src/test/recovery/t/035_standby_logical_decoding.pl (M0149-0039):
// logical decoding on a standby, the recovery conflicts that invalidate a
// standby's logical slots, and promotion.
//
// Ported so far (slice 1):
//   - a standby with logical slots refuses to start with hot_standby = off;
//   - logical slots created on the standby (pg_recvlogical --create-slot,
//     unblocked by pg_log_standby_snapshot on the primary) decode the
//     primary's changes through SQL and pg_recvlogical.
//
// Pairings: all-goopg, a PG 18.3 primary with a goopg standby, a goopg
// primary with a PG 18.3 standby, and all-PG 18.3 as the port's own
// reference. PG nodes use the test-module toolchain (test_decoding,
// injection_points).
//
// Gated by GOOPG_TAP_035=1 until it passes (M0149-0039).
func TestPort_Recovery035StandbyLogicalDecoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_035") == "" {
		t.Skip("035 port is not passing yet (M0149-0039); set GOOPG_TAP_035=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPGModules(t, repo, name) }
	goopgFrom := func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node {
		return tapnode.InitFromBackupGoopg(t, repo, name, root, bkp, true)
	}
	pgFrom := func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node {
		return tapnode.InitFromBackupPGModules(t, repo, name, root, bkp, true)
	}
	for _, tc := range []struct {
		name    string
		primary func(t *testing.T, name string) *tapnode.Node
		standby func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopgFrom},
		{"pg18-primary-goopg-standby", pg, goopgFrom},
		{"goopg-primary-pg18-standby", goopg, pgFrom},
		{"all-pg18-reference", pg, pgFrom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run035(t, repo, tc.primary(t, "primary"), func(root *tapnode.Node, bkp string) *tapnode.Node {
				return tc.standby(t, "standby", root, bkp)
			})
		})
	}
}

func run035(t *testing.T, repo string, primary *tapnode.Node, fromBackup func(root *tapnode.Node, bkp string) *tapnode.Node) {
	const primarySlot = "primary_physical"

	// Initialize primary node
	primary.EnableArchiving()
	for _, l := range []string{
		"wal_level = 'logical'",
		"max_replication_slots = 4",
		"max_wal_senders = 4",
		"autovacuum = off",
	} {
		primary.AppendConf(l)
	}
	primary.Start()
	// check_extension('injection_points'): the port needs it, so a missing
	// extension is a failure rather than upstream's skip_all.
	if got := primary.SafePSQL("postgres", `SELECT count(*) FROM pg_available_extensions WHERE name = 'injection_points'`); got != "1" {
		t.Fatalf("Extension injection_points not installed")
	}
	_, _ = primary.PSQL("postgres", `CREATE DATABASE testdb`)
	primary.SafePSQL("testdb", `SELECT * FROM pg_create_physical_replication_slot('`+primarySlot+`');`)

	// Check conflicting is NULL for physical slot
	if res := primary.SafePSQL("postgres",
		`SELECT conflicting is null FROM pg_replication_slots where slot_name = '`+primarySlot+`';`); res != "t" {
		t.Errorf("Physical slot reports conflicting as NULL: got %q", res)
	}

	bkp := primary.Backup("b1")

	// Some tests need to wait for VACUUM to be replayed. But vacuum does not
	// flush WAL. An insert into flush_wal outside transaction does guarantee
	// a flush.
	_, _ = primary.PSQL("testdb", `CREATE TABLE flush_wal();`)

	// Initialize standby node
	standby := fromBackup(primary, bkp)
	standby.AppendConf("primary_slot_name = '" + primarySlot + "'")
	standby.AppendConf("max_replication_slots = 5")
	standby.Start()
	waitForReplayOf(t, primary, standby)

	// Test that the standby requires hot_standby to be enabled for
	// pre-existing logical slots.
	standby.CreateLogicalSlotOnStandby(primary, "restart_test", "postgres")
	standby.Stop(tapnode.StopFast)
	logOffset := standby.LogSize()
	standby.AppendConf("hot_standby = off")
	if err := standby.TryStart(); err == nil {
		t.Fatalf("the standby started with hot_standby = off and a logical slot")
	}
	logText := standby.LogFrom(logOffset)
	if !regexp.MustCompile(`FATAL: .* logical replication slot ".*" exists on the standby, but "hot_standby" = "off"`).MatchString(logText) {
		t.Errorf("the standby ends with an error during startup because hot_standby was disabled; log:\n%s", logText)
	}
	standby.AppendConf("hot_standby = on")
	standby.Start()
	standby.SafePSQL("postgres", `SELECT pg_drop_replication_slot('restart_test')`)

	// Test that logical decoding on the standby behaves correctly.
	createLogicalSlots035(standby, primary, "behaves_ok_")

	primary.SafePSQL("testdb", `CREATE TABLE decoding_test(x integer, y text);`)
	primary.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(1,10) s;`)
	waitForReplayOf(t, primary, standby)

	result := standby.SafePSQL("testdb", `SELECT pg_logical_slot_get_changes('behaves_ok_activeslot', NULL, NULL);`)
	if n := len(strings.Split(result, "\n")); n != 14 {
		t.Errorf("Decoding produced 14 rows (2 BEGIN/COMMIT and 10 rows): got %d\n%s", n, result)
	}

	// Insert some rows and verify that we get the same results from
	// pg_recvlogical and the SQL interface.
	primary.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(1,4) s;`)
	expected := `BEGIN
table public.decoding_test: INSERT: x[integer]:1 y[text]:'1'
table public.decoding_test: INSERT: x[integer]:2 y[text]:'2'
table public.decoding_test: INSERT: x[integer]:3 y[text]:'3'
table public.decoding_test: INSERT: x[integer]:4 y[text]:'4'
COMMIT`
	waitForReplayOf(t, primary, standby)

	stdoutSQL := standby.SafePSQL("testdb",
		`SELECT data FROM pg_logical_slot_peek_changes('behaves_ok_activeslot', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1');`)
	if stdoutSQL != expected {
		t.Errorf("got expected output from SQL decoding session:\n%s\nwant\n%s", stdoutSQL, expected)
	}
	endpos := standby.SafePSQL("testdb",
		`SELECT lsn FROM pg_logical_slot_peek_changes('behaves_ok_activeslot', NULL, NULL) ORDER BY lsn DESC LIMIT 1;`)

	// Insert some rows after endpos, which we won't read.
	primary.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(5,50) s;`)
	waitForReplayOf(t, primary, standby)

	recvlogical := func(slot, endpos string, opts ...string) string {
		t.Helper()
		args := []string{"--slot", slot, "--dbname", standby.ConnStr() + " dbname=testdb", "--endpos", endpos,
			"--file", "-", "--no-loop", "--start"}
		for _, o := range opts {
			args = append(args, "--option", o)
		}
		ctx, cancel := context.WithTimeout(context.Background(), tapnode.TimeoutDefault())
		defer cancel()
		out, err := exec.CommandContext(ctx, filepath.Join(tapnode.BinDir(repo), "pg_recvlogical"), args...).CombinedOutput()
		if err != nil {
			t.Fatalf("pg_recvlogical: %v\n%s", err, out)
		}
		return strings.TrimRight(string(out), "\n")
	}
	if got := recvlogical("behaves_ok_activeslot", endpos, "include-xids=0", "skip-empty-xacts=1"); got != expected {
		t.Errorf("got same expected output from pg_recvlogical decoding session:\n%s\nwant\n%s", got, expected)
	}
	if !standby.PollQueryUntil("testdb",
		`SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = 'behaves_ok_activeslot' AND active_pid IS NULL)`, "t") {
		t.Fatalf("slot never became inactive")
	}
	if got := recvlogical("behaves_ok_activeslot", endpos, "include-xids=0", "skip-empty-xacts=1"); got != "" {
		t.Errorf("pg_recvlogical acknowledged changes: got %q", got)
	}
}

// createLogicalSlots035 is 035's create_logical_slots(node, prefix): an
// inactive and an active test_decoding slot on the standby in testdb.
func createLogicalSlots035(standby, primary *tapnode.Node, prefix string) {
	standby.CreateLogicalSlotOnStandby(primary, prefix+"inactiveslot", "testdb")
	standby.CreateLogicalSlotOnStandby(primary, prefix+"activeslot", "testdb")
}

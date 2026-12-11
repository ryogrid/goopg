package testport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery035StandbyLogicalDecoding ports
// postgres/src/test/recovery/t/035_standby_logical_decoding.pl (M0149-0039):
// logical decoding on a standby, the recovery conflicts that invalidate a
// standby's logical slots, and promotion.
//
// Every section is ported: hot_standby = off with logical slots; decoding
// on the standby through SQL and pg_recvlogical; subscribing to the standby;
// the recovery-conflict scenarios 1-6 (catalog row removal by VACUUM FULL,
// VACUUM, a shared catalog, a user table with no conflict, on-access pruning
// of a user_catalog_table, the primary dropping to wal_level replica); DROP
// DATABASE dropping the standby's slots; and promotion with a cascading
// standby decoding across it.
//
// Pairings: all-goopg, a PG 18.3 primary with a goopg standby, a goopg
// primary with a PG 18.3 standby, and all-PG 18.3 as the port's own
// reference. PG nodes use the test-module toolchain (test_decoding,
// injection_points).
//
// Promoted 2026-12-12 (M0149-0039): every section passes in all four
// pairings; ungated.
func TestPort_Recovery035StandbyLogicalDecoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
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
		// subscriber is the node that subscribes to the standby: the
		// standby's flavor.
		subscriber func(t *testing.T, name string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopgFrom, goopg},
		{"pg18-primary-goopg-standby", pg, goopgFrom, goopg},
		{"goopg-primary-pg18-standby", goopg, pgFrom, pg},
		{"all-pg18-reference", pg, pgFrom, pg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run035(t, repo, tc.primary(t, "primary"), func(root *tapnode.Node, bkp, name string) *tapnode.Node {
				return tc.standby(t, name, root, bkp)
			}, func() *tapnode.Node { return tc.subscriber(t, "subscriber") })
		})
	}
}

func run035(t *testing.T, repo string, primary *tapnode.Node, fromBackup func(root *tapnode.Node, bkp, name string) *tapnode.Node, newSubscriber func() *tapnode.Node) {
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
	standby := fromBackup(primary, bkp, "standby")
	standby.AppendConf("primary_slot_name = '" + primarySlot + "'")
	standby.AppendConf("max_replication_slots = 5")
	standby.Start()
	waitForReplayOf(t, primary, standby)

	// Initialize subscriber node
	subscriber := newSubscriber()
	subscriber.Start()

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

	primary.SafePSQL("postgres", `CREATE DATABASE otherdb`)
	// Wait for catchup to ensure that the new database is visible to other
	// sessions on the standby.
	waitForReplayOf(t, primary, standby)
	if _, stderr, _ := standby.PSQLExit("otherdb",
		`SELECT lsn FROM pg_logical_slot_peek_changes('behaves_ok_activeslot', NULL, NULL) ORDER BY lsn DESC LIMIT 1;`); !strings.Contains(stderr,
		`replication slot "behaves_ok_activeslot" was not created in this database`) {
		t.Errorf("replaying logical slot from another database fails: stderr %q", stderr)
	}

	// Test that we can subscribe on the standby with the publication created
	// on the primary.
	primary.SafePSQL("postgres", `CREATE TABLE tab_rep (a int primary key)`)
	subscriber.SafePSQL("postgres", `CREATE TABLE tab_rep (a int primary key)`)
	primary.SafePSQL("postgres", `CREATE PUBLICATION tap_pub for table tab_rep`)
	waitForReplayOf(t, primary, standby)

	// CREATE SUBSCRIPTION waits for the slot it creates on the standby,
	// which waits for a standby snapshot from the primary: run it in the
	// background and log the snapshot meanwhile.
	standbyConnstr := standby.ConnStr()
	subDone := make(chan string, 1)
	go func() {
		_, stderr, _ := subscriber.PSQLExit("postgres", `CREATE SUBSCRIPTION tap_sub
     CONNECTION '`+standbyConnstr+`'
     PUBLICATION tap_pub
     WITH (copy_data = off);`)
		subDone <- stderr
	}()
	primary.LogStandbySnapshot(standby, "tap_sub")
	if stderr := <-subDone; strings.Contains(stderr, "ERROR") {
		t.Fatalf("CREATE SUBSCRIPTION on the standby: %s", stderr)
	}
	waitForSubscriptionSync(t, subscriber, nil, "tap_sub")

	primary.SafePSQL("postgres", `INSERT INTO tab_rep select generate_series(1,10);`)
	waitForReplayOf(t, primary, standby)
	waitForStandbyPublisherCatchup(t, standby, "tap_sub")
	if got := subscriber.SafePSQL("postgres", `SELECT count(*) FROM tab_rep`); got != "10" {
		t.Errorf("check replicated inserts after subscription on standby: got %q", got)
		st, _, _ := standby.PSQLExit("postgres", "SELECT application_name, state, sent_lsn, write_lsn, flush_lsn, replay_lsn FROM pg_stat_replication")
		sl, _, _ := standby.PSQLExit("postgres", "SELECT slot_name, plugin, active, restart_lsn, confirmed_flush_lsn FROM pg_replication_slots")
		rp, _, _ := standby.PSQLExit("postgres", "SELECT pg_last_wal_replay_lsn(), (SELECT count(*) FROM tab_rep)")
		ss, _, _ := subscriber.PSQLExit("postgres", "SELECT subname, received_lsn, latest_end_lsn FROM pg_stat_subscription")
		t.Logf("diagnostics: standby repl=%q slots=%q replay=%q sub=%q", st, sl, rp, ss)
		t.Logf("diagnostics: standby log tail:\n%s\nsubscriber log tail:\n%s", fileTail(standby.LogPath(), 3000), fileTail(subscriber.LogPath(), 2000))
	}
	// We do not need the subscription and the subscriber anymore
	subscriber.SafePSQL("postgres", `DROP SUBSCRIPTION tap_sub`)
	subscriber.Stop(tapnode.StopFast)

	// Create the injection_points extension
	primary.SafePSQL("testdb", `CREATE EXTENSION injection_points;`)

	h := &h035{t: t, repo: repo, primary: primary, standby: standby}

	// Recovery conflict: Invalidate conflicting slots, including in-use
	// slots. Scenario 1: hot_standby_feedback off and vacuum FULL.
	//
	// In passing, ensure that replication slot stats are not removed when
	// the active slot is invalidated, and check that an error occurs when
	// attempting to alter the invalid slot.
	h.reactiveSlotsChangeHFSAndWaitForXmins("behaves_ok_", "vacuum_full_", false, true)
	logStart := standby.LogSize()

	// Ensure that replication slot stats are not empty before triggering
	// the conflict.
	primary.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT 100,'100';`)
	if !standby.PollQueryUntil("testdb",
		`SELECT total_txns > 0 FROM pg_stat_replication_slots WHERE slot_name = 'vacuum_full_activeslot'`, "t") {
		t.Fatalf("replication slot stats of vacuum_full_activeslot not updated")
	}

	// This should trigger the conflict
	h.waitUntilVacuumCanRemove("full", `CREATE TABLE conflict_test(x integer, y text);
								 DROP TABLE conflict_test;`, "pg_class")

	// Check invalidation in the logfile and in pg_stat_database_conflicts
	h.checkForInvalidation("vacuum_full_", logStart, "with vacuum FULL on pg_class")

	// Verify reason for conflict is 'rows_removed' in pg_replication_slots
	h.checkSlotsConflictReason("vacuum_full_", "rows_removed")

	// Attempting to alter an invalidated slot should result in an error
	_, stderr, _ := standby.PSQLConnstr(standby.ConnStr()+" replication=database",
		`ALTER_REPLICATION_SLOT vacuum_full_inactiveslot (failover);`, false)
	if !strings.Contains(stderr, `ERROR:  can no longer access replication slot "vacuum_full_inactiveslot"`) ||
		!strings.Contains(stderr, `DETAIL:  This replication slot has been invalidated due to "rows_removed".`) {
		t.Errorf("invalidated slot cannot be altered: stderr %q", stderr)
	}

	// Ensure that replication slot stats are not removed after invalidation.
	if got := standby.SafePSQL("testdb",
		`SELECT total_txns > 0 FROM pg_stat_replication_slots WHERE slot_name = 'vacuum_full_activeslot'`); got != "t" {
		t.Errorf("replication slot stats not removed after invalidation: got %q", got)
	}

	// We are not able to read from the slot as it has been invalidated
	h.makeSlotActive("vacuum_full_", false)
	h.checkPgRecvlogicalStderr(`can no longer access replication slot "vacuum_full_activeslot"`)

	// Attempt to copy an invalidated logical replication slot
	_, stderr, _ = standby.PSQLConnstr(standby.ConnStr()+" replication=database",
		`select pg_copy_logical_replication_slot('vacuum_full_inactiveslot', 'vacuum_full_inactiveslot_copy');`, false)
	if !strings.Contains(stderr, `ERROR:  cannot copy invalidated replication slot "vacuum_full_inactiveslot"`) {
		t.Errorf("invalidated slot cannot be copied: stderr %q", stderr)
	}

	// Set hot_standby_feedback to on
	h.changeHotStandbyFeedbackAndWaitForXmins(true, true)

	// Verify that invalidated logical slots stay invalidated across a
	// restart.
	standby.Restart()
	h.checkSlotsConflictReason("vacuum_full_", "rows_removed")

	// Verify that invalidated logical slots do not lead to retaining WAL.
	restartLSN := standby.SafePSQL("postgres", `SELECT restart_lsn FROM pg_replication_slots
		WHERE slot_name = 'vacuum_full_activeslot' AND conflicting;`)
	// As pg_walfile_name() can not be executed on the standby, get the WAL
	// file name associated to this lsn from the primary
	walfileName := primary.SafePSQL("postgres", "SELECT pg_walfile_name('"+restartLSN+"')")
	// Generate some activity and switch WAL file on the primary
	primary.AdvanceWAL(1)
	primary.SafePSQL("postgres", "checkpoint;")
	waitForReplayOf(t, primary, standby)
	// Request a checkpoint on the standby to trigger the WAL file(s) removal
	standby.SafePSQL("postgres", "checkpoint;")
	if _, err := os.Stat(filepath.Join(standby.DataDir(), "pg_wal", walfileName)); err == nil {
		t.Errorf("invalidated logical slots do not lead to retaining WAL: %s still in the standby's pg_wal (restart_lsn %s)", walfileName, restartLSN)
	}

	// Recovery conflict: Invalidate conflicting slots, including in-use
	// slots. Scenario 2: conflict due to row removal with
	// hot_standby_feedback off.
	logStart = standby.LogSize()
	h.reactiveSlotsChangeHFSAndWaitForXmins("vacuum_full_", "row_removal_", false, true)
	h.waitUntilVacuumCanRemove("", `CREATE TABLE conflict_test(x integer, y text);
							 DROP TABLE conflict_test;`, "pg_class")
	h.checkForInvalidation("row_removal_", logStart, "with vacuum on pg_class")
	h.checkSlotsConflictReason("row_removal_", "rows_removed")
	h.makeSlotActive("row_removal_", false)
	h.checkPgRecvlogicalStderr(`can no longer access replication slot "row_removal_activeslot"`)

	// Recovery conflict: Same as Scenario 2 but on a shared catalog table.
	// Scenario 3: conflict due to row removal with hot_standby_feedback off.
	logStart = standby.LogSize()
	h.reactiveSlotsChangeHFSAndWaitForXmins("row_removal_", "shared_row_removal_", false, true)
	h.waitUntilVacuumCanRemove("", `CREATE ROLE create_trash;
							 DROP ROLE create_trash;`, "pg_authid")
	h.checkForInvalidation("shared_row_removal_", logStart, "with vacuum on pg_authid")
	h.checkSlotsConflictReason("shared_row_removal_", "rows_removed")
	h.makeSlotActive("shared_row_removal_", false)
	h.checkPgRecvlogicalStderr(`can no longer access replication slot "shared_row_removal_activeslot"`)

	// Recovery conflict: Same as Scenario 2 but on a non catalog table.
	// Scenario 4: No conflict expected.
	logStart = standby.LogSize()
	h.reactiveSlotsChangeHFSAndWaitForXmins("shared_row_removal_", "no_conflict_", false, true)
	h.waitUntilVacuumCanRemove("", `CREATE TABLE conflict_test(x integer, y text);
							 INSERT INTO conflict_test(x,y) SELECT s, s::text FROM generate_series(1,4) s;
							 UPDATE conflict_test set x=1, y=1;`, "conflict_test")
	for _, slot := range []string{"no_conflict_inactiveslot", "no_conflict_activeslot"} {
		if strings.Contains(standby.LogFrom(logStart), `invalidating obsolete replication slot "`+slot+`"`) {
			t.Errorf("%s slot invalidation is not logged with vacuum on conflict_test", slot)
		}
	}
	// Verify that pg_stat_database_conflicts.confl_active_logicalslot has not
	// been updated
	if !standby.PollQueryUntil("postgres",
		"select (confl_active_logicalslot = 0) from pg_stat_database_conflicts where datname = 'testdb'", "t") {
		t.Fatalf("confl_active_logicalslot not updated: timed out")
	}
	// Verify slots are reported as non conflicting in pg_replication_slots
	if got := standby.SafePSQL("postgres", `select bool_or(conflicting) from
		  (select conflicting from pg_replication_slots
			where slot_type = 'logical')`); got != "f" {
		t.Errorf("Logical slots are reported as non conflicting: got %q", got)
	}
	// Turn hot_standby_feedback back on
	h.changeHotStandbyFeedbackAndWaitForXmins(true, false)
	// Restart the standby node to ensure no slots are still active
	standby.Restart()

	// Recovery conflict: Invalidate conflicting slots, including in-use
	// slots. Scenario 5: conflict due to on-access pruning.
	logStart = standby.LogSize()
	// One way to produce recovery conflict is to trigger an on-access
	// pruning on a relation marked as user_catalog_table.
	h.reactiveSlotsChangeHFSAndWaitForXmins("no_conflict_", "pruning_", false, false)
	// Injection point avoids seeing a xl_running_xacts (see
	// waitUntilVacuumCanRemove).
	primary.SafePSQL("testdb", `SELECT injection_points_attach('skip-log-running-xacts', 'error');`)
	primary.SafePSQL("testdb", `CREATE TABLE prun(id integer, s char(2000)) WITH (fillfactor = 75, user_catalog_table = true);`)
	primary.SafePSQL("testdb", `INSERT INTO prun VALUES (1, 'A');`)
	for _, v := range []string{"B", "C", "D", "E"} {
		primary.SafePSQL("testdb", `UPDATE prun SET s = '`+v+`';`)
	}
	waitForReplayOf(t, primary, standby)
	primary.SafePSQL("testdb", `SELECT injection_points_detach('skip-log-running-xacts');`)
	h.checkForInvalidation("pruning_", logStart, "with on-access pruning")
	h.checkSlotsConflictReason("pruning_", "rows_removed")
	h.makeSlotActive("pruning_", false)
	h.checkPgRecvlogicalStderr(`can no longer access replication slot "pruning_activeslot"`)
	// Turn hot_standby_feedback back on
	h.changeHotStandbyFeedbackAndWaitForXmins(true, true)

	// Recovery conflict: Invalidate conflicting slots, including in-use
	// slots. Scenario 6: incorrect wal_level on primary.
	logStart = standby.LogSize()
	h.dropLogicalSlots("pruning_")
	createLogicalSlots035(standby, primary, "wal_level_")
	h.makeSlotActive("wal_level_", true)
	// reset stat: easier to check for confl_active_logicalslot in
	// pg_stat_database_conflicts
	_, _ = standby.PSQL("testdb", `select pg_stat_reset();`)
	// Make primary wal_level replica. This will trigger slot conflict.
	primary.AppendConf("wal_level = 'replica'")
	primary.Restart()
	waitForReplayOf(t, primary, standby)
	h.checkForInvalidation("wal_level_", logStart, "due to wal_level")
	h.checkSlotsConflictReason("wal_level_", "wal_level_insufficient")
	h.makeSlotActive("wal_level_", false)
	// We are not able to read from the slot as it requires wal_level >=
	// logical on the primary server
	h.checkPgRecvlogicalStderr(`logical decoding on standby requires "wal_level" >= "logical" on the primary`)
	// Restore primary wal_level
	primary.AppendConf("wal_level = 'logical'")
	primary.Restart()
	waitForReplayOf(t, primary, standby)
	h.makeSlotActive("wal_level_", false)
	// as the slot has been invalidated we should not be able to read
	h.checkPgRecvlogicalStderr(`can no longer access replication slot "wal_level_activeslot"`)

	// DROP DATABASE should drop its slots, including active slots.
	h.dropLogicalSlots("wal_level_")
	createLogicalSlots035(standby, primary, "drop_db_")
	h.makeSlotActive("drop_db_", true)
	// Create a slot on a database that would not be dropped. This slot
	// should not get dropped.
	standby.CreateLogicalSlotOnStandby(primary, "otherslot", "postgres")
	// dropdb on the primary to verify slots are dropped on standby
	primary.SafePSQL("postgres", `DROP DATABASE testdb`)
	waitForReplayOf(t, primary, standby)
	if got := standby.SafePSQL("postgres", `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = 'testdb')`); got != "f" {
		t.Errorf("database dropped on standby: got %q", got)
	}
	// check_slots_dropped('drop_db', $handle): upstream passes the prefix
	// without its underscore, so its two slot_type checks look up names
	// that never existed; the pg_recvlogical check is the real one.
	h.checkSlotsDropped("drop_db")
	h.checkPgRecvlogicalStderr("conflict with recovery")
	if got := standby.SafePSQL("postgres", `SELECT slot_type FROM pg_replication_slots WHERE slot_name = 'otherslot'`); got != "logical" {
		t.Errorf("otherslot on standby not dropped: slot_type %q", got)
	}
	// Cleanup : manually drop the slot that was not dropped.
	_, _ = standby.PSQL("postgres", `SELECT pg_drop_replication_slot('otherslot')`)

	// Test standby promotion and logical decoding behavior after the
	// standby gets promoted.
	standby.Reload()
	_, _ = primary.PSQL("postgres", `CREATE DATABASE testdb`)
	primary.SafePSQL("testdb", `CREATE TABLE decoding_test(x integer, y text);`)
	// Wait for the standby to catchup before initializing the cascading
	// standby
	waitForReplayOf(t, primary, standby)
	// Create a physical replication slot on the standby.
	standby.SafePSQL("testdb", `SELECT * FROM pg_create_physical_replication_slot('standby_physical');`)
	// Initialize cascading standby node
	cascadeBkp := standby.Backup("b1")
	cascading := fromBackup(standby, cascadeBkp, "cascading_standby")
	cascading.AppendConf("primary_slot_name = 'standby_physical'")
	cascading.AppendConf("hot_standby_feedback = on")
	cascading.Start()
	// create the logical slots
	createLogicalSlots035(standby, primary, "promotion_")
	// Wait for the cascading standby to catchup before creating the slots
	waitForCascadeReplay(t, standby, cascading, primary)
	// create the logical slots on the cascading standby too
	createLogicalSlots035(cascading, primary, "promotion_")
	// Make slots actives
	recv := startRecvlogical035(t, repo, standby, "promotion_activeslot")
	cascadingRecv := startRecvlogical035(t, repo, cascading, "promotion_activeslot")
	// Insert some rows before the promotion
	primary.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(1,4) s;`)
	// Wait for both standbys to catchup
	waitForReplayOf(t, primary, standby)
	waitForCascadeReplay(t, standby, cascading, primary)
	// promote
	standby.Promote()
	if !standby.PollQueryUntil("postgres", "SELECT NOT pg_is_in_recovery()", "t") {
		t.Fatalf("standby never left recovery after promote")
	}
	// insert some rows on promoted standby
	standby.SafePSQL("testdb", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(5,7) s;`)
	// Wait for the cascading standby to catchup
	waitForReplayOf(t, standby, cascading)
	promoExpected := `BEGIN
table public.decoding_test: INSERT: x[integer]:1 y[text]:'1'
table public.decoding_test: INSERT: x[integer]:2 y[text]:'2'
table public.decoding_test: INSERT: x[integer]:3 y[text]:'3'
table public.decoding_test: INSERT: x[integer]:4 y[text]:'4'
COMMIT
BEGIN
table public.decoding_test: INSERT: x[integer]:5 y[text]:'5'
table public.decoding_test: INSERT: x[integer]:6 y[text]:'6'
table public.decoding_test: INSERT: x[integer]:7 y[text]:'7'
COMMIT`
	peek := `SELECT data FROM pg_logical_slot_peek_changes('promotion_inactiveslot', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1');`
	if got := standby.SafePSQL("testdb", peek); got != promoExpected {
		t.Errorf("got expected output from SQL decoding session on promoted standby:\n%s\nwant\n%s", got, promoExpected)
	}
	if got := recv.untilTwoCommits(); got != promoExpected {
		t.Errorf("got same expected output from pg_recvlogical decoding session:\n%s\nwant\n%s", got, promoExpected)
	}
	if got := cascading.SafePSQL("testdb", peek); got != promoExpected {
		t.Errorf("got expected output from SQL decoding session on cascading standby:\n%s\nwant\n%s", got, promoExpected)
	}
	if got := cascadingRecv.untilTwoCommits(); got != promoExpected {
		t.Errorf("got same expected output from pg_recvlogical decoding session on cascading standby:\n%s\nwant\n%s", got, promoExpected)
	}
}

// waitForCascadeReplay is Cluster.pm's
// mid->wait_for_replay_catchup(cascade, primary): the target LSN is the
// primary's current write position (mid is itself in recovery), and mid's
// walsender to cascade must have replayed it.
func waitForCascadeReplay(t *testing.T, mid, cascade, primary *tapnode.Node) {
	t.Helper()
	target := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	q := "SELECT '" + target + "' <= replay_lsn AND state = 'streaming' FROM pg_catalog.pg_stat_replication WHERE application_name IN ('" + cascade.Name() + "', 'walreceiver')"
	if !mid.PollQueryUntil("postgres", q, "t") {
		st, _, _ := mid.PSQLExit("postgres", "SELECT application_name, state, sent_lsn, replay_lsn FROM pg_catalog.pg_stat_replication")
		t.Fatalf("timed out waiting for %s to replay %s on %s; pg_stat_replication: %q", cascade.Name(), target, mid.Name(), st)
	}
}

// recv035 is a running pg_recvlogical --start whose stdout is collected
// (035's make_slot_active with the stdout pumped by pump_until).
type recv035 struct {
	t   *testing.T
	out *syncBuf035
}

type syncBuf035 struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf035) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf035) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// startRecvlogical035 starts pg_recvlogical on node's slot in testdb and
// waits until the slot is active.
func startRecvlogical035(t *testing.T, repo string, node *tapnode.Node, slot string) *recv035 {
	t.Helper()
	cmd := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_recvlogical"),
		"--dbname", node.ConnStr()+" dbname=testdb", "--slot", slot,
		"--option", "include-xids=0", "--option", "skip-empty-xacts=1",
		"--file", "-", "--no-loop", "--start")
	out := &syncBuf035{}
	cmd.Stdout = out
	cmd.Stderr = &syncBuf035{}
	if err := cmd.Start(); err != nil {
		t.Fatalf("pg_recvlogical: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if !node.PollQueryUntil("testdb",
		`SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = '`+slot+`' AND active_pid IS NOT NULL)`, "t") {
		t.Fatalf("slot never became active")
	}
	return &recv035{t: t, out: out}
}

// untilTwoCommits is pump_until(handle, timeout, stdout, qr/^.*COMMIT.*COMMIT$/s)
// followed by chomp: it waits for the second COMMIT and returns the output.
func (r *recv035) untilTwoCommits() string {
	r.t.Helper()
	re := regexp.MustCompile(`(?s)^.*COMMIT.*COMMIT\n?$`)
	deadline := time.Now().Add(tapnode.TimeoutDefault())
	for !re.MatchString(r.out.String()) {
		if time.Now().After(deadline) {
			r.t.Errorf("got 2 COMMIT from pg_recvlogical output: timed out; output so far %q", r.out.String())
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return strings.TrimRight(r.out.String(), "\n")
}

// checkSlotsDropped is check_slots_dropped's slot half: neither of the
// prefix's slots exists any longer on the standby.
func (h *h035) checkSlotsDropped(prefix string) {
	h.t.Helper()
	for _, slot := range []string{prefix + "inactiveslot", prefix + "activeslot"} {
		if got := h.standby.SafePSQL("postgres", `SELECT slot_type FROM pg_replication_slots WHERE slot_name = '`+slot+`'`); got != "" {
			h.t.Errorf("%s on standby dropped: slot_type %q", slot, got)
		}
	}
}

// h035 carries 035's shared state for its helper subs.
type h035 struct {
	t                *testing.T
	repo             string
	primary, standby *tapnode.Node
	// recv is make_slot_active's pg_recvlogical: its process and stderr.
	recv       *exec.Cmd
	recvStderr *strings.Builder
	recvDone   chan error
}

// waitForXmins is 035's wait_for_xmins(node, slot, check_expr).
func (h *h035) waitForXmins(node *tapnode.Node, slot, checkExpr string) {
	h.t.Helper()
	if !node.PollQueryUntil("postgres", "SELECT "+checkExpr+" FROM pg_catalog.pg_replication_slots WHERE slot_name = '"+slot+"';", "t") {
		got, _, _ := node.PSQLExit("postgres", "SELECT xmin, catalog_xmin FROM pg_catalog.pg_replication_slots WHERE slot_name = '"+slot+"'")
		h.t.Fatalf("Timed out waiting for slot xmins to advance (%s); xmin|catalog_xmin = %q", checkExpr, got)
	}
}

// dropLogicalSlots is 035's drop_logical_slots(prefix).
func (h *h035) dropLogicalSlots(prefix string) {
	_, _ = h.standby.PSQL("postgres", `SELECT pg_drop_replication_slot('`+prefix+`inactiveslot')`)
	_, _ = h.standby.PSQL("postgres", `SELECT pg_drop_replication_slot('`+prefix+`activeslot')`)
}

// changeHotStandbyFeedbackAndWaitForXmins is 035's
// change_hot_standby_feedback_and_wait_for_xmins(hsf, invalidated).
func (h *h035) changeHotStandbyFeedbackAndWaitForXmins(hsf, invalidated bool) {
	h.t.Helper()
	v := "off"
	if hsf {
		v = "on"
	}
	h.standby.AppendConf("hot_standby_feedback = " + v)
	h.standby.Reload()
	const ps = "primary_physical"
	switch {
	case hsf && invalidated:
		// With hot_standby_feedback on, xmin should advance, but
		// catalog_xmin should still remain NULL since there is no logical
		// slot.
		h.waitForXmins(h.primary, ps, "xmin IS NOT NULL AND catalog_xmin IS NULL")
	case hsf:
		// With hot_standby_feedback on, xmin and catalog_xmin should advance.
		h.waitForXmins(h.primary, ps, "xmin IS NOT NULL AND catalog_xmin IS NOT NULL")
	default:
		// Both should be NULL since hs_feedback is off
		h.waitForXmins(h.primary, ps, "xmin IS NULL AND catalog_xmin IS NULL")
	}
}

// makeSlotActive is 035's make_slot_active(node, prefix, wait): a
// pg_recvlogical --start on the active slot, left running; with wait, until
// the slot shows an active_pid.
func (h *h035) makeSlotActive(prefix string, wait bool) {
	h.t.Helper()
	slot := prefix + "activeslot"
	h.recv = exec.Command(filepath.Join(tapnode.BinDir(h.repo), "pg_recvlogical"),
		"--dbname", h.standby.ConnStr()+" dbname=testdb", "--slot", slot,
		"--option", "include-xids=0", "--option", "skip-empty-xacts=1",
		"--file", "-", "--no-loop", "--start")
	h.recvStderr = &strings.Builder{}
	h.recv.Stderr = h.recvStderr
	if err := h.recv.Start(); err != nil {
		h.t.Fatalf("pg_recvlogical: %v", err)
	}
	cmd, done := h.recv, make(chan error, 1)
	h.recvDone = done
	go func() { done <- cmd.Wait() }()
	h.t.Cleanup(func() { _ = cmd.Process.Kill() })
	if wait && !h.standby.PollQueryUntil("testdb",
		`SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = '`+slot+`' AND active_pid IS NOT NULL)`, "t") {
		h.t.Fatalf("slot never became active")
	}
}

// checkPgRecvlogicalStderr is 035's check_pg_recvlogical_stderr(handle,
// pattern): the pg_recvlogical client exits non-zero with pattern in stderr.
func (h *h035) checkPgRecvlogicalStderr(pattern string) {
	h.t.Helper()
	var err error
	select {
	case err = <-h.recvDone:
	case <-time.After(tapnode.TimeoutDefault()):
		h.t.Fatalf("pg_recvlogical did not exit (want %q)", pattern)
	}
	if err == nil {
		h.t.Errorf("pg_recvlogical exited non-zero: it exited 0")
		return
	}
	if !strings.Contains(h.recvStderr.String(), pattern) {
		h.t.Errorf("slot has been invalidated: pg_recvlogical stderr %q, want %q", h.recvStderr.String(), pattern)
	}
}

// reactiveSlotsChangeHFSAndWaitForXmins is 035's
// reactive_slots_change_hfs_and_wait_for_xmins(prev, prefix, hsf,
// invalidated).
func (h *h035) reactiveSlotsChangeHFSAndWaitForXmins(prev, prefix string, hsf, invalidated bool) {
	h.t.Helper()
	h.dropLogicalSlots(prev)
	createLogicalSlots035(h.standby, h.primary, prefix)
	h.changeHotStandbyFeedbackAndWaitForXmins(hsf, invalidated)
	h.makeSlotActive(prefix, true)
	// reset stat: easier to check for confl_active_logicalslot in
	// pg_stat_database_conflicts
	_, _ = h.standby.PSQL("testdb", `select pg_stat_reset();`)
}

// checkForInvalidation is 035's check_for_invalidation(prefix, log_start,
// test_name).
func (h *h035) checkForInvalidation(prefix string, logStart int64, name string) {
	h.t.Helper()
	for _, slot := range []string{prefix + "inactiveslot", prefix + "activeslot"} {
		want := `invalidating obsolete replication slot "` + slot + `"`
		deadline := time.Now().Add(tapnode.TimeoutDefault())
		for !strings.Contains(h.standby.LogFrom(logStart), want) {
			if time.Now().After(deadline) {
				h.t.Errorf("%s slot invalidation is logged %s", slot, name)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// Verify that pg_stat_database_conflicts.confl_active_logicalslot has
	// been updated
	if !h.standby.PollQueryUntil("postgres",
		"select (confl_active_logicalslot = 1) from pg_stat_database_conflicts where datname = 'testdb'", "t") {
		h.t.Fatalf("Timed out waiting confl_active_logicalslot to be updated")
	}
}

// checkSlotsConflictReason is 035's check_slots_conflict_reason(prefix,
// reason).
func (h *h035) checkSlotsConflictReason(prefix, reason string) {
	h.t.Helper()
	for _, slot := range []string{prefix + "activeslot", prefix + "inactiveslot"} {
		if got := h.standby.SafePSQL("postgres",
			`select invalidation_reason from pg_replication_slots where slot_name = '`+slot+`' and conflicting;`); got != reason {
			h.t.Errorf("%s reason for conflict is %s: got %q", slot, reason, got)
		}
	}
}

// waitUntilVacuumCanRemove is 035's wait_until_vacuum_can_remove(vac_option,
// sql, to_vac): with standby snapshots suppressed, run sql, wait for a newer
// xmin horizon, VACUUM, and wait for the standby to replay it.
func (h *h035) waitUntilVacuumCanRemove(vacOption, sql, toVac string) {
	h.t.Helper()
	// Note that from this point the checkpointer and bgwriter will skip
	// writing xl_running_xacts record.
	h.primary.SafePSQL("testdb", `SELECT injection_points_attach('skip-log-running-xacts', 'error');`)
	xidHorizon := h.primary.SafePSQL("testdb", `select pg_snapshot_xmin(pg_current_snapshot());`)
	h.primary.SafePSQL("testdb", sql)
	if !h.primary.PollQueryUntil("testdb",
		"SELECT (select pg_snapshot_xmin(pg_current_snapshot())::text::int - "+xidHorizon+") > 0", "t") {
		h.t.Fatalf("new snapshot does not have a newer horizon")
	}
	h.primary.SafePSQL("testdb", `VACUUM `+vacOption+` verbose `+toVac+`;
										  INSERT INTO flush_wal DEFAULT VALUES;`)
	waitForReplayOf(h.t, h.primary, h.standby)
	h.primary.SafePSQL("testdb", `SELECT injection_points_detach('skip-log-running-xacts');`)
}

// waitForStandbyPublisherCatchup is Cluster.pm's wait_for_catchup(appname) on
// a node in recovery: the target is the node's pg_last_wal_replay_lsn(), and
// the walsender serving appname must have replayed up to it.
func waitForStandbyPublisherCatchup(t *testing.T, node *tapnode.Node, appname string) {
	t.Helper()
	target := node.SafePSQL("postgres", "SELECT pg_last_wal_replay_lsn()")
	q := "SELECT '" + target + "' <= replay_lsn AND state = 'streaming' FROM pg_catalog.pg_stat_replication WHERE application_name IN ('" + appname + "', 'walreceiver')"
	if !node.PollQueryUntil("postgres", q, "t") {
		st, _, _ := node.PSQLExit("postgres", "SELECT application_name, state, sent_lsn, write_lsn, flush_lsn, replay_lsn FROM pg_catalog.pg_stat_replication")
		t.Fatalf("timed out waiting for %s to catch up to %s; pg_stat_replication: %q", appname, target, st)
	}
}

// createLogicalSlots035 is 035's create_logical_slots(node, prefix): an
// inactive and an active test_decoding slot on the standby in testdb.
func createLogicalSlots035(standby, primary *tapnode.Node, prefix string) {
	standby.CreateLogicalSlotOnStandby(primary, prefix+"inactiveslot", "testdb")
	standby.CreateLogicalSlotOnStandby(primary, prefix+"activeslot", "testdb")
}

package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery040StandbyFailoverSlotsSync ports
// postgres/src/test/recovery/t/040_standby_failover_slots_sync.pl
// (M0149-0072): failover logical slots synchronized to a standby and used
// after promotion. The owner split the port by section (0072a..0072f):
//   - 0072a (lines 11-107): CREATE SUBSCRIPTION ... (failover = true) sets
//     the publisher slot's failover flag; ALTER SUBSCRIPTION ... SET
//     (failover) toggles it; an enabled subscription refuses the change.
//   - 0072b (lines 108-211): pg_sync_replication_slots() refuses a
//     non-standby; pgoutput and test_decoding failover slots sync to a
//     standby, flagged synced, with the synced slot's own inactive_since.
//   - 0072c (lines 212-388): synced-slot drop and re-create, protections,
//     dbname and cascading-standby refusals.
//   - 0072d (lines 389-595): snapbuild sync, malicious search_path, slot sync
//     worker GUC restart, confirmed_flush_lsn via the worker.
//   - 0072e (lines 596-838): synchronized_standby_slots waits.
//   - 0072f (lines 839-969): two_phase sync, promotion, retained synced
//     slots, the prepared transaction and the subscriber switchover.
//
// Pairings: all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg
// publisher with a PG 18.3 subscriber, and all-PG 18.3 as the port's own
// reference. PG nodes use the test-module toolchain (test_decoding).
func TestPort_Recovery040StandbyFailoverSlotsSync(t *testing.T) {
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
		name                  string
		publisher, subscriber func(t *testing.T, name string) *tapnode.Node
		// standby is the publisher's flavor: standby1 is built from a
		// backup of the publisher (the primary).
		standby func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopg, goopgFrom},
		{"pg18-publisher-goopg-subscriber", pg, goopg, pgFrom},
		{"goopg-publisher-pg18-subscriber", goopg, pg, goopgFrom},
		{"all-pg18-reference", pg, pg, pgFrom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run040(t, tc.publisher(t, "publisher"), tc.subscriber(t, "subscriber1"),
				func(name string, root *tapnode.Node, bkp string) *tapnode.Node { return tc.standby(t, name, root, bkp) },
				func(name string) *tapnode.Node { return tc.subscriber(t, name) })
		})
	}
}

func run040(t *testing.T, publisher, subscriber1 *tapnode.Node, fromBackup func(name string, root *tapnode.Node, bkp string) *tapnode.Node, newSubscriber func(name string) *tapnode.Node) {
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
	publisher.SafePSQL("postgres", "CREATE PUBLICATION regress_mypub FOR ALL TABLES;")
	publisherConnstr := publisher.ConnStr()

	subscriber1.AppendConf("max_prepared_transactions = 1")
	subscriber1.Start()

	// Capture the time before the logical failover slot is created on the
	// primary. We later call this publisher as primary anyway.
	slotCreationTimeOnPrimary := publisher.SafePSQL("postgres", "SELECT current_timestamp;")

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

	// Test that pg_sync_replication_slots() cannot be executed on a
	// non-standby server.
	_, stderr, _ = publisher.PSQLExit("postgres", "SELECT pg_sync_replication_slots();")
	if !strings.Contains(stderr, `ERROR:  replication slots can only be synchronized to a standby server`) {
		t.Errorf("cannot sync slots on a non-standby server: stderr %q", stderr)
	}

	// Test logical failover slots corresponding to different plugins can be
	// synced to the standby.
	primary := publisher
	bkp := primary.Backup("backup")
	standby1 := fromBackup("standby1", primary, bkp)
	standby1.AppendConf("hot_standby_feedback = on")
	standby1.AppendConf("primary_slot_name = 'sb1_slot'")
	standby1.AppendConf("primary_conninfo = '" + primary.ConnStr() + "'")
	standby1.AppendConf("log_min_messages = 'debug2'")
	primary.AppendConf("log_min_messages = 'debug2'")
	primary.Reload()

	// Drop the subscription to prevent further advancement of the
	// restart_lsn for the lsub1_slot.
	subscriber1.SafePSQL("postgres", "DROP SUBSCRIPTION regress_mysub1;")
	// To ensure that restart_lsn has moved to a recent WAL position, we
	// re-create the lsub1_slot.
	_, _ = primary.PSQL("postgres", "SELECT pg_create_logical_replication_slot('lsub1_slot', 'pgoutput', false, false, true);")
	_, _ = primary.PSQL("postgres", "SELECT pg_create_logical_replication_slot('lsub2_slot', 'test_decoding', false, false, true);")
	_, _ = primary.PSQL("postgres", "SELECT pg_create_physical_replication_slot('sb1_slot');")

	// Start the standby so that slot syncing can begin
	standby1.Start()

	// Capture the inactive_since of the slot from the primary.
	inactiveSinceOnPrimary := validateSlotInactiveSince(t, primary, "lsub1_slot", slotCreationTimeOnPrimary)

	// Wait for the standby to catch up so that the standby is not lagging
	// behind the failover slots.
	waitForReplayOf(t, primary, standby1)

	// Synchronize the primary server slots to the standby.
	standby1.SafePSQL("postgres", "SELECT pg_sync_replication_slots();")
	is(standby1.SafePSQL("postgres",
		"SELECT count(*) = 2 FROM pg_replication_slots WHERE slot_name IN ('lsub1_slot', 'lsub2_slot') AND synced AND NOT temporary;"),
		"t", "logical slots have synced as true on standby")
	inactiveSinceOnStandby := validateSlotInactiveSince(t, standby1, "lsub1_slot", slotCreationTimeOnPrimary)
	is(standby1.SafePSQL("postgres",
		"SELECT '"+inactiveSinceOnPrimary+"'::timestamptz < '"+inactiveSinceOnStandby+"'::timestamptz;"),
		"t", "synchronized slot has got its own inactive_since")

	inactiveSinceOnPrimary = run040SectionC(t, primary, standby1, fromBackup)
	run040SectionD(t, primary, standby1, subscriber1, publisherConnstr)
	run040SectionE(t, primary, standby1, subscriber1, publisherConnstr, fromBackup, newSubscriber)
	run040SectionF(t, primary, standby1, subscriber1, inactiveSinceOnPrimary)
}

// run040SectionC is 040 lines 212-388 (M0149-0072c): synced-slot drop and
// invalidated re-create, the synced-slot protections, and the dbname and
// cascading-standby checks of pg_sync_replication_slots().
func run040SectionC(t *testing.T, primary, standby1 *tapnode.Node, fromBackup func(name string, root *tapnode.Node, bkp string) *tapnode.Node) (inactiveSinceOnPrimary string) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	errLike := func(stderr, want, name string) {
		t.Helper()
		if !strings.Contains(stderr, want) {
			t.Errorf("not ok: %s: stderr %q, want it to contain %q", name, stderr, want)
		}
	}

	// Test that the synchronized slot will be dropped if the corresponding
	// remote slot on the primary server has been dropped.
	_, _ = primary.PSQL("postgres", "SELECT pg_drop_replication_slot('lsub2_slot');")
	standby1.SafePSQL("postgres", "SELECT pg_sync_replication_slots();")
	is(standby1.SafePSQL("postgres", "SELECT count(*) = 0 FROM pg_replication_slots WHERE slot_name = 'lsub2_slot';"),
		"t", "synchronized slot has been dropped")

	// Test that if the synchronized slot is invalidated while the remote
	// slot is still valid, the slot will be dropped and re-created on the
	// standby by executing pg_sync_replication_slots() again.
	standby1.AppendConf("max_slot_wal_keep_size = 64kB")
	standby1.Reload()
	primary.AdvanceWAL(1)
	_, _ = primary.PSQL("postgres", "CHECKPOINT")
	waitForReplayOf(t, primary, standby1)
	standby1.SafePSQL("postgres", "CHECKPOINT")
	is(standby1.SafePSQL("postgres", "SELECT invalidation_reason = 'wal_removed' FROM pg_replication_slots WHERE slot_name = 'lsub1_slot';"),
		"t", "synchronized slot has been invalidated")
	standby1.AppendConf("max_slot_wal_keep_size = -1")
	standby1.Reload()

	slotCreationTimeOnPrimary := primary.SafePSQL("postgres", "SELECT current_timestamp;")
	primary.SafePSQL("postgres", `SELECT pg_drop_replication_slot('lsub1_slot');
SELECT pg_create_logical_replication_slot('lsub1_slot', 'pgoutput', false, false, true);`)
	inactiveSinceOnPrimary = validateSlotInactiveSince(t, primary, "lsub1_slot", slotCreationTimeOnPrimary)
	waitForReplayOf(t, primary, standby1)

	logOffset := standby1.LogSize()
	standby1.SafePSQL("postgres", "SELECT pg_sync_replication_slots();")
	waitForLog(t, standby1, regexp.MustCompile(`dropped replication slot "lsub1_slot" of database with OID [0-9]+`), logOffset)
	is(standby1.SafePSQL("postgres", "SELECT invalidation_reason IS NULL AND synced AND NOT temporary FROM pg_replication_slots WHERE slot_name = 'lsub1_slot';"),
		"t", "logical slot is re-synced")

	primary.AppendConf("log_min_messages = 'warning'")
	primary.Reload()
	standby1.AppendConf("log_min_messages = 'warning'")
	standby1.Reload()

	// Test that a synchronized slot can not be decoded, altered or dropped
	// by the user.
	_, stderr, _ := standby1.PSQLExit("postgres", "select * from pg_logical_slot_get_changes('lsub1_slot', NULL, NULL);")
	errLike(stderr, `ERROR:  cannot use replication slot "lsub1_slot" for logical decoding`,
		"logical decoding is not allowed on synced slot")
	_, stderr, _ = standby1.PSQLConnstr(standby1.ConnStr()+" replication=database", "ALTER_REPLICATION_SLOT lsub1_slot (failover);", false)
	errLike(stderr, `ERROR:  cannot alter replication slot "lsub1_slot"`, "synced slot on standby cannot be altered")
	_, stderr, _ = standby1.PSQLExit("postgres", "SELECT pg_drop_replication_slot('lsub1_slot');")
	errLike(stderr, `ERROR:  cannot drop replication slot "lsub1_slot"`, "synced slot on standby cannot be dropped")

	// Test that we cannot synchronize slots if dbname is not specified in
	// the primary_conninfo.
	connstr1 := "port=" + primary.Port() + " host=" + primary.Host() + " user=" + primary.User()
	standby1.AppendConf("primary_conninfo = '" + connstr1 + "'")
	standby1.Reload()
	// The postmaster reads the file a moment after the signal.
	standby1.PollQueryUntil("postgres", "SELECT current_setting('primary_conninfo') !~ 'dbname'", "t")
	_, stderr, _ = standby1.PSQLExit("postgres", "SELECT pg_sync_replication_slots();")
	errLike(stderr, `ERROR:  replication slot synchronization requires "dbname" to be specified in "primary_conninfo"`,
		"cannot sync slots if dbname is not specified in primary_conninfo")
	standby1.AppendConf("primary_conninfo = '" + connstr1 + " dbname=postgres'")
	standby1.Reload()

	// Test that we cannot synchronize slots to a cascading standby server.
	bkp2 := standby1.Backup("backup2")
	cascading := fromBackup("cascading_standby", standby1, bkp2)
	cascading.AppendConf("hot_standby_feedback = on")
	cascading.AppendConf("primary_slot_name = 'cascading_sb_slot'")
	cascading.AppendConf("primary_conninfo = '" + standby1.ConnStr() + "'")
	_, _ = standby1.PSQL("postgres", "SELECT pg_create_physical_replication_slot('cascading_sb_slot');")
	cascading.Start()
	_, stderr, _ = cascading.PSQLExit("postgres", "SELECT pg_sync_replication_slots();")
	errLike(stderr, `ERROR:  cannot synchronize replication slots from a standby server`,
		"cannot sync slots to a cascading standby server")
	cascading.Stop(tapnode.StopFast)
	return inactiveSinceOnPrimary
}

// validateSlotInactiveSince is Cluster.pm's validate_slot_inactive_since:
// the slot's inactive_since is set, after the epoch and after reference.
func validateSlotInactiveSince(t *testing.T, node *tapnode.Node, slot, reference string) string {
	t.Helper()
	got := node.SafePSQL("postgres", "SELECT inactive_since FROM pg_replication_slots WHERE slot_name = '"+slot+"' AND inactive_since IS NOT NULL;")
	if ok := node.SafePSQL("postgres", "SELECT '"+got+"'::timestamptz > to_timestamp(0) AND '"+got+"'::timestamptz > '"+reference+"'::timestamptz;"); ok != "t" {
		t.Fatalf("last inactive time for slot %s is valid on node %s: inactive_since %q, reference %q", slot, node.Name(), got, reference)
	}
	return got
}

// run040SectionD is 040 lines 389-595 (M0149-0072d): a snapbuild slot's
// confirmed_flush_lsn reaches the standby, slot sync resists a malicious
// search_path, the slot sync worker restarts on invalid then valid GUCs, and
// the worker syncs confirmed_flush_lsn.
func run040SectionD(t *testing.T, primary, standby1, subscriber1 *tapnode.Node, publisherConnstr string) {
	// Create a failover slot and advance the restart_lsn to a position where
	// a running transaction exists.
	primary.SafePSQL("postgres", "SELECT pg_create_logical_replication_slot('snap_test_slot', 'test_decoding', false, false, true);")
	waitForReplayOf(t, primary, standby1)
	standby1.SafePSQL("postgres", "SELECT pg_sync_replication_slots();")
	primary.SafePSQL("postgres", `BEGIN;
SELECT txid_current();
SELECT pg_log_standby_snapshot();
COMMIT;
BEGIN;
SELECT txid_current();
SELECT pg_log_standby_snapshot();
COMMIT;`)
	primary.SafePSQL("postgres", "SELECT pg_replication_slot_advance('snap_test_slot', pg_current_wal_lsn());")
	waitForReplayOf(t, primary, standby1)
	primary.SafePSQL("postgres", "SELECT pg_logical_emit_message(false, 'test', 'test');")
	confirmedFlushLSN := primary.SafePSQL("postgres", "SELECT confirmed_flush_lsn from pg_replication_slots WHERE slot_name = 'snap_test_slot';")
	standby1.SafePSQL("postgres", "SELECT pg_sync_replication_slots();")
	if !standby1.PollQueryUntil("postgres",
		"SELECT '"+confirmedFlushLSN+"' = confirmed_flush_lsn from pg_replication_slots WHERE slot_name = 'snap_test_slot' AND synced AND NOT temporary;", "t") {
		t.Errorf("not ok: confirmed_flush_lsn of slot snap_test_slot synced to standby")
	}

	// Test to confirm that the slot synchronization is protected from
	// malicious users.
	_, _ = primary.PSQL("postgres", "CREATE DATABASE slotsync_test_db")
	waitForReplayOf(t, primary, standby1)
	standby1.Stop(tapnode.StopFast)
	primary.SafePSQL("slotsync_test_db", `CREATE ROLE repl_role REPLICATION LOGIN;
CREATE SCHEMA myschema;
CREATE FUNCTION myschema.myintne(bigint, int) RETURNS bool as $$
		BEGIN
		  RETURN $1 <> $2;
		END;
	  $$ LANGUAGE plpgsql immutable;
CREATE OPERATOR myschema.= (
	  leftarg    = bigint,
	  rightarg   = int,
	  procedure  = myschema.myintne);
ALTER DATABASE slotsync_test_db SET SEARCH_PATH TO myschema,pg_catalog;
GRANT USAGE on SCHEMA myschema TO repl_role;`)
	connstr1 := "port=" + primary.Port() + " host=" + primary.Host() + " user=" + primary.User()
	standby1.AppendConf("primary_conninfo = '" + connstr1 + " dbname=slotsync_test_db user=repl_role'")
	standby1.Start()
	standby1.SafePSQL("slotsync_test_db", "SELECT pg_sync_replication_slots();")
	standby1.AppendConf("primary_conninfo = '" + connstr1 + " dbname=postgres'")
	standby1.Reload()
	_, _ = primary.PSQL("postgres", "DROP DATABASE slotsync_test_db;")

	// Test to confirm that the slot sync worker exits on invalid GUC(s) and
	// get started again on valid GUC(s).
	logOffset := standby1.LogSize()
	standby1.AppendConf("sync_replication_slots = on")
	standby1.Reload()
	waitForLog(t, standby1, regexp.MustCompile(`slot sync worker started`), logOffset)
	logOffset = standby1.LogSize()
	standby1.AppendConf("hot_standby_feedback = off")
	standby1.Reload()
	waitForLog(t, standby1, regexp.MustCompile(`slot synchronization worker will restart because of a parameter change`), logOffset)
	waitForLog(t, standby1, regexp.MustCompile(`slot synchronization requires "hot_standby_feedback" to be enabled`), logOffset)
	logOffset = standby1.LogSize()
	standby1.AppendConf("hot_standby_feedback = on")
	standby1.Reload()
	waitForLog(t, standby1, regexp.MustCompile(`slot sync worker started`), logOffset)

	// Test to confirm that confirmed_flush_lsn of the logical slot on the
	// primary is synced to the standby via the slot sync worker.
	primary.SafePSQL("postgres", `CREATE TABLE tab_int (a int PRIMARY KEY);
INSERT INTO tab_int SELECT generate_series(1, 10);`)
	subscriber1.SafePSQL("postgres", `CREATE TABLE tab_int (a int PRIMARY KEY);
CREATE SUBSCRIPTION regress_mysub1 CONNECTION '`+publisherConnstr+`' PUBLICATION regress_mypub WITH (slot_name = lsub1_slot, failover = true, create_slot = false);`)
	waitForSubscriberSync(t, subscriber1)
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 DISABLE")
	if !primary.PollQueryUntil("postgres",
		"SELECT COUNT(*) FROM pg_catalog.pg_replication_slots WHERE slot_name = 'lsub1_slot' AND active='f'", "1") {
		t.Fatalf("lsub1_slot never became inactive on the publisher")
	}
	primaryFlushLSN := primary.SafePSQL("postgres", "SELECT confirmed_flush_lsn from pg_replication_slots WHERE slot_name = 'lsub1_slot';")
	if !standby1.PollQueryUntil("postgres",
		"SELECT '"+primaryFlushLSN+"' = confirmed_flush_lsn from pg_replication_slots WHERE slot_name = 'lsub1_slot' AND synced AND NOT temporary;", "t") {
		t.Errorf("not ok: confirmed_flush_lsn of slot lsub1_slot synced to standby")
	}
}

// waitForAppCatchup is Cluster.pm's wait_for_catchup(appname) on the
// publisher: the walsender serving appname has replayed (for a logical
// walsender: confirmed) up to the current WAL position.
func waitForAppCatchup(t *testing.T, publisher *tapnode.Node, appname string) {
	t.Helper()
	target := publisher.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	q := "SELECT '" + target + "' <= replay_lsn AND state = 'streaming' FROM pg_catalog.pg_stat_replication WHERE application_name = '" + appname + "'"
	if !publisher.PollQueryUntil("postgres", q, "t") {
		st, _, _ := publisher.PSQLExit("postgres", "SELECT application_name, state, sent_lsn, write_lsn, flush_lsn, replay_lsn FROM pg_catalog.pg_stat_replication")
		t.Fatalf("timed out waiting for %s to catch up to %s; pg_stat_replication: %q", appname, target, st)
	}
}

// run040SectionE is 040 lines 596-838 (M0149-0072e): logical failover slots
// wait for the physical slots in synchronized_standby_slots — the walsender
// of a failover subscription, pg_logical_slot_get_changes, and an inactive
// standby slot until it is removed from the list.
func run040SectionE(t *testing.T, primary, standby1, subscriber1 *tapnode.Node, publisherConnstr string,
	fromBackup func(name string, root *tapnode.Node, bkp string) *tapnode.Node, newSubscriber func(name string) *tapnode.Node) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	waitingRe := regexp.MustCompile(`replication slot "sb1_slot" specified in parameter "synchronized_standby_slots" does not have active_pid`)

	_, _ = primary.PSQL("postgres", "SELECT pg_create_physical_replication_slot('sb2_slot');")
	bkp := primary.Backup("backup3")
	standby2 := fromBackup("standby2", primary, bkp)
	standby2.AppendConf("primary_slot_name = 'sb2_slot'")
	standby2.Start()
	waitForReplayOf(t, primary, standby2)

	primary.AppendConf("synchronized_standby_slots = 'sb1_slot'")
	primary.Reload()

	subscriber2 := newSubscriber("subscriber2")
	subscriber2.Start()
	subscriber2.SafePSQL("postgres", `CREATE TABLE tab_int (a int PRIMARY KEY);
CREATE SUBSCRIPTION regress_mysub2 CONNECTION '`+publisherConnstr+`' PUBLICATION regress_mypub WITH (slot_name = lsub2_slot);`)
	waitForSubscriberSync(t, subscriber2)

	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 ENABLE")
	offset := primary.LogSize()
	standby1.Stop(tapnode.StopFast)

	primaryRowCount := "20"
	primary.SafePSQL("postgres", "INSERT INTO tab_int SELECT generate_series(11, "+primaryRowCount+");")
	waitForReplayOf(t, primary, standby2)
	is(standby2.SafePSQL("postgres", "SELECT count(*) = "+primaryRowCount+" FROM tab_int;"), "t", "standby2 gets data from primary")
	waitForAppCatchup(t, primary, "regress_mysub2")
	is(subscriber2.SafePSQL("postgres", "SELECT count(*) = "+primaryRowCount+" FROM tab_int;"), "t", "subscriber2 gets data from primary")
	waitForLog(t, primary, waitingRe, offset)
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) <> "+primaryRowCount+" FROM tab_int;"), "t",
		"subscriber1 doesn't get data from primary until standby1 acknowledges changes")

	standby1.Start()
	waitForReplayOf(t, primary, standby1)
	is(standby1.SafePSQL("postgres", "SELECT count(*) = "+primaryRowCount+" FROM tab_int;"), "t", "standby1 gets data from primary")
	waitForAppCatchup(t, primary, "regress_mysub1")
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) = "+primaryRowCount+" FROM tab_int;"), "t",
		"subscriber1 gets data from primary after standby1 acknowledges changes")

	// Verify that when using pg_logical_slot_get_changes to consume changes
	// from a logical failover slot, it will also wait for the slots
	// specified in synchronized_standby_slots to catch up.
	primary.SafePSQL("postgres", "TRUNCATE tab_int;")
	waitForAppCatchup(t, primary, "regress_mysub1")
	standby1.Stop(tapnode.StopFast)
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 DISABLE")
	if !primary.PollQueryUntil("postgres",
		"SELECT COUNT(*) FROM pg_catalog.pg_replication_slots WHERE slot_name = 'lsub1_slot' AND active = 'f'", "1") {
		t.Fatalf("lsub1_slot never became inactive")
	}
	primary.SafePSQL("postgres", "SELECT pg_create_logical_replication_slot('test_slot', 'test_decoding', false, false, true);")
	backQ := primary.BackgroundPSQL("postgres", false)
	offset = primary.LogSize()
	backQ.Send("\\echo logical_slot_get_changes\nSELECT pg_logical_slot_get_changes('test_slot', NULL, NULL);\n")
	waitForLog(t, primary, waitingRe, offset)
	primary.AppendConf("synchronized_standby_slots = ''")
	primary.Reload()
	if err := backQ.Quit(); err != nil {
		t.Errorf("not ok: pg_logical_slot_get_changes session did not end after synchronized_standby_slots was cleared: %v", err)
	}
	primary.SafePSQL("postgres", "SELECT pg_drop_replication_slot('test_slot');")
	primary.AppendConf("synchronized_standby_slots = 'sb1_slot'")
	primary.Reload()
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 ENABLE")

	// Test that logical replication will wait for the user-created inactive
	// physical slot to catch up until we remove the slot from
	// synchronized_standby_slots.
	offset = primary.LogSize()
	primaryRowCount = "10"
	primary.SafePSQL("postgres", "INSERT INTO tab_int SELECT generate_series(1, "+primaryRowCount+");")
	waitForLog(t, primary, waitingRe, offset)
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) = 0 FROM tab_int;"), "t",
		"subscriber1 doesn't get data as the sb1_slot doesn't catch up")
	primary.AppendConf("synchronized_standby_slots = ''")
	primary.Reload()
	waitForAppCatchup(t, primary, "regress_mysub1")
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) = "+primaryRowCount+" FROM tab_int;"), "t",
		"subscriber1 gets data from primary after standby1 is removed from the synchronized_standby_slots list")
	primary.AppendConf("synchronized_standby_slots = 'sb1_slot'")
	primary.Reload()
}

// run040SectionF is 040 lines 839-969 (M0149-0072f): a subscription's
// two_phase setting is synced to the standby; the standby is promoted, keeps
// its synced slots with a fresh inactive_since, and serves the subscriber,
// which receives the transaction prepared before the failover; the synced
// snap_test_slot can be decoded on the new primary.
func run040SectionF(t *testing.T, primary, standby1, subscriber1 *tapnode.Node, inactiveSinceOnPrimary string) {
	is := func(got, want, name string) {
		t.Helper()
		if got != want {
			t.Errorf("not ok: %s: got %q, want %q", name, got, want)
		}
	}
	standby1.Start()
	primary.SafePSQL("postgres", `BEGIN;
INSERT INTO tab_int values(0);
PREPARE TRANSACTION 'test_twophase_slotsync';`)
	waitForReplayOf(t, primary, standby1)
	waitForAppCatchup(t, primary, "regress_mysub1")
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 DISABLE")
	if !primary.PollQueryUntil("postgres",
		"SELECT COUNT(*) FROM pg_catalog.pg_replication_slots WHERE slot_name = 'lsub1_slot' AND active='f'", "1") {
		t.Fatalf("lsub1_slot never became inactive")
	}
	subscriber1.SafePSQL("postgres", `ALTER SUBSCRIPTION regress_mysub1 SET (two_phase = true);
ALTER SUBSCRIPTION regress_mysub1 ENABLE;`)
	waitForAppCatchup(t, primary, "regress_mysub1")
	twoPhaseAt := primary.SafePSQL("postgres", "SELECT two_phase_at from pg_replication_slots WHERE slot_name = 'lsub1_slot';")
	if !standby1.PollQueryUntil("postgres",
		"SELECT two_phase AND '"+twoPhaseAt+"' = two_phase_at from pg_replication_slots WHERE slot_name = 'lsub1_slot' AND synced AND NOT temporary;", "t") {
		const q = "SELECT two_phase, two_phase_at, restart_lsn, confirmed_flush_lsn, catalog_xmin, synced, temporary, invalidation_reason FROM pg_replication_slots WHERE slot_name = 'lsub1_slot'"
		p, _, _ := primary.PSQLExit("postgres", q)
		sb, _, _ := standby1.PSQLExit("postgres", q)
		t.Errorf("not ok: two_phase setting of slot lsub1_slot synced to standby (two_phase_at %q); primary: %q; standby: %q", twoPhaseAt, p, sb)
	}
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) = 0 FROM pg_prepared_xacts;"), "t",
		"the prepared transaction is not replicated to the subscriber")

	// Promote the standby1 to primary.
	waitForReplayOf(t, primary, standby1)
	promotionTimeOnPrimary := standby1.SafePSQL("postgres", "SELECT current_timestamp;")
	standby1.Promote()
	inactiveSinceOnNewPrimary := validateSlotInactiveSince(t, standby1, "lsub1_slot", promotionTimeOnPrimary)
	is(standby1.SafePSQL("postgres", "SELECT '"+inactiveSinceOnNewPrimary+"'::timestamptz > '"+inactiveSinceOnPrimary+"'::timestamptz"), "t",
		"synchronized slot has got its own inactive_since on the new primary after promotion")
	subscriber1.SafePSQL("postgres", "ALTER SUBSCRIPTION regress_mysub1 CONNECTION '"+standby1.ConnStr()+"';")
	is(standby1.SafePSQL("postgres",
		"SELECT count(*) = 2 FROM pg_replication_slots WHERE slot_name IN ('lsub1_slot', 'snap_test_slot') AND synced AND NOT temporary;"),
		"t", "synced slot retained on the new primary")
	standby1.SafePSQL("postgres", "COMMIT PREPARED 'test_twophase_slotsync';")
	waitForAppCatchup(t, standby1, "regress_mysub1")
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) FROM tab_int;"), "11", "prepared data replicated from the new primary")
	standby1.SafePSQL("postgres", "INSERT INTO tab_int SELECT generate_series(11, 20);")
	waitForAppCatchup(t, standby1, "regress_mysub1")
	is(subscriber1.SafePSQL("postgres", "SELECT count(*) FROM tab_int;"), "21", "data replicated from the new primary")
	is(standby1.SafePSQL("postgres",
		"SELECT count(*) FROM pg_logical_slot_get_changes('snap_test_slot', NULL, NULL) WHERE data ~ 'message*';"),
		"1", "data can be consumed using snap_test_slot")
}

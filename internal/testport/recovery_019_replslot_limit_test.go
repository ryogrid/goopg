package testport

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery019ReplslotLimitWire is the M0149-0078 re-port of
// postgres/src/test/recovery/t/019_replslot_limit.pl to the M0149 contract:
// real primaries, standbys and a subscriber, every upstream assertion, in
// upstream order, in three pairings. Assertions are counted ("tap 019
// <pairing>: a/n") and do not stop a section; a timeout does, as upstream's
// die does.
//
// Each section of the .pl that has its own servers is a subtest, so one that
// stops does not hide the others. The two inactive_since sections share a
// primary, so they are one subtest.
//
// TestPort_Recovery019ReplslotLimit stays the must-pass function until this
// one passes everywhere and replaces it (the milestone's re-port rules 2 and
// 3). Set GOOPG_TAP_019=1 to run this one.
func TestPort_Recovery019ReplslotLimitWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_019") == "" {
		t.Skip("M0149-0078 re-port in progress; set GOOPG_TAP_019=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name              string
		pgPrimary, pgStby bool
	}{
		{"all-goopg", false, false},
		{"goopg-primary-pg18-standby", false, true},
		{"pg18-primary-goopg-standby", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &replslotLimitRun{repo: repo, pgPrimary: tc.pgPrimary, pgStandby: tc.pgStby}
			defer func() {
				t.Logf("tap 019 %s: %d/%d assertions passed (%d reached)", t.Name(), r.passed, recovery019Assertions, r.seen)
				if !t.Failed() && r.seen != recovery019Assertions {
					t.Errorf("reached %d assertions, the .pl makes %d", r.seen, recovery019Assertions)
				}
			}()
			t.Run("limit", r.limit)
			t.Run("checkpoint-not-blocked", r.checkpointNotBlocked)
			t.Run("terminate-walsender", r.terminateWalsender)
			t.Run("inactive-since", r.inactiveSince)
		})
	}
}

// recovery019Assertions is the number of assertions the .pl makes: 16 is, 6
// ok and 2 like calls, and the is in validate_slot_inactive_since, which
// runs twice.
const recovery019Assertions = 26

type replslotLimitRun struct {
	repo                 string
	pgPrimary, pgStandby bool
	passed, seen         int
}

func (r *replslotLimitRun) ok(t *testing.T, cond bool, name, diag string) {
	t.Helper()
	r.seen++
	if cond {
		r.passed++
		return
	}
	t.Errorf("not ok - %s: %s", name, diag)
}

func (r *replslotLimitRun) is(t *testing.T, got, want, name string) {
	t.Helper()
	r.ok(t, got == want, name, "got "+got+", want "+want)
}

// newNode is new + init on the primary's side (or, for the subscriber, the
// standby's).
func (r *replslotLimitRun) newNode(t *testing.T, pg bool, name string, initArgs ...string) *tapnode.Node {
	t.Helper()
	var n *tapnode.Node
	if pg {
		n = tapnode.NewPG(t, r.repo, name, initArgs...)
	} else {
		n = tapnode.NewGoopg(t, r.repo, name, initArgs...)
	}
	r.logOnFailure(t, n)
	return n
}

// newPrimary is init(allows_streaming => level), plus conf.
func (r *replslotLimitRun) newPrimary(t *testing.T, name, level string, initArgs []string, conf ...string) *tapnode.Node {
	t.Helper()
	n := r.newNode(t, r.pgPrimary, name, initArgs...)
	for _, l := range append([]string{"wal_level = " + level, "max_wal_senders = 10", "max_replication_slots = 10"}, conf...) {
		n.AppendConf(l)
	}
	return n
}

// newStandby is init_from_backup(primary, backup, has_streaming => 1) with
// primary_slot_name.
func (r *replslotLimitRun) newStandby(t *testing.T, name string, primary *tapnode.Node, backup, slot string) *tapnode.Node {
	t.Helper()
	var n *tapnode.Node
	if r.pgStandby {
		n = tapnode.InitFromBackupPG(t, r.repo, name, primary, backup, true)
	} else {
		n = tapnode.InitFromBackupGoopg(t, r.repo, name, primary, backup, true)
	}
	n.AppendConf("primary_slot_name = '" + slot + "'")
	r.logOnFailure(t, n)
	return n
}

func (r *replslotLimitRun) logOnFailure(t *testing.T, n *tapnode.Node) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		log := n.LogFrom(0)
		if i := strings.Index(log, "\npanic: "); i >= 0 {
			// A server panic: keep its whole stack, not just the log tail.
			t.Log(n.Name() + " PANIC" + log[i:min(len(log), i+6000)])
		}
		var lines []string
		for _, l := range strings.Split(log, "\n") {
			if strings.Contains(l, "ERROR") || strings.Contains(l, "FATAL") || strings.Contains(l, "WARNING") ||
				strings.Contains(l, "invalidat") || strings.Contains(l, "already been removed") {
				lines = append(lines, l)
			}
		}
		for _, l := range lines[max(0, len(lines)-8):] {
			t.Log(n.Name() + " log| " + l)
		}
	})
}

// logContains is log_contains(regexp, offset).
func logContains(n *tapnode.Node, re string, offset int64) bool {
	return regexp.MustCompile(re).MatchString(n.LogFrom(offset))
}

// pollLog is the .pl's loops over log_contains, up to timeout_default.
func pollLog(n *tapnode.Node, re string, offset int64) bool {
	for deadline := time.Now().Add(tapnode.TimeoutDefault()); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if logContains(n, re, offset) {
			return true
		}
	}
	return false
}

// limit is the first section: wal_status and safe_wal_size as the slot falls
// behind, and the slot's invalidation.
func (r *replslotLimitRun) limit(t *testing.T) {
	// Initialize primary node, setting wal-segsize to 1MB
	primary := r.newPrimary(t, "primary", "replica", []string{"--wal-segsize=1"},
		"min_wal_size = 2MB", "max_wal_size = 4MB", "log_checkpoints = yes")
	primary.Start()
	P := func(sql string) string { t.Helper(); return primary.SafePSQL("postgres", sql) }
	P("SELECT pg_create_physical_replication_slot('rep1')")

	// The slot state and remain should be null before the first connection
	r.is(t, P("SELECT restart_lsn IS NULL, wal_status is NULL, safe_wal_size is NULL FROM pg_replication_slots WHERE slot_name = 'rep1'"),
		"t|t|t", `check the state of non-reserved slot is "unknown"`)

	// Take backup
	backup := primary.Backup("my_backup")

	// Create a standby linking to it using the replication slot
	standby := r.newStandby(t, "standby_1", primary, backup, "rep1")
	standby.Start()

	// Wait until standby has replayed enough data
	waitForCatchup(t, primary, standby)

	// Stop standby
	standby.Stop(tapnode.StopFast)

	const statusAndSafe = "SELECT wal_status, safe_wal_size IS NULL FROM pg_replication_slots WHERE slot_name = 'rep1'"
	const status = "SELECT wal_status FROM pg_replication_slots WHERE slot_name = 'rep1'"

	// Preparation done, the slot is the state "reserved" now
	r.is(t, P(statusAndSafe), "reserved|t", "check the catching-up state")

	// Advance WAL by five segments (= 5MB) on primary
	primary.AdvanceWAL(1)
	P("CHECKPOINT;")

	// The slot is always "safe" when fitting max_wal_size
	r.is(t, P(statusAndSafe), "reserved|t", "check that it is safe if WAL fits in max_wal_size")

	primary.AdvanceWAL(4)
	P("CHECKPOINT;")

	// The slot is always "safe" when max_slot_wal_keep_size is not set
	r.is(t, P(statusAndSafe), "reserved|t", "check that slot is working")

	// The standby can reconnect to primary
	reconnect := func() {
		t.Helper()
		standby.Start()
		waitForCatchup(t, primary, standby)
		standby.Stop(tapnode.StopFast)
	}
	reconnect()

	// Set max_slot_wal_keep_size on primary
	primary.AppendConf("max_slot_wal_keep_size = 6MB")
	primary.Reload()

	// The slot is in safe state.
	r.is(t, P(status), "reserved", "check that max_slot_wal_keep_size is working")

	// Advance WAL again then checkpoint, reducing remain by 2 MB.
	primary.AdvanceWAL(2)
	P("CHECKPOINT;")

	// The slot is still working
	r.is(t, P(status), "reserved", "check that safe_wal_size gets close to the current LSN")

	// The standby can reconnect to primary
	reconnect()

	// wal_keep_size overrides max_slot_wal_keep_size
	P("ALTER SYSTEM SET wal_keep_size to '8MB'; SELECT pg_reload_conf();")
	// Advance WAL again then checkpoint, reducing remain by 6 MB.
	primary.AdvanceWAL(6)
	r.is(t, P("SELECT wal_status as remain FROM pg_replication_slots WHERE slot_name = 'rep1'"),
		"extended", "check that wal_keep_size overrides max_slot_wal_keep_size")
	// restore wal_keep_size
	P("ALTER SYSTEM SET wal_keep_size to 0; SELECT pg_reload_conf();")

	// The standby can reconnect to primary
	reconnect()

	// Advance WAL again without checkpoint, reducing remain by 6 MB.
	primary.AdvanceWAL(6)

	// Slot gets into 'reserved' state
	r.is(t, P(status), "extended", `check that the slot state changes to "extended"`)

	// do checkpoint so that the next checkpoint runs too early
	P("CHECKPOINT;")

	// Advance WAL again without checkpoint; remain goes to 0.
	primary.AdvanceWAL(1)

	// Slot gets into 'unreserved' state and safe_wal_size is negative
	r.is(t, P("SELECT wal_status, safe_wal_size <= 0 FROM pg_replication_slots WHERE slot_name = 'rep1'"),
		"unreserved|t", `check that the slot state changes to "unreserved"`)

	// The standby still can connect to primary before a checkpoint
	reconnect()

	r.ok(t, !logContains(standby, "requested WAL segment [0-9A-F]+ has already been removed", 0),
		"check that required WAL segments are still available", "the standby's log says a segment was removed")

	// Create one checkpoint, to improve stability of the next steps
	P("CHECKPOINT;")

	// Prevent other checkpoints from occurring while advancing WAL segments
	P("ALTER SYSTEM SET max_wal_size='40MB'; SELECT pg_reload_conf()")

	// Advance WAL again. The slot loses the oldest segment by the next
	// checkpoint
	logstart := primary.LogSize()
	primary.AdvanceWAL(7)

	// Now create another checkpoint and wait until the WARNING is issued
	P("ALTER SYSTEM RESET max_wal_size; SELECT pg_reload_conf()")
	P("CHECKPOINT;")
	r.ok(t, pollLog(primary, `invalidating obsolete replication slot "rep1"`, logstart),
		"check that slot invalidation has been logged", "not logged")

	r.is(t, P(`
	SELECT slot_name, active, restart_lsn IS NULL, wal_status, safe_wal_size
	FROM pg_replication_slots WHERE slot_name = 'rep1'`),
		"rep1|f|t|lost|", `check that the slot became inactive and the state "lost" persists`)

	// Wait until current checkpoint ends
	r.ok(t, pollLog(primary, "checkpoint complete: ", logstart),
		"waited for checkpoint to end", "not logged")

	// The invalidated slot shouldn't keep the old-segment horizon back; see
	// bug #17103: https://postgr.es/m/17103-004130e8f27782c9@postgresql.org
	// Test for this by creating a new slot and comparing its restart LSN to
	// the oldest existing file.
	redoseg := P("SELECT pg_walfile_name(lsn) FROM pg_create_physical_replication_slot('s2', true)")
	oldestseg := P("SELECT pg_ls_dir AS f FROM pg_ls_dir('pg_wal') WHERE pg_ls_dir ~ '^[0-9A-F]{24}$' ORDER BY 1 LIMIT 1")
	P("SELECT pg_drop_replication_slot('s2')")
	r.is(t, oldestseg, redoseg, "check that segments have been removed")

	// The standby no longer can connect to the primary
	logstart = standby.LogSize()
	standby.Start()
	r.ok(t, pollLog(standby, `This replication slot has been invalidated due to "wal_removed".`, logstart),
		"check that replication has been broken", "not logged")

	primary.Stop(tapnode.StopFast)
	standby.Stop(tapnode.StopFast)
}

// checkpointNotBlocked is the second section: with
// max_slot_wal_keep_size = 0, a checkpoint does not wait for the slot.
func (r *replslotLimitRun) checkpointNotBlocked(t *testing.T) {
	primary2 := r.newPrimary(t, "primary2", "replica", nil,
		"min_wal_size = 32MB", "max_wal_size = 32MB", "log_checkpoints = yes")
	primary2.Start()
	primary2.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('rep1')")
	backup := primary2.Backup("my_backup2")

	primary2.Stop(tapnode.StopFast)
	primary2.AppendConf("max_slot_wal_keep_size = 0")
	primary2.Start()

	standby := r.newStandby(t, "standby_2", primary2, backup, "rep1")
	standby.Start()
	primary2.AdvanceWAL(1)

	// safe_psql(..., timeout => timeout_default)
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := primary2.PSQL("postgres", "CHECKPOINT; SELECT 'finished';")
		done <- result{out, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("CHECKPOINT: %v", res.err)
		}
		r.is(t, res.out, "finished", "check if checkpoint command is not blocked")
	case <-time.After(tapnode.TimeoutDefault()):
		t.Fatal("timed out waiting for CHECKPOINT")
	}

	primary2.Stop(tapnode.StopFast)
	standby.Stop(tapnode.StopFast)
}

// terminateWalsender is the third section: get a slot terminated while the
// walsender is active. Upstream sends SIGSTOP to the walsender and the
// walreceiver.
func (r *replslotLimitRun) terminateWalsender(t *testing.T) {
	primary3 := r.newPrimary(t, "primary3", "replica", []string{"--wal-segsize=1"},
		"min_wal_size = 2MB", "max_wal_size = 2MB", "log_checkpoints = yes", "max_slot_wal_keep_size = 1MB")
	primary3.Start()
	primary3.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('rep3')")
	// Take backup
	backup := primary3.Backup("my_backup")
	// Create standby
	standby3 := r.newStandby(t, "standby_3", primary3, backup, "rep3")
	standby3.Start()
	waitForCatchup(t, primary3, standby3)

	// We've seen occasional cases where multiple walsender pids are still
	// active at this point, apparently just due to process shutdown being
	// slow. To avoid spurious failures, retry a couple times.
	pid := regexp.MustCompile(`^[0-9]+$`)
	senderpid := ""
	for deadline := time.Now().Add(tapnode.TimeoutDefault()); ; time.Sleep(100 * time.Millisecond) {
		senderpid = primary3.SafePSQL("postgres", "SELECT pid FROM pg_stat_activity WHERE backend_type = 'walsender'")
		if pid.MatchString(senderpid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("could not determine walsender pid, can't continue (got %q)", senderpid)
		}
	}
	r.ok(t, pid.MatchString(senderpid), "have walsender pid "+senderpid, senderpid)

	receiverpid := standby3.SafePSQL("postgres", "SELECT pid FROM pg_stat_activity WHERE backend_type = 'walreceiver'")
	r.ok(t, pid.MatchString(receiverpid), "have walreceiver pid "+receiverpid, "got "+receiverpid)

	// freeze walsender and walreceiver. Slot will still be active, but
	// walreceiver won't get anything anymore.
	//
	// kill 'STOP', $senderpid, $receiverpid is NOT ported, and this file
	// must not signal these pids. A goopg pid is a number that goopg made
	// up: it names no goopg process, and can name somebody else's. Every
	// pairing has a goopg node, so at least one of the two is always such a
	// pid. The last two assertions of this section ("walsender termination
	// logged" and "slot invalidation logged") need a decision about goopg's
	// process model (C4's architecture escape hatch).
	t.Fatalf("cannot freeze walsender %s and walreceiver %s: a goopg node has no process for its pid; assertions 19 and 20 are not reached", senderpid, receiverpid)
}

// validateSlotInactiveSince is validate_slot_inactive_since.
func (r *replslotLimitRun) validateSlotInactiveSince(t *testing.T, n *tapnode.Node, slot, reference string) string {
	t.Helper()
	inactiveSince := n.SafePSQL("postgres", `SELECT inactive_since FROM pg_replication_slots
			WHERE slot_name = '`+slot+`' AND inactive_since IS NOT NULL;`)

	// Check that the inactive_since is sane
	before := r.passed
	r.is(t, n.SafePSQL("postgres", `SELECT '`+inactiveSince+`'::timestamptz > to_timestamp(0) AND
				'`+inactiveSince+`'::timestamptz > '`+reference+`'::timestamptz;`),
		"t", "last inactive time for slot "+slot+" is valid on node "+n.Name())
	if r.passed == before {
		t.Fatalf("could not validate captured inactive_since for slot %s", slot)
	}
	return inactiveSince
}

// inactiveSince is the last two sections, which share a primary: the
// inactive_since of a streaming standby's slot and of a logical
// subscriber's slot.
func (r *replslotLimitRun) inactiveSince(t *testing.T) {
	// Testcase start: Check inactive_since property of the streaming
	// standby's slot

	// Initialize primary node
	primary4 := r.newPrimary(t, "primary4", "logical", nil)
	primary4.Start()
	P := func(sql string) string { t.Helper(); return primary4.SafePSQL("postgres", sql) }

	// Take backup
	backup := primary4.Backup("my_backup4")

	// Create a standby linking to the primary using the replication slot
	const sb4Slot = "sb4_slot"
	standby4 := r.newStandby(t, "standby4", primary4, backup, sb4Slot)

	slotCreationTime := P("SELECT current_timestamp;")
	P("SELECT pg_create_physical_replication_slot(slot_name := '" + sb4Slot + "');")

	// Get inactive_since value after the slot's creation. Note that the slot
	// is still inactive till it's used by the standby below.
	inactiveSince := r.validateSlotInactiveSince(t, primary4, sb4Slot, slotCreationTime)

	standby4.Start()

	// Wait until standby has replayed enough data
	waitForCatchup(t, primary4, standby4)

	isNull := func(slot string) string {
		t.Helper()
		return P("SELECT inactive_since IS NULL FROM pg_replication_slots WHERE slot_name = '" + slot + "';")
	}
	isUpdated := func(slot, since string) string {
		t.Helper()
		return P("SELECT inactive_since > '" + since + "'::timestamptz FROM pg_replication_slots WHERE slot_name = '" + slot + "' AND inactive_since IS NOT NULL;")
	}

	// Now the slot is active so inactive_since value must be NULL
	r.is(t, isNull(sb4Slot), "t", "last inactive time for an active physical slot is NULL")

	// Stop the standby to check its inactive_since value is updated
	standby4.Stop(tapnode.StopFast)

	// Let's restart the primary so that the inactive_since is set upon
	// loading the slot from the disk.
	primary4.Restart()

	r.is(t, isUpdated(sb4Slot, inactiveSince), "t",
		"last inactive time for an inactive physical slot is updated correctly")

	// Testcase start: Check inactive_since property of the logical
	// subscriber's slot
	publisher4 := primary4

	// Create subscriber node
	subscriber4 := r.newNode(t, r.pgStandby, "subscriber4")

	// Setup logical replication
	P("CREATE PUBLICATION pub FOR ALL TABLES")

	slotCreationTime = P("SELECT current_timestamp;")

	const lsub4Slot = "lsub4_slot"
	P("SELECT pg_create_logical_replication_slot(slot_name := '" + lsub4Slot + "', plugin := 'pgoutput');")

	// Get inactive_since value after the slot's creation. Note that the slot
	// is still inactive till it's used by the subscriber below.
	inactiveSince = r.validateSlotInactiveSince(t, publisher4, lsub4Slot, slotCreationTime)

	// (ConnStr already carries dbname=postgres.)
	subscriber4.Start()
	subscriber4.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+publisher4.ConnStr()+"' PUBLICATION pub WITH (slot_name = '"+lsub4Slot+"', create_slot = false)")

	// Wait until subscriber has caught up
	waitForSubscriptionSync(t, subscriber4, publisher4, "sub")

	// Now the slot is active so inactive_since value must be NULL
	r.is(t, isNull(lsub4Slot), "t", "last inactive time for an active logical slot is NULL")

	// Stop the subscriber to check its inactive_since value is updated
	subscriber4.Stop(tapnode.StopFast)

	// Let's restart the publisher so that the inactive_since is set upon
	// loading the slot from the disk.
	publisher4.Restart()

	r.is(t, isUpdated(lsub4Slot, inactiveSince), "t",
		"last inactive time for an inactive logical slot is updated correctly")

	publisher4.Stop(tapnode.StopFast)
}

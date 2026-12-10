package catalog

import "testing"

// TestRecoveryConflictStats: pgstat_report_recovery_conflict counts each
// reason in the database's conflict_* counters, except a database conflict;
// pg_stat_database.conflicts is their sum (pg_stat_get_db_conflict_all).
// M0149-0031a.
func TestRecoveryConflictStats(t *testing.T) {
	const db = 4243001
	defer DropRecoveryConflictStats(db)
	for _, r := range []RecoveryConflictReason{
		RecoveryConflictLock, RecoveryConflictLock, RecoveryConflictSnapshot,
		RecoveryConflictBufferPin, RecoveryConflictTablespace,
		RecoveryConflictStartupDeadlock, RecoveryConflictDatabase,
	} {
		ReportRecoveryConflict(db, r)
	}
	c := recoveryConflictsOf(db)
	want := recoveryConflictCounts{tablespace: 1, lock: 2, snapshot: 1, bufferpin: 1, startupDeadlock: 1}
	if c != want {
		t.Fatalf("counters = %+v, want %+v", c, want)
	}
	if c.all() != 6 {
		t.Fatalf("conflict_all = %d, want 6", c.all())
	}
	DropRecoveryConflictStats(db)
	if c := recoveryConflictsOf(db); c.all() != 0 {
		t.Fatalf("counters survive the database drop: %+v", c)
	}
}

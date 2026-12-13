package catalog

import "sync"

// RecoveryConflictReason is a hot-standby recovery-conflict reason
// (ProcSignalReason's PROCSIG_RECOVERY_CONFLICT_* members, procsignal.h). The
// standby's startup process signals a conflicting backend with one of these;
// the backend reports it to the cumulative statistics before it errors out
// (pgstat_report_recovery_conflict). M0149-0031a.
type RecoveryConflictReason int

const (
	RecoveryConflictDatabase RecoveryConflictReason = iota + 1
	RecoveryConflictTablespace
	RecoveryConflictLock
	RecoveryConflictSnapshot
	RecoveryConflictLogicalSlot
	RecoveryConflictBufferPin
	RecoveryConflictStartupDeadlock
)

// recoveryConflictCounts is PgStat_StatDBEntry's conflict_* counters for
// one database.
type recoveryConflictCounts struct {
	tablespace, lock, snapshot, bufferpin, logicalslot, startupDeadlock int64
}

// all is pg_stat_get_db_conflict_all: the sum of every counted reason.
func (c recoveryConflictCounts) all() int64 {
	return c.tablespace + c.lock + c.snapshot + c.bufferpin + c.logicalslot + c.startupDeadlock
}

var (
	recoveryConflictMu    sync.Mutex
	recoveryConflictStats = map[uint32]recoveryConflictCounts{}
)

// ReportRecoveryConflict is pgstat_report_recovery_conflict
// (pgstat_database.c): the backend connected to dbOid counts the conflict it
// was cancelled for. A database conflict is not counted — "Since we drop the
// information about the database as soon as it replicates, there is no point
// in counting these conflicts."
func ReportRecoveryConflict(dbOid uint32, reason RecoveryConflictReason) {
	recoveryConflictMu.Lock()
	defer recoveryConflictMu.Unlock()
	c := recoveryConflictStats[dbOid]
	switch reason {
	case RecoveryConflictTablespace:
		c.tablespace++
	case RecoveryConflictLock:
		c.lock++
	case RecoveryConflictSnapshot:
		c.snapshot++
	case RecoveryConflictBufferPin:
		c.bufferpin++
	case RecoveryConflictLogicalSlot:
		c.logicalslot++
	case RecoveryConflictStartupDeadlock:
		c.startupDeadlock++
	default:
		return
	}
	recoveryConflictStats[dbOid] = c
}

// DropRecoveryConflictStats forgets dbOid's counters, as dropping a
// database drops its PgStat_StatDBEntry.
func DropRecoveryConflictStats(dbOid uint32) {
	recoveryConflictMu.Lock()
	delete(recoveryConflictStats, dbOid)
	recoveryConflictMu.Unlock()
}

func recoveryConflictsOf(dbOid uint32) recoveryConflictCounts {
	recoveryConflictMu.Lock()
	defer recoveryConflictMu.Unlock()
	return recoveryConflictStats[dbOid]
}

// RecoveryConflictCounters is a database's conflict_* counters in
// PgStat_StatDBEntry's field order: tablespace, lock, snapshot,
// logicalslot, bufferpin, startup_deadlock. The statistics file stores them
// there.
type RecoveryConflictCounters [6]int64

func (c recoveryConflictCounts) counters() RecoveryConflictCounters {
	return RecoveryConflictCounters{c.tablespace, c.lock, c.snapshot, c.logicalslot, c.bufferpin, c.startupDeadlock}
}

// AllRecoveryConflictStats returns every database's conflict counters, for
// the statistics file written at shutdown (pgstat_write_statsfile).
func AllRecoveryConflictStats() map[uint32]RecoveryConflictCounters {
	recoveryConflictMu.Lock()
	defer recoveryConflictMu.Unlock()
	out := make(map[uint32]RecoveryConflictCounters, len(recoveryConflictStats))
	for db, c := range recoveryConflictStats {
		out[db] = c.counters()
	}
	return out
}

// RestoreRecoveryConflictStats replaces every database's conflict counters,
// from the statistics file read at startup (pgstat_read_statsfile), or with
// nothing when the statistics are discarded or reset.
func RestoreRecoveryConflictStats(m map[uint32]RecoveryConflictCounters) {
	recoveryConflictMu.Lock()
	defer recoveryConflictMu.Unlock()
	recoveryConflictStats = make(map[uint32]recoveryConflictCounts, len(m))
	for db, v := range m {
		c := recoveryConflictCounts{tablespace: v[0], lock: v[1], snapshot: v[2], logicalslot: v[3], bufferpin: v[4], startupDeadlock: v[5]}
		if c.all() != 0 {
			recoveryConflictStats[db] = c
		}
	}
}

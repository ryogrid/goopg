package postmaster

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// Hot-standby recovery conflicts (standby.c / postgres.c), M0149-0031a.
//
// A goopg standby replays WAL in a goroutine of the same process its
// backends run in, so PG's procsignal (SendProcSignal with a
// PROCSIG_RECOVERY_CONFLICT_* reason) becomes: record the reason on the
// backend's cancel entry, then cancel its connection context. The backend's
// serve loop then reports the conflict the way ProcessRecoveryConflictInterrupt
// does for a session idle in (or outside) a transaction — FATAL "terminating
// connection due to conflict with recovery" with the reason's DETAIL — and
// counts it (pgstat_report_recovery_conflict).

// recoveryConflictDetail is errdetail_recovery_conflict (postgres.c).
func recoveryConflictDetail(reason catalog.RecoveryConflictReason) string {
	switch reason {
	case catalog.RecoveryConflictBufferPin:
		return "User was holding shared buffer pin for too long."
	case catalog.RecoveryConflictLock:
		return "User was holding a relation lock for too long."
	case catalog.RecoveryConflictTablespace:
		return "User was or might have been using tablespace that must be dropped."
	case catalog.RecoveryConflictSnapshot:
		return "User query might have needed to see row versions that must be removed."
	case catalog.RecoveryConflictLogicalSlot:
		return "User was using a logical replication slot that must be invalidated."
	case catalog.RecoveryConflictStartupDeadlock:
		return "User transaction caused buffer deadlock with recovery."
	case catalog.RecoveryConflictDatabase:
		return "User was connected to a database that must be dropped."
	}
	return ""
}

const (
	recoveryConflictFatalMsg  = "terminating connection due to conflict with recovery"
	recoveryConflictFatalHint = "In a moment you should be able to reconnect to the database and repeat your command."
)

// writeRecoveryConflictFatal is ProcessRecoveryConflictInterrupt's session
// cancel: the conflict is counted for the backend's database, logged, and
// sent to the client as FATAL (57P04 for a dropped database, 40001
// otherwise) with the reason's DETAIL and the reconnect HINT.
func (s *Server) writeRecoveryConflictFatal(w *libpq.FrameWriter, logger *slog.Logger, reason catalog.RecoveryConflictReason, dbName string) {
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok && im != nil {
		catalog.ReportRecoveryConflict(im.DatabaseOid(dbName), reason)
	}
	code := errcodes.TRSerializationFailure
	if reason == catalog.RecoveryConflictDatabase {
		code = errcodes.DatabaseDropped
	}
	detail := recoveryConflictDetail(reason)
	if logger != nil {
		logger.Log(context.Background(), xlog.LogLevelFatal, recoveryConflictFatalMsg,
			"detail", detail, "hint", recoveryConflictFatalHint)
	}
	_ = w.WriteErrorResponse([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "FATAL"},
		{Code: libpq.FieldSeverityNonLocal, Value: "FATAL"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: recoveryConflictFatalMsg},
		{Code: libpq.FieldDetail, Value: detail},
		{Code: libpq.FieldHint, Value: recoveryConflictFatalHint},
	})
	_ = w.Flush()
}

// writeTerminationFatal reports why a backend's connection context ended:
// a recovery conflict the startup process signalled, else die()'s
// administrator-command FATAL.
func (s *Server) writeTerminationFatal(w *libpq.FrameWriter, logger *slog.Logger, entry *cancelEntry, dbName string) {
	if entry != nil {
		if reason := catalog.RecoveryConflictReason(entry.conflictReason.Load()); reason != 0 {
			s.writeRecoveryConflictFatal(w, logger, reason, dbName)
			return
		}
	}
	s.writeFatal(w, errcodes.AdminShutdown, "terminating connection due to administrator command")
}

// databaseBackendPIDs lists the backends connected to the database with
// physical oid dbOid (CountDBBackends' scan of the proc array).
func (s *Server) databaseBackendPIDs(dbOid uint32) []uint32 {
	if s.cfg.Activity == nil {
		return nil
	}
	im, _ := s.cfg.Catalog.(*catalog.InMemory)
	if im == nil {
		return nil
	}
	var out []uint32
	for _, b := range s.cfg.Activity.Snapshot() {
		if b.DatName == "" || im.DatabaseOid(b.DatName) != dbOid {
			continue
		}
		pid, err := strconv.ParseUint(b.PID, 10, 32)
		if err != nil {
			continue
		}
		if s.cancelReg.has(uint32(pid)) {
			out = append(out, uint32(pid))
		}
	}
	return out
}

// ResolveRecoveryConflictWithDatabase is standby.c's
// ResolveRecoveryConflictWithDatabase, run by XLOG_DBASE_DROP replay before
// the database's files go: every backend connected to the database is
// forced off (CancelDBBackends with PROCSIG_RECOVERY_CONFLICT_DATABASE), and
// replay waits until none remain — no max_standby_*_delay grace.
func (s *Server) ResolveRecoveryConflictWithDatabase(dbOid uint32) {
	for {
		pids := s.databaseBackendPIDs(dbOid)
		if len(pids) == 0 {
			return
		}
		for _, pid := range pids {
			s.cancelReg.signalRecoveryConflict(pid, catalog.RecoveryConflictDatabase)
		}
		// Wait awhile for them to die so that we avoid flooding an
		// unresponsive backend when system is heavily loaded.
		time.Sleep(10 * time.Millisecond)
	}
}

// SignalRecoveryConflict is SendProcSignal with a
// PROCSIG_RECOVERY_CONFLICT_* reason (CancelVirtualTransaction): the startup
// process cancels backend pid, which blocks replay. Returns false when no
// such backend is registered.
func (s *Server) SignalRecoveryConflict(pid uint32, reason catalog.RecoveryConflictReason) bool {
	return s.cancelReg.signalRecoveryConflict(pid, reason)
}

// ResolveRecoveryConflictWithSnapshot is standby.c's
// ResolveRecoveryConflictWithSnapshot, run before a record carrying a
// snapshotConflictHorizon is applied: the backends of database dbOid whose
// snapshot xmin is at or before the horizon (GetConflictingVirtualXIDs)
// might still need the row versions the record removes. Replay waits for
// them to finish until limit (GetStandbyLimitTime; the zero time waits
// forever), then cancels them with PROCSIG_RECOVERY_CONFLICT_SNAPSHOT and
// waits for them to go (ResolveRecoveryConflictWithVirtualXIDs). It returns
// early when ctx ends.
//
// A record on a catalog relation (isCatalog) at wal_level logical then also
// invalidates the logical slots whose xmin or catalog_xmin the horizon passes
// (InvalidateObsoleteReplicationSlots with RS_INVAL_HORIZON). M0149-0039.
func (s *Server) ResolveRecoveryConflictWithSnapshot(ctx context.Context, horizon, dbOid uint32, isCatalog bool, limit time.Time) {
	if horizon == 0 || s.cfg.TxnMgr == nil {
		return
	}
	if isCatalog && s.cfg.WalLevel == "logical" {
		defer s.invalidateHorizonSlots(ctx, horizon, dbOid)
	}
	dbName := ""
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok && im != nil && dbOid != 0 {
		for _, n := range im.ListDatabases() {
			if im.DatabaseOid(n) == dbOid {
				dbName = n
				break
			}
		}
	}
	for ctx.Err() == nil {
		pids := s.cancelReg.backendsAt(s.cfg.TxnMgr.ProcsWithXminAtOrBefore(storage.TransactionID(horizon)), dbName)
		if len(pids) == 0 {
			return
		}
		if !limit.IsZero() && !time.Now().Before(limit) {
			for _, pid := range pids {
				s.cancelReg.signalRecoveryConflict(pid, catalog.RecoveryConflictSnapshot)
			}
		}
		// Wait a little bit for them to finish or die.
		time.Sleep(5 * time.Millisecond)
	}
}

// ResolveRecoveryConflictWithBufferPin is LockBufferForCleanup's wait in hot
// standby (bufmgr.c, standby.c ResolveRecoveryConflictWithBufferPin): replay
// needs a cleanup lock on tag, and the backends holding a pin on it
// (HoldingBufferPinThatDelaysRecovery) delay it. Replay waits for them to
// release the pin until limit (GetStandbyLimitTime; the zero time waits
// forever), then cancels them with PROCSIG_RECOVERY_CONFLICT_BUFFERPIN and
// waits for the pins to go. It returns early when ctx ends. M0149-0031c.
func (s *Server) ResolveRecoveryConflictWithBufferPin(ctx context.Context, tag storage.BufferTag, limit time.Time, deadlockTimeout time.Duration) {
	start := time.Now()
	for ctx.Err() == nil {
		pids := s.cancelReg.backendsAt(executor.StandbyPinHolders(tag), "")
		if len(pids) == 0 {
			return
		}
		now := time.Now()
		switch {
		case !limit.IsZero() && !now.Before(limit):
			for _, pid := range pids {
				s.cancelReg.signalRecoveryConflict(pid, catalog.RecoveryConflictBufferPin)
			}
		case deadlockTimeout > 0 && now.Sub(start) >= deadlockTimeout:
			// STANDBY_DEADLOCK_TIMEOUT: SendRecoveryConflictWithBufferPin
			// (PROCSIG_RECOVERY_CONFLICT_STARTUP_DEADLOCK). A backend that
			// holds the pin AND waits for a lock (GetAwaitedLock) may be
			// waiting for a lock replay holds while replay waits for its
			// pin: it is cancelled (ProcessRecoveryConflictInterrupt).
			for _, pid := range s.lockWaitingBackends(pids) {
				s.cancelReg.signalRecoveryConflict(pid, catalog.RecoveryConflictStartupDeadlock)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// lockWaitingBackends filters pids to the backends waiting for a
// heavyweight lock (wait_event_type Lock), PG's GetAwaitedLock() != NULL.
func (s *Server) lockWaitingBackends(pids []uint32) []uint32 {
	if s.cfg.Activity == nil || len(pids) == 0 {
		return nil
	}
	waiting := map[string]bool{}
	for _, b := range s.cfg.Activity.Snapshot() {
		if b.WaitEventType == activity.WaitTypeLock {
			waiting[b.PID] = true
		}
	}
	var out []uint32
	for _, pid := range pids {
		if waiting[strconv.FormatUint(uint64(pid), 10)] {
			out = append(out, pid)
		}
	}
	return out
}

// ResolveRecoveryConflictWithTablespace is standby.c's
// ResolveRecoveryConflictWithTablespace: XLOG_TBLSPC_DROP replay found files
// left in the tablespace — standby backends' temp files — so every backend
// running a transaction might be using it (GetConflictingVirtualXIDs with no
// xmin or database limit). Replay waits for them until limit (the zero time
// waits forever), then cancels them with PROCSIG_RECOVERY_CONFLICT_TABLESPACE
// and waits for their transactions to end; their temp files go with them.
// M0149-0031d.
func (s *Server) ResolveRecoveryConflictWithTablespace(spcOid uint32, limit time.Time) {
	if s.cfg.TxnMgr == nil {
		return
	}
	for {
		pids := s.cancelReg.backendsAt(s.cfg.TxnMgr.ProcsInTransaction(), "")
		if len(pids) == 0 {
			return
		}
		if !limit.IsZero() && !time.Now().Before(limit) {
			for _, pid := range pids {
				s.cancelReg.signalRecoveryConflict(pid, catalog.RecoveryConflictTablespace)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// invalidateHorizonSlots is InvalidateObsoleteReplicationSlots(RS_INVAL_HORIZON,
// 0, dbOid, horizon) as the startup process runs it: every logical slot of the
// record's database whose xmin or catalog_xmin the horizon passes is
// invalidated ("rows_removed"). dbOid is the record's physical database oid
// (0 = a shared catalog, which conflicts with every database). M0149-0039.
func (s *Server) invalidateHorizonSlots(ctx context.Context, horizon, dbOid uint32) {
	if s.cfg.Slots == nil {
		return
	}
	slotDB := dbOid
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok && im != nil && dbOid != 0 {
		for _, n := range im.ListDatabases() {
			if im.DatabaseOid(n) == dbOid {
				if disp, ok := im.DatabaseDisplayOIDByName(n); ok {
					slotDB = disp
				}
				break
			}
		}
	}
	s.invalidateObsoleteSlots(ctx, xlog.SlotInvalidationCauseHorizon,
		"The slot conflicted with xid horizon "+strconv.FormatUint(uint64(horizon), 10)+".",
		func() []xlog.Slot { return s.cfg.Slots.HorizonConflicts(slotDB, horizon) })
}

// InvalidateSlotsForWalLevel is xlog_redo's XLOG_PARAMETER_CHANGE arm: on a
// hot standby running at wal_level logical, a primary that now runs below
// logical invalidates every logical slot (InvalidateObsoleteReplicationSlots
// with RS_INVAL_WAL_LEVEL, "wal_level_insufficient"). walLevel is the replayed
// wal_level enum (WAL_LEVEL_LOGICAL = 2). M0149-0039.
func (s *Server) InvalidateSlotsForWalLevel(ctx context.Context, walLevel uint32) {
	if walLevel >= 2 || s.cfg.WalLevel != "logical" || s.cfg.HotStandbyDisabled || s.cfg.Slots == nil {
		return
	}
	s.invalidateObsoleteSlots(ctx, xlog.SlotInvalidationCauseWalLevel,
		`Logical decoding on standby requires "wal_level" >= "logical" on the primary server.`,
		s.cfg.Slots.LogicalConflicts)
}

// invalidateObsoleteSlots is InvalidatePossiblyObsoleteSlot's loop (slot.c)
// for the slots conflicts lists: a slot in use is released first — its
// process is told so ("terminating process …") and signalled with
// PROCSIG_RECOVERY_CONFLICT_LOGICALSLOT, and replay waits for it to let go —
// then the slot is saved invalidated with cause and the invalidation logged
// with detail (ReportSlotInvalidation). M0149-0039.
func (s *Server) invalidateObsoleteSlots(ctx context.Context, cause, detail string, conflicts func() []xlog.Slot) {
	logger := s.cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	signalled := map[string]int32{}
	for ctx.Err() == nil {
		waiting := false
		for _, sl := range conflicts() {
			if sl.ActivePID != 0 {
				waiting = true
				if signalled[sl.Name] != sl.ActivePID {
					logger.Info("terminating process "+strconv.Itoa(int(sl.ActivePID))+
						" to release replication slot \""+sl.Name+"\"", "detail", detail)
					s.cancelReg.signalRecoveryConflict(uint32(sl.ActivePID), catalog.RecoveryConflictLogicalSlot)
					signalled[sl.Name] = sl.ActivePID
				}
				continue
			}
			done, err := s.cfg.Slots.InvalidateLogical(sl.Name, cause)
			if err != nil {
				logger.Warn("could not save invalidated replication slot", "slot", sl.Name, "err", err)
				continue
			}
			if done {
				logger.Info("invalidating obsolete replication slot \""+sl.Name+"\"", "detail", detail)
			} else {
				waiting = true // became active again: look once more
			}
		}
		if !waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

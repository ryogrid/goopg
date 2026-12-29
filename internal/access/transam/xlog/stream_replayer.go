// Continuous (streaming) WAL replay for standby servers.
//
// The crash-recovery path (ReplayRecords / ReplayFromDirWithMgr) is
// batch-oriented: it reads all records under pg_wal, finds the last
// checkpoint, and applies the tail in a single pass. That model
// works for the "open the data dir, replay, then start serving" boot
// flow but is wrong for streaming replication, where new records
// arrive indefinitely and must apply as soon as the writer has
// flushed them.
//
// `StreamReplayer` wraps the per-record `ApplyRecord` kernel and
// drives it from a `RecordIterator`. The standby's main loop wires
// it up alongside the walreceiver: walreceiver Append's into the
// local WAL writer, the iterator wakes on the writer's flush
// subscription, and `StreamReplayer.Run` applies each record
// one-at-a-time. Apply is idempotent via `pd_lsn` so restart-resume
// never needs a separate apply cursor — we always start the
// iterator at the writer's WrittenLSN at boot time and the
// previously-applied tail is silently skipped.
//
// See docs/design/0005-0002-standby-recovery-and-replay.md.
package xlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// StreamReplayer is the standby-side continuous-replay driver.
// Construct via `NewStreamReplayer`, then call `Run(ctx, iter)` from
// a goroutine. `ApplyLSN()` is safe to call concurrently and returns
// the LSN of the last record successfully applied (or the
// constructor-supplied baseline when no records have been applied
// yet).
type StreamReplayer struct {
	atTarget atomic.Bool
	minDir   string // SetMinRecoveryPointDir
	onXid    func(xid storage.TransactionID)
	mgr *storage.Manager

	// onXactReplay is an optional hook called for every commit/abort
	// record the replayer processes. The first argument is the
	// transaction's XID; the second is true for commit, false for
	// abort. Used by the standby to advance the local MVCC manager's
	// nextXID so replayed tuples become visible to queries.
	onXactReplay func(xid storage.TransactionID, committed bool)
	// onPrepareReplay / onPreparedFinish: two-phase replay (PrepareRedoAdd /
	// PrepareRedoRemove). M0149-0015b.
	onPrepareReplay  func(endLSN uint64, state []byte)
	onPreparedFinish func(xid storage.TransactionID)
	// onCatalogReplay / catalogXIDs: the live catalog refresh (M0149-0010a).
	onCatalogReplay func()
	onInplaceReplay func(tag storage.BufferTag, line uint16)
	// onApplied runs after each record is applied (SetAppliedHook).
	onApplied func()
	// onStatsDropReplay: pgstat_execute_transactional_drops (M0149-0032c).
	onStatsDropReplay func(items []transam.XactStatsItem)
	onNextOIDReplay func(next uint32)
	// onRelDropReplay: DropRelationFiles' buffer drop (M0149-0032c).
	onRelDropReplay  func(rel storage.RelFileNode)
	onSeqReplay      func(rel storage.RelFileNode) // M0149-0077a
	history          *DecodingHistory
	catalogXIDs      map[uint32]struct{}
	catalogKnownFrom storage.TransactionID // see SetCatalogReplayHook
	// standbyLocks: hot-standby AccessExclusiveLock replay (M0149-0031a).
	standbyLocks StandbyLockHooks
	// onSnapshotConflict: ResolveRecoveryConflictWithSnapshot (M0149-0031a).
	// isCatalog is the record's isCatalogRel (M0149-0039).
	onSnapshotConflict func(ctx context.Context, horizon, dbOid uint32, isCatalog bool)
	// onParameterChange: xlog_redo's XLOG_PARAMETER_CHANGE, before the
	// control file is updated; walLevel is the primary's new wal_level
	// (RS_INVAL_WAL_LEVEL invalidation, M0149-0039).
	onParameterChange func(ctx context.Context, walLevel uint32)
	backupStart       uint64
	onBackupEnd       func(end uint64) error
	// onCleanupLock: LockBufferForCleanup's wait in hot standby
	// (ResolveRecoveryConflictWithBufferPin, M0149-0031c).
	onCleanupLock func(ctx context.Context, tag storage.BufferTag)
	// Recovery pause / apply delay (stream_replayer_pause.go). M0149-0013.
	applyDelay       atomic.Pointer[func() time.Duration]
	pauseState       atomic.Int32
	promoteTriggered atomic.Bool
	// target is the recovery target (stream_replayer_target.go), set before
	// Run. M0149-0023b.
	target *ReplayTarget

	mu       sync.Mutex
	applyLSN uint64
	// applyFeedback: see ApplyFeedback.
	applyFeedback chan struct{}
	// lastStart is the StartLSN of the record that set applyLSN (0 before
	// any): promotion resumes WAL after it with xl_prev naming it.
	lastStart uint64
	records   uint64
	applied   uint64
	// iter is the iterator the current Run call is draining. Held so
	// observers outside the replay goroutine (the promotion drain)
	// can ask whether replay has reached end-of-WAL. nil before the
	// first Run.
	iter *RecordIterator
	// lastCheckpoint is the last checkpoint record replay applied, the
	// restartpoint candidate (see ReplayedCheckpoint); hasCheckpoint is
	// false before the first.
	lastCheckpoint ReplayedCheckpoint
	hasCheckpoint  bool
}

// ReplayedCheckpoint is the last checkpoint record a standby replayed: PG's
// XLogCtl->lastCheckPointRecPtr / lastCheckPointEndPtr / lastCheckPoint,
// which RecoveryRestartPoint (xlog.c) records for every replayed
// XLOG_CHECKPOINT_ONLINE/SHUTDOWN and CreateRestartPoint later adopts into
// pg_control (M0122-0013).
type ReplayedCheckpoint struct {
	// StartLSN is the record's internal 1-based start (PG's ReadRecPtr is
	// StartLSN-1); EndLSN is PG's EndRecPtr.
	StartLSN uint64
	EndLSN   uint64
	// Fields and Time are the record's decoded CheckPoint struct.
	Fields CheckPointFields
	Time   int64
}

// LastCheckpoint returns the last checkpoint record replay applied; ok is
// false before the first.
func (sr *StreamReplayer) LastCheckpoint() (ReplayedCheckpoint, bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.lastCheckpoint, sr.hasCheckpoint
}

// NewStreamReplayer constructs a replayer rooted at `mgr`.
// `baselineLSN` seeds the initial `ApplyLSN()` reading; pass the
// local WAL writer's `WrittenLSN()` at boot so observers see a
// monotone progression even before the first record arrives.
func NewStreamReplayer(mgr *storage.Manager, baselineLSN uint64) *StreamReplayer {
	if mgr == nil {
		panic("wal: NewStreamReplayer: nil storage manager")
	}
	return &StreamReplayer{mgr: mgr, applyLSN: baselineLSN, applyFeedback: make(chan struct{}, 1)}
}

// SetXactReplayHook installs a callback that is invoked for every
// commit or abort record the replayer encounters. fn(xid, true)
// signals a commit; fn(xid, false) signals an abort. The typical
// standby use-case wires this to mvcc.Manager.ReplayXactCommit /
// ReplayXactAbort so queries on the standby see replayed tuples as
// committed (xmin < snap.Xmax) rather than as "future" XIDs.
// Must be called before Run.
func (sr *StreamReplayer) SetXactReplayHook(fn func(xid storage.TransactionID, committed bool)) {
	sr.onXactReplay = fn
}

// SetXidReplayHook installs fn to get the transaction of each record that has
// one, before the record is applied (AdvanceNextFullTransactionIdPastXid).
func (sr *StreamReplayer) SetXidReplayHook(fn func(xid storage.TransactionID)) { sr.onXid = fn }

// SetTwoPhaseReplayHooks installs the two-phase replay callbacks: prepare
// is called with each XLOG_XACT_PREPARE record's end LSN and state buffer
// (xact_redo's PrepareRedoAdd), finish with the xid each COMMIT/ABORT
// PREPARED record finishes (PrepareRedoRemove). Must be called before Run.
func (sr *StreamReplayer) SetTwoPhaseReplayHooks(prepare func(endLSN uint64, state []byte), finish func(xid storage.TransactionID)) {
	sr.onPrepareReplay = prepare
	sr.onPreparedFinish = finish
}

// SetInplaceReplayHook installs fn, called after an XLOG_HEAP_INPLACE record of
// pg_class changed the tuple at line: no commit follows, whose
// refresh would find it. Must be called before Run.
func (sr *StreamReplayer) SetInplaceReplayHook(fn func(tag storage.BufferTag, line uint16)) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.onInplaceReplay = fn
}

func (sr *StreamReplayer) noteInplace(rec Record) {
	x := rec.XLog
	if sr.onInplaceReplay == nil || x == nil || x.Header.Rmid != RmgrHeap || x.Header.Info&xlogHeapOpMask != xlogHeapInplace || len(x.MainData) < 2 {
		return
	}
	if b, ok := xlogBlockRefByID(x, 0); ok && b.Rel.RelOid == catalog.RelationRelationId {
		sr.onInplaceReplay(storage.BufferTag{Rel: b.Rel, Block: b.Block}, binary.LittleEndian.Uint16(x.MainData))
	}
}

// SetDecodingHistory gives h the former definitions that the primary stored.
func (sr *StreamReplayer) SetDecodingHistory(h *DecodingHistory) { sr.history = h }

// SetSequenceReplayHook installs fn, called after an XLOG_SEQ_LOG record
// rebuilt the page of sequence relation rel (seq_redo), so the server's
// sequence state follows the replayed page. M0149-0077a.
func (sr *StreamReplayer) SetSequenceReplayHook(fn func(rel storage.RelFileNode)) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.onSeqReplay = fn
}

// SetStatsDropReplayHook installs fn, called with the dropped-stats items
// (XACT_XINFO_HAS_DROPPED_STATS) of every replayed commit, abort, COMMIT
// PREPARED or ABORT PREPARED record that carries any: xact_redo_commit /
// xact_redo_abort → pgstat_execute_transactional_drops. Must be called
// before Run. M0149-0032c.
func (sr *StreamReplayer) SetStatsDropReplayHook(fn func(items []transam.XactStatsItem)) {
	sr.onStatsDropReplay = fn
}

// SetNextOIDReplayHook installs fn, called with the value of each replayed
// XLOG_NEXTOID record. Must be called before Run.
func (sr *StreamReplayer) SetNextOIDReplayHook(fn func(next uint32)) { sr.onNextOIDReplay = fn }

// SetRelDropReplayHook installs fn, called for every fork of each relation
// a replayed commit or abort record drops (XACT_XINFO_HAS_RELFILELOCATORS)
// before its files are removed: DropRelationFiles → smgrdounlinkall drops
// the relation's buffers (DropRelationsAllBuffers) before unlinking, so a
// page a hot-standby read dirtied (hint bits) is never written back to a
// removed — or since reused — relfilenode. Must be called before Run.
// M0149-0032c.
func (sr *StreamReplayer) SetRelDropReplayHook(fn func(rel storage.RelFileNode)) {
	sr.onRelDropReplay = fn
}

// StandbyLockHooks are the hot-standby lock replay callbacks (standby.c):
// Acquire is StandbyAcquireAccessExclusiveLock for each lock of a replayed
// XLOG_STANDBY_LOCK — it returns once the lock is held, having resolved any
// conflict with the standby's sessions (ResolveRecoveryConflictWithLock);
// Release is StandbyReleaseLockTree for a replayed commit or abort.
// M0149-0031a.
type StandbyLockHooks struct {
	Acquire func(ctx context.Context, lock StandbyLock)
	Release func(xid storage.TransactionID, subxids []storage.TransactionID)
}

// SetStandbyLockHooks installs the hot-standby lock replay callbacks.
func (sr *StreamReplayer) SetStandbyLockHooks(h StandbyLockHooks) {
	sr.standbyLocks = h
}

// SetSnapshotConflictHook installs fn, called before a record carrying a
// snapshotConflictHorizon is applied (SnapshotConflictOf); it returns once
// no standby backend's snapshot conflicts with the horizon any longer.
func (sr *StreamReplayer) SetSnapshotConflictHook(fn func(ctx context.Context, horizon, dbOid uint32, isCatalog bool)) {
	sr.onSnapshotConflict = fn
}

// SetBackupEndHook installs fn, called with the end of the XLOG_BACKUP_END
// record of the backup that began at start.
func (sr *StreamReplayer) SetBackupEndHook(start uint64, fn func(end uint64) error) {
	sr.backupStart, sr.onBackupEnd = start, fn
}

// SetParameterChangeHook installs fn, called with the replayed wal_level
// before an XLOG_PARAMETER_CHANGE record is applied. M0149-0039.
func (sr *StreamReplayer) SetParameterChangeHook(fn func(ctx context.Context, walLevel uint32)) {
	sr.onParameterChange = fn
}

// ParameterChangeWalLevelOf returns the wal_level an XLOG_PARAMETER_CHANGE
// record carries (xl_parameter_change.wal_level). M0149-0039.
func ParameterChangeWalLevelOf(rec Record) (uint32, bool) {
	x := rec.XLog
	if x == nil || x.Header.Rmid != RmgrXLog || x.Header.Info&XLRRmgrInfoMask != xlogXLogParameterChange || len(x.MainData) < 24 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(x.MainData[20:24]), true
}

// SetCleanupLockHook installs fn, called before a record whose redo takes a
// cleanup lock on a page (CleanupLockOf) is applied; it returns once no
// standby backend holds a pin on that page.
func (sr *StreamReplayer) SetCleanupLockHook(fn func(ctx context.Context, tag storage.BufferTag)) {
	sr.onCleanupLock = fn
}

// acquireStandbyLocks is standby_redo's XLOG_STANDBY_LOCK arm.
func (sr *StreamReplayer) acquireStandbyLocks(ctx context.Context, rec Record) {
	if sr.standbyLocks.Acquire == nil || rec.XLog == nil || rec.XLog.Header.Rmid != RmgrStandby ||
		rec.XLog.Header.Info&XLRRmgrInfoMask != xlogStandbyLock {
		return
	}
	locks, err := DecodeStandbyLocks(rec.XLog.MainData)
	if err != nil {
		return
	}
	for _, l := range locks {
		sr.standbyLocks.Acquire(ctx, l)
	}
}

// SetAppliedHook installs a callback that runs after a record's pages are
// written and before its effects become visible, to bring buffers that were
// pinned meanwhile up to date. Call it before Run. M0146-0161.
func (sr *StreamReplayer) SetAppliedHook(fn func()) { sr.onApplied = fn }

// SetCatalogReplayHook installs a callback invoked, after the replayed
// commit of a transaction that changed system catalogs. It is the standby's counterpart of the relcache
// invalidation PG's commit records carry (XACT_XINFO_HAS_INVALS): the hook
// refreshes the running standby's catalog so relations the primary created
// become visible without a restart. Must be called before Run. M0149-0010a.
//
// next is the next transaction ID at that time. The older transactions can have
// changed catalogs in WAL that this replayer does not see.
func (sr *StreamReplayer) SetCatalogReplayHook(next storage.TransactionID, fn func()) {
	sr.catalogKnownFrom = next
	sr.onCatalogReplay = fn
}

// dropReplayedRelBuffers runs the rel-drop hook for every fork of each
// relation an RM_XACT commit/abort record lists (the files dropXactRelFiles
// removes), with the tablespace mapped as dropXactRelFiles maps it.
func (sr *StreamReplayer) dropReplayedRelBuffers(rec Record) {
	if sr.onRelDropReplay == nil || rec.XLog == nil || rec.XLog.Header.Rmid != RmgrXact {
		return
	}
	switch rec.XLog.Header.Info & xlogXactOpMask {
	case xlogXactCommit, xlogXactAbort, xlogXactCommitPrepared, xlogXactAbortPrepared:
	default:
		return
	}
	parsed, err := ParseXactRecord(rec.XLog.Header.Info, rec.XLog.MainData)
	if err != nil {
		return
	}
	for _, l := range parsed.DroppedRels {
		rel := storage.RelFileNode{TblOid: l.SpcOid, DBOid: l.DbOid, RelOid: l.RelNumber}
		if rel.TblOid == pgDefaultTableSpaceOID || rel.TblOid == pgGlobalTableSpaceOID {
			rel.TblOid = 0
		}
		for fork := storage.ForkNumber(0); fork <= storage.InitFork; fork++ {
			rel.Fork = fork
			sr.onRelDropReplay(rel)
		}
	}
}

// noteCatalogBlocks remembers that the transaction of rec has changed a system
// catalog (relfilenode below FirstNormalObjectId). Key 0 is for records without
// a transaction: the next commit refreshes.
func (sr *StreamReplayer) noteCatalogBlocks(rec Record) {
	if sr.onCatalogReplay == nil || rec.XLog == nil {
		return
	}
	for _, b := range rec.XLog.Blocks {
		if b.Rel.RelOid != 0 && b.Rel.RelOid < 16384 {
			if sr.catalogXIDs == nil {
				sr.catalogXIDs = make(map[uint32]struct{})
			}
			sr.catalogXIDs[rec.XLog.Header.XID] = struct{}{}
			return
		}
	}
}

// changedCatalogs reports whether the transaction tree that rec ends has
// changed system catalogs, and forgets it.
func (sr *StreamReplayer) changedCatalogs(rec Record, xid storage.TransactionID, committed bool) bool {
	changed := sr.catalogKnownFrom != 0 && storage.XIDPrecedes(xid, sr.catalogKnownFrom)
	if rec.XLog != nil && rec.XLog.Header.Rmid == RmgrXact {
		if parsed, err := ParseXactRecord(rec.XLog.Header.Info, rec.XLog.MainData); err == nil {
			changed = changed || parsed.Xinfo&xactXinfoHasInvals != 0
		}
	}
	keys := []storage.TransactionID{xid}
	if committed {
		keys = append(keys, 0)
	}
	for _, x := range append(keys, replayedSubxacts(rec)...) {
		if _, ok := sr.catalogXIDs[uint32(x)]; ok {
			changed = true
			delete(sr.catalogXIDs, uint32(x))
		}
	}
	return changed && committed
}

// ApplyLSN returns the LSN of the most recently applied record (or
// the baseline supplied to NewStreamReplayer when no records have
// been applied yet).
func (sr *StreamReplayer) ApplyLSN() uint64 {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.applyLSN
}

// LastApplied returns the StartLSN and EndLSN of the last record applied;
// ok is false before the first. The end is PG's lastReplayedEndRecPtr, where
// a promotion's new timeline begins, and the start (0-based: start-1) is
// what the first record on it names as xl_prev.
func (sr *StreamReplayer) LastApplied() (start, end uint64, ok bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.lastStart, sr.applyLSN, sr.lastStart != 0
}

// AtEndOfWAL reports that replay has applied every complete record
// the local WAL writer holds and is parked waiting for bytes that
// have not arrived. Returns false before Run has started.
//
// The promotion drain uses this as its stop condition because
// ApplyLSN can never reach WrittenLSN when the received stream was
// cut mid-record — see RecordIterator.AtEndOfWAL for the full
// argument and its correctness precondition (the appender must be
// stopped first).
func (sr *StreamReplayer) AtEndOfWAL() bool {
	sr.mu.Lock()
	iter := sr.iter
	sr.mu.Unlock()
	if iter == nil {
		return false
	}
	return iter.AtEndOfWAL()
}

// Stats returns a snapshot of the replayer's progress counters: the
// total number of records observed (including markers) and the
// number that triggered a real page mutation.
func (sr *StreamReplayer) Stats() (records, applied uint64) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.records, sr.applied
}

// Run pulls records from `iter` and applies each one until the
// context is cancelled or the iterator returns io.EOF (the writer
// closed). Returns:
//   - nil when ctx is cancelled cleanly
//   - nil when the iterator hits io.EOF (writer closed or iterator
//     closed) — graceful end-of-stream is not an error
//   - the wrapped apply error on any per-record failure (the caller
//     decides whether to crash or retry; in v0 cmd/goopg start logs
//     and exits the standby because a divergence between primary
//     WAL and standby data files is unrecoverable without a fresh
//     base backup)
func (sr *StreamReplayer) Run(ctx context.Context, iter *RecordIterator) error {
	if iter == nil {
		return errors.New("wal: StreamReplayer.Run: nil iterator")
	}
	sr.mu.Lock()
	sr.iter = iter
	sr.mu.Unlock()
	groups, err := sr.groups(iter)
	if err != nil {
		return err
	}
	for {
		rec, target, err := groups.next(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			if errors.Is(err, io.EOF) || errors.Is(err, ErrClosed) {
				return nil
			}
			return fmt.Errorf("wal: stream replay read: %w", err)
		}
		if target != nil {
			sr.reachTarget(ctx, *target)
			return nil
		}
		if err := verifyOverwriteContrecord(rec); err != nil {
			return err
		}
		if sr.onXid != nil && rec.XLog != nil && rec.XLog.Header.XID != 0 {
			sr.onXid(storage.TransactionID(rec.XLog.Header.XID))
		}
		sr.dropReplayedRelBuffers(rec)
		sr.acquireStandbyLocks(ctx, rec)
		if sr.onSnapshotConflict != nil {
			if horizon, db, isCatalog, ok := SnapshotConflictOf(rec); ok {
				sr.onSnapshotConflict(ctx, horizon, db, isCatalog)
			}
		}
		// heap_xlog_prune_freeze resolves the snapshot conflict first, then
		// reads the page with a cleanup lock.
		if sr.onCleanupLock != nil {
			if tag, ok := CleanupLockOf(rec); ok {
				sr.onCleanupLock(ctx, tag)
			}
		}
		if sr.onBackupEnd != nil && IsBackupEnd(rec, sr.backupStart) {
			if err := sr.onBackupEnd(rec.EndLSN); err != nil {
				return err
			}
			sr.onBackupEnd = nil
		}
		if sr.onParameterChange != nil {
			if lvl, ok := ParameterChangeWalLevelOf(rec); ok {
				sr.onParameterChange(ctx, lvl)
			}
		}
		applied, err := ApplyRecord(sr.mgr, rec)
		if err != nil {
			return fmt.Errorf("wal: stream replay record lsn[%d,%d]: %w", rec.StartLSN, rec.EndLSN, err)
		}
		if sr.onApplied != nil {
			sr.onApplied()
		}
		// Notify the standby MVCC manager about commit/abort so that
		// replayed tuples become visible to queries (standby hot-read
		// visibility). The hook is called outside the replayer's mutex
		// because the mvcc.Manager has its own lock; holding both would
		// risk a deadlock with concurrent snapshot takers.
		sr.noteCatalogBlocks(rec)
		sr.noteInplace(rec)
		if err := sr.history.Replayed(rec); err != nil {
			return err
		}
		if sr.onSeqReplay != nil && rec.XLog != nil && rec.XLog.Header.Rmid == RmgrSeq &&
			rec.XLog.Header.Info&XLRRmgrInfoMask == xlogSeqLog {
			if b, ok := xlogBlockRefByID(rec.XLog, 0); ok {
				sr.onSeqReplay(b.Rel)
			}
		}
		if sr.onNextOIDReplay != nil && rec.XLog != nil && rec.XLog.Header.Rmid == RmgrXLog &&
			rec.XLog.Header.Info&XLRRmgrInfoMask == xlogXLogNextOid {
			if next, err := DecodeXLogNextOid(rec.XLog.MainData); err == nil {
				sr.onNextOIDReplay(next)
			}
		}
		finishesPrepared := false
		if rec.XLog != nil && rec.XLog.Header.Rmid == RmgrXact {
			switch rec.XLog.Header.Info & xlogXactOpMask {
			case xlogXactPrepare:
				if sr.onPrepareReplay != nil {
					sr.onPrepareReplay(rec.EndLSN, append([]byte(nil), rec.XLog.MainData...))
				}
			case xlogXactCommitPrepared, xlogXactAbortPrepared:
				finishesPrepared = true
			}
		}
		applyFeedback := false
		if xid, committed, ok := replayedXactInfo(rec); ok {
			applyFeedback = committed && wantsApplyFeedback(rec)
			if sr.onXactReplay != nil {
				// xact_redo_commit / xact_redo_abort mark the whole
				// transaction tree: the record's subtransactions first, then
				// the top-level xid (TransactionIdCommitTree). M0149-0010a.
				for _, sub := range replayedSubxacts(rec) {
					sr.onXactReplay(sub, committed)
				}
				sr.onXactReplay(xid, committed)
			}
			if sr.changedCatalogs(rec, xid, committed) && sr.onCatalogReplay != nil {
				sr.onCatalogReplay()
			}
			// xact_redo_commit / xact_redo_abort: StandbyReleaseLockTree
			// once the transaction tree is marked (M0149-0031a) and the
			// catalog has its changes: who waited for the lock looks there.
			if sr.standbyLocks.Release != nil {
				sr.standbyLocks.Release(xid, replayedSubxacts(rec))
			}
			if finishesPrepared && sr.onPreparedFinish != nil {
				sr.onPreparedFinish(xid)
			}
			if sr.onStatsDropReplay != nil && rec.XLog != nil && rec.XLog.Header.Rmid == RmgrXact {
				if parsed, err := ParseXactRecord(rec.XLog.Header.Info, rec.XLog.MainData); err == nil && len(parsed.DroppedStats) > 0 {
					sr.onStatsDropReplay(parsed.DroppedStats)
				}
			}
		}
		// RecoveryRestartPoint (xlog.c): remember the checkpoint for the
		// checkpointer's next restartpoint. A legacy 1-byte marker carries
		// no CheckPoint struct and is not a restartpoint candidate.
		var cpRec ReplayedCheckpoint
		cpOK := false
		if isCheckpointRecord(rec) {
			if f, t, ok := decodeCheckPointStruct(checkpointStructOf(rec)); ok {
				cpRec, cpOK = ReplayedCheckpoint{StartLSN: rec.StartLSN, EndLSN: rec.EndLSN, Fields: f, Time: t}, true
			}
		}
		sr.mu.Lock()
		if cpOK {
			sr.lastCheckpoint, sr.hasCheckpoint = cpRec, true
		}
		sr.records++
		if applied {
			sr.applied++
		}
		// lastReplayedEndRecPtr, so pg_last_wal_replay_lsn() reaches what
		// pg_switch_wal() returned on the primary without waiting for the
		// next segment (M0149-0019a).
		end := endOfRecord(rec, iter.segSize)
		if end > sr.applyLSN {
			sr.applyLSN = end
			sr.lastStart = rec.StartLSN
		}
		sr.mu.Unlock()
		// WalRcvForceReply, after lastReplayedEndRecPtr has moved.
		if applyFeedback {
			select {
			case sr.applyFeedback <- struct{}{}:
			default:
			}
		}
		// recoveryStopsAfter: the target ends replay after this record.
		if ev, stop := sr.targetAfter(rec); stop {
			sr.reachTarget(ctx, ev)
			return nil
		}
	}
}

// ApplyFeedback receives a value once a commit whose committer waits for its
// replay (XACT_COMPLETION_APPLY_FEEDBACK) is in ApplyLSN: walrcv->force_reply.
func (sr *StreamReplayer) ApplyFeedback() <-chan struct{} { return sr.applyFeedback }

// wantsApplyFeedback is XactCompletionApplyFeedback(xinfo).
func wantsApplyFeedback(rec Record) bool {
	if rec.XLog == nil || rec.XLog.Header.Info&xlogXactHasInfo == 0 || len(rec.XLog.MainData) < 12 {
		return false
	}
	// xl_xact_xinfo follows xact_time.
	return binary.LittleEndian.Uint32(rec.XLog.MainData[8:])&xactCompletionApplyFeedback != 0
}

func replayedXactInfo(rec Record) (storage.TransactionID, bool, bool) {
	if len(rec.Payload) > 0 {
		switch rec.Payload[0] {
		case RecordKindXactCommit:
			xid, err := DecodeXactMarker(rec.Payload)
			return xid, true, err == nil
		case RecordKindXactAbort:
			xid, err := DecodeXactMarker(rec.Payload)
			return xid, false, err == nil
		}
	}
	if rec.XLog == nil || rec.XLog.Header.Rmid != RmgrXact {
		return 0, false, false
	}
	switch rec.XLog.Header.Info & xlogXactOpMask {
	case xlogXactCommit:
		return storage.TransactionID(rec.XLog.Header.XID), true, true
	case xlogXactAbort:
		return storage.TransactionID(rec.XLog.Header.XID), false, true
	case xlogXactCommitPrepared, xlogXactAbortPrepared:
		// The finished transaction is the record's twophase xid, not the
		// header xid of the backend that ran COMMIT/ROLLBACK PREPARED.
		// M0149-0012.
		parsed, err := ParseXactRecord(rec.XLog.Header.Info, rec.XLog.MainData)
		if err != nil || parsed.TwophaseXid == 0 {
			return 0, false, false
		}
		return storage.TransactionID(parsed.TwophaseXid), rec.XLog.Header.Info&xlogXactOpMask == xlogXactCommitPrepared, true
	default:
		return 0, false, false
	}
}

// replayedSubxacts returns the subtransaction xids a PG commit or abort record
// lists (XACT_XINFO_HAS_SUBXACTS), or nil.
func replayedSubxacts(rec Record) []storage.TransactionID {
	if rec.XLog == nil || rec.XLog.Header.Rmid != RmgrXact {
		return nil
	}
	parsed, err := ParseXactRecord(rec.XLog.Header.Info, rec.XLog.MainData)
	if err != nil || len(parsed.Subxacts) == 0 {
		return nil
	}
	out := make([]storage.TransactionID, len(parsed.Subxacts))
	for i, x := range parsed.Subxacts {
		out[i] = storage.TransactionID(x)
	}
	return out
}

// SnapshotConflictOf returns the snapshotConflictHorizon a redo routine hands
// ResolveRecoveryConflictWithSnapshot before it applies rec, the database of
// the relation it touches, and the record's isCatalogRel (a catalog or
// user_catalog_table relation, whose conflicts also invalidate logical slots):
// XLOG_HEAP2_PRUNE_* with XLHP_HAS_CONFLICT_HORIZON (heap_xlog_prune_freeze),
// XLOG_HEAP2_VISIBLE (heap_xlog_visible) and XLOG_BTREE_DELETE
// (btree_xlog_delete). ok is false for other records and for an invalid
// horizon (no conflict). M0149-0031a; isCatalogRel and btree delete
// M0149-0039.
func SnapshotConflictOf(rec Record) (horizon, dbOid uint32, isCatalog, ok bool) {
	x := rec.XLog
	if x == nil {
		return 0, 0, false, false
	}
	le := binary.LittleEndian
	switch x.Header.Rmid {
	case RmgrHeap2:
		switch x.Header.Info & XLRRmgrInfoMask & xlogHeapOpMask {
		case xlogHeap2PruneOnAccess, xlogHeap2PruneVacuumScan, xlogHeap2PruneVacuumClean:
			if len(x.MainData) < sizeOfXLogHeapPruneData+4 || x.MainData[1]&xlhpHasConflictHorizon == 0 {
				return 0, 0, false, false
			}
			horizon = le.Uint32(x.MainData[sizeOfXLogHeapPruneData:])
			isCatalog = x.MainData[1]&xlhpIsCatalogRel != 0
		case xlogHeap2Visible:
			if len(x.MainData) < 4 {
				return 0, 0, false, false
			}
			horizon = le.Uint32(x.MainData)
			isCatalog = len(x.MainData) > 4 && x.MainData[4]&xlogVisibilitymapXLogCatalogRel != 0
		default:
			return 0, 0, false, false
		}
	case RmgrBtree:
		if x.Header.Info&XLRRmgrInfoMask != xlogBtreeDelete {
			return 0, 0, false, false
		}
		// xl_btree_delete: snapshotConflictHorizon(4) ndeleted(2)
		// nupdated(2) isCatalogRel(1).
		if len(x.MainData) < 9 {
			return 0, 0, false, false
		}
		horizon = le.Uint32(x.MainData)
		isCatalog = x.MainData[8] != 0
	default:
		return 0, 0, false, false
	}
	if horizon == 0 {
		return 0, 0, false, false
	}
	b, found := xlogBlockRefByID(x, 0)
	if !found {
		return 0, 0, false, false
	}
	return horizon, b.Rel.DBOid, isCatalog, true
}

// CleanupLockOf returns the page a record's redo reads with a cleanup lock
// (XLogReadBufferForRedoExtended with get_cleanup_lock): block 0 of an
// XLOG_HEAP2_PRUNE_* record carrying XLHP_CLEANUP_LOCK
// (heap_xlog_prune_freeze). M0149-0031c.
func CleanupLockOf(rec Record) (storage.BufferTag, bool) {
	x := rec.XLog
	if x == nil || x.Header.Rmid != RmgrHeap2 {
		return storage.BufferTag{}, false
	}
	switch x.Header.Info & XLRRmgrInfoMask & xlogHeapOpMask {
	case xlogHeap2PruneOnAccess, xlogHeap2PruneVacuumScan, xlogHeap2PruneVacuumClean:
	default:
		return storage.BufferTag{}, false
	}
	if len(x.MainData) < sizeOfXLogHeapPruneData || x.MainData[1]&xlhpCleanupLock == 0 {
		return storage.BufferTag{}, false
	}
	b, ok := xlogBlockRefByID(x, 0)
	if !ok {
		return storage.BufferTag{}, false
	}
	return storage.BufferTag{Rel: b.Rel, Block: b.Block}, true
}

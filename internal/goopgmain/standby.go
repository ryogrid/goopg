// Standby-mode lifecycle: launches the walreceiver + continuous-replay
// pair on top of `initdb.Runtime`, then exposes a `Promote` method
// that drains pending replay, removes `standby.signal`, and switches
// the runtime back to primary mode.
//
// All goroutine wiring lives here so `runStart` only deals with one
// handle (`*standbyController`). The control-plane PROMOTE command
// calls into `Promote(ctx)`; clean shutdown calls into `Close()`.
//
// See docs/design/0005-0005-promotion.md.

package goopgmain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/postmaster"
	"github.com/goopg/goopg/internal/replication"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

// drainPollInterval is how often Promote checks the replayer's
// ApplyLSN against the WAL writer's WrittenLSN while waiting for
// in-flight records to land. 10ms is short enough that promotion
// feels instant on an idle standby and doesn't hot-loop on a busy
// one (the replayer wakes on writer flush events; the poll just
// observes the result).
const drainPollInterval = 10 * time.Millisecond

// drainTimeout caps how long Promote will wait for the replayer to
// catch up. Five seconds is generous: the receiver context has
// already been cancelled, so no new records can land — we're only
// waiting for the replayer to apply the records the receiver had
// already written. Longer than this means a real apply problem
// (corrupt page, OOM, etc.) and surfacing the error is better than
// hanging the operator's `goopg promote` indefinitely.
const drainTimeout = 5 * time.Second

// promoteSignalPollInterval is how often the standby checks for the
// presence of `<datadir>/promote`. 250 ms matches PG's
// `min_recovery_apply_delay` granularity; faster is wasted poll
// traffic on idle standbys, slower makes M0102 E2E tests sluggish.
const promoteSignalPollInterval = 250 * time.Millisecond

// standbyController owns the receiver + replayer goroutines for the
// lifetime of a standby-mode goopg start. It exposes Promote (drains
// and switches to primary) and Close (cancels both goroutines and
// waits for them to exit).
type standbyController struct {
	rt     *initdb.Runtime
	logger *slog.Logger
	// recoveryEndCommand reads recovery_end_command (PGC_SIGHUP) at
	// promotion time; nil reads as empty (M0122-0013).
	recoveryEndCommand func() string
	// restoreCommand reads restore_command (PGC_SIGHUP): promotion probes
	// the archive for timelines a sibling already took (M0149-0018c).
	restoreCommand func() string
	// archiveEnd is set if the server has only paused at the target of an
	// archive recovery (recovery.signal). stopped is the target that recovery
	// ended at.
	archiveEnd *archiveRecoveryEnd
	stopped    atomic.Pointer[xlog.StopEval]
	// wired is closed when the server has the hooks below. A promotion waits
	// for it. nil: no server.
	wired <-chan struct{}
	// fixedTimeline: recovery_target_timeline is not 'latest', so a newer
	// timeline in pg_wal was not followed.
	fixedTimeline bool

	receiverCancel context.CancelFunc
	receiverDone   chan struct{}
	replayerCancel context.CancelFunc
	replayerDone   chan struct{}
	replayer       *xlog.StreamReplayer

	// consistentAt is the replay position at which recovery becomes
	// consistent (CheckRecoveryConsistency: minRecoveryPoint, raised to the
	// checkpoint's redo as InitWalRecovery does, and backupEndPoint), as a
	// PG position; consistent latches once replay has passed it.
	// backupEndRequired waits for the backup's XLOG_BACKUP_END record, which
	// raises consistentAt.
	consistentAt      atomic.Uint64
	backupEndRequired atomic.Bool
	consistent        atomic.Bool

	// signalCancel cancels the promote signal file poller goroutine.
	// Close cancels it explicitly; a successful Promote also
	// returns from the watcher loop on its own.
	signalCancel context.CancelFunc
	signalDone   chan struct{}

	// promoting guards against concurrent or repeated PROMOTE
	// commands. A second invocation after a successful promote is
	// a no-op that returns nil; one already in flight returns an
	// "already promoting" error so the operator notices. A promote
	// that FAILED clears the flag again — promotion is retryable,
	// which is what promoteSignalWatcher's "re-create the file to
	// retry" contract assumes (review/260831-2 CM-1).
	promoting  atomic.Bool
	promoteErr atomic.Pointer[error]
	promoted   atomic.Bool
	// promoteTriggered: Promote was called (PromoteIsTriggered). M0149-0013.
	promoteTriggered atomic.Bool
	// onRecoveredPrepared hands the prepared transactions restored at
	// promotion to the running server (Server.AddRecoveredPrepared).
	onRecoveredPrepared atomic.Pointer[func([]initdb.RecoveredPrepared)]
	// onDatabaseConflict is the running server's
	// ResolveRecoveryConflictWithDatabase (M0149-0031a); nil until the
	// server exists, when no backend can be connected yet.
	onDatabaseConflict atomic.Pointer[func(uint32)]
	// onSignalConflict is the running server's SignalRecoveryConflict:
	// replay cancels a backend that blocks it (M0149-0031a).
	onSignalConflict atomic.Pointer[func(pid uint32, reason catalog.RecoveryConflictReason) bool]
	// onSnapshotConflict is the running server's
	// ResolveRecoveryConflictWithSnapshot (M0149-0031a).
	onSnapshotConflict atomic.Pointer[func(ctx context.Context, horizon, dbOid uint32, isCatalog bool, limit time.Time)]
	// onParameterChange is the running server's
	// InvalidateSlotsForWalLevel (M0149-0039).
	onParameterChange atomic.Pointer[func(ctx context.Context, walLevel uint32)]
	// onBufferPinConflict is the running server's
	// ResolveRecoveryConflictWithBufferPin (M0149-0031c).
	onBufferPinConflict atomic.Pointer[func(ctx context.Context, tag storage.BufferTag, limit time.Time, deadlockTimeout time.Duration)]
	// onTablespaceConflict is the running server's
	// ResolveRecoveryConflictWithTablespace (M0149-0031d).
	onTablespaceConflict atomic.Pointer[func(spcOid uint32, limit time.Time)]

	// lastReceived is the highest WAL position a walreceiver reported. PG's
	// pg_last_wal_receive_lsn keeps answering WalRcv->flushedUpto after the
	// walreceiver exits (promotion, a reconnect); goopg's receiver registry
	// forgets a stopped receiver, so recoveryLSNs remembers it here.
	lastReceived atomic.Uint64

	// walLevel is the wal_level enum (minimal 0, replica 1, logical 2)
	// XLOG_END_OF_RECOVERY records.
	walLevel int32
}

// walLevelEnum maps a wal_level setting to its enum value (WalLevel,
// access/xlog.h).
func walLevelEnum(s string) int32 {
	switch s {
	case "minimal":
		return 0
	case "logical":
		return 2
	}
	return 1
}

// endOfLog is where the promoted timeline begins — PG's EndOfLog — and
// the 0-based start of the record before it, the first new record's
// xl_prev. It is the end of the last record replay applied. With none
// applied it is the replayer's baseline, the end of the WAL the writer
// opened with, whose prev the writer's tracker still holds (walreceiver
// appends never move it).
func (sc *standbyController) endOfLog() (end, prev uint64) {
	if sc.replayer != nil {
		if start, e, ok := sc.replayer.LastApplied(); ok {
			return e, start - 1
		}
	}
	if sc.rt.WAL == nil {
		return 0, 0
	}
	_, prev = sc.rt.WAL.InsertPosition()
	if sc.replayer != nil {
		return sc.replayer.ApplyLSN(), prev
	}
	return sc.rt.WAL.WrittenLSN(), prev
}

// recoveryLSNs reports pg_last_wal_receive_lsn's and pg_last_wal_replay_lsn's
// positions: the WAL received from the primary, and the end of the last
// record replayed (StreamReplayer.ApplyLSN, PG's lastReplayedEndRecPtr).
func (sc *standbyController) recoveryLSNs() (receive, replay uint64) {
	if st, ok := sc.rt.WalReceivers.Snapshot(); ok {
		for {
			prev := sc.lastReceived.Load()
			if st.ReceivedLSN <= prev || sc.lastReceived.CompareAndSwap(prev, st.ReceivedLSN) {
				break
			}
		}
	}
	if sc.replayer != nil {
		replay = sc.replayer.ApplyLSN()
	}
	return sc.lastReceived.Load(), replay
}

// startStandby launches the receiver + replayer goroutines and
// returns a controller. parent is the top-level server context;
// cancelling it (e.g. SIGTERM) tears down both goroutines via
// Close. registry supplies the GUC values the receiver needs
// (`primary_conninfo` and friends).
func startStandby(parent context.Context, rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger) *standbyController {
	return startWiredStandby(parent, rt, registry, logger, nil)
}

func startWiredStandby(parent context.Context, rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger, wired <-chan struct{}) *standbyController {
	rcvCtx, rcvCancel := context.WithCancel(parent)
	rplCtx, rplCancel := context.WithCancel(parent)
	sigCtx, sigCancel := context.WithCancel(parent)

	rcvDone := make(chan struct{})
	rplDone := make(chan struct{})
	sigDone := make(chan struct{})

	// read_backup_label (InitWalRecovery) for a standby: recovery starts at
	// the label's redo, not pg_control's checkpoint, which a low-level
	// backup copies last. With an empty pg_wal the writer — and with it the
	// archive feeder and the replayer — would start at 0 (M0149-0021a).
	startStandbyFromBackupLabel(rt, logger)

	// M0149-0012: hot-standby snapshots see a primary transaction only once
	// its replayed commit has stamped the commit log.
	if rt.TxnMgr != nil {
		rt.TxnMgr.SetInRecovery(true)
	}
	// M0149-0023b: a recovery target stops continuous replay there, and
	// recovery_target_action decides what follows (PerformWalRecovery).
	var scRef atomic.Pointer[standbyController]
	// Replay moves the point in pg_control.
	consistentAt, backupEndRequired := recoveryConsistencyPoint(rt.DataDir)
	replayer := startStandbyReplayer(rplCtx, rplDone, rt, logger, standbyRecoveryTarget(registry, logger, &scRef), func(sr *xlog.StreamReplayer) {
		cd, err := control.ReadControlFile(rt.DataDir)
		if err != nil || cd == nil || cd.BackupStartPoint == 0 {
			return
		}
		sr.SetBackupEndHook(cd.BackupStartPoint, func(end uint64) error {
			for scRef.Load() == nil { // it has read pg_control then
				time.Sleep(time.Millisecond)
			}
			return scRef.Load().backupEnd(end)
		})
	})
	// M0149-0031a: XLOG_STANDBY_LOCK replay takes the primary transaction's
	// AccessExclusiveLocks; a session holding a conflicting lock is cancelled
	// once max_standby_streaming_delay has passed.
	replayer.SetStandbyLockHooks(xlog.StandbyLockHooks{
		Acquire: func(ctx context.Context, l xlog.StandbyLock) {
			// Already processed? (StandbyAcquireAccessExclusiveLock)
			if rt.TxnMgr != nil && rt.TxnMgr.TransactionFinished(storage.TransactionID(l.Xid)) {
				return
			}
			executor.StandbyAcquireAccessExclusiveLock(ctx, l.Xid, l.DbOid, l.RelOid,
				standbyLimitTime(registry), func(pid uint32) {
					if sc := scRef.Load(); sc != nil {
						if fn := sc.onSignalConflict.Load(); fn != nil {
							(*fn)(pid, catalog.RecoveryConflictLock)
						}
					}
				})
		},
		Release: func(xid storage.TransactionID, subxids []storage.TransactionID) {
			subs := make([]uint32, len(subxids))
			for i, x := range subxids {
				subs[i] = uint32(x)
			}
			executor.StandbyReleaseLockTree(uint32(xid), subs)
		},
	})
	// M0149-0031a: a record carrying a snapshotConflictHorizon first
	// resolves the conflict with standby snapshots that may need the row
	// versions it removes.
	replayer.SetSnapshotConflictHook(func(ctx context.Context, horizon, dbOid uint32, isCatalog bool) {
		if sc := scRef.Load(); sc != nil {
			if fn := sc.onSnapshotConflict.Load(); fn != nil {
				(*fn)(ctx, horizon, dbOid, isCatalog, standbyLimitTime(registry))
			}
		}
	})
	// M0149-0039: an XLOG_PARAMETER_CHANGE below wal_level logical
	// invalidates the standby's logical slots.
	replayer.SetParameterChangeHook(func(ctx context.Context, walLevel uint32) {
		if sc := scRef.Load(); sc != nil {
			if fn := sc.onParameterChange.Load(); fn != nil {
				(*fn)(ctx, walLevel)
			}
		}
	})
	// M0149-0031c: a record whose redo takes a cleanup lock waits for the
	// standby backends pinning the page.
	replayer.SetCleanupLockHook(func(ctx context.Context, tag storage.BufferTag) {
		if sc := scRef.Load(); sc != nil {
			if fn := sc.onBufferPinConflict.Load(); fn != nil {
				(*fn)(ctx, tag, standbyLimitTime(registry),
					time.Duration(intGUC(registry, "deadlock_timeout", 1000))*time.Millisecond)
			}
		}
	})
	// M0149-0013: recovery_min_apply_delay (SIGHUP; re-read per commit).
	replayer.SetApplyDelay(func() time.Duration {
		return time.Duration(intGUC(registry, "recovery_min_apply_delay", 0)) * time.Millisecond
	})
	// Recovery flushes become restartpoints: the checkpointer adopts the
	// last checkpoint record replay applied into pg_control
	// (CreateRestartPoint), so a restarted standby replays from there.
	if rt.Checkpointer != nil && replayer != nil {
		rt.Checkpointer.SetRestartPointSource(replayer.LastCheckpoint)
		// The max_wal_size trigger requests restartpoints by the replayed
		// WAL, as PG's XLogPageRead does, not by the received WAL.
		rt.Checkpointer.SetReplayPositionSource(replayer.ApplyLSN)
	}
	var systemID uint64
	var rcvWALDir string
	if rt.DataDir != "" {
		systemID, _ = initdb.LoadOrCreateSystemID(rt.DataDir)
		rcvWALDir = walDirFor(rt)
	}
	// Without primary_conninfo, a standby with restore_command takes its
	// WAL from the archive instead (M0149-0018b).
	if rt.ReachedTarget != nil {
		close(rcvDone) // no more WAL is needed
	} else if stringGUC(registry, "primary_conninfo", "") == "" && stringGUC(registry, "restore_command", "") != "" {
		go runArchiveThenStream(rcvCtx, rcvDone, rt, registry, logger, replayer, systemID, rcvWALDir)
	} else {
		startWalReceiverForStandby(rcvCtx, rcvDone, rt, registry, logger, replayer, systemID, rcvWALDir)
	}
	// The slot sync worker runs while the server is a hot standby; the
	// receiver context ends at promotion (ShutDownSlotSync). M0149-0038.
	if rt.Slots != nil {
		syncCfg := standbySlotSyncConfig(rt, registry, logger, &scRef)
		go replication.RunSlotSyncLauncher(rcvCtx, syncCfg)
		// pg_sync_replication_slots() runs the same pass once (M0149-0072b).
		executor.SyncReplicationSlotsFunc = func(ctx context.Context) error {
			return replication.SyncReplicationSlotsOnce(ctx, syncCfg)
		}
	}

	sc := &standbyController{
		wired:              wired,
		fixedTimeline:      recoveryTargetTimeline(registry).Goal != xlog.TargetTimelineLatest,
		rt:                 rt,
		logger:             logger,
		recoveryEndCommand: func() string { return stringGUC(registry, "recovery_end_command", "") },
		restoreCommand:     func() string { return stringGUC(registry, "restore_command", "") },
		receiverCancel:     rcvCancel,
		receiverDone:       rcvDone,
		replayerCancel:     rplCancel,
		replayerDone:       rplDone,
		replayer:           replayer,
		signalCancel:       sigCancel,
		signalDone:         sigDone,
		walLevel:           walLevelEnum(stringGUC(registry, "wal_level", "replica")),
	}
	sc.setConsistencyPoint(consistentAt, backupEndRequired)
	scRef.Store(sc)
	// dbase_redo's recovery_create_dbdir decides by reachedConsistency and
	// allow_in_place_tablespaces (M0149-0030c).
	xlog.SetDbaseRedoState(&xlog.DbaseRedoState{
		Consistent:              sc.Consistent,
		AllowInPlaceTablespaces: func() bool { return boolGUC(registry, "allow_in_place_tablespaces", false) },
		DropDBSlots: func(dbOID uint32) {
			if rt.Slots == nil {
				return
			}
			for _, sl := range rt.Slots.List() {
				if sl.Kind == xlog.SlotLogical && sl.DatabaseOID == dbOID {
					_ = rt.Slots.Drop(sl.Name)
				}
			}
		},
		ResolveConflictWithDatabase: func(dbOID uint32) {
			if fn := sc.onDatabaseConflict.Load(); fn != nil {
				(*fn)(dbOID)
			}
			// The dropped database's statistics go with it.
			catalog.DropRecoveryConflictStats(dbOID)
		},
		ResolveConflictWithTablespace: func(spcOID uint32) {
			if fn := sc.onTablespaceConflict.Load(); fn != nil {
				(*fn)(spcOID, standbyLimitTime(registry))
			}
		},
		DropDatabaseBuffers: func(dbOID uint32) {
			if rt.Pool != nil {
				rt.Pool.DropDatabaseBuffers(dbOID)
			}
		},
		FlushDatabaseBuffers: func(dbOID uint32) error {
			if rt.Pool == nil {
				return nil
			}
			return rt.Pool.FlushDatabaseBuffers(dbOID)
		},
	})
	// Clear any stale promote signal file left by a previous run before
	// starting the watcher. Upstream's xlogrecovery.c initialises
	// the trigger state in StartupXLOG before the replay loop ever
	// calls CheckForStandbyTrigger; a residual file would otherwise
	// cause an immediate promote on the next start, surprising the
	// operator.
	removeStalePromoteSignal(rt.DataDir, logger)
	go sc.promoteSignalWatcher(sigCtx)
	return sc
}

func removeStalePromoteSignal(dataDir string, logger *slog.Logger) {
	if dataDir == "" {
		return
	}
	path := filepath.Join(dataDir, initdb.PromoteSignalFile)
	if err := os.Remove(path); err == nil {
		logger.Warn("removed stale promote signal file at standby startup",
			"path", path)
	}
}

func standbyApplyLSNFunc(replayer *xlog.StreamReplayer) func() uint64 {
	if replayer == nil {
		return nil
	}
	return replayer.ApplyLSN
}

// Promote is the OnPromote handler. The sequence:
//
//  1. Cancel the walreceiver so no new WAL records arrive.
//  2. Wait for the receiver goroutine to exit (no more Append calls
//     into rt.WAL).
//  3. Snapshot the current WrittenLSN — that's the drain target. The
//     replayer must apply at least up to here before promotion is
//     safe.
//  4. Poll the replayer's ApplyLSN until it reaches the target (or
//     drainTimeout elapses).
//  5. Cancel the replayer and wait for it to exit.
//  6. Remove `<DataDir>/standby.signal` so a future restart comes up
//     as a primary even if the operator forgets to clear the file.
//
// Steps 1+2 are mandatory before reading WrittenLSN as the drain
// target — otherwise a record that lands during step 3 would be
// counted but not waited for.
//
// Returns nil if the standby was already promoted by a prior call.
// Concurrent callers see an "already promoting" error. A promote that
// failed is NOT sticky: the node is still a standby, so a later call
// runs the sequence again (steps 1-2 are idempotent — the receiver
// context stays cancelled and its done channel stays closed).
func (sc *standbyController) Promote(ctx context.Context) error {
	// CheckForStandbyTrigger: a promotion ends a replay pause and an apply
	// delay (recoveryPausesHere, recoveryApplyDelay). M0149-0013.
	sc.promoteTriggered.Store(true)
	if sc.replayer != nil {
		sc.replayer.TriggerPromote()
	}
	if sc.promoted.Load() {
		return nil
	}
	if !sc.promoting.CompareAndSwap(false, true) {
		return errors.New("promotion already in progress")
	}
	// Release the in-flight guard on EVERY exit, success or failure:
	// a promote that returned an error (drain timeout, cancelled
	// context) leaves the node a standby, and the operator must be
	// able to try again. Leaving the flag set wedged every later
	// PROMOTE — control socket and promote signal file alike — behind a
	// misleading "already in progress" (review/260831-2 CM-1).
	defer sc.promoting.Store(false)
	if sc.wired != nil {
		select {
		case <-sc.wired:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A promote may have completed between the two loads above.
	if sc.promoted.Load() {
		return nil
	}
	err := sc.runPromote(ctx)
	sc.promoteErr.Store(&err)
	if err == nil {
		sc.promoted.Store(true)
		if sc.rt != nil && sc.rt.TxnMgr != nil {
			sc.rt.TxnMgr.SetInRecovery(false)
		}
	}
	return err
}

// restorePreparedAtPromotion is RecoverPreparedTransactions at the end of
// recovery: every prepared transaction the standby replayed and has not seen
// finished gets a dedicated proc slot holding its xid (and its subxacts),
// and is handed to the server so COMMIT/ROLLBACK PREPARED can finish it.
// M0149-0015b.
func (sc *standbyController) restorePreparedAtPromotion() {
	out := restoreReplayedPrepared(sc.rt, sc.logger, nil)
	if len(out) == 0 {
		return
	}
	if fn := sc.onRecoveredPrepared.Load(); fn != nil {
		(*fn)(out)
	}
}

func (sc *standbyController) runPromote(ctx context.Context) error {
	sc.logger.Info("promote: starting; cancelling walreceiver")
	sc.receiverCancel()
	select {
	case <-sc.receiverDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	// ShutDownSlotSync → update_synced_slots_inactive_since: the receiver
	// context also ended the slot sync launcher; the synced slots now get the
	// promotion time as their inactive_since. M0149-0072f.
	if sc.rt.Slots != nil {
		sc.rt.Slots.UpdateSyncedSlotsInactiveSince(time.Now())
	}

	if sc.rt.WAL == nil {
		// Defensive: a runtime with no WAL writer means there's
		// nothing to drain. Just remove the signal and exit.
		return sc.finalizePromotion()
	}

	target := sc.rt.WAL.WrittenLSN()
	sc.logger.Info("promote: draining replay", "target_lsn", target)

	deadline := time.NewTimer(drainTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(drainPollInterval)
	defer tick.Stop()

	for {
		applied := uint64(0)
		if sc.replayer != nil {
			applied = sc.replayer.ApplyLSN()
		}
		if applied >= target || sc.replayer != nil && sc.replayer.AtTarget() {
			break
		}
		// `target` is a byte position, `applied` a record boundary, and
		// the two need not ever meet: the primary's walsender cuts the
		// stream at an arbitrary byte offset, so the tail the receiver
		// appended is routinely a partially-transmitted record (or page
		// padding no record covers). Upstream recovery ends at the last
		// *complete* record in exactly this situation
		// (xlogrecovery.c ReadRecord: a short tail is end-of-WAL, not an
		// error), so once replay is parked with nothing left to read we
		// are drained even though applied < target. Sound only because
		// the receiver above has already exited — nothing can append
		// after this point. Nightly AI-20260812-005501-001 failed here
		// with a 208-byte shortfall that no amount of waiting could
		// close.
		if sc.replayer != nil && sc.replayer.AtEndOfWAL() {
			sc.logger.Info("promote: replay reached end of WAL short of the written tail",
				"apply_lsn", applied, "written_lsn", target,
				"partial_tail_bytes", target-applied)
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("promote: drain cancelled at apply_lsn=%d target=%d: %w",
				applied, target, ctx.Err())
		case <-deadline.C:
			return fmt.Errorf("promote: drain timed out after %s (apply_lsn=%d, target=%d)",
				drainTimeout, applied, target)
		case <-tick.C:
		}
	}

	sc.logger.Info("promote: replay drained; cancelling replayer",
		"apply_lsn", sc.replayer.ApplyLSN(), "target_lsn", target)
	sc.replayerCancel()
	select {
	case <-sc.replayerDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	// The end of PerformWalRecovery and the checks of StartupXLOG behind it are
	// FATAL: the server ends, still a standby.
	var err error
	switch {
	case sc.replayer.TargetPending():
		err = errors.New("recovery ended before configured recovery target was reached")
	case sc.backupEndRequired.Load():
		err = errors.New("WAL ends before end of online backup")
	case !sc.Consistent():
		err = errors.New("WAL ends before consistent recovery point")
	}
	if err != nil {
		sc.logger.Log(context.Background(), xlog.LogLevelFatal, err.Error())
		fatalShutdown()
		return fmt.Errorf("promote: %w", err)
	}

	return sc.finalizePromotion()
}

// finalizePromotion runs the M0102-0003 timeline-bump sequence then
// flips the runtime flag. Steps, in order:
//
//  1. Compute the new TLI (oldTLI + 1) from the persisted value.
//  2. Append a history entry for oldTLI + EndOfLog to any pre-existing
//     history chain and atomically write `pg_wal/<newTLI>.history`.
//  3. Persist newTLI to `goopg_timeline_id` and pg_control.
//  4. Switch the running WAL writer to newTLI at the end of the last
//     replayed record and write XLOG_END_OF_RECOVERY there
//     (Writer.SwitchTimeline; design m0119-promotion-timeline-switch.md).
//  5. Remove `standby.signal` so a future restart still comes up as
//     primary even if the operator forgets to clear it.
//
// Errors at any step are returned to the caller — leaving the
// standby half-promoted is preferable to silently masking an
// inconsistency that a heterogeneous reattach would later trip on.
func (sc *standbyController) finalizePromotion() error {
	if sc.archiveEnd != nil {
		err := sc.finalizeArchiveRecovery()
		if err != nil {
			// A second try would begin with half a promotion.
			sc.logger.Log(context.Background(), xlog.LogLevelFatal, err.Error())
			fatalShutdown()
		}
		return err
	}
	if sc.rt.DataDir != "" {
		oldTLI, err := initdb.LoadOrCreateTimelineID(sc.rt.DataDir)
		if err != nil {
			return fmt.Errorf("promote: load timeline_id: %w", err)
		}
		// The timeline being promoted from is the one replay is on
		// (StartupXLOG's recoveryTargetTLI). A standby that streamed onto
		// its primary's newer timeline is on that one even when
		// timeline_id was not rewritten, and the new history must chain
		// through it (M0149-0015).
		if sc.rt.WAL != nil && sc.rt.WAL.TimelineID() > oldTLI {
			oldTLI = sc.rt.WAL.TimelineID()
		}
		walDir := walDirFor(sc.rt)
		// A standby restarted after it had streamed onto a newer timeline
		// replays that timeline's segments from pg_wal while timeline_id and
		// the writer still name the older one; recovery is on the newer
		// timeline (expectedTLEs, recovery_target_timeline = latest), and the
		// new history must descend from it (M0149-0016).
		if sc.rt.WAL != nil && !sc.fixedTimeline {
			endLSN, _ := sc.endOfLog()
			oldTLI = xlog.ReplayTimelineAt(walDir, endLSN, sc.rt.WAL.SegmentSize(), oldTLI)
		}
		// StartupXLOG: newTLI = findNewestTimeLine(recoveryTargetTLI) + 1.
		// The walreceiver fetches the primary's history files, so a
		// timeline the primary (or a sibling standby) already used is
		// skipped instead of reused.
		// A standby restoring from the archive probes it too
		// (existsTimeLineHistory under ArchiveRecoveryRequested): a
		// sibling that promoted first has archived <tli>.history.
		newestTLI := xlog.FindNewestTimeline(walDir, oldTLI)
		if sc.restoreCommand != nil && sc.rt.WAL != nil {
			if rc := sc.restoreCommand(); rc != "" {
				newestTLI = max(newestTLI, xlog.FindNewestTimelineArchive(context.Background(), walDir, rc,
					lastRestartPointFileName(sc.rt, sc.rt.WAL.SegmentSize()), oldTLI))
			}
		}
		newTLI := newestTLI + 1

		// The switch point is the end of the last record replay
		// applied: received bytes past it are a partial record, which
		// the new timeline overwrites (endOfLog).
		endLSN, prevRecPtr := sc.endOfLog()

		prev, err := xlog.ReadHistory(walDir, oldTLI)
		if err != nil {
			return fmt.Errorf("promote: read prior history: %w", err)
		}
		reason := xlog.ArchiveRecoveryResult{}.StopReason()
		if ev := sc.stopped.Load(); ev != nil {
			reason = ev.Result().StopReason()
		}
		entries := append(prev, xlog.TimelineHistoryEntry{
			TLI:       oldTLI,
			SwitchLSN: endLSN,
			Reason:    reason,
		})
		if err := xlog.WriteHistory(walDir, newTLI, entries); err != nil {
			return fmt.Errorf("promote: write timeline history: %w", err)
		}
		if err := initdb.WriteTimelineID(sc.rt.DataDir, newTLI); err != nil {
			return fmt.Errorf("promote: persist new timeline_id: %w", err)
		}
		if err := stampTimelineWithoutWAL(sc.rt, oldTLI, newTLI, endLSN); err != nil {
			return fmt.Errorf("promote: update pg_control TLI: %w", err)
		}
		if err := switchWriterToNewTimeline(sc.rt, oldTLI, newTLI, endLSN, prevRecPtr, sc.walLevel); err != nil {
			return fmt.Errorf("promote: %w", err)
		}
		sc.logger.Info("promote: timeline bumped",
			"old_tli", oldTLI, "new_tli", newTLI, "switch_lsn", endLSN,
			"history_file", filepath.Join(walDir, xlog.TimelineHistoryFileName(newTLI)))
		// writeTimeLineHistory: XLogArchiveNotify(histfname) — the new
		// timeline's history file is archived too (M0149-0018a).
		walArchiver.Notify(xlog.TimelineHistoryFileName(newTLI))
	}

	if err := sc.rt.MultiXact.CatchUp(false); err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	if err := sc.rt.ReloadForkMaps(); err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	if err := initdb.RemoveStandbySignal(sc.rt.DataDir); err != nil {
		return fmt.Errorf("promote: remove standby.signal: %w", err)
	}
	if sc.rt.Pool != nil {
		sc.rt.Pool.SetHotStandby(false) // replay has ended; hint bits may be written again
	}
	// RecoverPreparedTransactions runs before StartupXLOG ends recovery:
	// the prepared transactions replay kept are back in progress, and
	// finishable, before pg_control says DB_IN_PRODUCTION — which is when
	// pg_ctl promote returns — and before recovery snapshots end, after
	// which an xid with no clog status below a snapshot's xmin would read as
	// committed (M0149-0015b). EndRecovery must not meet a transaction of this
	// server, so sessions cannot write yet.
	if sc.rt.TxnMgr != nil {
		sc.restorePreparedAtPromotion()
		if err := sc.rt.TxnMgr.EndRecovery(); err != nil {
			return fmt.Errorf("promote: %w", err)
		}
	}
	sc.rt.Standby = false
	// exitArchiveRecovery: the files archive recovery restored into are
	// removed once it ends.
	removeRecoveryFiles(walDirFor(sc.rt))
	// Out of recovery: with archive_mode = on the archiver starts now.
	walArchiver.Wakeup()
	// Recovery-mode checkpoints intentionally avoid creating local WAL. Once
	// promotion completes this runtime owns its timeline again, so restore the
	// normal checkpoint path before accepting primary writes.
	if sc.rt.Checkpointer != nil {
		sc.rt.Checkpointer.SetRecoveryMode(false)
		sc.rt.Checkpointer.SetRestartPointSource(nil)
		sc.rt.Checkpointer.SetReplayPositionSource(nil)
	}
	// Archive recovery is over: run recovery_end_command, as
	// CleanupAfterArchiveRecovery does before StartupXLOG stamps
	// DB_IN_PRODUCTION (xlog.c). A command killed by a signal fails the
	// promotion (failOnSignal); any other failure is a WARNING.
	var endCmd string
	if sc.recoveryEndCommand != nil {
		endCmd = sc.recoveryEndCommand()
	}
	if err := runRecoveryEndCommand(sc.rt, endCmd, sc.logger); err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	// ShutdownRecoveryTransactionEnvironment: the locks replay took for
	// primary transactions go (StandbyReleaseAllLocks). M0149-0031a.
	executor.StandbyReleaseAllLocks()
	// Recovery is over: pg_control leaves DB_IN_ARCHIVE_RECOVERY for
	// DB_IN_PRODUCTION, as the end of StartupXLOG stamps it after promotion
	// (xlog.c:6204-6211) (M0122-0013).
	if err := control.UpdateControlFile(sc.rt.DataDir, func(cd *control.ControlFileData) {
		cd.State = control.DBStateInProduction
		cd.Time = time.Now().Unix()
		cd.BackupStartPoint, cd.BackupEndPoint, cd.BackupEndRequired = 0, 0, false
	}); err != nil {
		return fmt.Errorf("promote: stamp pg_control DB_IN_PRODUCTION: %w", err)
	}
	// StartupXLOG ends a promotion by requesting an online checkpoint
	// (RequestCheckpoint(CHECKPOINT_FORCE), xlog.c): not needed for
	// consistency, but the last restartpoint may be far back.
	promotionCheckpoint(sc.rt, sc.logger)
	sc.logger.Info("promote: standby.signal removed; runtime is now primary")
	return nil
}

// promotionCheckpoint requests the online checkpoint StartupXLOG asks for at
// the end of a promotion (RequestCheckpoint(CHECKPOINT_FORCE), xlog.c): not
// needed for consistency, but the last restartpoint may be far back. The
// promotion calls it once the writer is on the new timeline and the
// checkpointer has left recovery mode, so the checkpoint record and
// pg_control's checkPointCopy carry the new timeline. The checkpointer loop
// serves the request; with no loop serving requests it runs here. A failure
// is a WARNING — recovery itself is complete and the next scheduled
// checkpoint redoes the bookkeeping, as endOfRecoveryCheckpoint treats it.
// (Archive recovery ending without a promote trigger takes its
// end-of-recovery checkpoint in endArchiveRecoveryOnNewTimeline instead.)
func promotionCheckpoint(rt *initdb.Runtime, logger *slog.Logger) {
	if rt == nil || rt.Checkpointer == nil {
		return
	}
	// The checkpoint stamps the writer's timeline into pg_control. If the
	// writer was not switched (no WAL to switch at), a checkpoint would
	// undo the promotion's timeline; the scheduled checkpoint after a
	// restart, when the writer opens on the new timeline, does it instead.
	if rt.WAL != nil && rt.DataDir != "" {
		if cd, err := control.ReadControlFile(rt.DataDir); err == nil && cd != nil && rt.WAL.TimelineID() < cd.CheckPointCopyThisTLI {
			logger.Warn("end-of-recovery checkpoint skipped: the WAL writer is still on the old timeline",
				"writer_tli", rt.WAL.TimelineID(), "control_tli", cd.CheckPointCopyThisTLI)
			return
		}
	}
	if rt.Checkpointer.RequestCheckpoint() {
		return
	}
	if err := rt.Checkpointer.CheckpointNow(); err != nil {
		logger.Warn("end-of-recovery checkpoint failed; promotion is complete but pg_control still points at the last restartpoint", "err", err)
	}
}

// Close cancels both goroutines and waits for them to exit. Safe to
// call after Promote — the cancellations are idempotent.
func (sc *standbyController) Close() {
	sc.receiverCancel()
	sc.replayerCancel()
	if sc.signalCancel != nil {
		sc.signalCancel()
	}
	<-sc.receiverDone
	<-sc.replayerDone
	if sc.signalDone != nil {
		<-sc.signalDone
	}
}

// promoteSignalWatcher polls for `<DataDir>/promote` at
// promoteSignalPollInterval and triggers Promote(ctx) when the file
// appears. Mirrors upstream's `CheckForStandbyTrigger` in
// `postgres/src/backend/access/transam/xlogrecovery.c`, which checks
// the same filename on each WAL replay cycle.
//
// On detect: remove the file first (so a partial Promote can be
// retried by re-creating the file), then call Promote. The
// promoted/promoting flags inside Promote provide idempotency
// against the control-socket PROMOTE path. The watcher exits after a successful trigger; on
// context cancellation (Close, shutdown) it also exits cleanly.
func (sc *standbyController) promoteSignalWatcher(ctx context.Context) {
	defer close(sc.signalDone)
	if sc.rt.DataDir == "" {
		// No data directory means no file to poll for; in-process
		// tests that hit this path want the goroutine to exit
		// immediately rather than spin.
		<-ctx.Done()
		return
	}
	path := filepath.Join(sc.rt.DataDir, initdb.PromoteSignalFile)
	t := time.NewTicker(promoteSignalPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := os.Stat(path); err != nil {
				continue
			}
			// Remove first to make re-trigger explicit on Promote
			// failure. Errors here are surfaced for visibility but
			// do not block the Promote call — if removal fails the
			// next loop iteration will re-fire.
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				sc.logger.Warn("promote signal file removal failed",
					"path", path, "err", rmErr)
			}
			sc.logger.Info("promote signal file detected; triggering Promote",
				"path", path)
			if err := sc.Promote(ctx); err != nil {
				sc.logger.Error("promote signal file triggered Promote failed",
					"err", err)
			}
			return
		}
	}
}

// boundPromoteToServer returns a closure suitable for
// server.Config.Promote: it forwards to sc.Promote with a fresh
// timeout-bounded context so a stuck promote can't wedge the
// control-plane goroutine.
func boundPromoteToServer(sc *standbyController) func() error {
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout+5*time.Second)
		defer cancel()
		return sc.Promote(ctx)
	}
}

// followUpstreamTimeline is the startup process's turn when the upstream
// reports that the timeline being streamed has ended — rescanLatestTimeLine
// for recovery_target_timeline = 'latest', the expectedTLEs walk for a
// numeric target; 'current' never moves. The target is the newest timeline
// whose history file pg_wal holds (the walreceiver fetched the upstream's),
// or the numeric one. Its history must list the current timeline ("new
// timeline %u is not a child of database system timeline %u"), and the
// local WAL must not extend past the point where the history leaves it
// ("new timeline %u forked off current database system timeline %u before
// current recovery point %X/%X"). When the local WAL ends exactly there, the
// writer moves onto the timeline that follows the current one in the
// target's history (SwitchTimeline: the switch segment is copied to the new
// timeline's name), so the walreceiver's next connection streams it. It
// reports whether the writer moved.
func followUpstreamTimeline(w *xlog.Writer, walDir, dataDir string, goal xlog.TargetTimeline, logger *slog.Logger) (bool, error) {
	cur := w.TimelineID()
	var target uint32
	switch goal.Goal {
	case xlog.TargetTimelineCurrent:
		return false, nil
	case xlog.TargetTimelineNumeric:
		target = goal.TLI
	default:
		target = xlog.FindNewestTimeline(walDir, cur)
	}
	if target <= cur {
		return false, nil
	}
	history, err := xlog.ReadHistory(walDir, target)
	if err != nil {
		return false, err
	}
	next, switchLSN, found := target, uint64(0), false
	for i, e := range history {
		if e.TLI == cur {
			switchLSN, found = e.SwitchLSN, true
			if i+1 < len(history) {
				next = history[i+1].TLI
			}
			break
		}
	}
	if !found {
		logger.Info(fmt.Sprintf("new timeline %d is not a child of database system timeline %d", target, cur))
		return false, nil
	}
	pos := w.WrittenLSN()
	if pos > switchLSN {
		logger.Info(fmt.Sprintf("new timeline %d forked off current database system timeline %d before current recovery point %X/%X",
			target, cur, uint32(pos>>32), uint32(pos)))
		return false, nil
	}
	if pos < switchLSN {
		// The rest of the current timeline has not arrived yet; the next
		// connection streams it.
		return false, nil
	}
	if dataDir != "" {
		if err := initdb.WriteTimelineID(dataDir, next); err != nil {
			return false, err
		}
	}
	if err := w.SwitchTimeline(next, switchLSN, 0); err != nil {
		return false, fmt.Errorf("follow timeline %d: %w", next, err)
	}
	logger.Info(fmt.Sprintf("new target timeline is %d", target))
	return true, nil
}

// walDirFor is a small helper used by the standby launchers and
// promotion path so they agree on where pg_wal lives. Centralising
// this avoids drift if the layout ever changes.
func walDirFor(rt *initdb.Runtime) string {
	return filepath.Join(rt.DataDir, "pg_wal")
}

// stampTimelineWithoutWAL names the new timeline in pg_control's checkpoint if
// there is no WAL to switch at. Otherwise the checkpoint stays on its own
// timeline, or a start after a crash would look for its WAL on the new one;
// minRecoveryPointTLI (CreateEndOfRecoveryRecord) and the next checkpoint name it.
func stampTimelineWithoutWAL(rt *initdb.Runtime, oldTLI, newTLI uint32, endLSN uint64) error {
	if rt.WAL != nil && endLSN != 0 {
		return nil
	}
	return control.UpdateControlFile(rt.DataDir, func(cd *control.ControlFileData) {
		cd.CheckPointCopyThisTLI = newTLI
		cd.CheckPointCopyPrevTLI = oldTLI
	})
}

// switchWriterToNewTimeline moves the running WAL writer onto newTLI at
// endLSN — the end of the last replayed record — and makes
// XLOG_END_OF_RECOVERY its first record, as StartupXLOG does at the end of
// archive recovery (XLogInitNewTimeline, CreateEndOfRecoveryRecord), then
// points pg_control's minRecoveryPoint past it so crash recovery follows the
// timeline change. The writer used to stay on the old timeline until
// restart, so post-promotion WAL carried the old TLI. Shared by the
// streaming promotion and the recovery.signal promotion.
func switchWriterToNewTimeline(rt *initdb.Runtime, oldTLI, newTLI uint32, endLSN, prevRecPtr uint64, walLevel int32) error {
	if rt.WAL == nil || endLSN == 0 {
		return nil
	}
	if err := rt.WAL.SwitchTimeline(newTLI, endLSN, prevRecPtr); err != nil {
		return fmt.Errorf("switch WAL timeline: %w", err)
	}
	return appendEndOfRecoveryRecord(rt, oldTLI, newTLI, walLevel)
}

// endArchiveRecoveryOnNewTimeline moves the writer onto newTLI at endLSN and
// ends archive recovery as PG does when no promote was triggered
// (PerformRecoveryXLogAction): an end-of-recovery checkpoint —
// CHECKPOINT_END_OF_RECOVERY | IMMEDIATE | WAIT, a shutdown-type checkpoint
// whose PrevTimeLineID is oldTLI — is the first record on the new timeline
// and marks the timeline change, instead of the XLOG_END_OF_RECOVERY a
// promotion writes. It runs before CleanupAfterArchiveRecovery's
// recovery_end_command. Without a checkpointer (tools) the end-of-recovery
// record marks the change instead. A failed checkpoint fails the start, as
// an ERROR in PG's startup process does.
func endArchiveRecoveryOnNewTimeline(rt *initdb.Runtime, oldTLI, newTLI uint32, endLSN, prevRecPtr uint64, walLevel int32) error {
	if rt.WAL == nil || endLSN == 0 {
		return nil
	}
	if rt.Checkpointer == nil {
		return switchWriterToNewTimeline(rt, oldTLI, newTLI, endLSN, prevRecPtr, walLevel)
	}
	if err := rt.WAL.SwitchTimeline(newTLI, endLSN, prevRecPtr); err != nil {
		return fmt.Errorf("switch WAL timeline: %w", err)
	}
	if err := rt.Checkpointer.CheckpointEndOfRecovery(oldTLI); err != nil {
		return fmt.Errorf("end-of-recovery checkpoint: %w", err)
	}
	return nil
}

// appendEndOfRecoveryRecord writes XLOG_END_OF_RECOVERY as the first record
// on newTLI (CreateEndOfRecoveryRecord) and points minRecoveryPoint past it.
func appendEndOfRecoveryRecord(rt *initdb.Runtime, oldTLI, newTLI uint32, walLevel int32) error {
	rec, err := xlog.EncodeEndOfRecoveryPG(xlog.PGTimestampTz(time.Now()), newTLI, oldTLI, walLevel)
	if err != nil {
		return fmt.Errorf("encode end-of-recovery record: %w", err)
	}
	_, recEnd, err := rt.WAL.Append(rec)
	if err != nil {
		return fmt.Errorf("write end-of-recovery record: %w", err)
	}
	if err := rt.WAL.FlushUpTo(recEnd); err != nil {
		return fmt.Errorf("flush end-of-recovery record: %w", err)
	}
	if err := control.UpdateControlFile(rt.DataDir, func(cd *control.ControlFileData) {
		cd.MinRecoveryPoint = recEnd
		cd.MinRecoveryPointTLI = newTLI
	}); err != nil {
		return fmt.Errorf("update pg_control min recovery point: %w", err)
	}
	return nil
}

// adoptRestoredWAL brings the running WAL writer to endOfLog after archive
// recovery. The segments restore_command supplied lie past the writer's
// end — it never wrote them — so without this the writer resumed at its own
// end and the first post-promotion record overwrote WAL whose changes
// replay had already applied (a crash then left pages ahead of the WAL that
// describes them; P0-E17). PG's startup process reads that WAL through its
// own reader and the new timeline begins at EndOfLog (StartupXLOG). Feeding
// the restored bytes through AppendRaw — the walreceiver's path, which writes
// the identical bytes back into the same segment files, one segment at a
// time — gives the writer the position a streaming standby would have, so
// the shared timeline switch applies unchanged.
//
// When recovery followed the history onto newer timelines, the writer
// crosses each switch the same way a standby following a timeline does:
// append up to the timeline's begin, switch the writer onto it there, go on.
// The switch zero-fills the new timeline's copy of the segment past its
// begin (copySegmentPrefix), so those restored bytes are read before it.
func adoptRestoredWAL(rt *initdb.Runtime, startOfLog, endOfLog uint64, timelines []xlog.TimelineSpan) error {
	if rt.WAL == nil || endOfLog <= rt.WAL.WrittenLSN() {
		return nil
	}
	walDir := walDirFor(rt)
	segSize := uint64(rt.WAL.SegmentSize())
	// An empty pg_wal (a low-level backup's): the WAL begins at the first
	// restored segment, the backup's redo segment, not at 0.
	if rt.WAL.WrittenLSN() == 0 && startOfLog >= segSize {
		if err := rt.WAL.StartAt(startOfLog / segSize * segSize); err != nil {
			return fmt.Errorf("adopt restored WAL: %w", err)
		}
	}
	readRestored := func(a, b uint64) ([]byte, error) {
		segNo, off := a/segSize, a%segSize
		name, ok, err := xlog.NewestSegmentPath(walDir, segNo)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("segment %d missing", segNo)
		}
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		buf := make([]byte, b-a)
		if _, err := f.ReadAt(buf, int64(off)); err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		return buf, nil
	}
	appendRange := func(a, b uint64) error {
		for pos := a; pos < b; {
			n := min(segSize-pos%segSize, b-pos)
			buf, err := readRestored(pos, pos+n)
			if err != nil {
				return err
			}
			if _, _, err := rt.WAL.AppendRaw(buf); err != nil {
				return fmt.Errorf("append: %w", err)
			}
			pos += n
		}
		return nil
	}
	for i, sp := range timelines {
		if sp.TLI <= rt.WAL.TimelineID() || sp.Begin >= endOfLog {
			continue
		}
		// A timeline whose child forked off before it began owns no WAL:
		// a PITR that stopped short of its target timeline's own switch
		// point writes that point-in-history as the child's switch point,
		// and tliOfPointInHistory never lands on the empty span between
		// (M0149-0027, 028_pitr_timelines).
		if i+1 < len(timelines) && timelines[i+1].Begin <= sp.Begin {
			continue
		}
		if sp.Begin < rt.WAL.WrittenLSN() {
			return fmt.Errorf("adopt restored WAL: local WAL on timeline %d extends to %X, past timeline %d's start %X",
				rt.WAL.TimelineID(), rt.WAL.WrittenLSN(), sp.TLI, sp.Begin)
		}
		if err := appendRange(rt.WAL.WrittenLSN(), sp.Begin); err != nil {
			return fmt.Errorf("adopt restored WAL: %w", err)
		}
		segEnd := (sp.Begin/segSize + 1) * segSize
		var hold []byte
		if tail := min(segEnd, endOfLog); tail > sp.Begin {
			b, err := readRestored(sp.Begin, tail)
			if err != nil {
				return fmt.Errorf("adopt restored WAL: %w", err)
			}
			hold = b
		}
		if err := rt.WAL.SwitchTimeline(sp.TLI, sp.Begin, 0); err != nil {
			return fmt.Errorf("adopt restored WAL: follow timeline %d: %w", sp.TLI, err)
		}
		if len(hold) > 0 {
			if _, _, err := rt.WAL.AppendRaw(hold); err != nil {
				return fmt.Errorf("adopt restored WAL: append: %w", err)
			}
		}
	}
	if err := appendRange(rt.WAL.WrittenLSN(), endOfLog); err != nil {
		return fmt.Errorf("adopt restored WAL: %w", err)
	}
	if err := rt.WAL.FlushUpTo(rt.WAL.WrittenLSN()); err != nil {
		return fmt.Errorf("adopt restored WAL: flush: %w", err)
	}
	return nil
}

// archiveRecoveryEnd is what the recovery.signal promotion needs from the
// archive recovery that preceded it.
type archiveRecoveryEnd struct {
	Recovery           xlog.ArchiveRecoveryResult // what RunArchiveRecovery replayed
	RecoveryEndCommand func() string
	WalLevel           int32
	// ReportParameters is XLogReportParameters for a server that has paused.
	ReportParameters func() error
}

// promoteAfterRecovery runs the post-recovery promotion sequence for
// archive recovery (M0130-S9). Mirrors finalizePromotion but does not
// require a standby controller — the archive recovery loop already
// replayed all available WAL. Steps:
//
//  1. Compute the new TLI (oldTLI + 1).
//  2. Append a history entry for oldTLI + endLSN.
//  3. Write the timeline history file for newTLI.
//  4. Persist newTLI to the flat file and pg_control.
//  5. Bring the writer to EndOfLog (adoptRestoredWAL), switch it to newTLI
//     and take the end-of-recovery checkpoint there — the first record on
//     the new timeline (endArchiveRecoveryOnNewTimeline).
//  6. Run recovery_end_command.
//  7. Remove recovery.signal.
func promoteAfterRecovery(rt *initdb.Runtime, end archiveRecoveryEnd, logger *slog.Logger) error {
	if rt.DataDir == "" {
		return nil
	}
	if err := rt.MultiXact.CatchUp(false); err != nil {
		return fmt.Errorf("promote after recovery: %w", err)
	}
	if err := rt.ReloadForkMaps(); err != nil {
		return fmt.Errorf("promote after recovery: %w", err)
	}
	oldTLI, err := initdb.LoadOrCreateTimelineID(rt.DataDir)
	if err != nil {
		return fmt.Errorf("promote after recovery: load timeline_id: %w", err)
	}
	rec := end.Recovery
	// The WAL ends on EndOfLogTLI, which the first record of the new timeline
	// names. The parent in the history is recoveryTargetTLI, also if the WAL
	// ends in front of the fork to it. The new timeline is past every one that
	// the archive knows (StartupXLOG).
	oldTLI = max(oldTLI, rec.EndTLI)
	parentTLI := max(oldTLI, rec.TargetTLI)
	newTLI := max(parentTLI, rec.NewestTLI) + 1
	walDir := walDirFor(rt)

	// The switch point is PG's EndOfLog: the end of the last record
	// replayed (xlog.c StartupXLOG → writeTimeLineHistory). Segments the
	// archive supplied lie past the writer's own end, so their last record
	// (endOfLog, from RunArchiveRecovery) is the switch point when there is
	// one; otherwise the local WAL the writer holds ends the log.
	var endLSN, prevRecPtr uint64
	if rt.WAL != nil {
		// Archive recovery may have replaced a segment the writer opened
		// before recovery (the archived copy wins over pg_wal); from here on
		// every write must reach the file now in pg_wal.
		if err := rt.WAL.ReopenSegmentFiles(); err != nil {
			return fmt.Errorf("promote after recovery: %w", err)
		}
		endLSN = rt.WAL.WrittenLSN()
		_, prevRecPtr = rt.WAL.InsertPosition()
	}
	if rec.EndOfLog > endLSN {
		if err := adoptRestoredWAL(rt, rec.StartOfLog, rec.EndOfLog, rec.Timelines); err != nil {
			return fmt.Errorf("promote after recovery: %w", err)
		}
	}
	if rec.EndOfLog != 0 {
		// Local WAL can also reach behind a recovery target.
		endLSN, prevRecPtr = rec.EndOfLog, rec.LastStart-1
	}

	// writeTimeLineHistory copies the parent's history: archive recovery
	// read the target timeline's history through RECOVERYHISTORY without
	// keeping it in pg_wal, so the parent's entries come from there when the
	// parent is the target; otherwise from the pg_wal copy.
	prev := rec.TargetHistory
	if parentTLI != rec.TargetTLI {
		var err error
		if prev, err = xlog.ReadHistory(walDir, parentTLI); err != nil {
			return fmt.Errorf("promote after recovery: read prior history: %w", err)
		}
	}
	entries := append(append([]xlog.TimelineHistoryEntry(nil), prev...), xlog.TimelineHistoryEntry{
		TLI:       parentTLI,
		SwitchLSN: endLSN,
		Reason:    rec.StopReason(), // getRecoveryStopReason
	})
	if err := xlog.WriteHistory(walDir, newTLI, entries); err != nil {
		return fmt.Errorf("promote after recovery: write timeline history: %w", err)
	}
	if err := initdb.WriteTimelineID(rt.DataDir, newTLI); err != nil {
		return fmt.Errorf("promote after recovery: persist new timeline_id: %w", err)
	}
	if err := stampTimelineWithoutWAL(rt, oldTLI, newTLI, endLSN); err != nil {
		return fmt.Errorf("promote after recovery: update pg_control TLI: %w", err)
	}
	// Archive recovery ran with recovery-mode checkpoints (no WAL records);
	// the end-of-recovery checkpoint on the new timeline is a real one.
	if rt.Checkpointer != nil {
		rt.Checkpointer.SetRecoveryMode(false)
	}
	if err := endArchiveRecoveryOnNewTimeline(rt, oldTLI, newTLI, endLSN, prevRecPtr, end.WalLevel); err != nil {
		return fmt.Errorf("promote after recovery: %w", err)
	}
	// Recovery is over: DB_IN_ARCHIVE_RECOVERY → DB_IN_PRODUCTION, as the end
	// of StartupXLOG stamps it (the end-of-recovery checkpoint already does
	// when there is a checkpointer).
	if err := control.UpdateControlFile(rt.DataDir, func(cd *control.ControlFileData) {
		cd.State = control.DBStateInProduction
		cd.Time = time.Now().Unix()
		cd.BackupStartPoint, cd.BackupEndPoint, cd.BackupEndRequired = 0, 0, false
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("promote after recovery: stamp pg_control DB_IN_PRODUCTION: %w", err)
	}

	// CleanupAfterArchiveRecovery runs recovery_end_command once archive
	// recovery has ended (xlog.c). A signal-killed command is FATAL: the
	// recovery.signal stays, so the next start retries recovery.
	endCommand := ""
	if end.RecoveryEndCommand != nil {
		endCommand = end.RecoveryEndCommand()
	}
	if err := runRecoveryEndCommand(rt, endCommand, logger); err != nil {
		return fmt.Errorf("promote after recovery: %w", err)
	}

	if err := initdb.RemoveRecoverySignal(rt.DataDir); err != nil {
		return fmt.Errorf("promote after recovery: remove recovery.signal: %w", err)
	}
	walArchiver.Notify(xlog.TimelineHistoryFileName(newTLI))
	logger.Info("archive recovery promotion complete",
		"old_tli", oldTLI, "new_tli", newTLI, "switch_lsn", endLSN,
		"history_file", filepath.Join(walDir, xlog.TimelineHistoryFileName(newTLI)))
	return nil
}

// validateRecoveryParameters is the compulsory-parameter check of PG's
// validateRecoveryParameters (xlogrecovery.c), run when archive recovery was
// requested (a standby.signal or recovery.signal file):
//   - standby mode with neither primary_conninfo nor restore_command: a
//     WARNING — the server polls pg_wal for files placed there;
//   - archive recovery without standby mode and without restore_command:
//     FATAL, returned as an error; the start aborts and recovery.signal
//     stays, so the operator can supply the command and restart.
//
// goopg used to warn, delete recovery.signal and start as a primary, which
// opened a restored backup without replaying its archived WAL.
func validateRecoveryParameters(rt *initdb.Runtime, restoreCommand, primaryConnInfo string, logger *slog.Logger) error {
	if rt == nil || (!rt.Standby && !rt.Recovery) {
		return nil
	}
	if rt.Standby {
		if primaryConnInfo == "" && restoreCommand == "" {
			logger.Warn(`specified neither "primary_conninfo" nor "restore_command"`,
				"hint", "The database server will regularly poll the pg_wal subdirectory to check for files placed there.")
		}
		return nil
	}
	if restoreCommand == "" {
		return errors.New(`must specify "restore_command" when standby mode is not enabled`)
	}
	return nil
}

// runRecoveryEndCommand is the recovery_end_command arm of PG's
// CleanupAfterArchiveRecovery (xlog.c): ExecuteRecoveryCommand with
// failOnSignal true. %r is the WAL file holding the oldest restartpoint's
// redo — GetOldestRestartPoint reads pg_control's checkPointCopy (redo and
// timeline). A command that fails with a signal (or a shell status above
// 125, wait_result_is_any_signal) is FATAL, returned as an error; any other
// failure is a WARNING and recovery ends normally. Empty command: nothing
// runs.
func runRecoveryEndCommand(rt *initdb.Runtime, command string, logger *slog.Logger) error {
	if command == "" || rt == nil || rt.DataDir == "" {
		return nil
	}
	cd, err := control.ReadControlFile(rt.DataDir)
	if err != nil {
		return fmt.Errorf("recovery_end_command: read pg_control: %w", err)
	}
	if cd == nil {
		return fmt.Errorf("recovery_end_command: pg_control missing")
	}
	segSize := xlog.WALSegmentSize()
	if rt.WAL != nil && rt.WAL.SegmentSize() > 0 {
		segSize = rt.WAL.SegmentSize()
	}
	anySignal, err := xlog.ExecuteRecoveryCommandIn(rt.DataDir, command, "recovery_end_command", cd.CheckPointCopyRedo, cd.CheckPointCopyThisTLI, segSize)
	if err == nil {
		return nil
	}
	if anySignal {
		return err
	}
	// ExecuteRecoveryCommand's WARNING (xlogarchive.c): the message is PG's
	// `recovery_end_command "<command>": <wait_result_to_str>`.
	logger.Warn(err.Error())
	return nil
}

// reqStandbyConfig is a no-op compile-time check that the wal +
// initdb + server packages we just used are all reachable; without
// this Go would still compile (since the rest of the file uses
// them) but moving things around in a future refactor could quietly
// drop an import. Keeping the alias barrier explicit avoids that
// surprise.
var _ postmaster.Config
var _ = xlog.DefaultSegmentSize
var _ = walDirFor

// endInterruptedArchiveRecovery ends goopg start when recovery.signal's
// archive recovery did not run to the end of the archive. Recovery is left
// unfinished — no promotion, recovery.signal stays, so the next start
// resumes archive recovery — and nothing is written to WAL: the runtime's
// Close skips its shutdown checkpoint, as a server still in recovery writes
// no checkpoint record.
//
//   - An immediate shutdown (SIGQUIT; immediate is set) ends here with exit 0
//     and no pg_control update at all.
//   - A shutdown request (xlog.ErrRecoveryShutdown: SIGTERM/SIGINT, or the
//     restore_command child killed by SIGTERM) is upstream's fast shutdown
//     during recovery: the startup process exits, the checkpointer's
//     shutdown restartpoint (CreateRestartPoint with CHECKPOINT_IS_SHUTDOWN)
//     records DB_SHUTDOWNED_IN_RECOVERY, and the postmaster exits 0.
//   - Anything else — a FATAL restore_command failure (a signal or an
//     unrunnable command), a read or replay error — is the startup process
//     dying FATAL: the postmaster aborts startup and exits 1, and pg_control
//     keeps its in-recovery state, so the next start recovers again.
func endInterruptedArchiveRecovery(rt *initdb.Runtime, err error, immediate bool, logger *slog.Logger, stderr io.Writer) int {
	rt.SetImmediateShutdown()
	if immediate && errors.Is(err, xlog.ErrRecoveryShutdown) {
		// An immediate shutdown (SIGQUIT) writes nothing — no shutdown
		// restartpoint, so pg_control keeps its in-recovery state.
		return 0
	}
	if errors.Is(err, xlog.ErrRecoveryShutdown) {
		logger.Info("received fast shutdown request during archive recovery; recovery not completed, recovery.signal kept")
		if uerr := control.UpdateControlFile(rt.DataDir, func(cd *control.ControlFileData) {
			cd.State = control.DBStateShutdownedInRecovery
			cd.Time = time.Now().Unix()
		}); uerr != nil && !errors.Is(uerr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "goopg start: archive recovery: could not update pg_control: %v\n", uerr)
			return 1
		}
		return 0
	}
	var recFatal *xlog.RecoveryFatalError
	if errors.As(err, &recFatal) {
		// ereport(FATAL) during archive recovery (xlog_redo): PG's message,
		// detail and hint (M0149-0020).
		logger.Log(context.Background(), xlog.LogLevelFatal, recFatal.Msg, "detail", recFatal.Detail, "hint", recFatal.Hint)
		fmt.Fprintf(stderr, "goopg start: FATAL:  %s\n", recFatal.Msg)
		if recFatal.Detail != "" {
			fmt.Fprintf(stderr, "DETAIL:  %s\n", recFatal.Detail)
		}
		if recFatal.Hint != "" {
			fmt.Fprintf(stderr, "HINT:  %s\n", recFatal.Hint)
		}
		return 1
	}
	fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
	var fatal *xlog.RestoreFatalError
	if errors.As(err, &fatal) && fatal.Detail != "" {
		fmt.Fprintf(stderr, "DETAIL: %s\n", fatal.Detail)
	}
	// The server log carries it as PG's startup process does: FATAL, with
	// its DETAIL (M0149-0023a: "recovery ended before configured recovery
	// target was reached").
	if errors.As(err, &fatal) {
		if fatal.Detail != "" {
			logger.Log(context.Background(), xlog.LogLevelFatal, fatal.Msg, "detail", fatal.Detail)
		} else {
			logger.Log(context.Background(), xlog.LogLevelFatal, fatal.Msg)
		}
	}
	return 1
}

// recoveryTargetTimeline reads recovery_target_timeline (PGC_POSTMASTER)
// for archive recovery; its check hook already rejected an unparseable
// value when the configuration was loaded.
func recoveryTargetTimeline(registry *misc.Registry) xlog.TargetTimeline {
	// The raw value, not stringGUC's fallback: an empty setting is
	// strtoul("") = timeline 0, which recovery then reports as missing.
	value := "latest"
	if registry != nil {
		if v, ok := registry.Get("recovery_target_timeline"); ok {
			value = v.Display()
		}
	}
	goal, tli, _ := misc.ParseRecoveryTargetTimeline(value)
	switch goal {
	case misc.RecoveryTargetTimelineCurrent:
		return xlog.TargetTimeline{Goal: xlog.TargetTimelineCurrent}
	case misc.RecoveryTargetTimelineNumeric:
		return xlog.TargetTimeline{Goal: xlog.TargetTimelineNumeric, TLI: tli}
	}
	return xlog.TargetTimeline{Goal: xlog.TargetTimelineLatest}
}

// recoveryStop reads recovery_target_lsn and recovery_target_inclusive
// (their check hooks validated them when the configuration was loaded).
func recoveryStop(registry *misc.Registry) xlog.RecoveryStop {
	stop := xlog.RecoveryStop{Inclusive: boolGUC(registry, "recovery_target_inclusive", true)}
	if value := stringGUC(registry, "recovery_target_lsn", ""); value != "" {
		stop.LSN, stop.Set = misc.ParsePGLSN(value)
	}
	if xid, set, ok := misc.ParseRecoveryTargetXid(stringGUC(registry, "recovery_target_xid", "")); set && ok {
		stop.Xid, stop.XidSet = xid, true
	}
	if name := stringGUC(registry, "recovery_target_name", ""); name != "" {
		stop.Name, stop.NameSet = name, true
	}
	if stringGUC(registry, "recovery_target", "") == "immediate" {
		stop.Immediate = true
	}
	if value := stringGUC(registry, "recovery_target_time", ""); value != "" {
		// validateRecoveryParameters: timestamptz_in in the server's zone.
		if t, err := executor.ParseTimestamptzText(value, stringGUC(registry, "timezone", "")); err == nil {
			const pgEpochUnixMicros = 946684800 * 1000000
			stop.Time, stop.TimeSet = t.UnixMicro()-pgEpochUnixMicros, true
		}
	}
	return stop
}

// recoveryTargetTimeError is recovery_target_time's parse failure, which
// PG's check hook reports as the startup FATAL `invalid value for parameter
// "recovery_target_time"`; nil when the value is empty or parses.
func recoveryTargetTimeError(registry *misc.Registry) error {
	value := stringGUC(registry, "recovery_target_time", "")
	if value == "" {
		return nil
	}
	if _, err := executor.ParseTimestamptzText(value, stringGUC(registry, "timezone", "")); err != nil {
		return fmt.Errorf(`invalid value for parameter "recovery_target_time": "%s"`, value)
	}
	return nil
}

// checkSingleRecoveryTarget is error_multiple_recovery_targets: at most one
// recovery target may be set. PG raises it from the target GUCs' assign
// hooks while the configuration loads, so the server does not start.
func checkSingleRecoveryTarget(registry *misc.Registry) error {
	set := 0
	for _, name := range []string{"recovery_target", "recovery_target_lsn", "recovery_target_name", "recovery_target_time", "recovery_target_xid"} {
		if stringGUC(registry, name, "") != "" {
			set++
		}
	}
	if set > 1 {
		return &xlog.RestoreFatalError{
			Msg:    "multiple recovery targets specified",
			Detail: `At most one of "recovery_target", "recovery_target_lsn", "recovery_target_name", "recovery_target_time", "recovery_target_xid" may be set.`,
		}
	}
	return nil
}

// recoveryTargetAction is recovery_target_action as validateRecoveryParameters
// leaves it: 'pause' becomes 'shutdown' when hot_standby is off.
func recoveryTargetAction(registry *misc.Registry) string {
	action := stringGUC(registry, "recovery_target_action", "pause")
	if action == "pause" && !boolGUC(registry, "hot_standby", true) {
		return "shutdown"
	}
	return action
}

// shutdownAtRecoveryTarget is recovery_target_action = 'shutdown': the startup
// process logs "shutdown at recovery target" and exits, the postmaster shuts
// down normally, the checkpointer's shutdown restartpoint records
// DB_SHUTDOWNED_IN_RECOVERY, and the signal file stays — the next start
// recovers again. No promotion, no WAL written.
//
// end and tli are where replay stopped: the server must not become consistent
// before that, for the pages have it all.
func shutdownAtRecoveryTarget(rt *initdb.Runtime, end uint64, tli uint32, logger *slog.Logger, stderr io.Writer) int {
	rt.SetImmediateShutdown()
	if err := control.UpdateControlFile(rt.DataDir, func(cd *control.ControlFileData) {
		if cd.MinRecoveryPoint < end {
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = end, max(tli, cd.CheckPointCopyThisTLI)
		}
		cd.State = control.DBStateShutdownedInRecovery
		cd.Time = time.Now().Unix()
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "goopg start: shutdown at recovery target: could not update pg_control: %v\n", err)
		return 1
	}
	logger.Info("shutdown at recovery target")
	return 0
}

// recoveryConsistencyPoint is the replay position at which a standby's
// recovery becomes consistent, from pg_control as InitWalRecovery leaves it:
// minRecoveryPoint, raised to the checkpoint's redo when older, and the
// backup's end point. endRequired says that instead of the last the
// XLOG_BACKUP_END record gives the position. A missing pg_control makes
// recovery consistent at once.
func recoveryConsistencyPoint(dataDir string) (at uint64, endRequired bool) {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil {
		return 0, false
	}
	at = max(cd.MinRecoveryPoint, cd.CheckPointCopyRedo, cd.BackupEndPoint)
	return at, cd.BackupEndRequired && cd.BackupEndPoint == 0
}

func (sc *standbyController) setConsistencyPoint(at uint64, endRequired bool) {
	sc.consistentAt.Store(at)
	sc.backupEndRequired.Store(endRequired)
}

// backupEnd is installed in the replayer for the end of the backup the standby
// was made from.
func (sc *standbyController) backupEnd(end uint64) error {
	if err := xlog.ClearBackup(sc.rt.DataDir, end); err != nil {
		return err
	}
	sc.consistentAt.Store(max(sc.consistentAt.Load(), end))
	sc.backupEndRequired.Store(false)
	return nil
}

// Consistent is reachedConsistency for hot standby: whether replay has
// passed the consistency point (CheckRecoveryConsistency). It latches, and
// logs PG's "consistent recovery state reached at X/X" the first time it is
// observed.
func (sc *standbyController) Consistent() bool {
	if sc.consistent.Load() {
		return true
	}
	if sc.backupEndRequired.Load() {
		return false
	}
	applied := uint64(0)
	if sc.replayer != nil {
		applied = sc.replayer.ApplyLSN()
	}
	if applied < sc.consistentAt.Load() {
		return false
	}
	if sc.consistent.CompareAndSwap(false, true) && sc.logger != nil {
		sc.logger.Info(fmt.Sprintf("consistent recovery state reached at %X/%X", uint32(applied>>32), uint32(applied)))
	}
	return true
}

// endInterruptedCrashRecovery ends goopg start when a shutdown request
// stopped initdb.Open's crash replay. Nothing was written to WAL (replay
// runs before the WAL writer opens). A fast shutdown is upstream's
// shutdown during recovery: the checkpointer's shutdown restartpoint finds
// no new checkpoint and records DB_SHUTDOWNED_IN_RECOVERY
// (CreateRestartPoint's skip arm with CHECKPOINT_IS_SHUTDOWN); an
// immediate shutdown (SIGQUIT) writes nothing, leaving
// DB_IN_CRASH_RECOVERY. Either way the next start replays from the same
// redo point. Exit 0, as the postmaster's normal shutdown exit.
func endInterruptedCrashRecovery(dataDir string, immediate bool, logger *slog.Logger, stderr io.Writer) int {
	if immediate {
		return 0
	}
	logger.Info("received fast shutdown request during crash recovery; recovery not completed")
	if err := control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		cd.State = control.DBStateShutdownedInRecovery
		cd.Time = time.Now().Unix()
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "goopg start: crash recovery: could not update pg_control: %v\n", err)
		return 1
	}
	return 0
}

// recoveryPause serves pg_wal_replay_pause / pg_wal_replay_resume /
// pg_get_wal_replay_pause_state (xlogfuncs.c) from the stream replayer's
// pause state. M0149-0013.
func (sc *standbyController) recoveryPause(action string) (string, bool) {
	if sc.replayer == nil {
		return "not paused", false
	}
	if sc.promoted.Load() || sc.promoteTriggered.Load() {
		return sc.replayer.PauseState(), true
	}
	switch action {
	case "pause":
		sc.replayer.RequestPause()
	case "resume":
		sc.replayer.Resume()
	}
	return sc.replayer.PauseState(), false
}

// startWalReceiverForStandby starts the streaming walreceiver (the
// XLOG_FROM_STREAM source).
func startWalReceiverForStandby(rcvCtx context.Context, rcvDone chan struct{}, rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger, replayer *xlog.StreamReplayer, systemID uint64, rcvWALDir string) {
	var forceReply <-chan struct{}
	if replayer != nil {
		forceReply = replayer.ApplyFeedback()
	}
	replication.StartWalReceiver(rcvCtx, rcvDone, replication.WalReceiverLauncherConfig{
		WAL:          rt.WAL,
		Receivers:    rt.WalReceivers,
		Activity:     rt.Activity,
		Registry:     registry,
		Logger:       logger,
		ApplyLSNFunc: standbyApplyLSNFunc(replayer),
		ForceReply:   forceReply,
		// M0149-0077i: hot_standby_feedback (SIGHUP, read per message) and
		// GetReplicationHorizons for the 'h' message.
		HSFeedbackFunc: func() (bool, uint32, uint32) {
			if rt.TxnMgr == nil {
				return false, 0, 0
			}
			xmin, catalogXmin := rt.TxnMgr.ReplicationHorizons()
			return boolGUC(registry, "hot_standby_feedback", false), uint32(xmin), uint32(catalogXmin)
		},
		SystemID: systemID,
		WALDir:   rcvWALDir,
		OnEndOfTimeline: func(eot *replication.EndOfTimeline) {
			if rcvWALDir == "" {
				return
			}
			if _, err := followUpstreamTimeline(rt.WAL, rcvWALDir, rt.DataDir, recoveryTargetTimeline(registry), logger); err != nil {
				logger.Warn("standby: could not follow the upstream's timeline switch", "err", err)
			}
		},
	})
}

// runArchiveThenStream feeds a standby without primary_conninfo from the
// archive until a reload sets primary_conninfo (PGC_SIGHUP), then switches
// to streaming, as WaitForWALToBecomeAvailable does: the walreceiver starts
// at the segment holding the next record replay needs
// (RequestXLogStreaming rounds the start down to the segment), on the
// current timeline, and re-receives that segment over what the archive
// supplied — past an invalid record the archive copy is not the WAL the
// upstream has (043_no_contrecord_switch, M0149-0028). done closes once
// both the feeder and any walreceiver have exited.
func runArchiveThenStream(ctx context.Context, done chan struct{}, rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger, replayer *xlog.StreamReplayer, systemID uint64, rcvWALDir string) {
	defer close(done)
	feedCtx, feedCancel := context.WithCancel(ctx)
	defer feedCancel()
	feedDone := make(chan struct{})
	go runArchiveFeeder(feedCtx, feedDone, rt, registry, logger)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for stringGUC(registry, "primary_conninfo", "") == "" {
		select {
		case <-ctx.Done():
			<-feedDone
			return
		case <-feedDone:
			return // a FATAL restore failure
		case <-tick.C:
		}
	}
	feedCancel()
	<-feedDone
	if rt.WAL != nil && replayer != nil {
		segSize := uint64(rt.WAL.SegmentSize())
		next := replayer.ApplyLSN()
		if err := rt.WAL.RewindTo(next - next%segSize); err != nil {
			logger.Warn("standby mode: could not rewind WAL to the streaming start point", "err", err)
		}
	}
	rcvDone := make(chan struct{})
	startWalReceiverForStandby(ctx, rcvDone, rt, registry, logger, replayer, systemID, rcvWALDir)
	<-rcvDone
}

// removeRecoveryFiles drops pg_wal/RECOVERYXLOG and RECOVERYHISTORY, as
// exitArchiveRecovery does at the end of archive recovery (M0149-0018c).
func removeRecoveryFiles(walDir string) {
	_ = os.Remove(filepath.Join(walDir, xlog.RecoveryXLogName))
	_ = os.Remove(filepath.Join(walDir, xlog.RecoveryHistoryName))
}

// startStandbyFromBackupLabel moves an empty WAL writer to the redo segment of
// backup_label (else of pg_control's checkpoint) so the archive feeder fetches
// and the replayer reads from there. If the label's WAL was in pg_wal,
// initdb.Open has used the label.
func startStandbyFromBackupLabel(rt *initdb.Runtime, logger *slog.Logger) {
	if rt == nil || rt.WAL == nil || rt.DataDir == "" {
		return
	}
	label, haveLabel, err := xlog.ReadBackupLabel(rt.DataDir)
	if err != nil {
		logger.Warn(err.Error())
		haveLabel = false
	}
	var redo uint64
	if haveLabel {
		redo = label.StartLSN
	} else if cd, cerr := control.ReadControlFile(rt.DataDir); cerr == nil && cd != nil {
		redo = cd.CheckPointCopyRedo
	}
	segSize := uint64(rt.WAL.SegmentSize())
	if rt.WAL.WrittenLSN() == 0 && redo >= segSize {
		if err := rt.WAL.StartAt(redo / segSize * segSize); err != nil {
			logger.Warn("standby mode: could not position the WAL writer at the redo segment", "err", err)
		}
	}
	if haveLabel {
		if err := label.AdoptLocation(rt.DataDir); err != nil {
			logger.Warn(err.Error())
		}
	}
}

// standbyRecoveryTarget installs the standby's recovery target on its
// replayer: when replay reaches it, the stop is logged as PG logs it
// ("recovery stopping …"), and recovery_target_action decides what follows —
// pause waits at the end of recovery ("pausing at the end of recovery",
// promoting on pg_wal_replay_resume), promote promotes, shutdown stops the
// server. No target means no option. M0149-0023b.
func standbyRecoveryTarget(registry *misc.Registry, logger *slog.Logger, scRef *atomic.Pointer[standbyController]) func(*xlog.StreamReplayer) {
	stop := recoveryStop(registry)
	if !stop.Requested() {
		return func(*xlog.StreamReplayer) {}
	}
	controller := func() *standbyController {
		for scRef.Load() == nil { // redo in initdb.Open can have ended at the target
			time.Sleep(time.Millisecond)
		}
		return scRef.Load()
	}
	promote := func() {
		if err := controller().Promote(context.Background()); err != nil {
			logger.Warn("promotion at recovery target failed", "err", err)
		}
	}
	return func(sr *xlog.StreamReplayer) {
		sr.SetRecoveryTarget(xlog.ReplayTarget{
			Stop: stop,
			Consistent: func() bool {
				return controller().Consistent()
			},
			ConsistentAt: func(end uint64) bool {
				sc := controller()
				return !sc.backupEndRequired.Load() && end >= sc.consistentAt.Load()
			},
			Reached: func(ev xlog.StopEval) bool {
				logger.Info(ev.Result().StopMessage())
				sc := controller()
				sc.stopped.Store(&ev)
				if !sc.Consistent() {
					err := xlog.ErrStopBeforeConsistent()
					logger.Log(context.Background(), xlog.LogLevelFatal, err.Error())
					fatalShutdown()
					return false
				}
				switch recoveryTargetAction(registry) {
				case "pause":
					logPauseAtEnd(logger)
					return true
				case "promote":
					go promote()
				default: // shutdown
					logger.Info("shutdown at recovery target")
					fatalShutdown()
				}
				return false
			},
			Resumed: func() { go promote() },
		})
	}
}

// restoreReplayedPrepared is RecoverPreparedTransactions at the end of
// recovery: every prepared transaction replay registered and saw no
// COMMIT/ABORT PREPARED for gets a proc slot holding its xid, ready to hand
// to the server. Transactions already in known (restored at startup from
// pg_twophase) are skipped. Shared by a standby's promotion and archive
// recovery (M0149-0015b, M0149-0024).
func restoreReplayedPrepared(rt *initdb.Runtime, logger *slog.Logger, known []initdb.RecoveredPrepared) []initdb.RecoveredPrepared {
	if rt == nil || rt.TxnMgr == nil {
		return nil
	}
	have := map[storage.TransactionID]bool{}
	for _, k := range known {
		have[k.XID] = true
	}
	var out []initdb.RecoveredPrepared
	for _, p := range rt.TxnMgr.PreparedXacts() {
		if have[p.XID] {
			continue
		}
		tx, err := rt.TxnMgr.RestorePrepared(p)
		if err != nil {
			logger.Warn("could not restore prepared transaction", "xid", p.XID, "gid", p.GID, "err", err)
			continue
		}
		st, _ := xlog.ParseTwoPhaseState(p.State)
		logger.Info("recovering prepared transaction", "xid", p.XID, "gid", p.GID, "subxacts", len(p.Subxacts))
		out = append(out, initdb.RecoveredPrepared{
			GID: p.GID, XID: p.XID, Tx: tx, Database: st.Database, Owner: st.Owner, PreparedAt: st.PreparedAt, Locks: st.Locks,
		})
	}
	return out
}

// standbySlotSyncConfig is what the slot sync worker reads from this
// standby: its flush position (GetStandbyFlushRecPtr), the redo pointer
// (GetRedoRecPtr) and get_database_oid. M0149-0038.
func standbySlotSyncConfig(rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger, scRef *atomic.Pointer[standbyController]) replication.SlotSyncConfig {
	return replication.SlotSyncConfig{
		Registry: registry,
		Slots:    rt.Slots,
		Logger:   logger,
		StandbyFlushLSN: func() uint64 {
			sc := scRef.Load()
			if sc == nil {
				return 0
			}
			receive, replay := sc.recoveryLSNs()
			return max(receive, replay)
		},
		RedoLSN: func() uint64 {
			if rt.Checkpointer != nil {
				if r := rt.Checkpointer.CheckpointRedoLSN(); r > 0 {
					return r - 1
				}
			}
			if r := control.StartupRedoLSN1(rt.DataDir); r > 0 {
				return r - 1
			}
			return 0
		},
		DatabaseOID: func(name string) (uint32, bool) {
			im, ok := rt.Catalog.(*catalog.InMemory)
			if !ok || im == nil {
				return 0, false
			}
			return im.DatabaseDisplayOIDByName(name)
		},
		Promoting: func() bool {
			sc := scRef.Load()
			return sc != nil && (sc.promoting.Load() || sc.promoteTriggered.Load() || sc.promoted.Load())
		},
	}
}

// standbyLimitTime is GetStandbyLimitTime (standby.c): how long replay may
// wait for a conflicting standby session before cancelling it —
// max_standby_streaming_delay from now; the zero time (a delay of -1) waits
// forever. PG counts from the last WAL receipt time, and uses
// max_standby_archive_delay for WAL restored from the archive. M0149-0031a.
func standbyLimitTime(registry *misc.Registry) time.Time {
	d := intGUC(registry, "max_standby_streaming_delay", 30000)
	if d < 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(d) * time.Millisecond)
}

// pauseAtRecoveryTarget is recovery_target_action = 'pause' for a server with
// recovery.signal: it stays in recovery and takes read-only connections, as a
// standby does, until pg_wal_replay_resume or a promotion ends the recovery.
func pauseAtRecoveryTarget(parent context.Context, rt *initdb.Runtime, end archiveRecoveryEnd, logger *slog.Logger, wired <-chan struct{}) *standbyController {
	rplCtx, rplCancel := context.WithCancel(parent)
	sigCtx, sigCancel := context.WithCancel(parent)
	sc := &standbyController{
		wired: wired, rt: rt, logger: logger, archiveEnd: &end, walLevel: end.WalLevel,
		receiverCancel: func() {}, receiverDone: make(chan struct{}),
		replayerCancel: rplCancel, replayerDone: make(chan struct{}),
		signalCancel: sigCancel, signalDone: make(chan struct{}),
	}
	close(sc.receiverDone)
	sc.consistent.Store(true)
	rt.Standby = true
	if rt.TxnMgr != nil {
		rt.TxnMgr.SetInRecovery(true)
	}
	if rt.Pool != nil {
		rt.Pool.SetHotStandby(true)
	}
	replayed := end.Recovery.EndOfLog
	if replayed == 0 && rt.WAL != nil {
		replayed = rt.WAL.WrittenLSN()
	}
	sc.replayer = xlog.NewStreamReplayer(rt.StorageMgr, replayed)
	if rt.Checkpointer != nil {
		rt.Checkpointer.SetReplayPositionSource(sc.replayer.ApplyLSN)
	}
	promote := func() {
		if err := sc.Promote(context.Background()); err != nil {
			logger.Warn("promotion at recovery target failed", "err", err)
		}
	}
	sc.replayer.SetRecoveryTarget(xlog.ReplayTarget{
		Reached: func(xlog.StopEval) bool {
			logPauseAtEnd(logger)
			return true
		},
		Resumed: func() { go promote() },
	})
	removeStalePromoteSignal(rt.DataDir, logger)
	go func() {
		defer close(sc.replayerDone)
		sc.replayer.HoldAtTarget(rplCtx, xlog.StopEval{})
	}()
	go sc.promoteSignalWatcher(sigCtx)
	return sc
}

func logPauseAtEnd(logger *slog.Logger) {
	logger.Info("pausing at the end of recovery", "hint", "Execute pg_wal_replay_resume() to promote.")
}

// finalizeArchiveRecovery is finalizePromotion for pauseAtRecoveryTarget.
func (sc *standbyController) finalizeArchiveRecovery() error {
	rt := sc.rt
	if rt.TxnMgr != nil {
		sc.restorePreparedAtPromotion()
		if err := rt.TxnMgr.EndRecovery(); err != nil {
			return err
		}
	}
	if err := promoteAfterRecovery(rt, *sc.archiveEnd, sc.logger); err != nil {
		return err
	}
	if rt.Pool != nil {
		rt.Pool.SetHotStandby(false)
	}
	if rt.Checkpointer != nil {
		rt.Checkpointer.SetReplayPositionSource(nil)
	}
	if sc.archiveEnd.ReportParameters != nil {
		if err := sc.archiveEnd.ReportParameters(); err != nil {
			return err
		}
	}
	rt.Standby = false
	walArchiver.Wakeup()
	return nil
}

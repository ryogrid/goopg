package xlog

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity/stats"
)

// DirtyPageFlusher is the buffer-pool contract used by the checkpointer.
type DirtyPageFlusher interface {
	FlushAll() error
}

// pacedFlusher is implemented by *storage.Pool so the
// checkpointer can spread dirty-page writeback over a target
// wall-clock window (mirrors upstream's
// checkpoint_completion_target). Optional — flushers that don't
// satisfy it fall back to FlushAll, matching v0 behaviour.
type pacedFlusher interface {
	FlushAllPaced(pacer func(progress float64) error) error
}

// redoPublisher is implemented by *storage.Pool so the checkpointer can
// publish the redo pointer at checkpoint START (before the buffer flush) —
// PG CreateCheckPoint order. Publication is the FPI epoch boundary: the
// pool's per-record pd_lsn<=redo test keys on it, replacing the old
// post-checkpoint ResetCheckpointEpoch sweep whose reset-after-redo-sample
// ordering left an image-less replay window (perf-optimize3-dash/03).
// Optional — checkpointers constructed in tests with a flusher that doesn't
// satisfy this interface keep working.
type redoPublisher interface {
	PublishRedoBarrier(sample func() uint64) uint64
}

// dataFileSyncer is implemented by anything that can fdatasync every
// open data file (e.g. *storage.Pool wrapping *storage.Manager.SyncAll).
// Optional — tests that use stub flushers without storage backing
// keep working; only production checkpoints need durability across
// power loss. M0089-0001.
type dataFileSyncer interface {
	SyncAllDataFiles() error
}

type checkpointWAL interface {
	Append(payload []byte) (uint64, uint64, error)
	FlushUpTo(lsn uint64) error
}

// volumeReporter is implemented by a *Writer so the checkpointer
// can drive the max_wal_size trigger without coupling to the
// concrete type. checkpointWAL stays narrow for tests that don't
// exercise the volume trigger.
type volumeReporter interface {
	WrittenLSN() uint64
}

// CheckpointerConfig controls checkpoint cadence and logging.
// GUCParameters holds the 8 GUC fields that PostgreSQL broadcasts via
// XLOG_PARAMETER_CHANGE so standbys can enforce compatibility via
// CheckRequiredParameterValues (src/backend/access/transam/xlog.c).
// Mirrors `xl_parameter_change` in src/include/access/xlog_internal.h.
type GUCParameters struct {
	MaxConnections     int32
	MaxWorkerProcesses int32
	MaxWalSenders      int32
	MaxPreparedXacts   int32
	MaxLocksPerXact    int32
	// WalLevel: 0=minimal, 1=replica, 2=logical (matches PG's WalLevel enum).
	WalLevel             int32
	WalLogHints          bool
	TrackCommitTimestamp bool
}

// DefaultGUCParameters returns the standard GUC values for a goopg primary
// that matches a PG18 initdb configuration.
func DefaultGUCParameters() GUCParameters {
	return GUCParameters{
		MaxConnections:       100,
		MaxWorkerProcesses:   8,
		MaxWalSenders:        10,
		MaxPreparedXacts:     0,
		MaxLocksPerXact:      64,
		WalLevel:             1, // replica — minimum for streaming replication
		WalLogHints:          false,
		TrackCommitTimestamp: false,
	}
}

type CheckpointerConfig struct {
	// Interval is the period between automatic checkpoints
	// (mirrors upstream's checkpoint_timeout).
	Interval time.Duration
	// MaxWALBytes, when > 0, is upstream's max_wal_size expressed in
	// bytes. It is NOT the trigger distance: like PG, the distance is
	// derived from it by CalculateCheckpointSegments — see
	// checkpointSegments/volumeTriggerFires. Requires the underlying
	// writer to satisfy volumeReporter; otherwise the trigger is a
	// no-op.
	MaxWALBytes uint64
	// VolumeCheckInterval is how often the loop polls
	// WrittenLSN to evaluate the volume trigger between timer
	// ticks. Defaults to 1s when MaxWALBytes is set.
	VolumeCheckInterval time.Duration
	// CompletionTarget is the fraction of Interval over which
	// timer-driven checkpoints spread their dirty-page writeback
	// (mirrors upstream's checkpoint_completion_target). 0
	// disables spreading; values are clamped to [0, 1]. Volume-
	// triggered and SQL-triggered (CheckpointNow) checkpoints
	// always run at IMMEDIATE speed and ignore this knob.
	CompletionTarget float64
	Logger           *slog.Logger
	// SegmentSize is the WAL segment size (default 16 MiB). Only used
	// by EncodeCheckpointCompat to compute the correct first-page
	// header size when encoding a PG-compatible checkpoint record.
	SegmentSize int64
	// DataDir, when non-empty, causes each successful checkpoint to
	// update <DataDir>/global/pg_control via control.UpdateControlFile.
	// When empty the pg_control update is skipped (tests that don't
	// write a real data directory leave this blank).
	DataDir string

	// GUCParams holds the 8 GUC echo fields that are written into pg_control
	// at each checkpoint so a PG standby always reads consistent values.
	// Populated by initdb.Open from DefaultGUCParameters() at server start.
	// M0106-0010 batched-33.
	GUCParams GUCParameters

	// NextXIDFn, when non-nil, is invoked at each checkpoint to read the
	// live "next-to-assign" XID from the MVCC manager so the
	// checkpointCopy.nextXid field in pg_control reflects current XID
	// consumption. Without this hook the field stays at the bootstrap
	// value (FirstNormalTransactionId = 3) and a PG standby attached via
	// basebackup boots with snapshot xmax=3, hiding every tuple created
	// after initdb. M0106-0010 batched-45.
	NextXIDFn func() uint64

	// NextOIDFn, when non-nil, is invoked at each checkpoint to read the
	// live "next-to-assign" OID from the catalog so the
	// checkpointCopy.nextOid field in pg_control and the checkpoint WAL
	// record reflect current OID consumption. Without this hook the
	// field stays at the hardcoded bootstrap value (FirstNormalObjectId =
	// 16384) and a crashed cluster that had allocated OIDs above 16384
	// cannot recover the OID counter from pg_control alone, requiring
	// pg_catalog.json. M0106-0013.
	NextOIDFn func(shutdown bool) uint32

	// TimelineIDFn, when non-nil, is invoked at each checkpoint to read
	// the LIVE timeline the WAL writer is emitting on (M0131-S18.3).
	// Both the checkpoint record's ThisTimeLineID/PrevTimeLineID and
	// pg_control's checkPointCopy used to be hardcoded to 1, so the first
	// checkpoint after a promotion (M0130-S8.5 finalizePromotion) stomped
	// pg_control back to TLI 1 while the segments on disk were named for
	// TLI 2 — a real PG then PANICs "could not locate a valid checkpoint
	// record". Wired to Writer.TimelineID by initdb.Open; nil keeps the
	// historical TLI 1. PrevTimeLineID mirrors ThisTimeLineID, matching
	// upstream CreateCheckPoint for every non-end-of-recovery checkpoint
	// (xlog.c:7030-7034).
	TimelineIDFn func() uint32

	// FullPageWritesFn, when non-nil, reports the live full_page_writes
	// setting as the buffer pool sees it — upstream samples
	// Insert->fullPageWrites under the WAL insert lock (xlog.c:7041), not
	// the postgresql.conf text, because a runtime ALTER SYSTEM takes
	// effect only at the next XLOG_FPW_CHANGE. The GUC reaches the pool
	// (internal/goopgmain/main.go, Pool.SetFullPageWrites) but never reached
	// pg_control or the checkpoint record before M0131-S18.3. nil keeps
	// the historical unconditional `on`.
	FullPageWritesFn func() bool

	// MultiXactFn reports the multixact counters. nil gives those of a cluster
	// that never had a multixact.
	MultiXactFn func() multixact.Counters

	// OldestXidFn reports the oldest datfrozenxid and its database. nil gives
	// those of a new cluster.
	OldestXidFn func() (xid storage.TransactionID, db uint32)

	// PostCheckpointFn, when non-nil, is called at the end of each
	// successful checkpoint (timed, volume-triggered, or on-demand).
	// initdb.Open wires this to regenerate pg_internal.init files so PG
	// standbys can always attach: crash-recovery WAL replay of
	// RecordKindXactCommitInval unlinks the init files, and the commit-
	// time hook may not run before the next pg_basebackup attempt.
	// Errors are logged as warnings and do not fail the checkpoint.
	// M0106-0011 follow-up (b).
	PostCheckpointFn func() error

	// PostReleaseFn, when non-nil, runs right AFTER the data-file sync
	// phase of every checkpoint (parity bundle D-6): closes cached smgr
	// handles for relations whose backing files vanished since the last
	// checkpoint (upstream smgrdestroyall, checkpointer.c:488-490).
	// Non-fatal errors are logged like sibling hooks.
	PostReleaseFn func() int

	// TruncateCLOGFn, when non-nil, is called at the end of each successful
	// checkpoint AFTER the checkpoint marker is durable, to truncate CLOG
	// (pg_xact) up to the conservative oldest-safe XID (G1). Wiring truncation
	// here makes it durable-ordered: the checkpoint that records the advanced
	// redo point is on disk before any clog segment is removed, so a crash
	// between the two leaves recoverable state. The callee is responsible for
	// computing a conservative horizon (never above OldestXmin or any live
	// snapshot's xmin) and for emitting the CLOG_TRUNCATE WAL record. Errors
	// are logged as warnings and do not fail the checkpoint. G1.
	TruncateCLOGFn func() error

	// TruncateSubtransFn, when non-nil, is called at the end of each
	// successful checkpoint AFTER the checkpoint marker is durable — and at
	// each adopted restartpoint on a standby (CreateRestartPoint) — alongside
	// TruncateCLOGFn, to truncate pg_subtrans (both the in-memory subxact map
	// and its on-disk SLRU mirror) up to the same conservative horizon
	// (M0122-0009). Without this, a long-lived cluster's subxact parent-link
	// tracking grows without bound. The callee is responsible for computing a
	// conservative horizon (never above any live snapshot's xmin); no WAL
	// record is emitted (matches upstream — pg_subtrans truncation is not
	// WAL-logged). Errors are logged as warnings and do not fail the
	// checkpoint, same treatment as TruncateCLOGFn.
	TruncateSubtransFn func() error

	// TruncateMultiXactFn, when non-nil, removes the multixacts that no table
	// can have, at the end of a checkpoint (not of a restartpoint: a standby
	// replays the record).
	TruncateMultiXactFn func() error

	// FlushCLOGFn, when non-nil, is called during the dirty-page flush phase
	// of every checkpoint (timed, volume-triggered, or on-demand) — in the
	// same phase as, and before, the primary buffer-pool flush's redo LSN is
	// sampled — to drain the CLOG buffer pool's dirty pages. This bounds how
	// long an async commit's deferred CLOG write-back
	// (mvcc.CLog.setStatusWithLSN, M0117-0007 Part B continuation) can stay
	// unflushed: without it, a CLOG page dirtied by synchronous_commit=off
	// commits would rely solely on a later synchronous commit's group flush
	// or LRU eviction, unbounded on an all-async workload. Wired to
	// mvcc.CLog.FlushAll. Unlike PostCheckpointFn/TruncateCLOGFn, an error
	// here fails the checkpoint (same treatment as the primary flush): a
	// checkpoint whose redo LSN advances past commits whose CLOG state
	// failed to flush would leave crash recovery unable to reconstruct that
	// state (recovery only replays WAL from the checkpoint's redo LSN
	// onward).
	FlushCLOGFn func() error

	// PGCompatCheckpoints, when true, writes an 88-byte PG18 CheckPoint
	// struct with the EXPLICIT checkpoint opcode (EncodeCheckpointPG:
	// XLOG_CHECKPOINT_SHUTDOWN for shutdown checkpoints, ONLINE otherwise —
	// A9-checkpoint-opcode), preceding every ONLINE checkpoint with an
	// XLOG_RUNNING_XACTS record (upstream LogStandbySnapshot, xlog.c:7243)
	// so a hot-standby PG reaches STANDBY_SNAPSHOT_READY. When false
	// (default), the legacy 1-byte RecordKindCheckpoint marker is used.
	// Set to true by initdb.Open; tests that do not need PG compatibility
	// leave this false so legacy detection code works.
	PGCompatCheckpoints bool

	// RunningXactsFn, when set alongside PGCompatCheckpoints, supplies the
	// running-transaction snapshot stamped into the XLOG_RUNNING_XACTS
	// record before an ONLINE checkpoint and into CheckPoint.oldestActiveXid:
	// the running top-level xids, the oldest running xid (nextXid when none),
	// and latestCompletedXid (nextXid-1 when idle). Wired to the mvcc
	// manager's snapshot by initdb.Open. When nil, the checkpointer
	// synthesises the idle-system values from NextXIDFn — correct for the
	// bootstrap/immediate checkpoints that run with no user xact in flight.
	RunningXactsFn func() (xids []uint32, oldestRunning, latestCompleted uint32)

	// OnLoopStart/OnLoopEnd, when set, bracket Run's entire timer/volume
	// loop (called once each, not per-checkpoint) so a caller can register
	// this goroutine's identity with the activity registry the same way
	// wal.Config's OnLoopStart/OnLoopEnd let initdb.Open track the WAL
	// writer goroutine (walProcNum). SQL-triggered checkpoints
	// (CheckpointNow, called directly from a client backend's own
	// goroutine) do not go through Run and so are unaffected — they keep
	// attributing to the calling backend's own already-registered identity.
	// Without this the timer/volume-driven checkpointer's dirty-page
	// flushes (flushDirty → accountCheckpointerWrite) have no registered
	// goroutine to attribute a wait event to (M0122-0003 writeback
	// simplification 3 follow-up).
	OnLoopStart func()
	OnLoopEnd   func()

	// BeforeOldWALRemoval runs where CreateCheckPoint reaches
	// INJECTION_POINT("checkpoint-before-old-wal-removal") (xlog.c): after
	// the checkpoint record and before old WAL segments are removed. A test
	// that attaches a wait action there holds the checkpoint at that point.
	// M0149-0079a.
	BeforeOldWALRemoval func()
	// BeforeRestartpointSlotInvalidation runs where CreateRestartPoint
	// reaches INJECTION_POINT("restartpoint-before-slot-invalidation")
	// (xlog.c): after the restartpoint's old-segment horizon is known,
	// before InvalidateObsoleteReplicationSlots and the WAL removal. nil:
	// none. M0149-0038.
	BeforeRestartpointSlotInvalidation func()
}

func (c *CheckpointerConfig) withDefaults() {
	if c.Interval <= 0 {
		c.Interval = 10 * time.Second
	}
	if c.VolumeCheckInterval <= 0 {
		c.VolumeCheckInterval = time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// Checkpointer periodically flushes dirty pages and writes a
// checkpoint marker to WAL.
type Checkpointer struct {
	// twoPhaseFn is CheckPointTwoPhase (SetTwoPhaseCheckpointFn).
	twoPhaseFn atomic.Pointer[func(redo uint64) error]
	// shutdownSlotsFn is Slots.LimitSavedLSNs (SetShutdownSlotsFn).
	shutdownSlotsFn atomic.Pointer[func(recordLSN uint64)]
	// saveSlotsFn is Slots.SaveDirty (SetSaveSlotsFn).
	saveSlotsFn atomic.Pointer[func() error]

	flusher DirtyPageFlusher
	wal     checkpointWAL
	cfg     CheckpointerConfig

	// recoveryMode is set for a physical standby.  Recovery may flush dirty
	// data pages, but it must never manufacture a local checkpoint record:
	// the standby WAL stream is owned by the primary and its reconnect LSN is
	// derived from that stream's durable tail.
	recoveryMode atomic.Bool
	// restartPointSrc, set on a standby, reports the last checkpoint record
	// replay applied; runRecoveryFlush adopts it into pg_control after the
	// flush, as CreateRestartPoint does (M0122-0013). nil: no restartpoints.
	restartPointSrc atomic.Pointer[func() (ReplayedCheckpoint, bool)]
	// replayPosSrc, set on a standby, reports the replay position (the
	// end of the last applied record, in WrittenLSN's units). In recovery
	// the max_wal_size trigger measures it instead of the received WAL, as
	// PG's XLogPageRead tests XLogCheckpointNeeded(readSegNo) on the segment
	// replay is reading (M0122-0013). nil: the writer's position.
	replayPosSrc atomic.Pointer[func() uint64]
	// recoveryVolumeSegNo is the replay segment of the last recovery
	// volume request (+1; 0 before any): a request fires only from a newer
	// segment, PG's evaluation point — XLogPageRead tests once per segment
	// it leaves, not on every poll.
	recoveryVolumeSegNo atomic.Uint64

	// retainer, when non-nil, runs after each successful
	// checkpoint marker is durable. The slot-aware production
	// implementation lives in retention.go; tests can wire a
	// fake. nil disables WAL pruning entirely (the v0 default —
	// caller opts in by passing SetRetainer).
	retainer Retainer
	// archiveCleanupSrc reports archive_cleanup_command's current value
	// (PGC_SIGHUP, read at each restartpoint); nil: none (M0122-0013).
	archiveCleanupSrc atomic.Pointer[func() string]

	// The settings that a reload changes while the loop runs: checkpoint_timeout
	// (ns), max_wal_size (bytes) and checkpoint_completion_target (the bits of
	// the float64). cfg has only their first values.
	intervalNS             atomic.Int64
	maxWALBytes            atomic.Uint64
	completionTargetBits   atomic.Uint64
	lastCheckpointLSN      atomic.Uint64
	lastCheckpointRedoLSN  atomic.Uint64
	lastCheckpointStartLSN atomic.Uint64

	// gucOverride holds the settings pg_control echoes, once the server
	// has read them (SetGUCParams, M0149-0020).
	gucOverride atomic.Pointer[GUCParameters]

	// volumeAnchor is the fallback RedoRecPtr for the max_wal_size
	// trigger before this process has completed its first checkpoint:
	// the writer position observed when Run started. Upstream always has
	// a RedoRecPtr — recovery seeds it from the checkpoint it started
	// from — so the elapsed-segment count is measured from "where this
	// server began writing" rather than from LSN 0. Anchoring at 0 would
	// make every restart of a cluster whose WAL has already passed
	// max_wal_size fire a checkpoint on the first poll (M0131-S30.4).
	volumeAnchor atomic.Uint64

	// distMu guards priorRedoLSN/checkPointDistanceEstimate. Checkpoints
	// are infrequent (seconds-to-minutes apart) so a plain mutex — rather
	// than lock-free float CAS — is fine here.
	distMu                     sync.Mutex
	priorRedoLSN               uint64
	checkPointDistanceEstimate float64
	// prevCheckPointDistance is PrevCheckPointDistance: the last cycle's
	// redo distance, printed by LogCheckpointEnd. distMu.
	prevCheckPointDistance float64
	// logCheckpoints is log_checkpoints (default on). M0149-0078i.
	logCheckpoints atomic.Bool

	// runMu makes checkpoints one at a time, as PG's single checkpointer
	// process does: the timer and volume triggers, SQL CHECKPOINT, base
	// backup, promotion and the shutdown checkpoint used to be able to run
	// runCheckpoint concurrently (M0122-0013).
	runMu sync.Mutex
	// pendingImmediate counts callers waiting for runMu that want an
	// IMMEDIATE checkpoint; immediateWake interrupts a spread checkpoint's
	// pacer sleep. Together they are PG's ImmediateCheckpointRequested:
	// CheckpointWriteDelay stops throttling once an immediate request is
	// queued, so the running checkpoint finishes at full speed and the
	// waiter's own checkpoint follows.
	pendingImmediate atomic.Int32
	immediateWake    chan struct{}
	// requestC carries RequestCheckpoint's no-wait requests to Run;
	// loopRunning reports whether Run is serving it.
	requestC    chan struct{}
	loopRunning atomic.Bool

	// Aggregate counters surfaced through pg_stat_checkpointer.
	// Mirror the upstream PG 18 view's counter shape:
	// num_timed     — timer-driven cycles
	// num_requested — SQL CHECKPOINT, CLI ctl, max_wal_size volume
	// write_time_ms — cumulative wall time inside flushDirty
	// statsResetAt  — timestamp of the last counter reset
	//                 (currently only set at construction)
	numTimed     stats.Counter
	numRequested stats.Counter
	numDone      stats.Counter // num_performed: checkpoints completed (M0149-0007)
	writeTimeMs  stats.Counter
	statsResetAt atomic.Int64 // unix nanos
}

// Stats is the snapshot pg_stat_checkpointer renders into a row.
type Stats struct {
	NumTimed          uint64
	NumRequested      uint64
	NumDone           uint64
	WriteTimeMs       uint64
	LastCheckpointLSN uint64
	StatsResetAt      time.Time
}

// Stats returns a coherent counter snapshot. Atomic loads only —
// the result is a point-in-time view, fine for the
// pg_stat_checkpointer virtual table.
func (c *Checkpointer) Stats() Stats {
	return Stats{
		NumTimed:          uint64(c.numTimed.Sum()),
		NumRequested:      uint64(c.numRequested.Sum()),
		NumDone:           uint64(c.numDone.Sum()),
		WriteTimeMs:       uint64(c.writeTimeMs.Sum()),
		LastCheckpointLSN: c.lastCheckpointLSN.Load(),
		StatsResetAt:      time.Unix(0, c.statsResetAt.Load()),
	}
}

// ResetStats is pgstat_reset_of_kind(PGSTAT_KIND_CHECKPOINTER)
// (pg_stat_reset_shared('checkpointer')): the counters restart from zero and
// stats_reset is now. M0149-0007.
func (c *Checkpointer) ResetStats() {
	c.numTimed.Reset()
	c.numRequested.Reset()
	c.numDone.Reset()
	c.writeTimeMs.Reset()
	c.statsResetAt.Store(time.Now().UnixNano())
}

// RestoreStats loads the counters a clean shutdown saved in
// pg_stat/pgstat.stat (pgstat_read_statsfile's checkpointer chunk). A zero
// StatsResetAt keeps the current one. M0149-0007.
func (c *Checkpointer) RestoreStats(s Stats) {
	c.numTimed.Reset()
	c.numRequested.Reset()
	c.numDone.Reset()
	c.writeTimeMs.Reset()
	c.numTimed.Add(int64(s.NumTimed))
	c.numRequested.Add(int64(s.NumRequested))
	c.numDone.Add(int64(s.NumDone))
	c.writeTimeMs.Add(int64(s.WriteTimeMs))
	if !s.StatsResetAt.IsZero() {
		c.statsResetAt.Store(s.StatsResetAt.UnixNano())
	}
}

// NewCheckpointer constructs a checkpointer worker.
func NewCheckpointer(flusher DirtyPageFlusher, wal checkpointWAL, cfg CheckpointerConfig) *Checkpointer {
	cfg.withDefaults()
	c := &Checkpointer{
		flusher:       flusher,
		wal:           wal,
		cfg:           cfg,
		immediateWake: make(chan struct{}, 1),
		requestC:      make(chan struct{}, 1),
	}
	c.intervalNS.Store(int64(cfg.Interval))
	c.maxWALBytes.Store(cfg.MaxWALBytes)
	c.completionTargetBits.Store(math.Float64bits(cfg.CompletionTarget))
	c.statsResetAt.Store(time.Now().UnixNano())
	c.logCheckpoints.Store(true) // log_checkpoints defaults to on (PG 15+)
	return c
}

// LastCheckpointLSN returns the most recent successful checkpoint marker LSN.
func (c *Checkpointer) LastCheckpointLSN() uint64 {
	return c.lastCheckpointLSN.Load()
}

// LastCheckpointRedoLSN returns the REDO LSN for the most recent successful
// checkpoint — the position published at checkpoint START, from which crash
// recovery must replay. Exported for BASE_BACKUP's pg_control update path
// (M0102-0007).
func (c *Checkpointer) LastCheckpointRedoLSN() uint64 {
	return c.lastCheckpointRedoLSN.Load()
}

// LastCheckpointRecordLSN returns the START LSN (1-based) of the most recent
// checkpoint RECORD itself — the value backup_label's CHECKPOINT LOCATION and
// pg_control's CheckPoint field must carry. A9-checkpoint-opcode made this
// distinct from the redo point: an ONLINE checkpoint's record is preceded by
// an XLOG_RUNNING_XACTS record (and, in general, by any records appended
// after redo was captured), so a standby that looks for the checkpoint AT
// redo finds the wrong record ("invalid resource manager ID in checkpoint
// record"). Returns 0 if no checkpoint has completed yet.
func (c *Checkpointer) LastCheckpointRecordLSN() uint64 {
	return c.lastCheckpointStartLSN.Load()
}

// updateCheckPointDistanceEstimate mirrors upstream's
// UpdateCheckPointDistanceEstimate (xlog.c): a moving average of the WAL
// bytes generated between successive checkpoints' redo LSNs, consulted by
// SlotAwareRetainer to size WAL-segment recycling (XLOGfileslop, M0122-0009
// follow-up). The average declines slowly when a cycle used less WAL than
// estimated, but jumps immediately when a cycle used more — biased toward
// the peak load rather than a plain average, so a bursty workload isn't
// underestimated right after a quiet period. The very first checkpoint
// (priorRedoLSN still 0) has nothing to compare against and leaves the
// estimate at its zero value.
func (c *Checkpointer) updateCheckPointDistanceEstimate(redoLSN uint64) {
	c.distMu.Lock()
	defer c.distMu.Unlock()
	prior := c.priorRedoLSN
	c.priorRedoLSN = redoLSN
	if prior == 0 || redoLSN <= prior {
		return
	}
	c.addCheckPointDistanceLocked(float64(redoLSN - prior))
}

// addCheckPointDistanceLocked folds one cycle's redo distance into the
// estimate (UpdateCheckPointDistanceEstimate's body). distMu held.
func (c *Checkpointer) addCheckPointDistanceLocked(nbytes float64) {
	c.prevCheckPointDistance = nbytes // PrevCheckPointDistance
	if c.checkPointDistanceEstimate < nbytes {
		c.checkPointDistanceEstimate = nbytes
	} else {
		c.checkPointDistanceEstimate = 0.90*c.checkPointDistanceEstimate + 0.10*nbytes
	}
}

// noteRestartPointDistance is CreateRestartPoint's estimate step (xlog.c):
// PriorRedoPtr is pg_control's checkPointCopy.redo as it stood before the
// restartpoint replaced it, and UpdateCheckPointDistanceEstimate(RedoRecPtr -
// PriorRedoPtr) runs before the old WAL is removed, so the removal's spare-
// segment sizing sees this cycle. Unlike the primary path, the prior redo
// comes from pg_control, so a standby's first restartpoint after a start
// already measures a distance. The adopted redo becomes priorRedoLSN, which
// the next checkpoint after a promotion measures from, as PG's would from
// pg_control (M0122-0013).
func (c *Checkpointer) noteRestartPointDistance(priorRedo, redo uint64) {
	c.distMu.Lock()
	defer c.distMu.Unlock()
	c.priorRedoLSN = redo
	if priorRedo == 0 || redo <= priorRedo {
		return
	}
	c.addCheckPointDistanceLocked(float64(redo - priorRedo))
}

// CheckPointDistanceEstimate returns the current moving-average estimate
// (bytes) of inter-checkpoint WAL volume. Exported so SlotAwareRetainer can
// size WAL-segment recycling; 0 before the second checkpoint of a run
// completes (no distance to measure yet).
func (c *Checkpointer) CheckPointDistanceEstimate() float64 {
	c.distMu.Lock()
	defer c.distMu.Unlock()
	return c.checkPointDistanceEstimate
}

// CheckpointRedoLSN is the executor.Checkpointer interface method.
func (c *Checkpointer) CheckpointRedoLSN() uint64 {
	return c.lastCheckpointRedoLSN.Load()
}

// SetInterval updates the periodic checkpoint cadence. Call before
// Run starts; once Run is in flight the ticker is already armed
// against the original interval and a change here only affects a
// subsequent Run invocation. The control-socket reload path will
// hook into this once it observes the GUC registry.
// SetTwoPhaseCheckpointFn installs CheckPointTwoPhase, called with each
// checkpoint's redo pointer once the data files are synced.
func (c *Checkpointer) SetTwoPhaseCheckpointFn(fn func(redo uint64) error) {
	c.twoPhaseFn.Store(&fn)
}

// SetShutdownSlotsFn installs the replication slots' part of a shutdown
// checkpoint (CheckPointReplicationSlots). It is called with the 0-based
// position of the checkpoint record before that record is written, when no
// walsender can have sent it yet. M0149-0083b.
func (c *Checkpointer) SetShutdownSlotsFn(fn func(recordLSN uint64)) {
	c.shutdownSlotsFn.Store(&fn)
}

// SetSaveSlotsFn installs CheckPointReplicationSlots' save of the slots that
// changed only in memory (Slots.SaveDirty); every checkpoint calls it, the
// shutdown checkpoint after the shutdown slots function.
func (c *Checkpointer) SetSaveSlotsFn(fn func() error) {
	c.saveSlotsFn.Store(&fn)
}

func (c *Checkpointer) SetInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	c.intervalNS.Store(int64(d))
}

func (c *Checkpointer) interval() time.Duration { return time.Duration(c.intervalNS.Load()) }

func (c *Checkpointer) completionTarget() float64 {
	return math.Float64frombits(c.completionTargetBits.Load())
}

// SetMaxWALBytes updates the volume-driven trigger threshold,
// mirroring upstream's max_wal_size. Call before Run starts.
// Zero disables the trigger.
func (c *Checkpointer) SetMaxWALBytes(b uint64) {
	c.maxWALBytes.Store(b)
}

// SetRetainer installs the post-marker WAL pruning hook. nil
// disables pruning (the v0 default). Production wiring passes a
// *SlotAwareRetainer that consults the replication-slot registry.
// Call before Run starts.
// SetArchiveCleanupCommandSource installs the reader of
// archive_cleanup_command, which a standby's restartpoint runs once it has
// adopted a replayed checkpoint (CreateRestartPoint, xlog.c). nil: none.
func (c *Checkpointer) SetArchiveCleanupCommandSource(fn func() string) {
	if c == nil {
		return
	}
	if fn == nil {
		c.archiveCleanupSrc.Store(nil)
		return
	}
	c.archiveCleanupSrc.Store(&fn)
}

func (c *Checkpointer) SetRetainer(r Retainer) {
	c.retainer = r
}

// SetCompletionTarget updates the spread fraction (0 disables
// spreading, 1 spreads across the full Interval). Out-of-range
// values are clamped.
func (c *Checkpointer) SetCompletionTarget(t float64) {
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	c.completionTargetBits.Store(math.Float64bits(t))
}

// Run starts the periodic checkpoint loop and returns when ctx is canceled.
func (c *Checkpointer) Run(ctx context.Context) error {
	// Parity D-2: timer (not ticker) so a reloaded checkpoint_timeout is
	// picked up at the next fire.
	timer := time.NewTimer(c.interval())
	defer timer.Stop()

	// volumeTicker is non-nil only when MaxWALBytes is set AND
	// the writer can report its written LSN. Polling once a
	// second between timeout ticks is fine — checkpoints take
	// far longer than that.
	var volumeC <-chan time.Time
	vr, _ := c.wal.(volumeReporter)
	if c.maxWALBytes.Load() > 0 && vr != nil {
		// Seed the pre-first-checkpoint RedoRecPtr stand-in — see
		// volumeAnchor's doc comment.
		c.volumeAnchor.Store(vr.WrittenLSN())
		vt := time.NewTicker(c.cfg.VolumeCheckInterval)
		defer vt.Stop()
		volumeC = vt.C
	}

	// The hooks fire only once the loop is fully ARMED — after the
	// volume anchor is seeded, not before it (AI-20260813-005117-008).
	// The anchor is read from the writer inside this goroutine while the
	// caller that spawned Run keeps appending, so "Run has started" is
	// only an observable, useful fact once the anchor is stored: a waiter
	// that unblocks earlier can still race its own appends ahead of the
	// seed and be absorbed into the anchor, which silently widens the
	// first max_wal_size window. Production semantics are unchanged —
	// both hooks still bracket the entire timer/volume loop.
	c.loopRunning.Store(true)
	defer c.loopRunning.Store(false)
	if c.cfg.OnLoopStart != nil {
		c.cfg.OnLoopStart()
	}
	if c.cfg.OnLoopEnd != nil {
		defer c.cfg.OnLoopEnd()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.requestC:
			// RequestCheckpoint: a forced, spread checkpoint — PG's
			// CHECKPOINT_FORCE without IMMEDIATE. No idle skip (FORCE);
			// counted as requested, not timed.
			if err := c.runCheckpointOpts(ctx, checkpointOpts{spread: true, force: true}); err != nil {
				c.cfg.Logger.Warn("requested checkpoint failed", "err", err)
			}
		case <-timer.C:
			// Idle skip (xlog.c:7005–7019): a timeout checkpoint that would
			// start at the same WAL position as the last completed one is a
			// no-op upstream — nothing to flush, redo unchanged. Skip when
			// nothing has been written since the last anchor. FORCE /
			// shutdown / volume paths never take this shortcut.
			if vr != nil {
				start := c.lastCheckpointStartLSN.Load()
				if start != 0 && vr.WrittenLSN() <= start {
					continue
				}
			}
			if err := c.runCheckpointOpts(ctx, checkpointOpts{spread: true, timed: true}); err != nil {
				c.cfg.Logger.Warn("checkpoint failed", "err", err)
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(c.interval())
		case <-volumeC:
			if !c.volumeTriggerFires(vr) {
				continue
			}
			// Volume-triggered checkpoints run at IMMEDIATE
			// speed: max_wal_size is a backpressure signal,
			// not a cadence knob.
			if err := c.runCheckpointOpts(ctx, checkpointOpts{causeXLog: true}); err != nil {
				c.cfg.Logger.Warn("volume-triggered checkpoint failed", "err", err)
			}
		}
	}
}

// segmentSize reports the WAL segment size this checkpointer reasons in,
// falling back to the 16 MiB default when the config leaves it unset.
func (c *Checkpointer) segmentSize() uint64 {
	if c.cfg.SegmentSize > 0 {
		return uint64(c.cfg.SegmentSize)
	}
	return uint64(WALSegmentSize())
}

// checkpointSegments mirrors upstream's CalculateCheckpointSegments
// (xlog.c:2170-2198): max_wal_size is the ceiling on WAL kept for one
// checkpoint cycle, and a spread checkpoint itself consumes
// checkpoint_completion_target more segments while it runs, so the trigger
// distance is max_wal_size / (1 + checkpoint_completion_target) — NOT
// max_wal_size itself. Rounded down, floored at 1, exactly like upstream.
//
// M0131-S30.4: goopg used the raw byte value, so at the shared PG defaults
// (max_wal_size = 1 GiB, checkpoint_completion_target = 0.9, 16 MiB
// segments) it checkpointed every 1024 MiB where PG checkpoints every
// 32 segments = 512 MiB — half as often as the oracle under identical
// settings.
func (c *Checkpointer) checkpointSegments() uint64 {
	segs := uint64(float64(c.maxWALBytes.Load()/c.segmentSize()) / (1.0 + c.completionTargetForSegments()))
	if segs < 1 {
		segs = 1
	}
	return segs
}

// completionTargetForSegments clamps CompletionTarget into [0,1] for the
// segment math. SetCompletionTarget already clamps, but the field is also
// settable directly through a CheckpointerConfig literal.
func (c *Checkpointer) completionTargetForSegments() float64 {
	t := c.completionTarget()
	if t < 0 {
		return 0
	}
	if t > 1 {
		return 1
	}
	return t
}

// volumeTriggerFires reports whether enough WAL segments have elapsed since
// the last checkpoint's REDO point to warrant a new checkpoint, mirroring
// upstream's XLogCheckpointNeeded (xlog.c:2279-2289):
//
//	new_segno >= old_segno + (CheckPointSegments - 1)
//
// with old_segno taken from RedoRecPtr. Two deviations were fixed in
// M0131-S30.4: the distance is now CheckPointSegments (see
// checkpointSegments), and the anchor is the checkpoint's redo point rather
// than the checkpoint RECORD's end LSN. The record trails redo by the whole
// flush phase plus the running-xacts record, so anchoring on it silently
// shortened every window after the first by that gap.
func (c *Checkpointer) volumeTriggerFires(vr volumeReporter) bool {
	if c.maxWALBytes.Load() == 0 {
		return false
	}
	written := vr.WrittenLSN()
	recovery := false
	if src := c.replayPosSrc.Load(); src != nil && c.recoveryMode.Load() {
		// A standby requests a restartpoint by the WAL it has REPLAYED:
		// PG's XLogPageRead (xlogrecovery.c) calls
		// XLogCheckpointNeeded(readSegNo) when replay leaves a segment, so
		// WAL that has arrived but is not yet replayed (a lagging startup
		// process, recovery_min_apply_delay) does not count. Measuring the
		// received WAL requested a restartpoint on every poll once the
		// receiver ran ahead, each one a pg_control read in the skip arm.
		written, recovery = (*src)(), true
	}
	segSize := c.segmentSize()
	// lastCheckpointRedoLSN is stored 1-based (internal convention);
	// convert back to the 0-based byte position segment numbers use.
	anchor := c.volumeAnchor.Load()
	if redo := c.lastCheckpointRedoLSN.Load(); redo > 0 {
		anchor = redo - 1
	}
	newSegNo := written / segSize
	oldSegNo := anchor / segSize
	if newSegNo < oldSegNo {
		return false
	}
	if newSegNo-oldSegNo < c.elapsedSegmentsNeeded() {
		return false
	}
	if recovery {
		// Once per replay segment: a restartpoint adopts only a newer
		// replayed checkpoint, so the anchor may stay put; PG re-requests
		// at the next segment switch, not on every poll.
		if last := c.recoveryVolumeSegNo.Load(); last != 0 && newSegNo+1 <= last {
			return false
		}
		c.recoveryVolumeSegNo.Store(newSegNo + 1)
	}
	return true
}

// elapsedSegmentsNeeded is how many segment boundaries the written (or, on a
// standby, replayed) position must be past the redo segment before a volume
// checkpoint is requested. Upstream tests XLogCheckpointNeeded(new_segno) only
// when a segment is FINISHED (XLogWrite's finishing_seg arm, xlog.c; on a
// standby XLogPageRead when replay leaves readSegNo, xlogrecovery.c), with
// new_segno the finished segment:
//
//	finished >= redoSeg + (CheckPointSegments - 1)
//
// goopg polls a position instead, and a position in segment N means segment
// N-1 is the last finished one, so the same test reads
// N - redoSeg >= CheckPointSegments. Using CheckPointSegments - 1 here fired
// one segment early (M0149-0078k: with max_wal_size = 4MB, 1MB segments and
// the default target, goopg started a checkpoint as soon as the redo segment
// was finished, which invalidated recovery 019's slot one checkpoint early).
// CheckPointSegments is floored at 1, so a position that has not left the
// redo segment never fires, even at a tiny max_wal_size (M0131-S30.4: a bare
// elapsed >= 0 fired on every poll).
func (c *Checkpointer) elapsedSegmentsNeeded() uint64 {
	return c.checkpointSegments()
}

// CheckpointNow performs a synchronous, IMMEDIATE-speed
// checkpoint and returns when the marker is durable on disk.
// The SQL `CHECKPOINT` verb and the `goopg ctl` checkpoint
// subcommand both call this. Spread/throttling is bypassed;
// the caller asked for fast.
func (c *Checkpointer) CheckpointNow() error {
	c.announceImmediate()
	defer c.pendingImmediate.Add(-1)
	// The CHECKPOINT command's flags (utility.c): IMMEDIATE | WAIT | FORCE.
	return c.runCheckpointOpts(context.Background(), checkpointOpts{immediate: true, force: true, wait: true})
}

// RequestCheckpoint asks for a forced checkpoint without waiting for it —
// PG's RequestCheckpoint(CHECKPOINT_FORCE) (checkpointer.c): the request
// sets the checkpointer's flags and wakes it, and the checkpoint is spread
// over checkpoint_completion_target like a timed one. Requests made while
// one is pending coalesce, as PG ORs request flags. Reports whether Run is
// serving requests; when it is not (no checkpointer loop: tools, tests) the
// request is dropped and the caller decides what to do.
func (c *Checkpointer) RequestCheckpoint() bool {
	if c == nil || !c.loopRunning.Load() {
		return false
	}
	select {
	case c.requestC <- struct{}{}:
	default: // one is already pending; it will cover this request
	}
	return true
}

// CheckpointEndOfRecovery takes the checkpoint that ends archive recovery
// without a promote trigger — CHECKPOINT_END_OF_RECOVERY | IMMEDIATE | WAIT
// (PerformRecoveryXLogAction, xlog.c). It is a shutdown-type checkpoint
// record on the writer's (new) timeline whose PrevTimeLineID is prevTLI, the
// timeline recovery ended on: PG lets the timeline change only in a
// shutdown checkpoint or an end-of-recovery record, and this one is the
// former. pg_control ends in DB_IN_PRODUCTION (PG stamps DB_SHUTDOWNED here
// and StartupXLOG moves it to production right after).
func (c *Checkpointer) CheckpointEndOfRecovery(prevTLI uint32) error {
	c.announceImmediate()
	defer c.pendingImmediate.Add(-1)
	return c.runCheckpointOpts(context.Background(), checkpointOpts{endOfRecovery: true, prevTLI: prevTLI, immediate: true, wait: true})
}

// announceImmediate registers a waiter for an IMMEDIATE checkpoint and
// wakes a spread checkpoint's pacer so it stops throttling.
func (c *Checkpointer) announceImmediate() {
	c.pendingImmediate.Add(1)
	select {
	case c.immediateWake <- struct{}{}:
	default:
	}
}

// CheckpointShutdown runs a synchronous shutdown checkpoint: identical
// to CheckpointNow except it stamps pg_control's State field with
// DB_SHUTDOWNED instead of DB_IN_PRODUCTION. This mirrors upstream's
// CreateCheckPoint(CHECKPOINT_IS_SHUTDOWN) path (xlog.c), which sets
// ControlFile->state = DB_SHUTDOWNED once a shutdown checkpoint
// completes. It MUST be the last checkpoint of a clean shutdown (goopg
// wires it into Runtime.Close, the final durable checkpoint before WAL
// is closed) so external tools — pg_resetwal, pg_rewind, pg_controldata
// — observe a cleanly-shut-down cluster. goopg's own startup replays
// WAL regardless of State, so this is primarily an on-disk
// compatibility surface (M0110-0004 / RW-002).
func (c *Checkpointer) CheckpointShutdown() error {
	c.announceImmediate()
	defer c.pendingImmediate.Add(-1)
	return c.runCheckpointOpts(context.Background(), checkpointOpts{shutdown: true, immediate: true})
}

// SetRecoveryMode makes checkpoints flush received data without appending a
// local checkpoint record.  A physical standby resumes WAL streaming from its
// local durable tail; advancing that tail with a standby-local checkpoint
// would make the next START_REPLICATION request point past (or into) the
// primary's stream.  The setting is established during startup before Run is
// launched and remains fixed until promotion.
func (c *Checkpointer) SetRecoveryMode(enabled bool) {
	if c == nil {
		return
	}
	c.recoveryMode.Store(enabled)
}

// SetRestartPointSource installs the replayed-checkpoint source a standby's
// recovery flushes turn into restartpoints (nil disables them). Set by
// standby startup, possibly after Run has started (hence atomic).
func (c *Checkpointer) SetRestartPointSource(fn func() (ReplayedCheckpoint, bool)) {
	if c == nil {
		return
	}
	if fn == nil {
		c.restartPointSrc.Store(nil)
		return
	}
	c.restartPointSrc.Store(&fn)
}

// SetReplayPositionSource installs the standby's replay position (in
// WrittenLSN's units) for the max_wal_size trigger in recovery — PG's
// XLogCheckpointNeeded(readSegNo) in XLogPageRead (nil: the writer's
// position). Set by standby startup, possibly after Run has started.
func (c *Checkpointer) SetReplayPositionSource(fn func() uint64) {
	if c == nil {
		return
	}
	if fn == nil {
		c.replayPosSrc.Store(nil)
		return
	}
	c.replayPosSrc.Store(&fn)
}

// runCheckpoint executes one checkpoint cycle. When `spread` is
// true and CompletionTarget > 0, dirty-page writeback is paced so
// it finishes near `start + Interval * CompletionTarget`. The WAL
// marker is appended after writeback completes and is always
// flushed synchronously — pacing only governs the dirty-page
// drain.
//
// `spread` also classifies the checkpoint for pg_stat_checkpointer:
// timer-driven cycles set `spread=true` and bump num_timed; SQL
// CHECKPOINT / CLI ctl / volume-triggered cycles set `spread=false`
// and bump num_requested. write_time_ms accumulates the wall time
// spent in flushDirty, matching upstream's checkpointer view.
// runningXacts returns the running-transaction snapshot for the
// XLOG_RUNNING_XACTS record and CheckPoint.oldestActiveXid. Falls back to
// the idle-system synthesis (no xids, oldestRunning = nextXid,
// latestCompleted = nextXid-1 — what PG's GetRunningTransactionData reports
// with an empty procarray) when no RunningXactsFn is wired.
func (c *Checkpointer) runningXacts(nextXid uint64) ([]uint32, uint32, uint32) {
	if c.cfg.RunningXactsFn != nil {
		return c.cfg.RunningXactsFn()
	}
	if nextXid < 3 {
		nextXid = 3 // FirstNormalTransactionId floor, mirrors EncodeCheckpointPG
	}
	return nil, uint32(nextXid), uint32(nextXid - 1)
}

// timelineID reports the timeline this checkpoint belongs to (M0131-S18.3).
// Falls back to 1 — the bootstrap timeline — when no hook is wired, which
// is what every caller got unconditionally before the hook existed.
func (c *Checkpointer) timelineID() uint32 {
	if c.cfg.TimelineIDFn == nil {
		return 1
	}
	if tli := c.cfg.TimelineIDFn(); tli != 0 {
		return tli
	}
	return 1
}

// fullPageWrites reports the live full_page_writes setting (M0131-S18.3).
// Defaults to true, matching both the GUC's BootVal and the historical
// hardcoded value.
func (c *Checkpointer) fullPageWrites() bool {
	if c.cfg.FullPageWritesFn == nil {
		return true
	}
	return c.cfg.FullPageWritesFn()
}

func (c *Checkpointer) runCheckpoint(ctx context.Context, spread, shutdown bool) error {
	return c.runCheckpointOpts(ctx, checkpointOpts{spread: spread, shutdown: shutdown, timed: spread, immediate: shutdown})
}

// checkpointOpts are the checkpoint request flags runCheckpointOpts acts on.
type checkpointOpts struct {
	spread   bool // paced over checkpoint_completion_target (not IMMEDIATE)
	shutdown bool // shutdown checkpoint: pg_control state DB_SHUTDOWNED
	timed    bool // checkpoint_timeout cause: pg_stat_checkpointer num_timed
	// endOfRecovery is CHECKPOINT_END_OF_RECOVERY: "really a shutdown
	// checkpoint, just issued at a different time" (CreateCheckPoint) — a
	// shutdown-type record (no redo record, no running-xacts) whose
	// PrevTimeLineID is prevTLI, the timeline recovery forked off from, so
	// it marks the timeline change; the cluster stays in production.
	endOfRecovery bool
	prevTLI       uint32
	// The rest are the request flags LogCheckpointStart prints (xlog.c):
	// CHECKPOINT_IMMEDIATE, CHECKPOINT_FORCE, CHECKPOINT_WAIT and
	// CHECKPOINT_CAUSE_XLOG (timed is CHECKPOINT_CAUSE_TIME). They do not
	// change what the checkpoint does. M0149-0078i.
	immediate, force, wait, causeXLog bool
}

// logFlags is LogCheckpointStart's flag list, in its order.
func (o checkpointOpts) logFlags() string {
	var b strings.Builder
	for _, f := range []struct {
		on   bool
		name string
	}{
		{o.shutdown, " shutdown"},
		{o.endOfRecovery, " end-of-recovery"},
		{o.immediate, " immediate"},
		{o.force, " force"},
		{o.wait, " wait"},
		{o.causeXLog, " wal"},
		{o.timed, " time"},
	} {
		if f.on {
			b.WriteString(f.name)
		}
	}
	return b.String()
}

// runCheckpointOpts runs one checkpoint, serialised with every other one
// (runMu), as PG's single checkpointer process runs one at a time.
func (c *Checkpointer) runCheckpointOpts(ctx context.Context, o checkpointOpts) error {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	spread, shutdown := o.spread, o.shutdown
	// recordShutdown selects the shutdown record format, which an
	// end-of-recovery checkpoint shares; shutdown alone drives the
	// DB_SHUTDOWNED state and the recovery-mode flush below.
	recordShutdown := shutdown || o.endOfRecovery
	if spread && c.pendingImmediate.Load() == 0 {
		// A wake left by an immediate request that has since been served
		// must not cut this checkpoint's first pacing step short.
		select {
		case <-c.immediateWake:
		default:
		}
	}
	if c.recoveryMode.Load() {
		return c.runRecoveryFlush(ctx, shutdown)
	}
	start := time.Now()
	// LogCheckpointStart (xlog.c), when log_checkpoints is on.
	if c.logCheckpoints.Load() {
		c.cfg.Logger.Info("checkpoint starting:" + o.logFlags())
	}
	var bufsBefore int64
	wc, countsWrites := c.flusher.(checkpointWriteCounter)
	if countsWrites {
		bufsBefore = wc.CheckpointWrittenCount()
	}
	pacer := c.buildPacer(ctx, spread, start)

	// perf-optimize3-dash/03: compute AND PUBLISH the redo pointer BEFORE
	// the buffer flush (PG CreateCheckPoint order). The published pointer is
	// the FPI-epoch boundary for the pool's pd_lsn<=redo image test; the
	// flush below then trivially covers everything <= redo, and every page's
	// first post-redo modification carries a fresh image — closing the
	// image-less replay window the old post-record epoch reset left open.
	computeRedo := func() uint64 {
		pos := int64(0)
		if vr, ok := c.wal.(volumeReporter); ok {
			pos = int64(vr.WrittenLSN())
		}
		segSize := c.cfg.SegmentSize
		if segSize <= 0 {
			segSize = WALSegmentSize()
		}
		leading := 0
		if pos%XLOGBlockSize == 0 {
			leading = SizeOfXLogShortPHD
			if segSize > 0 && pos%segSize == 0 {
				leading = SizeOfXLogLongPHD
			}
		}
		return uint64(pos + int64(leading))
	}
	// A9-checkpoint-opcode: an ONLINE PG-compat checkpoint determines its redo
	// point by INSERTING an XLOG_CHECKPOINT_REDO record — the record's start
	// LSN becomes the redo pointer, exactly like upstream CreateCheckPoint
	// (xlog.c:7087-7099). PG17+ recovery validates that the record found at
	// CheckPoint.redo is this record whenever redo < the checkpoint record's
	// own LSN. The append happens INSIDE the redo barrier's critical section:
	// FPI-decision sections hold fpiPublishMu.RLock across decide->append, so
	// with the write side held here no torn-page-relevant record can land
	// between the sampled redo and the published one — appending the marker
	// under the same lock makes "redo == marker start" atomic. Lock order is
	// preserved (fpiPublishMu -> WAL stripe, the FPI sections' own order) and
	// the marker itself makes no FPI decision, so no self-deadlock.
	// Shutdown (and legacy) checkpoints keep the sampled-frontier redo: no
	// WAL may be written between a shutdown checkpoint's redo and its record,
	// so the record itself marks the redo point (upstream comment, xlog.c).
	var redoAppendErr error
	sampleRedo := computeRedo
	if c.cfg.PGCompatCheckpoints && !recordShutdown {
		sampleRedo = func() uint64 {
			rec, err := EncodeCheckpointRedoPG()
			if err != nil {
				redoAppendErr = err
				return computeRedo()
			}
			startLSN, _, err := c.wal.Append(rec)
			if err != nil {
				redoAppendErr = err
				return computeRedo()
			}
			return startLSN - 1
		}
	}
	var redoLSN0 uint64
	if rp, ok := c.flusher.(redoPublisher); ok {
		// The barrier waits out every in-flight FPI-decision->append critical
		// section BEFORE sampling the frontier, so no record decided against
		// the old redo can land at an LSN >= the new redo (PG's
		// fpw_lsn-under-insert-locks analog; adversarial review F1).
		redoLSN0 = rp.PublishRedoBarrier(sampleRedo)
	} else {
		redoLSN0 = sampleRedo()
	}
	if redoAppendErr != nil {
		return fmt.Errorf("append checkpoint-redo record: %w", redoAppendErr)
	}

	flushStart := time.Now()
	if err := c.flushDirty(pacer); err != nil {
		return fmt.Errorf("flush dirty pages: %w", err)
	}
	// M0117-0007 Part B continuation: drain the CLOG buffer pool's dirty
	// pages in the same phase as the primary flush above, before the redo
	// LSN below is sampled — see FlushCLOGFn's doc comment for why an error
	// here fails the checkpoint rather than being logged and swallowed.
	if c.cfg.FlushCLOGFn != nil {
		if err := c.cfg.FlushCLOGFn(); err != nil {
			return fmt.Errorf("flush clog dirty pages: %w", err)
		}
	}
	// M0089-0001: after pwrite'ing every dirty page, fdatasync the
	// data files so the bytes are durable before we advance the
	// checkpoint LSN. Without this, a host crash between
	// `FlushAllPaced` and the next OS-level flush could rewind the
	// data files even though WAL replay would believe those records
	// are already applied.
	syncStart := time.Now()
	if ds, ok := c.flusher.(dataFileSyncer); ok {
		if err := ds.SyncAllDataFiles(); err != nil {
			return fmt.Errorf("sync data files: %w", err)
		}
	}
	syncEnd := time.Now()
	c.writeTimeMs.Add(time.Since(flushStart).Milliseconds())
	// CheckPointGuts → CheckPointTwoPhase(checkPointRedo): prepared
	// transactions whose PREPARE record precedes the redo point get their
	// state files, since that WAL may be recycled after this checkpoint.
	// M0149-0015a.
	if fn := c.twoPhaseFn.Load(); fn != nil {
		if err := (*fn)(redoLSN0); err != nil {
			return fmt.Errorf("checkpoint two-phase state: %w", err)
		}
	}
	// A shutdown checkpoint's redo pointer is its own record's position.
	if fn := c.shutdownSlotsFn.Load(); fn != nil && shutdown {
		(*fn)(redoLSN0)
	}
	// CheckPointGuts → CheckPointReplicationSlots: slots changed only in
	// memory since their last save are written out. M0149-0083b item 1.
	if fn := c.saveSlotsFn.Load(); fn != nil {
		if err := (*fn)(); err != nil {
			return fmt.Errorf("checkpoint replication slots: %w", err)
		}
	}
	// M0102-0007: redoLSN0 (computed and published above, BEFORE the flush)
	// is what the PG-compatible checkpoint record carries — PG's xlogreader
	// validates it.
	// M0122-0009 follow-up: feed this cycle's redo distance into the
	// moving-average estimate SlotAwareRetainer consults for
	// XLOGfileslop-style WAL-segment recycling. Must run before the
	// retainer call below (via c.retainer.Retain) so the estimate it reads
	// already reflects this cycle.
	c.updateCheckPointDistanceEstimate(redoLSN0)
	// M0106-0010 batched-47: sample nextXid from the mvcc manager
	// BEFORE appending the checkpoint record so the on-wire CheckPoint
	// payload carries the live value. The standby reads nextXid out of
	// this record to initialise ShmemVariableCache->nextXid and
	// latestCompletedXid; if the value lags goopg's real allocator, the
	// standby's recovery snapshots treat post-initdb tuples as "future"
	// and 42P01s every user table on the first SELECT.
	var nextXid uint64
	if c.cfg.NextXIDFn != nil {
		nextXid = c.cfg.NextXIDFn()
	}
	// M0106-0013: sample nextOid from the catalog BEFORE appending the
	// checkpoint record so the on-wire CheckPoint payload carries the
	// live OID counter. PG's InitWalRecovery seeds
	// ShmemVariableCache->nextOid from this field on recovery, eliminating
	// the need for pg_catalog.json to survive a crash.
	var nextOid uint32
	if c.cfg.NextOIDFn != nil {
		nextOid = c.cfg.NextOIDFn(recordShutdown)
	}
	// M0131-S18.3/.4: sample the live timeline, full_page_writes and
	// multixact counters ONCE, before the record is encoded, so the
	// checkpoint record and the pg_control checkPointCopy written below
	// cannot disagree — PG cross-checks the two at startup.
	cpFields := CheckPointFields{
		ThisTLI:        c.timelineID(),
		FullPageWrites: c.fullPageWrites(),
		WalLevel:       uint32(max(c.gucParams().WalLevel, 0)),
		NextXid:        nextXid,
		NextOid:        nextOid,
	}
	if c.cfg.OldestXidFn != nil {
		xid, db := c.cfg.OldestXidFn()
		cpFields.OldestXid, cpFields.OldestXidDB = uint32(xid), db
	}
	if c.cfg.MultiXactFn != nil {
		m := c.cfg.MultiXactFn()
		cpFields.NextMulti, cpFields.NextMultiOffset = uint32(m.Next), m.NextOffset
		cpFields.OldestMulti, cpFields.OldestMultiDB = uint32(m.Oldest), m.OldestDB
	}
	// Resolve PrevTLI/OldestXidDB/OldestMultiDB and every floor now, so the
	// pg_control writer below reads the same values the record encodes
	// rather than re-deriving them.
	if o.endOfRecovery && o.prevTLI != 0 {
		cpFields.PrevTLI = o.prevTLI // XLogCtl->PrevTimeLineID (CreateCheckPoint)
	}
	cpFields = cpFields.withDefaults()
	var checkpointPayload []byte
	if c.cfg.PGCompatCheckpoints {
		// A9-checkpoint-opcode: explicit ONLINE/SHUTDOWN opcode via the
		// assembled-record path (the classify-by-len==88 hack is retired).
		// An online checkpoint is preceded by XLOG_RUNNING_XACTS — upstream
		// CreateCheckPoint calls LogStandbySnapshot() after CheckPointGuts
		// and before inserting the checkpoint record (xlog.c:7243) — so a
		// hot-standby PG recovering from this checkpoint's redo reaches
		// STANDBY_SNAPSHOT_READY. Shutdown checkpoints skip it (recovery
		// synthesises the running-xacts state on the wasShutdown path) and
		// stamp oldestActiveXid = InvalidTransactionId, exactly like PG.
		oldestActive := uint32(0)
		if !recordShutdown {
			xids, oldestRunning, latestCompleted := c.runningXacts(nextXid)
			oldestActive = oldestRunning
			rx, rerr := EncodeRunningXactsPG(uint32(max(nextXid, 3)), oldestRunning, latestCompleted, xids)
			if rerr != nil {
				return fmt.Errorf("encode running-xacts record: %w", rerr)
			}
			if _, _, err := c.wal.Append(rx); err != nil {
				return fmt.Errorf("append running-xacts record: %w", err)
			}
		}
		var cerr error
		cpFields.RedoLSN0 = redoLSN0
		cpFields.OldestActiveXid = oldestActive
		checkpointPayload, cerr = EncodeCheckpointPGFields(recordShutdown, cpFields)
		if cerr != nil {
			return fmt.Errorf("encode checkpoint record: %w", cerr)
		}
	} else {
		checkpointPayload = EncodeCheckpoint()
	}
	startLSN, endLSN, err := c.wal.Append(checkpointPayload)
	if err != nil {
		return fmt.Errorf("append checkpoint marker: %w", err)
	}
	if err := c.wal.FlushUpTo(endLSN); err != nil {
		return fmt.Errorf("flush checkpoint marker up to lsn %d: %w", endLSN, err)
	}
	// M0102-0007 / C2-S3 (review MUST-FIX): store the checkpoint's REDO
	// pointer — the position published at checkpoint START — not the
	// checkpoint record's own start. Records in the (redo, record] window
	// cover state the dirty-page/CLOG flush phase may not have captured
	// (a commit acked mid-flush leaves only its WAL record), so BASE_BACKUP
	// streams and recovery must begin at redo, exactly like PG's
	// checkPoint.redo. Stored 1-based (internal convention; redoLSN0 is
	// 0-based).
	c.lastCheckpointRedoLSN.Store(redoLSN0 + 1)
	c.lastCheckpointLSN.Store(endLSN)
	c.lastCheckpointStartLSN.Store(startLSN)
	// Update pg_control on disk so pg_controldata and standbys see the
	// current checkpoint location. Mirrors CreateCheckPoint (post-flush)
	// in upstream's UpdateControlFile call (xlog.c:7306).
	if c.cfg.DataDir != "" {
		checkLSN0 := startLSN - 1 // convert 1-based internal to 0-based PG LSN
		now := time.Now().Unix()
		guc := c.gucParams()
		if err := control.UpdateControlFile(c.cfg.DataDir, func(cd *control.ControlFileData) {
			// A shutdown checkpoint leaves the cluster cleanly shut down
			// (DB_SHUTDOWNED); every other checkpoint runs while the
			// cluster is live (DB_IN_PRODUCTION). Mirrors upstream's
			// CreateCheckPoint state assignment in xlog.c — only the
			// CHECKPOINT_IS_SHUTDOWN path sets DB_SHUTDOWNED. External
			// tools (pg_resetwal/pg_rewind/pg_controldata) gate on this
			// byte to decide whether recovery is required.
			if shutdown {
				cd.State = control.DBStateShutdowned
			} else {
				cd.State = control.DBStateInProduction
			}
			cd.Time = now
			cd.CheckPoint = checkLSN0
			cd.CheckPointCopyRedo = redoLSN0
			cd.CheckPointCopyTime = now
			// M0131-S18.3/.4: the same sample the checkpoint record above
			// carries. These three were hardcoded 1/1/true, which stomped
			// pg_control back to TLI 1 after a promotion.
			cd.CheckPointCopyThisTLI = cpFields.ThisTLI
			cd.CheckPointCopyPrevTLI = cpFields.PrevTLI
			cd.CheckPointCopyFullPageWrites = cpFields.FullPageWrites
			if c.cfg.OldestXidFn != nil {
				cd.CheckPointCopyOldestXid = cpFields.OldestXid
				cd.CheckPointCopyOldestXidDB = cpFields.OldestXidDB
			}
			cd.CheckPointCopyNextMulti = cpFields.NextMulti
			cd.CheckPointCopyNextMultiOffset = cpFields.NextMultiOffset
			cd.CheckPointCopyOldestMulti = cpFields.OldestMulti
			cd.CheckPointCopyOldestMultiDB = cpFields.OldestMultiDB
			// M0106-0010 batched-45: refresh checkPointCopy.nextXid so a
			// PG standby attached after this checkpoint sees the right
			// snapshot xmax instead of the bootstrap FirstNormalXID=3.
			// Only update when the hook is wired and the value advances —
			// nextXid in pg_control must be monotonic.
			if nextXid > cd.CheckPointCopyNextXid {
				cd.CheckPointCopyNextXid = nextXid
			}
			// M0106-0013: refresh checkPointCopy.nextOid so a crashed cluster
			// can recover the OID counter from pg_control rather than from
			// pg_catalog.json. A shutdown checkpoint can have a lower value than
			// the online one before it (InMemory.CheckpointOID).
			if nextOid != 0 {
				cd.CheckPointCopyNextOid = nextOid
			}
			cd.MinRecoveryPoint = 0
			cd.MinRecoveryPointTLI = 0
			// Refresh GUC echo fields at every checkpoint so a standby that
			// attaches after the checkpoint record always sees consistent values.
			// Mirrors CreateCheckPoint's ControlFile copy in xlog.c. M0106-0010.
			cd.WalLevel = uint32(guc.WalLevel)
			cd.WalLogHints = guc.WalLogHints
			cd.MaxConnections = uint32(guc.MaxConnections)
			cd.MaxWorkerProcesses = uint32(guc.MaxWorkerProcesses)
			cd.MaxWalSenders = uint32(guc.MaxWalSenders)
			cd.MaxPreparedXacts = uint32(guc.MaxPreparedXacts)
			cd.MaxLocksPerXact = uint32(guc.MaxLocksPerXact)
			cd.TrackCommitTimestamp = guc.TrackCommitTimestamp
		}); err != nil {
			c.cfg.Logger.Warn("pg_control update failed after checkpoint", "err", err)
		}
	}
	if o.timed {
		c.numTimed.Add(1)
	} else {
		c.numRequested.Add(1)
	}
	c.numDone.Add(1)
	// NOTE (perf-optimize3-dash/03): the FPI epoch boundary is the redo
	// publication at checkpoint START above — there is no post-record epoch
	// reset any more (the old ResetCheckpointEpoch sweep here raced writers
	// between the redo sample and the sweep, leaving image-less records).
	// Slot-aware WAL retention: prune segments that are no longer
	// needed by either crash recovery (everything below this
	// checkpoint LSN is now redo-redundant) or any live
	// replication slot. A retainer error is logged but does not
	// fail the checkpoint — the marker is already durable, and
	// retention is best-effort.
	if c.cfg.BeforeOldWALRemoval != nil {
		c.cfg.BeforeOldWALRemoval()
	}
	if c.retainer != nil {
		// C2-S3 (review MUST-FIX): retain from the REDO pointer, not the
		// checkpoint record — recycling the (redo, record] window would
		// destroy commit records whose CLOG lanes exist only in memory,
		// making the redo-anchored replay (wal.replayStart) unable to
		// reconstruct an acked commit after a crash.
		if err := c.retainer.RetainAt(redoLSN0+1, endLSN); err != nil {
			c.cfg.Logger.Warn("wal retention failed", "err", err)
		}
	}
	// M0106-0011 follow-up (b): call the post-checkpoint hook (when wired)
	// to regenerate pg_internal.init after crash-recovery WAL replay may
	// have unlinked it via RecordKindXactCommitInval. Non-fatal.
	if c.cfg.PostReleaseFn != nil {
		if n := c.cfg.PostReleaseFn(); n > 0 {
			c.cfg.Logger.Info("checkpoint: released forgotten relation handles", "count", n)
		}
	}
	if c.cfg.PostCheckpointFn != nil {
		if err := c.cfg.PostCheckpointFn(); err != nil {
			c.cfg.Logger.Warn("post-checkpoint init file refresh failed", "err", err)
		}
	}
	// G1: durable-ordered CLOG truncation. The checkpoint marker is now on
	// disk, so removing clog segments below the frozen horizon is crash-safe.
	if c.cfg.TruncateCLOGFn != nil {
		if err := c.cfg.TruncateCLOGFn(); err != nil {
			c.cfg.Logger.Warn("post-checkpoint clog truncation failed", "err", err)
		}
	}
	// M0122-0009: durable-ordered pg_subtrans truncation, same ordering
	// rationale as TruncateCLOGFn above.
	if c.cfg.TruncateSubtransFn != nil {
		if err := c.cfg.TruncateSubtransFn(); err != nil {
			c.cfg.Logger.Warn("post-checkpoint subtrans truncation failed", "err", err)
		}
	}
	if c.cfg.TruncateMultiXactFn != nil {
		if err := c.cfg.TruncateMultiXactFn(); err != nil {
			c.cfg.Logger.Warn("post-checkpoint multixact truncation failed", "err", err)
		}
	}
	// LogCheckpointEnd (xlog.c), when log_checkpoints is on.
	if c.logCheckpoints.Load() {
		st := checkpointLogStats{
			write: syncStart.Sub(flushStart), sync: syncEnd.Sub(syncStart), total: time.Since(start),
			lsn: startLSN - 1, redo: redoLSN0,
		}
		if countsWrites {
			st.bufsWritten = wc.CheckpointWrittenCount() - bufsBefore
			st.nBuffers = wc.Capacity()
		}
		if rc, ok := c.retainer.(retainCounter); ok && c.retainer != nil {
			st.segsRemoved, st.segsRecycled = rc.LastRetainCounts()
		}
		c.distMu.Lock()
		st.distance, st.estimate = c.prevCheckPointDistance, c.checkPointDistanceEstimate
		c.distMu.Unlock()
		c.cfg.Logger.Info(formatCheckpointComplete(false, st))
	}
	return nil
}

// checkpointWriteCounter is implemented by *storage.Pool: the running count
// of buffers its checkpoint flushes have written, and NBuffers.
type checkpointWriteCounter interface {
	CheckpointWrittenCount() int64
	Capacity() int
}

// retainCounter reports the WAL segments the last Retain removed and
// recycled (CheckpointStats.ckpt_segs_removed / ckpt_segs_recycled).
type retainCounter interface {
	LastRetainCounts() (removed, recycled int)
}

// checkpointLogStats is the part of PG's CheckpointStats that
// LogCheckpointEnd prints and goopg measures.
type checkpointLogStats struct {
	bufsWritten               int64
	nBuffers                  int
	segsRemoved, segsRecycled int
	write, sync, total        time.Duration
	distance, estimate        float64
	lsn, redo                 uint64
}

// formatCheckpointComplete is LogCheckpointEnd's message. goopg does not
// count SLRU buffers, added WAL files or synced files yet: those print 0
// (deferral ledger, M0149-0078i).
func formatCheckpointComplete(restartpoint bool, st checkpointLogStats) string {
	secs := func(d time.Duration) string {
		ms := d.Milliseconds()
		return fmt.Sprintf("%d.%03d", ms/1000, ms%1000)
	}
	pct := 0.0
	if st.nBuffers > 0 {
		pct = float64(st.bufsWritten) * 100 / float64(st.nBuffers)
	}
	kind := "checkpoint"
	if restartpoint {
		kind = "restartpoint"
	}
	return fmt.Sprintf("%s complete: wrote %d buffers (%.1f%%), "+
		"wrote %d SLRU buffers; %d WAL file(s) added, "+
		"%d removed, %d recycled; write=%s s, "+
		"sync=%s s, total=%s s; sync files=%d, "+
		"longest=%s s, average=%s s; distance=%d kB, "+
		"estimate=%d kB; lsn=%X/%X, redo lsn=%X/%X",
		kind, st.bufsWritten, pct, 0, 0, st.segsRemoved, st.segsRecycled,
		secs(st.write), secs(st.sync), secs(st.total), 0, secs(0), secs(0),
		int(st.distance/1024.0), int(st.estimate/1024.0),
		uint32(st.lsn>>32), uint32(st.lsn), uint32(st.redo>>32), uint32(st.redo))
}

// SetLogCheckpoints applies log_checkpoints (PGC_SIGHUP), at start and on
// every reload. M0149-0078i.
func (c *Checkpointer) SetLogCheckpoints(on bool) { c.logCheckpoints.Store(on) }

// runRecoveryFlush is the standby counterpart to a checkpoint — PG's
// CreateRestartPoint.  It preserves the durability ordering needed for
// replayed pages and CLOG and writes NO WAL: the stream belongs to the
// primary until promotion, and the local WAL tail must stay a valid physical
// restart position for the walreceiver after Stop+Start.  After the flush it
// adopts the last replayed checkpoint into pg_control (adoptRestartPoint), so
// a restarted standby begins replay at that checkpoint's redo rather than at
// its base backup's.
func (c *Checkpointer) runRecoveryFlush(ctx context.Context, shutdown bool) error {
	start := time.Now()
	c.cfg.Logger.Info("recovery checkpoint start", "type", "standby")
	// CreateRestartPoint takes its copy of the last replayed checkpoint
	// BEFORE CheckPointGuts: every page that record's redo depends on was
	// replayed, hence dirty or already written, when the copy was taken, so
	// the flush below covers it.
	var rp ReplayedCheckpoint
	haveRP := false
	if src := c.restartPointSrc.Load(); src != nil {
		rp, haveRP = (*src)()
	}
	// CreateRestartPoint's skip arm (xlog.c): with no replayed checkpoint
	// newer than pg_control's, there is nothing to adopt, and PG returns
	// before CheckPointGuts — no buffer, CLOG or data-file flush. Only a
	// shutdown restartpoint still stamps DB_SHUTDOWNED_IN_RECOVERY
	// (adoptRestartPoint's skip arm). A restarted standby replays from
	// pg_control's redo, so the unflushed pages are recovered from WAL as in
	// PG. Flushing first made every timed or volume-triggered request on a
	// standby with no new checkpoint a full flush and data-file sync
	// (M0122-0013). Without a data directory (no pg_control to compare
	// against) the flush runs as before.
	if c.cfg.DataDir != "" {
		skip, err := restartPointSkips(c.cfg.DataDir, rp, haveRP)
		if err != nil {
			return fmt.Errorf("restartpoint pg_control read: %w", err)
		}
		if skip {
			// The skip arm still runs UpdateMinRecoveryPoint(InvalidXLogRecPtr,
			// true): minRecoveryPoint moves up to the end of the replayed WAL,
			// so a standby restarted after this point does not open for
			// read-only connections at a point before it (xlog.c, "it would be
			// rather weird if the database opened up ... before the last
			// shutdown") (M0122-0013).
			if src := c.replayPosSrc.Load(); src != nil {
				if err := raiseMinRecoveryPointToReplay(c.cfg.DataDir, (*src)()); err != nil {
					return fmt.Errorf("restartpoint minRecoveryPoint update: %w", err)
				}
			}
			if shutdown {
				if _, err := adoptRestartPoint(c.cfg.DataDir, rp, haveRP, true); err != nil {
					return fmt.Errorf("restartpoint pg_control update: %w", err)
				}
			}
			c.numRequested.Add(1)
			c.cfg.Logger.Debug("skipping restartpoint, already performed", "redo", rp.Fields.RedoLSN0)
			return nil
		}
	}
	if err := c.flushDirty(c.buildPacer(ctx, false, start)); err != nil {
		return fmt.Errorf("flush recovery dirty pages: %w", err)
	}
	if c.cfg.FlushCLOGFn != nil {
		if err := c.cfg.FlushCLOGFn(); err != nil {
			return fmt.Errorf("flush recovery clog dirty pages: %w", err)
		}
	}
	if ds, ok := c.flusher.(dataFileSyncer); ok {
		if err := ds.SyncAllDataFiles(); err != nil {
			return fmt.Errorf("sync recovery data files: %w", err)
		}
	}
	// CreateRestartPoint → CheckPointGuts → CheckPointTwoPhase(redo): a
	// standby writes the state files of prepared transactions replayed
	// before the restartpoint's redo, so a restarted standby restores them
	// (M0149-0016).
	if fn := c.twoPhaseFn.Load(); fn != nil && haveRP {
		if err := (*fn)(rp.Fields.RedoLSN0); err != nil {
			return fmt.Errorf("restartpoint two-phase state: %w", err)
		}
	}
	if c.cfg.DataDir != "" && (haveRP || shutdown) {
		adopted, priorRedo, err := adoptRestartPointPrior(c.cfg.DataDir, rp, haveRP, shutdown)
		if err != nil {
			return fmt.Errorf("restartpoint pg_control update: %w", err)
		}
		if adopted {
			c.cfg.Logger.Info("recovery restart point", "redo", rp.Fields.RedoLSN0, "checkpoint", rp.StartLSN-1)
			// CreateRestartPoint then deletes the WAL the restartpoint made
			// redundant (xlog.c: XLByteToSeg(RedoRecPtr) → KeepLogSeg →
			// RemoveOldXlogFiles), the same retention the primary's
			// checkpoint runs — slot horizons, max_slot_wal_keep_size and
			// recycle-by-rename included. Only the arm that adopted a
			// restartpoint gets there; the skip arm returns first. The
			// retainer's lag yardstick, the writer's WrittenLSN, is the end
			// of the received WAL, KeepLogSeg's endptr (the later of the
			// receive and replay positions). Without it a standby's pg_wal
			// grew without bound (M0122-0013).
			// CreateRestartPoint moves RedoRecPtr to the restartpoint's redo
			// (xlog.c: RedoRecPtr = XLogCtl->RedoRecPtr = lastCheckPoint.redo)
			// and pg_control's checkPoint to its record. RedoRecPtr is what
			// XLogCheckpointNeeded measures elapsed segments from, so the
			// volume trigger (volumeTriggerFires) re-anchors here; without it
			// a standby kept the anchor it seeded at start and, once
			// max_wal_size / (1 + checkpoint_completion_target) of WAL had
			// arrived, ran a full restartpoint flush on every volume tick.
			// The same pair answers a BASE_BACKUP taken from the standby,
			// which PG starts at the last restartpoint (M0122-0013).
			c.lastCheckpointRedoLSN.Store(rp.Fields.RedoLSN0 + 1)
			c.lastCheckpointLSN.Store(rp.EndLSN)
			c.lastCheckpointStartLSN.Store(rp.StartLSN)
			c.noteRestartPointDistance(priorRedo, rp.Fields.RedoLSN0)
			if c.cfg.BeforeRestartpointSlotInvalidation != nil {
				c.cfg.BeforeRestartpointSlotInvalidation()
			}
			if c.retainer != nil {
				if err := c.retainer.Retain(rp.Fields.RedoLSN0 + 1); err != nil {
					c.cfg.Logger.Warn("restartpoint wal retention failed", "err", err)
				}
			}
			// CreateRestartPoint then truncates pg_subtrans
			// (TruncateSUBTRANS(GetOldestTransactionIdConsideredRunning()),
			// xlog.c) — without it a long-running standby's subxact map and
			// pg_subtrans segments grew without bound. PG skips it when
			// hot_standby is off because StartupSUBTRANS has not run; goopg's
			// standby always serves reads and its subxact map is always live,
			// so it truncates on every adopted restartpoint. The hook's
			// horizon (≤ datfrozenxid) is older than any transaction still
			// running on the primary.
			if c.cfg.TruncateSubtransFn != nil {
				if err := c.cfg.TruncateSubtransFn(); err != nil {
					c.cfg.Logger.Warn("restartpoint subtrans truncation failed", "err", err)
				}
			}
			c.runArchiveCleanupCommand(rp)
		}
	}
	c.numRequested.Add(1)
	c.cfg.Logger.Info("recovery checkpoint complete", "type", "standby",
		"elapsed_ms", time.Since(start).Milliseconds())
	return nil
}

// runArchiveCleanupCommand is CreateRestartPoint's last step (xlog.c): with
// archive_cleanup_command set, ExecuteRecoveryCommand runs it with %r naming
// the WAL file of the oldest restartpoint — pg_control's checkPointCopy.redo
// and timeline, which the restartpoint just made rp's. Only the arm that
// adopted a restartpoint gets here; the skip arm returns first. A failure is
// a WARNING (failOnSignal false); an invalid placeholder, PG's ERROR in the
// checkpointer, is logged and the checkpointer carries on.
func (c *Checkpointer) runArchiveCleanupCommand(rp ReplayedCheckpoint) {
	src := c.archiveCleanupSrc.Load()
	if src == nil {
		return
	}
	cmd := (*src)()
	if cmd == "" {
		return
	}
	if _, err := ExecuteRecoveryCommandIn(c.cfg.DataDir, cmd, "archive_cleanup_command", rp.Fields.RedoLSN0, rp.Fields.ThisTLI, c.cfg.SegmentSize); err != nil {
		c.cfg.Logger.Warn(err.Error())
	}
}

// raiseMinRecoveryPointToReplay is UpdateMinRecoveryPoint(InvalidXLogRecPtr,
// true) as the checkpointer runs it (xlog.c): with pg_control's
// minRecoveryPoint unset nothing moves (updateMinRecoveryPoint goes false);
// otherwise minRecoveryPoint is raised to the replay position —
// GetCurrentReplayRecPtr, PG's lastReplayedEndRecPtr, which is replayEnd
// (StreamReplayer.ApplyLSN) — when that is later.
func raiseMinRecoveryPointToReplay(dataDir string, replayEnd uint64) error {
	raise := func(cd *control.ControlFileData) bool {
		return cd.MinRecoveryPoint != 0 && cd.MinRecoveryPoint < replayEnd
	}
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil || !raise(cd) {
		return err
	}
	return control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		if !raise(cd) {
			return
		}
		// The replayer moves the point before a record that changes the timeline
		// is replayed, so what follows the point is on the same one.
		cd.MinRecoveryPoint = replayEnd
		if cd.MinRecoveryPointTLI == 0 {
			cd.MinRecoveryPointTLI = cd.CheckPointCopyThisTLI
		}
	})
}

// restartPointSkips is CreateRestartPoint's skip test: no replayed checkpoint
// (XLogRecPtrIsInvalid(lastCheckPointRecPtr)), or one whose redo is not newer
// than pg_control's checkPointCopy.redo. A missing control file never skips.
func restartPointSkips(dataDir string, rp ReplayedCheckpoint, haveRP bool) (bool, error) {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil {
		return false, err
	}
	return !haveRP || !(cd.CheckPointCopyRedo < rp.Fields.RedoLSN0), nil
}

// adoptRestartPoint is CreateRestartPoint's pg_control update (xlog.c):
// when pg_control still shows an older checkpoint (checkPointCopy.redo <
// the replayed checkpoint's redo), checkPoint and checkPointCopy become the
// replayed checkpoint's, and — only while the control file shows
// DB_IN_ARCHIVE_RECOVERY — minRecoveryPoint is raised to the record's end
// and a shutdown restartpoint leaves DB_SHUTDOWNED_IN_RECOVERY. When there is
// no newer checkpoint (haveRP false, or one already adopted) only a shutdown
// writes, stamping DB_SHUTDOWNED_IN_RECOVERY whatever the state, as the
// skip arm does (xlog.c:7685-7692). Reports whether it advanced the
// checkpoint.
func adoptRestartPoint(dataDir string, rp ReplayedCheckpoint, haveRP, shutdown bool) (bool, error) {
	adopted, _, err := adoptRestartPointPrior(dataDir, rp, haveRP, shutdown)
	return adopted, err
}

// adoptRestartPointPrior is adoptRestartPoint also reporting pg_control's
// checkPointCopy.redo as it stood before the update — CreateRestartPoint's
// PriorRedoPtr, which feeds the checkpoint distance estimate.
func adoptRestartPointPrior(dataDir string, rp ReplayedCheckpoint, haveRP, shutdown bool) (bool, uint64, error) {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil {
		return false, 0, err
	}
	priorRedo := cd.CheckPointCopyRedo
	if !haveRP || !(cd.CheckPointCopyRedo < rp.Fields.RedoLSN0) {
		if !shutdown {
			return false, priorRedo, nil
		}
		return false, priorRedo, control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
			cd.State = control.DBStateShutdownedInRecovery
		})
	}
	f := rp.Fields
	err = control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		if !(cd.CheckPointCopyRedo < f.RedoLSN0) {
			return
		}
		rp.setCheckPoint(cd)
		if cd.State == control.DBStateInArchiveRecovery {
			if cd.MinRecoveryPoint < rp.EndLSN {
				cd.MinRecoveryPoint = rp.EndLSN
				cd.MinRecoveryPointTLI = f.ThisTLI
			}
			if shutdown {
				cd.State = control.DBStateShutdownedInRecovery
			}
		}
	})
	return err == nil, priorRedo, err
}

// setCheckPoint makes the checkpoint pg_control's checkPoint and
// checkPointCopy.
func (rp ReplayedCheckpoint) setCheckPoint(cd *control.ControlFileData) {
	f := rp.Fields
	cd.CheckPoint = rp.StartLSN - 1
	cd.CheckPointCopyRedo = f.RedoLSN0
	cd.CheckPointCopyThisTLI = f.ThisTLI
	cd.CheckPointCopyPrevTLI = f.PrevTLI
	cd.CheckPointCopyFullPageWrites = f.FullPageWrites
	cd.CheckPointCopyWalLevel = f.WalLevel
	cd.CheckPointCopyNextXid = f.NextXid
	cd.CheckPointCopyNextOid = f.NextOid
	cd.CheckPointCopyNextMulti = f.NextMulti
	cd.CheckPointCopyNextMultiOffset = f.NextMultiOffset
	cd.CheckPointCopyOldestXid = f.OldestXid
	cd.CheckPointCopyOldestXidDB = f.OldestXidDB
	cd.CheckPointCopyOldestMulti = f.OldestMulti
	cd.CheckPointCopyOldestMultiDB = f.OldestMultiDB
	cd.CheckPointCopyTime = rp.Time
	cd.CheckPointCopyOldestCommitTsXid = f.OldestCommitTsXid
	cd.CheckPointCopyNewestCommitTsXid = f.NewestCommitTsXid
	cd.CheckPointCopyOldestActiveXid = f.OldestActiveXid
}

// flushDirty drains the buffer pool's dirty set, using the paced
// API when both the flusher and pacer are available.
func (c *Checkpointer) flushDirty(pacer func(progress float64) error) error {
	if pf, ok := c.flusher.(pacedFlusher); ok && pacer != nil {
		return pf.FlushAllPaced(pacer)
	}
	return c.flusher.FlushAll()
}

// buildPacer returns a per-buffer delay function that aims to
// finish writeback at start + Interval*CompletionTarget. Returns
// nil when spreading is disabled or the inputs are degenerate;
// flushDirty then takes the IMMEDIATE-speed FlushAll path.
func (c *Checkpointer) buildPacer(ctx context.Context, spread bool, start time.Time) func(float64) error {
	if !spread || c.completionTarget() <= 0 || c.interval() <= 0 {
		return nil
	}
	target := time.Duration(float64(c.interval()) * c.completionTarget())
	if target <= 0 {
		return nil
	}
	return func(progress float64) error {
		if progress >= 1.0 {
			return nil
		}
		// ImmediateCheckpointRequested (checkpointer.c CheckpointWriteDelay):
		// a queued IMMEDIATE request ends the throttling, so this
		// checkpoint finishes at full speed and the waiter's follows.
		if c.pendingImmediate.Load() > 0 {
			return nil
		}
		deadline := start.Add(time.Duration(float64(target) * progress))
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.immediateWake:
			return nil
		case <-time.After(wait):
			return nil
		}
	}
}

// SetGUCParams installs the server's current values of the settings
// pg_control echoes (XLogReportParameters, M0149-0020); until called the
// checkpointer echoes cfg.GUCParams (DefaultGUCParameters).
func (c *Checkpointer) SetGUCParams(p GUCParameters) {
	c.gucOverride.Store(&p)
}

func (c *Checkpointer) gucParams() GUCParameters {
	if p := c.gucOverride.Load(); p != nil {
		return *p
	}
	return c.cfg.GUCParams
}

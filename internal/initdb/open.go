package initdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/aio"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/injection"
)

// Runtime is the bundle of long-lived handles a running goopg
// server needs to drive table-touching statements: a storage
// Manager + Pool, an MVCC manager, and an in-memory catalog. Each
// component is independently usable from tests; Open is the
// production entry point that constructs the four together against
// a real data directory.
type Runtime struct {
	// RecoveredPrepared are the prepared transactions restored at startup
	// (pg_twophase files and PREPARE records after redo), still waiting for
	// COMMIT PREPARED or ROLLBACK PREPARED. M0149-0015a.
	RecoveredPrepared []RecoveredPrepared

	StorageMgr *storage.Manager
	Pool       *storage.Pool
	TxnMgr     *transam.Manager
	Catalog    catalog.Catalog
	// FSM is the in-memory free-space map (M0046-0003). VACUUM updates
	// it; INSERT consults it before extending the relation.
	FSM *storage.FSM
	// VM is the in-memory visibility map (M0046-0004). VACUUM sets the
	// ALL_VISIBLE bit; index-only scans check it to skip heap fetches.
	VM           *storage.VisibilityMap
	WAL          *xlog.Writer
	Checkpointer *xlog.Checkpointer
	Slots        *xlog.Slots
	// SyncRep is the synchronous-replication wait primitive
	// (M0102-0005). The commit-path xactMarkerLogger uses it to
	// block COMMIT until configured standbys ack the commit LSN; the
	// walsender feedback handler calls UpdateStandbyProgress. nil
	// here would disable sync replication entirely, but Open
	// constructs one unconditionally — it is a no-op when
	// `synchronous_standby_names` is empty (upstream's async default).
	SyncRep        *xlog.SyncRep
	WalSenders     *xlog.Senders
	WalReceivers   *xlog.Receivers
	WalSubscribers *xlog.Subscribers
	PubSub         *catalog.PubSub
	AIO            *aio.Engine
	DataDir        string

	// Activity is the backend-activity registry backing
	// pg_catalog.pg_stat_activity (M0022 Stage A). nil when
	// not configured.
	Activity *activity.Registry

	// Standby is true when `<DataDir>/standby.signal` was present
	// at Open time. cmd/goopg start uses this to decide whether to
	// dial the configured `primary_conninfo` and spawn a
	// `WalReceiver` instead of accepting client writes directly.
	// See docs/design/0005-0001-streaming-replication-architecture.md.
	Standby bool

	// MultiXact is the cluster's MultiXactIds (pg_multixact).
	MultiXact *multixact.Store

	// Recovery is true when `<DataDir>/recovery.signal` was present
	// at Open time. cmd/goopg start uses this to enter archive recovery
	// (fetch WAL segments via restore_command, replay them, then
	// promote). See docs/design/0130-0009-recovery-signal-archive-recovery.md.
	Recovery bool

	// walwriterStop, when non-nil, is closed by Close() to signal the
	// background WAL writer loop to exit. nil when the loop wasn't
	// started (WalWriterDelay == 0 in tests).
	walwriterStop chan struct{}
	// walwriterDelay is the loop's live wal_writer_delay; walwriterKick
	// wakes it after SetWalWriterDelay changes it (a reload).
	walwriterDelay atomic.Int64 // time.Duration
	walwriterKick  chan struct{}

	// bgwriter is the background page-writer goroutine (M0048-0003).
	// nil when BgwriterDelay == 0.
	bgwriter *storage.Bgwriter

	// immediateShutdown, when true, makes Close() skip the final
	// shutdown checkpoint so pg_control's State stays DB_IN_PRODUCTION
	// (an unclean cluster). Set via SetImmediateShutdown from the
	// control-plane STOPIMMEDIATE handler (`goopg stop -mode
	// immediate`), mirroring upstream's immediate (SIGQUIT) shutdown.
	// (M0110-0004 / RW-002 b.)
	immediateShutdown bool

	replayWritesForks *atomic.Bool
	// shutdownCheckpointDone records that ShutdownCheckpoint already wrote
	// the final checkpoint, so Close does not write a second one.
	shutdownCheckpointDone bool
}

// ShutdownCheckpoint writes the final shutdown checkpoint while the
// walsenders are still connected, as PG's postmaster does: the checkpointer
// writes it in PM_SHUTDOWN and only then do the walsenders send the rest of
// the WAL — the checkpoint included — and exit (PM_SHUTDOWN_2, WalSndDone).
// A standby so ends on the shutdown checkpoint, and the old primary can later
// follow it on a new timeline. Close then skips its own (M0149-0015).
func (r *Runtime) ShutdownCheckpoint() {
	if r == nil || r.Checkpointer == nil || r.immediateShutdown || r.shutdownCheckpointDone {
		return
	}
	r.WriteSequenceCounters()
	if err := r.Checkpointer.CheckpointShutdown(); err != nil {
		slog.Default().Warn("final shutdown checkpoint failed", "err", err,
			"note", "data files may not be fully durable on disk")
	}
	r.shutdownCheckpointDone = true
}

// WriteSequenceCounters stores the exact counters of the sequences for a clean
// stop. A standby writes nothing: its pages are the primary's.
func (r *Runtime) WriteSequenceCounters() {
	if r == nil || r.Standby || r.immediateShutdown || r.WAL == nil || r.Pool == nil || r.Catalog == nil {
		return
	}
	executor.WriteSequenceCounters(&executor.Context{Pool: r.Pool, Catalog: r.Catalog, WAL: r.WAL})
}

// SetImmediateShutdown marks the runtime so the next Close() skips its
// final shutdown checkpoint, leaving pg_control's State at
// DB_IN_PRODUCTION. Used by the control-plane STOPIMMEDIATE command to
// reproduce upstream's immediate (SIGQUIT) shutdown semantics: the
// cluster is left looking unclean and is recovered via WAL replay on the
// next start. (M0110-0004 / RW-002 b.)
func (r *Runtime) SetImmediateShutdown() {
	if r != nil {
		r.immediateShutdown = true
	}
}

// WriterSettings carries the WAL-writer, group-commit and background-writer
// parameters a configuration reload must reach on a running server. PG
// declares wal_writer_delay, wal_writer_flush_after, bgwriter_delay and
// bgwriter_lru_maxpages PGC_SIGHUP (guc_tables.c); its walwriter and
// bgwriter re-read them on the next loop after SIGHUP. commit_delay and
// commit_siblings are backend settings in PG; goopg's group-commit state is
// shared by the writer, so the reload carries their configured values.
type WriterSettings struct {
	WalWriterDelay      time.Duration // <= 0: unchanged
	WalWriterFlushAfter int64         // bytes
	CommitDelayUs       int64
	CommitSiblings      int
	BgwriterDelay       time.Duration // <= 0: unchanged
	BgwriterMaxPages    int
	// CheckpointFlushAfter and BgwriterFlushAfter are the checkpointer's and
	// bgwriter's writeback thresholds in BLCKSZ pages (PGC_SIGHUP).
	CheckpointFlushAfter int
	BgwriterFlushAfter   int
}

// ApplyWriterSettings pushes reloaded writer settings into the running
// walwriter, WAL writer and bgwriter. Loops that were not started (tests
// that open with a zero delay) are left alone.
func (r *Runtime) ApplyWriterSettings(ws WriterSettings) {
	if r == nil {
		return
	}
	if r.WAL != nil {
		r.WAL.SetWalWriterFlushAfter(ws.WalWriterFlushAfter)
		r.WAL.SetCommitDelayUs(ws.CommitDelayUs)
		r.WAL.SetCommitSiblings(ws.CommitSiblings)
	}
	if r.walwriterKick != nil && ws.WalWriterDelay > 0 &&
		time.Duration(r.walwriterDelay.Swap(int64(ws.WalWriterDelay))) != ws.WalWriterDelay {
		select {
		case r.walwriterKick <- struct{}{}:
		default:
		}
	}
	if r.bgwriter != nil {
		r.bgwriter.SetDelay(ws.BgwriterDelay)
		r.bgwriter.SetMaxPages(ws.BgwriterMaxPages)
	}
	if r.Pool != nil {
		r.Pool.SetCheckpointFlushAfter(ws.CheckpointFlushAfter)
		r.Pool.SetBgwriterFlushAfter(ws.BgwriterFlushAfter)
	}
}

// WalWriterDelay and Bgwriter report the running loops' settings (tests).
func (r *Runtime) WalWriterDelay() time.Duration {
	return time.Duration(r.walwriterDelay.Load())
}
func (r *Runtime) Bgwriter() *storage.Bgwriter { return r.bgwriter }

// OpenOptions controls Open.
type OpenOptions struct {
	// DataDir must point at a directory previously initialized by
	// goopg init (PG_VERSION present). Open does not run init for
	// you — that's a separate operator action.
	DataDir string

	// Interrupted, when non-nil, is asked before every crash-replay record
	// (the redo loop's ProcessStartupProcInterrupts). Once it reports true,
	// Open stops replaying and returns an error wrapping
	// xlog.ErrRecoveryShutdown — a shutdown request during crash recovery
	// (goopg start's SIGTERM / SIGINT / SIGQUIT).
	Interrupted func() bool

	// TimeZone is the server's TimeZone setting. Partition bounds stored by
	// older versions can hold a timestamptz without a zone.
	TimeZone string

	// PoolSlots is the number of buffer pool slots to allocate.
	// Defaults to 16384 when zero (128 MB at BlockSize=8 KB), which
	// matches upstream PostgreSQL's `shared_buffers` boot default.
	// cmd/goopg start derives this from the shared_buffers GUC so
	// postgresql.conf overrides flow through; tests pass an explicit
	// small value.
	PoolSlots int

	// WALInitZero, when true, forwards to wal.Config.Preallocate
	// so new WAL segments are zero-filled to SegmentSize at
	// creation time. Mirrors upstream's `wal_init_zero` GUC.
	// cmd/goopg start sets this from the GUC; tests typically
	// leave it false.
	WALInitZero bool

	// WALSenderMemoryBuffer sizes the in-memory WAL byte ring
	// the walsender RecordIterator consults before falling
	// back to disk reads. 0 disables the ring. Mirrors the
	// `wal_sender_memory_buffer` GUC. See
	// docs/design/0010-0002-walsender-in-memory-wal-handoff.md.
	WALSenderMemoryBuffer int64

	// WALBuffers sizes the in-memory WAL buffer that holds
	// generated WAL records before they hit segment files. 0
	// disables the buffer (legacy behaviour). Mirrors the
	// `wal_buffers` GUC. See
	// docs/design/0013-0001-wal-buffers-architecture.md.
	WALBuffers int64

	// WALSyncMethod forwards to wal.Config.SyncMethod, selecting
	// the commit-path durability barrier. Empty resolves to
	// wal.NewWriter's "fdatasync" default. Mirrors the
	// `wal_sync_method` GUC. See
	// docs/design/0007-0002-fdatasync-commit-path.md.
	WALSyncMethod string

	// FsyncDisabled mirrors `fsync = off` (inverted so the Go zero value
	// keeps the durable PG default): when true, every runtime durability
	// sync — WAL commit flush, checkpoint data-file sync, CLOG/SLRU sync —
	// is skipped. Writes still happen in the same order, so process-crash
	// recovery is unaffected; only host-crash durability is forfeit. Test
	// harnesses only (upstream Cluster.pm writes `fsync = off` into every
	// test instance). See
	// ci/design/test-gate-speedups/02-durability-off-for-test-servers.md.
	FsyncDisabled bool

	// CommitDelayUs / CommitSiblings forward to wal.Config for the
	// backend-driven flush group commit (docs/design/wal-backend-flush/).
	// Mirror the `commit_delay` (µs) and `commit_siblings` GUCs; PG defaults
	// 0 / 5 (a zero CommitSiblings resolves to 5 in wal.NewWriter).
	CommitDelayUs  int64
	CommitSiblings int

	// WALMinSize forwards to wal.Config.MinWALSize (bytes), the floor
	// on how many obsolete WAL segments RemoveOldSegments recycles
	// (zero-fill + rename into a future slot) instead of unlinking.
	// 0 disables recycling. Mirrors the `min_wal_size` GUC. See
	// docs/design/0122-0009-wal-segment-recycling.md.
	WALMinSize int64

	// WALMaxSize forwards to wal.Config.MaxWALSize (bytes), the ceiling
	// RemoveOldSegmentsWithEstimate's XLOGfileslop-style formula caps
	// recycling at. Mirrors the `max_wal_size` GUC. <= 0 disables the
	// ceiling. See docs/design/0122-0009-wal-segment-recycling.md.
	WALMaxSize int64

	// AIO* control the AIO engine the storage manager (and
	// future heap-scan / checkpointer / WAL-writer callers)
	// will use. Maps to the upstream-aligned `io_method`,
	// `io_workers`, and `io_max_concurrency` GUCs. When
	// AIOMethod is empty, no engine is attached and the
	// synchronous code paths run unchanged.
	AIOMethod         string
	AIOWorkers        int
	AIOMaxConcurrency int

	// WALSegmentSize overrides the WAL segment file size. 0 uses the
	// default (wal.DefaultSegmentSize = 16 MiB). Tests pass a smaller
	// value (e.g. 1 MiB) to exercise WAL retention with less data.
	// Maps directly to wal.Config.SegmentSize.
	WALSegmentSize int64

	// WalWriterDelay controls the period of the background WAL writer
	// loop (M0042-0003). The loop calls FlushUpTo(walWriter.WrittenLSN())
	// every WalWriterDelay to ensure buffered WAL bytes reach disk even
	// when no commits or checkpoints are in flight. 0 disables the loop
	// (used by tests that don't need background flushing). Default in
	// production: 200ms (mirrors upstream's wal_writer_delay GUC).
	WalWriterDelay time.Duration

	// WalWriterFlushAfter is wal_writer_flush_after in bytes (the GUC's 128 pages = 1MB),
	// forwarded to wal.Config for the background walwriter's fsync throttle.
	WalWriterFlushAfter int64

	// BgwriterDelay controls the period of the background page-writer
	// goroutine (M0048-0003). The bgwriter proactively flushes dirty
	// buffer-pool pages to reduce synchronous I/O on eviction.
	// 0 disables the bgwriter. Default 200ms mirrors upstream's
	// bgwriter_delay GUC.
	BgwriterDelay time.Duration

	// BgwriterMaxPages caps dirty pages written per bgwriter tick.
	// 0 disables the bgwriter. Default 100 mirrors upstream's
	// bgwriter_lru_maxpages GUC.
	BgwriterMaxPages int

	// CheckpointFlushAfter / BgwriterFlushAfter / BackendFlushAfter set
	// each context's pg_stat_io writeback threshold, in BLCKSZ pages (0
	// disables writeback for that context — see storage/writeback.go).
	// Mirror upstream's checkpoint_flush_after / bgwriter_flush_after /
	// backend_flush_after GUCs; like BgwriterMaxPages above, a caller
	// that leaves these at the Go zero value gets writeback disabled
	// (cmd/goopg always passes the live GUC value, whose own registered
	// default is checkpoint=32/bgwriter=64/backend=0).
	CheckpointFlushAfter int
	BgwriterFlushAfter   int
	BackendFlushAfter    int

	// TrackIOTiming gates the per-I/O activity.LookupGoroutine
	// wait-event hooks (BufferPin / DataFileRead / Write / Extend
	// / Sync / AIO). Default false (matches upstream PG's
	// `track_io_timing = off` default). When false, the hooks are
	// installed as nil so the storage / pool / AIO layers skip the
	// `runtime.Stack`-based LookupGoroutine call entirely — a
	// material saving on hot read paths (M0092-0005).
	//
	// pg_stat_activity wait events will not surface I/O blocking
	// reasons while off; diagnostic sessions can flip the GUC via
	// postgresql.conf to recover them. Runtime SET is not yet
	// supported (M0093 candidate).
	TrackIOTiming bool

	// TransactionBuffers is the resident-page budget for the CLOG SLRU
	// buffer pool (the live in-memory commit-log store since M0117-0006
	// Part B). It maps to the `transaction_buffers` GUC; 0 means
	// "auto-tune" (EffectiveCLOGBuffers floors it at one SLRU bank = 16
	// pages), which is the boot default and is correctness-safe. A
	// non-zero override is clamped to [16, 1GiB/BLCKSZ]. cmd/goopg start
	// derives this from the GUC so postgresql.conf overrides flow through;
	// tests leave it 0. Wired into CLog.SetCLOGBuffers before
	// EnablePGSLRUMirror creates the pool (a no-op afterwards).
	TransactionBuffers int
}

// Open prepares a Runtime against an existing data directory.
//
// v0 starts every server with an empty in-memory catalog because
// the on-disk catalog (`global/pg_class`, `pg_attribute`, etc.) is
// not yet implemented. Schema declared via SQL during a session
// vanishes when the process exits; persistence lands alongside the
// catalog work in milestone 7+. The data files themselves on the
// other hand do persist via the storage manager.
func Open(opts OpenOptions) (*Runtime, error) {
	if opts.DataDir == "" {
		return nil, errors.New("goopg: -D <data-directory> is required")
	}
	abs, err := filepath.Abs(opts.DataDir)
	if err == nil {
		// Cluster capabilities (goopg_features (formerly global/pg_goopg_features)): set before any
		// index is read or written.
		if err := adoptPostgresCluster(abs); err != nil {
			return nil, err
		}
		features := readGoopgFeatures(abs)
		catalog.SetNullKeyedIndexEntries(features[catalog.NullKeyedIndexEntriesFeature])
		storage.SetHeapLinePointerLifecycle(features[storage.HeapLinePointerLifecycleFeature])
		catalog.SetFixedLengthGeoTid(features[catalog.FixedLengthGeoTidFeature])
		catalog.SetFixedLengthMoney(features[catalog.FixedLengthMoneyFeature])
		catalog.SetFixedLengthAclItem(features[catalog.FixedLengthAclItemFeature])
		catalog.SetExpressionIndexTupleKeys(features[catalog.ExpressionIndexTupleKeysFeature])
	}
	if err != nil {
		return nil, fmt.Errorf("goopg: resolve %q: %w", opts.DataDir, err)
	}
	if err := verifyInitialized(abs); err != nil {
		return nil, err
	}
	// wal_segment_size comes from pg_control's xlog_seg_size
	// (ReadControlFile), as initdb --wal-segsize recorded it (M0149-0022a).
	if cd, cerr := control.ReadControlFile(abs); cerr == nil && cd != nil {
		xlog.SetWALSegmentSize(int64(cd.XLogSegSize))
	}
	if opts.WALSegmentSize <= 0 {
		opts.WALSegmentSize = xlog.WALSegmentSize()
	}
	// M0149-0001a1 S1: consolidate the postgres namespace's base/1 relation
	// files into base/5 before any relation is opened or WAL replayed.
	if err := migratePostgresCatalogsToBase5(abs); err != nil {
		return nil, err
	}
	// M0149-0001a1 S3: template1 moves from base/2 to base/1 (namespace OIDs
	// now equal PostgreSQL's database OIDs). Records of the WAL that existed
	// when the migration started are replayed with the pre-S3 mapping; the
	// copy runs after them (layout_template1_base1.go).
	legacyLayoutWALEnd, template1MigrationPending, err := prepareTemplate1Migration(abs)
	if err != nil {
		return nil, err
	}
	if template1MigrationPending {
		xlog.SetLegacyLayoutWALEnd(legacyLayoutWALEnd, func() error { return copyTemplate1ToBase1(abs) })
	}

	slots := opts.PoolSlots
	if slots <= 0 {
		slots = 16384
	}

	// Read pg_control's data_checksum_version up front so the storage
	// Manager knows whether to checksum every block it writes and verify
	// every block it reads. Version 1 ⇒ enabled (initdb --data-checksums);
	// 0 (the goopg default) ⇒ a checksum-less cluster, the byte-identical
	// fast path. A missing/unreadable control file leaves checksums off.
	checksumsEnabled := false
	if pgCtrl, pce := control.ReadControlFile(abs); pce == nil && pgCtrl != nil {
		checksumsEnabled = pgCtrl.DataChecksumVersion != 0
	}

	// M0149-0006b: the goopg relation-size sidecar moved from base/<db>/9410
	// to pg_goopg_relstats/<db>/9410. Move an older cluster's files before
	// anything opens the relation, and before replay can recreate it.
	if abs != "" {
		if err := storage.MigrateGoopgRelStatsSidecar(abs); err != nil {
			return nil, fmt.Errorf("goopg: relocate relation-size sidecar: %w", err)
		}
	}
	mgr := storage.NewManager(storage.ManagerConfig{
		DataDir:          abs,
		ChecksumsEnabled: checksumsEnabled,
		FsyncDisabled:    opts.FsyncDisabled,
	})

	// Activity registry (M0022 / M0107-0005): per-backend slot array with
	// atomic WaitEventStart/WaitEventEnd.  Background workers (WAL writer,
	// etc.) are assigned slots in the background-worker range above the
	// regular backend range.
	act := activity.NewActivityRegistry(transam.DefaultProcArraySize)
	// Publish the process-wide registry so hot-path callers can use
	// LookupByBackendID → gls.BackendID() instead of runtime.Stack.
	// See docs/design/tpch-round5-fixes/02.
	activity.SetGlobalRegistry(act)
	// Pre-register the WAL writer background slot so the OnWALWrite closure
	// can call WaitEventStart(walProcNum, ...) without a goroutine map lookup.
	walProcNum := act.RegisterBackground(activity.WalWriterIdx, &activity.Backend{
		PID:         "wal-writer-0",
		BackendType: "walwriter",
		State:       "active",
	})

	// AIO engine: optional. With opts.AIOMethod=="" no engine is
	// constructed and storage Manager.PrefetchBlock falls back to
	// synchronous reads. When set we adapt the engine through a
	// thin shim so internal/storage doesn't have to import
	// internal/aio (the aio package would otherwise need to know
	// about storage.RelFileNode types).
	var aioEngine *aio.Engine
	if opts.AIOMethod != "" {
		eng, err := aio.NewEngine(aio.EngineConfig{
			Method:         opts.AIOMethod,
			Workers:        opts.AIOWorkers,
			MaxConcurrency: opts.AIOMaxConcurrency,
		})
		if err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: aio: %w", err)
		}
		aioEngine = eng
		mgr.SetAIO(aioEngineAdapter{eng: eng})
	}

	// M0131-S20.1: ask pg_control whether the previous run shut down
	// cleanly, and stamp DB_IN_CRASH_RECOVERY if it did not, BEFORE any
	// record is replayed. Until this slice goopg never read State at all,
	// so a crashed cluster was indistinguishable from a clean one both to
	// goopg and to anything reading the control file mid-replay.
	// A standby's recovery is archive recovery (standby.signal is upstream's
	// ArchiveRecoveryRequested), and pg_control says so (M0122-0013).
	// recovery.signal is ArchiveRecoveryRequested too: crash replay and the
	// archive recovery that follows are one recovery, so pg_control shows
	// DB_IN_ARCHIVE_RECOVERY from the start, as StartupXLOG stamps it.
	startStandby, startRecovery := false, false
	if abs != "" {
		startStandby, _ = IsStandby(abs)
		startRecovery, _ = IsRecovery(abs)
	}
	recov, err := beginRecovery(abs, startStandby || startRecovery)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: stamp pg_control DB_IN_CRASH_RECOVERY: %w", err)
	}

	// Before the first checkpoint, which records its counters, and before
	// anything prunes. In storage a multi's updater is known by this hook only,
	// for the import cycle.
	mxStore, err := multixact.Open(abs, recov.multis)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: %w", err)
	}
	storage.ResolveMultiUpdater = func(xmax storage.TransactionID) (storage.TransactionID, bool, bool) {
		members, ok := mxStore.Members(multixact.MultiXactId(xmax))
		if !ok {
			return storage.InvalidTransactionID, false, false
		}
		upd, hasUpdater := multixact.GetUpdateXid(members)
		return upd, hasUpdater, true
	}

	// M0131-S20.3: sweep every pg_internal.init in the cluster before a
	// single record is replayed, the way StartupXLOG does
	// (xlog.c:5633). Unconditional by design — upstream removes them even
	// after a clean shutdown, and for goopg the file on disk may have been
	// written by real PostgreSQL against a catalog replay is about to move.
	clearRelcacheInitFiles(abs)

	// Crash recovery: replay any WAL records past the last
	// checkpoint into the data files BEFORE the buffer pool comes
	// online, so the pool always observes a consistent on-disk
	// state. Replay is idempotent — a clean shutdown leaves no
	// records past the last checkpoint, so this is a no-op for
	// normal restarts. See M0002 "Crash-recovery test" in
	// .ralph/fix_plan.md.
	//
	// M0131-S20.2: the replay start comes from pg_control's
	// checkPointCopy.redo, the way upstream's InitWalRecovery gets it,
	// instead of being reconstructed by scanning the stream for a record
	// goopg's own isCheckpointRecord recognises. The scan survives as the
	// fallback for redo == 0 (fresh cluster / no control file).
	// M0149-0003: StartupXLOG resets unlogged relations around redo when it
	// is in recovery: ResetUnloggedRelations(UNLOGGED_RELATION_CLEANUP)
	// removes every fork but _init before the first record replays, and
	// UNLOGGED_RELATION_INIT copies each _init over its main fork once redo
	// is done (storage/file/reinit.c).
	// M0149-0006a: PostmasterMain's RemovePgTempFiles (storage/file/fd.c)
	// deletes every temporary relation's file at startup; no backend that
	// could use one survives a restart.
	if abs != "" {
		storage.RemovePgTempRelationFiles(abs)
	}
	// M0149-0007: StartupXLOG's pgstat_discard_stats / pgstat_restore_stats
	// — a crash throws the cumulative statistics away, a clean start loads
	// pg_stat/pgstat.stat (and removes it). The choice is StartupXLOG's
	// didCrash, under which a standby shut down in recovery did not crash
	// (M0149-0032c).
	if abs != "" {
		if recov.didCrash {
			executor.DiscardPgStatFile(abs)
		} else {
			executor.RestorePgStatFile(abs)
		}
	}
	inRecovery := abs != "" && (recov.crashRecovery || startStandby || startRecovery)
	if inRecovery {
		if err := storage.ResetUnloggedRelations(abs, storage.UnloggedRelationCleanup); err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: reset unlogged relations (cleanup): %w", err)
		}
	}
	// M0149-0017a: crash recovery that ends inside a record whose
	// continuation never reached disk writes XLOG_OVERWRITE_CONTRECORD where
	// the continuation should have begun, and WAL continues from there
	// (xlog.c StartupXLOG: EndOfLog = missingContrecPtr,
	// CreateOverwriteContrecordRecord). Not under archive recovery or as a
	// standby (xlogrecovery.c). Written before replay: replay stops at the
	// incomplete record either way, and the segment run stays contiguous for
	// the reader and the WAL writer's resume scan.
	//
	// A standby's local WAL ends at a missing segment the same way: it
	// replays up to the hole and streams the rest from the primary, whose WAL
	// overwrites whatever stale files sit past the hole (026's cold copy has
	// a pre-allocated segment there, and the standby started replay in it).
	if abs != "" && (recov.crashRecovery || startStandby) && !startRecovery {
		walDir := filepath.Join(abs, "pg_wal")
		if removed, rerr := xlog.RemoveSegmentsAfterGap(walDir, opts.WALSegmentSize, recov.redoLSN); rerr != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: end of WAL at a missing segment: %w", rerr)
		} else if len(removed) > 0 {
			slog.Default().Info("WAL ends at a missing segment after the redo point; removed the segments past it", "removed", removed)
		}
	}
	// The end-of-WAL message is xlogreader.c's error for the WAL as it was
	// read during replay — before any overwrite record repairs the stream
	// (StartupXLOG writes it only after recovery ends). Compute it first.
	endOfWALMsg := ""
	if abs != "" && recov.crashRecovery {
		endOfWALMsg = xlog.PGEndOfWALMessage(filepath.Join(abs, "pg_wal"), 0)
	}
	if abs != "" && recov.crashRecovery && !startStandby && !startRecovery {
		walDir := filepath.Join(abs, "pg_wal")
		if mc, ok, ferr := xlog.FindMissingContrecord(walDir, opts.WALSegmentSize, recov.redoLSN); ferr != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: find missing contrecord: %w", ferr)
		} else if ok {
			if _, werr := xlog.WriteOverwriteContrecord(walDir, opts.WALSegmentSize, mc, xlog.TimestampTzNow()); werr != nil {
				_ = mgr.Close()
				return nil, fmt.Errorf("goopg: write overwrite contrecord: %w", werr)
			}
			slog.Default().Info(fmt.Sprintf("wrote XLOG_OVERWRITE_CONTRECORD at %X/%X for the missing continuation of the record at %X/%X",
				uint32(mc.MissingContrecPtr>>32), uint32(mc.MissingContrecPtr), uint32(mc.AbortedRecPtr>>32), uint32(mc.AbortedRecPtr)))
		}
	}
	if _, err := xlog.ReplayFromDirWithMgrAtInterruptible(mgr, filepath.Join(abs, "pg_wal"), 0, recov.redoLSN, opts.Interrupted); err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: wal replay: %w", err)
	}
	// A directory of PostgreSQL has no features; there redo knows all multis.
	features := readGoopgFeatures(abs)
	if err := mxStore.CatchUp(len(features) > 0 && !features[multiXactWALFeature]); err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: %w", err)
	}
	// M0149-0076: crash recovery ends where the WAL stops decoding, and
	// PostgreSQL logs xlogreader.c's reason at LOG ("invalid record length at
	// 0/...: expected at least 24, got 0" for an ordinary zero tail).
	if recov.crashRecovery && endOfWALMsg != "" {
		slog.Default().Info(endOfWALMsg)
	}
	// A standby keeps replaying; PG runs the init pass when recovery ends
	// (promotion), which this startup path does not reach.
	if inRecovery && !startStandby {
		if err := mgr.CloseAllRelations(); err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: reset unlogged relations: %w", err)
		}
		if err := storage.ResetUnloggedRelations(abs, storage.UnloggedRelationInit); err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: reset unlogged relations (init): %w", err)
		}
	}
	xlog.SetLegacyLayoutWALEnd(0, nil)
	if template1MigrationPending {
		if err := copyTemplate1ToBase1(abs); err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: %w", err)
		}
		if !recov.crashRecovery {
			// Clean start: no WAL past the checkpoint, so nothing to cover.
			if err := finishTemplate1Migration(abs); err != nil {
				_ = mgr.Close()
				return nil, fmt.Errorf("goopg: %w", err)
			}
			template1MigrationPending = false
		}
	}

	// Load (or generate) the cluster system identifier for WAL page headers.
	// M0101-0001: enables PG-compatible WAL format so pg_waldump can parse segments.
	systemID, err := LoadOrCreateSystemID(abs)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: system_identifier: %w", err)
	}

	// M0102-0003: load (or default-create) the persistent timeline ID.
	// The TLI is stamped into every WAL page header (xlp_tli) so a
	// heterogeneous standby reattaching after a goopg promote can
	// resolve which timeline its replayed bytes belong to.
	tli, err := LoadOrCreateTimelineID(abs)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: timeline_id: %w", err)
	}

	// M0106-0010 batched-34: post-recovery primary TLI bump.
	// If WAL segments carry a higher TLI than the persisted timeline_id
	// (e.g. crash after receiving streaming WAL on a new TLI but before
	// timeline_id was updated), write the missing history file and advance
	// timeline_id. Skip in standby mode — finalizePromotion handles the bump.
	if abs != "" {
		isStby, _ := IsStandby(abs)
		if isStby {
			// A standby resumes on the newest timeline its own pg_wal
			// carries (recovery_target_timeline = latest): after streaming
			// onto the primary's new timeline, its next start must replay
			// and write there, or a later promotion copies the switch
			// segment's prefix from the older timeline's file (M0149-0016).
			if t := xlog.LatestLocalTimeline(filepath.Join(abs, "pg_wal"), tli); t > tli {
				if err := WriteTimelineID(abs, t); err != nil {
					_ = mgr.Close()
					return nil, fmt.Errorf("goopg: adopt standby timeline %d: %w", t, err)
				}
				tli = t
			}
		}
		if !isStby {
			walDir := filepath.Join(abs, "pg_wal")
			if newTLI, wrote, tliErr := xlog.WriteHistoryAfterRecovery(walDir, tli, 0); tliErr != nil {
				_ = mgr.Close()
				return nil, fmt.Errorf("goopg: post-recovery TLI check: %w", tliErr)
			} else if wrote {
				if err := WriteTimelineID(abs, newTLI); err != nil {
					_ = mgr.Close()
					return nil, fmt.Errorf("goopg: update timeline_id after TLI recovery: %w", err)
				}
				tli = newTLI
			}
		}
	}

	if err := xlog.RemoveTempSegments(filepath.Join(abs, "pg_wal")); err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: remove temporary WAL segments: %w", err)
	}
	walCfg := xlog.Config{
		WALDir:              filepath.Join(abs, "pg_wal"),
		SegmentSize:         opts.WALSegmentSize, // 0 → wal.DefaultSegmentSize
		Preallocate:         opts.WALInitZero,
		SenderMemoryBuffer:  opts.WALSenderMemoryBuffer,
		WALBuffers:          opts.WALBuffers,
		SyncMethod:          opts.WALSyncMethod,
		FsyncDisabled:       opts.FsyncDisabled,
		MinWALSize:          opts.WALMinSize,
		MaxWALSize:          opts.WALMaxSize,
		CommitDelayUs:       opts.CommitDelayUs,
		CommitSiblings:      opts.CommitSiblings,
		WalWriterFlushAfter: opts.WalWriterFlushAfter,
		// M0101-0001: emit PG-compatible XLOG page headers so pg_waldump
		// can parse the WAL segments. SystemID is embedded in every page
		// header for cross-segment consistency checking.
		PageHeaders: true,
		SystemID:    systemID,
		TimelineID:  tli,
		// M0107-0005: closure-captures walProcNum (int32) as the FALLBACK
		// slot for unregistered callers. Probe-audit fix 2026-08-26: the
		// primary attribution is the CALLING goroutine's own slot — the
		// commit path parks/drains inside this hook on committer
		// goroutines, and upstream reports WALWrite on the waiting backend.
		OnWALWrite: func() {
			if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
				reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitWALWrite)
				return
			}
			if act != nil {
				act.WaitEventStart(walProcNum, activity.WaitTypeIO, activity.WaitWALWrite)
			}
		},
	}
	if aioEngine != nil {
		walCfg.AIO = walAIOEngineAdapter{eng: aioEngine}
	}
	walWriter, err := xlog.NewWriter(walCfg)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: wal: %w", err)
	}
	// Bridge the buffer pool's FPI hook to the WAL writer.
	// storage cannot import wal (wal imports storage), so we
	// adapt via a closure here.
	logFPI := func(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page) (storage.LSN, error) {
		// A9: emit a PG RM_XLOG standalone full-page-image record (XLOG_FPI) with
		// the page as a block-0 apply-image (hole removed) instead of the
		// goopg-native full-page body. Recovery restores it via the RmgrXLog
		// XLOG_FPI decoded arm (replayDecodedXLogHeapFPIBlocks).
		payload, err := xlog.EncodePageImagePG(rel, blk, page)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// XLOG_FPI_FOR_HINT: the image before the first hint-bit change after a
	// checkpoint, with data checksums or wal_log_hints (Pool.MarkDirtyHint).
	logHintFPI := func(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page) (storage.LSN, error) {
		payload, err := xlog.EncodeHintImagePG(rel, blk, page)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		return storage.LSN(end), err
	}

	// Atomic B-tree split record (Landing 3a of M0002 — see
	// docs/design/0002-0002-btree-concurrency.md). Same import-cycle
	// dodge as logFPI.
	logBtreeSplit := func(rel storage.RelFileNode, leftBlk, rightBlk storage.BlockNumber, prePage, leftPage, rightPage storage.Page, newItem []byte, sibBlk storage.BlockNumber, sibPage storage.Page, childBlk storage.BlockNumber, images ...storage.Page) (storage.LSN, error) {
		// A8: emit a PG RM_BTREE split record. Since M0130-S11.5b-2 the left
		// half is described incrementally from prePage + newItem when that
		// reproduces the page the primary wrote, and logged as a full-page
		// image when it does not.
		payload, err := xlog.EncodeBtreeSplitPG(rel, leftBlk, rightBlk, prePage, leftPage, rightPage, newItem, sibBlk, sibPage, childBlk, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// The visibility map. The heap WAL hooks below read it: a heap change on
	// an all-visible page clears the page's map bits right after logging, so
	// at log time the bits still say whether the change clears them, which
	// the record states with XLH_*_ALL_VISIBLE_CLEARED (heap_insert,
	// heap_delete, heap_update test PageIsAllVisible under the same buffer
	// lock). Redo then clears them too.
	vm, fsm := storage.NewVisibilityMap(), storage.NewFSM()
	vm.SetFsyncDisabled(opts.FsyncDisabled)
	fsm.SetFsyncDisabled(opts.FsyncDisabled)
	// replayWritesForks: the server runs in recovery, and redo writes the _vm and
	// _fsm files through the storage manager. A save replaces the file, and redo
	// would go on writing to the old one.
	replayWritesForks := new(atomic.Bool)
	visibleCleared := func(rel storage.RelFileNode, blk storage.BlockNumber) bool {
		return vm.AllVisible(rel, blk)
	}

	// Logical heap-insert change record (M0002 redo-records —
	// see docs/design/0002-0003-redo-records.md).
	logHeapInsert := func(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, tuple []byte, initPage bool, images ...storage.Page) (storage.LSN, error) {
		// A2: emit a PostgreSQL xl_heap_insert record (block ref + xl_heap_header
		// + tuple, xl_xid = t_xmin) instead of the goopg-native body. Recovery
		// routes it to replayDecodedXLogHeapInsert (the decoded path) since it
		// carries a block ref. See docs/design/wal-pg-identical-stream/01.
		payload, err := xlog.EncodeHeapInsertPGVis(rel, blk, lineSlot, tuple, initPage, visibleCleared(rel, blk), images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Logical btree non-split insert change record.
	logBtreeInsert := func(rel storage.RelFileNode, blk storage.BlockNumber, offnum uint16, item []byte, images ...storage.Page) (storage.LSN, error) {
		// A5: emit a PostgreSQL xl_btree_insert (INSERT_LEAF) record with the
		// IndexTuple as block-0 data instead of the goopg-native body. Recovery
		// routes it to replayDecodedXLogBtreeInsert.
		//
		// M0130-S11.4 slice 3b-2c-ii-B2-b-ii: offnum is now the REAL physical
		// offset number the writer placed the tuple at, where it used to be a
		// placeholder 0 because goopg replay re-inserted by key. That closes
		// A5's documented parity gap (a real-PG standby applies at offnum) and
		// is what lets goopg's own replay stop needing the index's key format.
		payload, err := xlog.EncodeBtreeInsertPG(rel, blk, offnum, item, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Internal-page insert that finishes a child split: PG's
	// XLOG_BTREE_INSERT_UPPER (block 0 the parent, block 1 the child whose
	// incomplete-split flag redo clears). M0122-0010.
	logBtreeInsertUpper := func(rel storage.RelFileNode, blk storage.BlockNumber, offnum uint16, item []byte, childBlk storage.BlockNumber, images ...storage.Page) (storage.LSN, error) {
		payload, err := xlog.EncodeBtreeInsertUpperPG(rel, blk, offnum, item, childBlk, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Logical heap-delete (xmax stamp) change record.
	// oldTuple carries the pre-delete heap-tuple bytes for logical
	// replication; nil when the caller doesn't need logical decoding.
	logHeapDelete := func(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, xmax storage.TupleXmax, oldTuple []byte, images ...storage.Page) (storage.LSN, error) {
		// A3: emit a PostgreSQL xl_heap_delete record (block ref + xmax/offnum
		// main-data, old tuple for logical) instead of the goopg-native body.
		payload, err := xlog.EncodeHeapDeletePGVis(rel, blk, lineSlot, xmax, oldTuple, visibleCleared(rel, blk), images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Logical heap-vacuum (page prune) change record.
	logHeapVacuum := func(rel storage.RelFileNode, blk storage.BlockNumber, deadSlots []uint16) (storage.LSN, error) {
		payload := xlog.EncodeHeapVacuum(rel, blk, deadSlots)
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Logical btree-vacuum (kept-items + opaque flags) change
	// record (M0079-0002). Replaces the FPI path in
	// `btree.VacuumIndexPages` so per-page vacuum cost is
	// proportional to surviving items rather than 8 KiB of
	// page bytes.
	logBtreeVacuum := func(rel storage.RelFileNode, blk storage.BlockNumber, prePage, page storage.Page, deleted []uint16, updates []storage.BtreePostingUpdate, images ...storage.Page) (storage.LSN, error) {
		// M0130-S11.5c: emit PG's xl_btree_vacuum — main data {ndeleted,
		// nupdated} plus the deleted offset numbers as block-0 data, or a
		// full-page image when the rewrite is not a plain deletion.
		payload, err := xlog.EncodeBtreeVacuumPG(rel, blk, prePage, page, deleted, updates, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Btree page deletion, phase 2 of 2 (M0130-S11.5d-3b-2): emit PG's
	// xl_btree_unlink_page — main data {leftsib, rightsib, level, safexid,
	// leaf*}, block 0 the target (WILL_INIT, redo rewrites it as an empty
	// deleted page), blocks 1/2 the siblings, block 3 the half-dead leaf of a
	// multi-level subtree, block 4 the metapage on the _META variant. Replaces
	// the goopg-native `RecordKindBtreeUnlinkPage`, which covered BOTH upstream
	// phases in one record under an RM_BTREE/XLOG_BTREE_UNLINK_PAGE header — a
	// standby reading it casts the main data to a struct it is not and then
	// PANICs in XLogInitBufferForRedo on a block id that was never registered.
	logBtreeUnlinkPage := func(rel storage.RelFileNode, req storage.BtreeUnlinkPageRequest) (storage.LSN, error) {
		payload, err := xlog.EncodeBtreeUnlinkPagePG(xlog.BtreeUnlinkPagePGRequest{
			Rel:        rel,
			TargetBlk:  req.TargetBlk,
			TargetPage: req.TargetPage,
			SafeXid:    req.SafeXid,
			LeafBlk:    req.LeafBlk,
			LeafPage:   req.LeafPage,
			MetaBlk:    req.MetaBlk,
			MetaPage:   req.MetaPage,
			Images:     req.Images,
		})
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}
	logBtreeNewRoot := func(rel storage.RelFileNode, rootBlk storage.BlockNumber, rootPage storage.Page, leftChildBlk storage.BlockNumber, metaBlk storage.BlockNumber, metaPage storage.Page, images ...storage.Page) (storage.LSN, error) {
		// A8 / M0130-S11.5a: emit a PG RM_BTREE new-root record — main data
		// xl_btree_newroot{rootblk, level}, block 0 the new root's item area in
		// _bt_restore_page form, block 1 the left child (incomplete-split clear),
		// block 2 the metapage as xl_btree_metadata. Content-parity with
		// upstream _bt_newroot; no longer full-page images.
		payload, err := xlog.EncodeBtreeNewRootPG(rel, rootBlk, rootPage, leftChildBlk, metaBlk, metaPage, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}
	// Btree page deletion, phase 1 of 2 (M0130-S11.5d-3b-2): emit PG's
	// xl_btree_mark_page_halfdead — main data {poffset, leafblk, leftblk,
	// rightblk, topparent}, block 0 the leaf (WILL_INIT; redo rebuilds it as a
	// half-dead page carrying the dummy top-parent high key), block 1 the
	// parent whose downlink is retargeted-and-deleted. Replaces the native
	// `RecordKindBtreeMarkPageHalfDead` (leafblk + a flags word, no registered
	// blocks at all) — see EncodeBtreeMarkPageHalfDeadPG for why that record
	// PANICs a standby rather than merely diverging.
	logBtreeMarkPageHalfDead := func(rel storage.RelFileNode, req storage.BtreeMarkPageHalfDeadRequest) (storage.LSN, error) {
		payload, err := xlog.EncodeBtreeMarkPageHalfDeadPG(rel, req.LeafBlk, req.LeafPage, req.ParentBlk, req.POffset, req.TopParent, req.Images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// M0080-0001: heap-freeze logical record.
	logHeapFreeze := func(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page, frozenSlots []uint16, image storage.Page) (storage.LSN, error) {
		// A7: emit a PostgreSQL xl_heap_prune (RM_HEAP2) record whose freeze
		// plans carry the frozen tuples' headers. Recovery routes it to
		// replayDecodedXLogHeapPrune (PageFreezeBySlots).
		payload, err := xlog.EncodeHeapFreezePG(rel, blk, page, frozenSlots, image)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Row-lock (lock-only xmax + lock-strength) change record.
	// M0021 tuple-level locking step 2 producer hook.
	logHeapLock := func(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, xmax storage.TupleXmax, images ...storage.Page) (storage.LSN, error) {
		// The lock clears the page's all-frozen bit right after logging, as
		// the changes above do with their bits.
		payload, err := xlog.EncodeHeapLockPG(rel, blk, lineSlot, xmax, vm.AllFrozen(rel, blk), images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	mxStore.SetWAL(func(info uint8, data []byte) error {
		payload, err := xlog.EncodeMultiXactPG(info, data)
		if err == nil {
			_, _, err = walWriter.Append(payload)
		}
		return err
	})

	// Opportunistic page-pruning change record (M0046-0002). Carries
	// the freed slot list so replay can deterministically reclaim the
	// same dead slots without re-running the isDead predicate.
	logHeapPruneOpt := func(rel storage.RelFileNode, blk storage.BlockNumber, redirects [][2]uint16, dead, unused []uint16, horizon storage.TransactionID, image storage.Page) (storage.LSN, error) {
		// A7: emit a PostgreSQL xl_heap_prune (RM_HEAP2) record with the redirect
		// + now-unused sub-records instead of the goopg-native body. Recovery
		// routes it to replayDecodedXLogHeapPrune.
		payload, err := xlog.EncodeHeapPruneOptPG(rel, blk, redirects, dead, unused, uint32(horizon), image)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// VACUUM's second-heap-pass record (M0145-0008v): the LP_DEAD items whose
	// index entries are gone become LP_UNUSED, as a PG
	// XLOG_HEAP2_PRUNE_VACUUM_CLEANUP record.
	logHeapVacuumCleanup := func(rel storage.RelFileNode, blk storage.BlockNumber, unused []uint16, image storage.Page) (storage.LSN, error) {
		payload, err := xlog.EncodeHeapVacuumCleanupPG(rel, blk, unused, image)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Atomic HOT-update change record (M0046-0001). Encodes the
	// old-slot xmax stamp + new tuple bytes on the same page in one
	// record so replay can reconstruct the HOT chain atomically.
	logHeapHotUpdate := func(rel storage.RelFileNode, blk storage.BlockNumber, oldSlot, newSlot uint16, xmax storage.TupleXmax, tupleBytes, oldTuple []byte, images ...storage.Page) (storage.LSN, error) {
		// A4: emit a PostgreSQL xl_heap_update (HOT opcode) record instead of the
		// goopg-native body. Recovery routes it to replayDecodedXLogHeapUpdate.
		// oldTuple (REPLICA IDENTITY FULL at wal_level = logical) rides in main
		// data for logical decoding.
		payload, err := xlog.EncodeHeapHotUpdatePGOld(rel, blk, oldSlot, newSlot, xmax, tupleBytes, oldTuple, visibleCleared(rel, blk), images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Atomic NON-HOT heap-update change record (B0.2, doc 02a §3): catalog
	// ALTERs update their heap row in place — old-version xmax stamp +
	// forward ctid + new version, one xl_heap_update record. Replay routes
	// to replayDecodedXLogHeapUpdate(hot=false).
	logHeapUpdate := func(rel storage.RelFileNode, oldBlk storage.BlockNumber, oldSlot uint16, newBlk storage.BlockNumber, newSlot uint16, xmax storage.TransactionID, tupleBytes []byte, initPage bool, images ...storage.Page) (storage.LSN, error) {
		payload, err := xlog.EncodeHeapUpdatePGVis(rel, oldBlk, oldSlot, newBlk, newSlot, xmax, tupleBytes,
			visibleCleared(rel, oldBlk), visibleCleared(rel, newBlk), initPage, images...)
		if err != nil {
			return 0, err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return 0, err
		}
		return storage.LSN(end), nil
	}

	// Relation-file creation WAL record (M0030-0002). Emitted by
	// Pool.PinNew when it creates block 0 of a new relfile so crash
	// recovery can recreate the file before replaying data pages.
	logSmgrCreate := func(rel storage.RelFileNode, xid storage.TransactionID) error {
		// A9: emit a PG RM_SMGR xl_smgr_create record (RelFileLocator+forkNum
		// main-data, creating xid in the header) instead of the goopg-native
		// body. Recovery routes it to the RmgrStorage/XLOG_SMGR_CREATE decoded arm.
		payload, err := xlog.EncodeSmgrCreatePG(rel, xid)
		if err != nil {
			return err
		}
		_, _, err = walWriter.Append(payload)
		return err
	}

	// M0149-0002: a relation tail truncation (VACUUM's lazy_truncate_heap) is
	// RelationTruncate's XLOG_SMGR_TRUNCATE, flushed before the file shrinks
	// so replay never meets pages the file no longer has.
	logSmgrTruncateTo := func(rel storage.RelFileNode, keep storage.BlockNumber) error {
		payload, err := xlog.EncodeSmgrTruncatePG(rel, keep, xlog.SmgrTruncateAll, storage.InvalidTransactionID)
		if err != nil {
			return err
		}
		_, end, err := walWriter.Append(payload)
		if err != nil {
			return err
		}
		return walWriter.FlushUpTo(end)
	}

	// Generic catalog-DDL WAL append (M0079-0001). The executor's
	// CREATE / DROP INDEX paths use this to emit pre-encoded
	// `RecordKindCreateIndex` / `RecordKindDropIndex` records
	// without taking a direct dependency on the wal package. The
	// returned LSN matches the record's end position; callers
	// don't currently use it but the signature mirrors the other
	// Log* hooks for consistency.
	logChangeRecord := func(payload []byte) (storage.LSN, error) {
		_, end, err := walWriter.Append(payload)
		return storage.LSN(end), err
	}

	pool, err := storage.NewPool(mgr, storage.PoolConfig{
		Slots:          slots,
		WAL:            walWriter,
		LogPageImage:   logFPI,
		LogBtreeSplit:  logBtreeSplit,
		LogHeapInsert:  logHeapInsert,
		LogBtreeInsert: logBtreeInsert,

		// M0122-0010: XLOG_BTREE_INSERT_UPPER for no-split downlink inserts.
		LogBtreeInsertUpper: logBtreeInsertUpper,
		LogHintPageImage:    logHintFPI,

		LogHeapDelete:  logHeapDelete,
		LogHeapVacuum:  logHeapVacuum,
		LogBtreeVacuum: logBtreeVacuum,
		// C3-S3: unlogged-hint flush barrier source (see
		// Pool.hintFlushBarrier) — the WAL frontier at hint-mark time.
		WALFrontier:              walWriter.WrittenLSN,
		LogBtreeUnlinkPage:       logBtreeUnlinkPage,
		LogBtreeNewRoot:          logBtreeNewRoot,
		LogBtreeMarkPageHalfDead: logBtreeMarkPageHalfDead,
		LogHeapFreeze:            logHeapFreeze,
		LogHeapLock:              logHeapLock,
		LogHeapHotUpdate:         logHeapHotUpdate,
		LogHeapUpdate:            logHeapUpdate,
		LogHeapPruneOpt:          logHeapPruneOpt,
		LogHeapVacuumCleanup:     logHeapVacuumCleanup,
		LogSmgrCreate:            logSmgrCreate,
		LogSmgrTruncateTo:        logSmgrTruncateTo,
		LogChangeRecord:          logChangeRecord,
		FullPageWrites:           true,
	})
	if err != nil {
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: bufpool: %w", err)
	}
	mgr.OnBlockWritten = func(rel storage.RelFileNode, blk storage.BlockNumber) {
		pool.InvalidateBlock(storage.BufferTag{Rel: rel, Block: blk})
		if rel.Fork == storage.VisibilityMapFork { // only replay writes the fork this way
			page := make(storage.Page, storage.BlockSize)
			if err := mgr.ReadBlock(rel, blk, page); err != nil {
				clear(page) // no bits: the queries look at the heap
			}
			vm.ReplayPage(rel, blk, page)
		}
	}
	mgr.OnForkTruncated = func(rel storage.RelFileNode, n storage.BlockNumber) {
		pool.ReplayTruncated(rel, n)
		if rel.Fork == storage.VisibilityMapFork {
			vm.ReplayTruncate(rel, n)
		}
	}
	// M0092-0005 / M0107-0005 / probe-audit 2026-08-26: BufferPin wait-event
	// hook. Wired unconditionally so a runtime `SET track_io_timing` takes
	// effect without a server restart. Wait-event WINDOWS are emitted for
	// every registered backend (upstream reports waits regardless of
	// track_io_timing); only the *_time accumulations stay gated via
	// LookupTrackedGoroutine's fast-path flag, keeping the default-off
	// timing cost to a single atomic load.
	pool.OnPinWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeBufferPin, activity.WaitBufferPin)
		}
	}
	pool.OnPinDone = func() {
		// The WAIT-EVENT window is emitted for every registered backend
		// regardless of track_io_timing (upstream reports IO waits
		// unconditionally); only the read_time ACCUMULATION stays gated on
		// the backend's track_io_timing, matching pg_stat_io's "zero
		// unless enabled" semantics (M0122-0003).
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			if _, _, tracked := reg.LookupTrackedGoroutine(); tracked {
				pool.AddReadTimeNanos(int64(d))
			}
		}
	}
	// write_time's OnPinWait/OnPinDone analogue: brackets evictVictim's
	// dirty-victim flushSlot call (M0122-0003 pg_stat_io follow-up).
	pool.OnFlushWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnFlushDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			if _, _, tracked := reg.LookupTrackedGoroutine(); tracked {
				pool.AddWriteTimeNanos(int64(d))
			}
		}
	}
	// extend_time's OnFlushWait/OnFlushDone analogue: brackets PinNew's
	// mgr.Extend call (M0122-0003 pg_stat_io follow-up).
	pool.OnExtendWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileExtend)
		}
	}
	pool.OnExtendDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			if _, _, tracked := reg.LookupTrackedGoroutine(); tracked {
				pool.AddExtendTimeNanos(int64(d))
			}
		}
	}
	// writeback's OnFlushWait/OnFlushDone analogues, one per context
	// (M0122-0003 pg_stat_io follow-up: writeback/writeback_time). All
	// three contexts now share the identical act.LookupTrackedGoroutine()
	// → WaitEventStart/WaitEventEnd pattern: bgwriter and checkpointer are
	// registered background slots (BgwriterIdx/CheckpointerIdx below;
	// checkpointerProcNum above) with their TrackIOTiming bit seeded once
	// from the boot-time GUC value at registration (background workers
	// have no per-session SET semantics to react to, unlike a client
	// backend), so the gate reduces to the same boot-time value the
	// previous plain time.Now()/time.Since pair used — but now backed by
	// the real activity-registry wait-event clock, which also makes their
	// writeback wait visible in pg_stat_activity (writeback simplification
	// 3, resolved: see deferral ledger).
	pool.OnBackendWritebackWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnBackendWritebackDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			if _, _, tracked := reg.LookupTrackedGoroutine(); tracked {
				pool.AddBackendWritebackTimeNanos(int64(d))
			}
		}
	}
	pool.OnBgwriterWritebackWait = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnBgwriterWritebackDone = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			pool.AddBgwriterWritebackTimeNanos(int64(d))
		}
	}
	pool.OnCheckpointerWritebackWait = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnCheckpointerWritebackDone = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			pool.AddCheckpointWritebackTimeNanos(int64(d))
		}
	}
	// write_time's OnCheckpointerWritebackWait/Done analogue: brackets
	// flushBatch's real dirty-page AIO write (M0122-0003 writeback
	// simplification (4), closed: checkpointer/bgwriter writes/write_bytes/
	// write_time cells were an honest 0; now real counters, same
	// LookupTrackedGoroutine pattern as every other On* pair above).
	pool.OnCheckpointerWriteWait = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnCheckpointerWriteDone = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			pool.AddCheckpointWriteTimeNanos(int64(d))
		}
	}
	pool.OnBgwriterWriteWait = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	pool.OnBgwriterWriteDone = func() {
		if reg, procNum, ok := act.LookupTrackedGoroutine(); ok {
			d := reg.WaitEventEnd(procNum)
			pool.AddBgwriterWriteTimeNanos(int64(d))
		}
	}
	pool.SetCheckpointFlushAfter(opts.CheckpointFlushAfter)
	pool.SetBgwriterFlushAfter(opts.BgwriterFlushAfter)
	pool.SetBackendFlushAfter(opts.BackendFlushAfter)
	// backend_flush_after is PGC_USERSET upstream: a connected backend's
	// own `SET backend_flush_after` takes precedence over the process-wide
	// default above (M0122-0003 writeback follow-up).
	pool.BackendFlushAfterOverride = act.BackendFlushAfterOverride
	if opts.TrackIOTiming {
		act.EnableTrackIOTimingFastPath()
	}
	// Wire FlushAll goroutine assertion (M0042-0004): Pool.FlushAll and
	// Pool.FlushAllPaced must only be called from the checkpointer goroutine
	// or from Pool.Close (unregistered goroutine). Client-backend goroutines
	// must never drive full-buffer flushes — they only flush WAL at commit.
	// The check uses the activity registry; if the calling goroutine is
	// registered and its BackendType is neither "checkpointer" nor
	// "autovacuum" nor "" (unregistered / Pool.Close), we panic with a
	// clear message so the invariant violation surfaces immediately in dev.
	pool.OnFlushAll = func() {
		reg, procNum, ok := activity.LookupCurrentGoroutine()
		if !ok {
			return // unregistered goroutine — Pool.Close or tests, OK
		}
		bt := reg.GetBackendType(procNum)
		switch bt {
		case "checkpointer", "autovacuum", "walwriter", "":
			// expected callers
		case "client_backend", "walsender":
			// A walsender requests one too: BASE_BACKUP's
			// do_pg_backup_start, and SQL CHECKPOINT on a logical
			// (replication=database) connection (M0149-0078c).
			// A client_backend executing SQL `CHECKPOINT` calls
			// checkpointOp.Open() → Checkpointer.CheckpointNow() →
			// flusher.FlushAll() — this is the legitimate Postgres-style
			// SQL CHECKPOINT pathway. Allow it; the Checkpointer is
			// responsible for running in a way that's safe from a client
			// goroutine (or we'd restructure it to delegate to the real
			// checkpointer goroutine). (M0042-0004 fix, 2026-05-06.)
		default:
			panic("BUG(M0042-0004): Pool.FlushAll called from " + bt +
				" goroutine — only checkpointer should flush all pages;" +
				" client backends must not drive full-buffer I/O directly")
		}
	}
	// The Pool's buffer-warming Prefetch hint was removed 2026-09-06 (it
	// allocated an 8 KiB buffer per hinted block and discarded it; removing
	// it is 11.2% faster on a cold page cache and 11.1% warm — see
	// docs/design/storage-prefetch-buffer/DESIGN.md). The engine attachment
	// still drives the checkpointer's batched flushes below.
	if aioEngine != nil {
		// Batch dirty-page flushes so the checkpointer's
		// FlushAllPaced pipelines writes through the engine.
		// Default batch = 8 (small enough that a checkpoint
		// pacing tick still fires reasonably often, large
		// enough to keep `io_workers=3` busy under load). A
		// future GUC can expose this; for now it's wired off
		// the engine attachment.
		pool.SetAsyncFlushBatchSize(8)
	}

	cat := catalog.NewInMemory()
	// Give the catalog the live relation-size read the planner's
	// relation-size fallback needs (M0125-0003). This is the same O(1)
	// in-memory counter the parallel-query size gate already uses
	// (server.parallelBlocksForTableFrom) and the same input PostgreSQL's
	// estimate_rel_size takes from RelationGetNumberOfBlocks() — so it is
	// available on a freshly started server, where TableStats.RowCount is
	// still zero because it is not persisted (ledger row pq-P6).
	//
	// Installed on this catalog instance, not process-wide: a test binary
	// starts several servers and each must see its own storage.
	cat.SetPlansOutdated(executor.PlansOutdated)
	cat.SetRelationSizer(func(rfn storage.RelFileNode) (int64, bool) {
		// A relation without storage (a function scan's or VALUES'
		// pseudo-table, OID 0) has no file; NBlocks would create base/<db>/0
		// through the smgr's O_CREATE open (018_wal_optimize
		// check_orphan_relfilenodes). M0149-0006.
		if rfn.RelOid == 0 {
			return 0, false
		}
		n, err := pool.NBlocks(rfn)
		if err != nil {
			return 0, false
		}
		return int64(n), true
	})
	txnMgr := transam.NewManager()
	txnMgr.SetTwoPhaseDir(filepath.Join(abs, transam.TwoPhaseDirName))
	var recoveredPrepared []RecoveredPrepared
	// M0130-S11.5d-3c: b-tree page deletion's recycle horizon. `next` is
	// upstream's ReadNextFullTransactionId (stamped into the deleted page as
	// its BTDeletedPageData.safexid); `oldestVisible` is the boundary
	// GlobalVisCheckRemovableFullXid tests — a deleted block stays a tombstone
	// until no live snapshot can still be descending to it. Both are widened
	// from goopg's 32-bit XID space with the epoch pinned to 0, the same
	// convention internal/amcheck uses.
	pool.SetBtreeRecycleHorizon(func() (next, oldestVisible uint64) {
		return uint64(txnMgr.NextXID()), uint64(txnMgr.OldestXmin())
	})
	// Wire the M0008 logical-decoding xact-marker hook: every
	// successful Commit / Rollback against this manager appends
	// an EncodeXactCommit / EncodeXactAbort record to the WAL
	// stream so the M0008 classifier can drive its reorder
	// buffer. Errors propagate back through Commit / Rollback so
	// a WAL-append failure stops the txn from finishing. See
	// docs/design/0008-0001-logical-decoding-pipeline.md.
	// Open the commit log (pg_xact). Created by bootstrapCLog during initdb;
	// upgraded on old clusters by InitializeAsCommitted.
	clogPath := filepath.Join(abs, "global", "pg_xact")
	clog, err := transam.OpenCLog(clogPath)
	if err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: open clog: %w", err)
	}
	// M0117-0006 Part B follow-up: size the live CLOG SLRU buffer pool from
	// the transaction_buffers GUC before EnablePGSLRUMirror creates it. 0 (the
	// boot default) keeps the auto-tuned 16-page floor; a non-zero override is
	// honoured (clamped in EffectiveCLOGBuffers). Must precede the mirror call —
	// SetCLOGBuffers is a no-op once the pool exists.
	clog.SetCLOGBuffers(opts.TransactionBuffers)
	// M0106-0010 batched-44: wire the PG-canonical pg_xact/ SLRU mirror so
	// every commit/abort updates the SLRU segment that the basebackup-shipped
	// standby reads via SimpleLruReadPage_ReadOnly. Since M0117-0006 Part C the
	// pool created here IS the CLOG store (no flat-file backfill round-trip);
	// it lazily faults pages in directly from the on-disk SLRU segments.
	if err := clog.EnablePGSLRUMirror(filepath.Join(abs, "pg_xact")); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: enable pg_xact slru mirror: %w", err)
	}
	clog.StartAt(recov.oldestXid)
	// M0117-0007 Part B: wire the CLOG SLRU buffer pool's async-commit write
	// barrier (M0117-0007 Part A, previously never connected to a live WAL
	// writer) to walWriter.FlushUpTo. From here on, any dirty CLOG page
	// write-back (group-commit flush or LRU eviction) flushes the WAL up to
	// that page's highest associated commit-record LSN first — the invariant
	// synchronous_commit=off relies on instead of an inline per-commit fsync.
	clog.SetFlushWALHook(walWriter.FlushUpTo)
	// M0131-S30.7: attach the durable commit log to the transaction manager so
	// every snapshot it captures can resolve an XID the in-memory
	// InProgress/Aborted arrays cannot classify. Manager.SetCLog was added by
	// M0117-0002 with exactly this contract ("called once during startup/recovery
	// wiring (initdb.Open)") but NO production caller was ever added, so
	// Snapshot.clog was nil on every live server and the whole durable-abort
	// fallback in Snapshot.SeesCommittedXID was dead code. The visible symptom:
	// after crash recovery the in-memory aborted array is empty, so the heap
	// changes of transactions that were in flight at the crash — correctly
	// stamped Aborted in pg_xact by the MarkUnknownAsAborted sweep below — read
	// as committed and broke sum(pgbench_accounts.abalance) ==
	// sum(pgbench_history.delta).
	txnMgr.SetCLog(clog)
	cat.SetOldestXmin(txnMgr.OldestXmin)
	// fsync=off (test harnesses only): skip the CLOG store's per-segment
	// fsyncs; write-through and ordering (including the FlushWAL barrier
	// above) are unchanged. See ci/design/test-gate-speedups/02.
	if opts.FsyncDisabled {
		clog.SetFsyncDisabled(true)
	}
	// M0117-0003: wire the persistent pg_subtrans SLRU so subtransaction
	// parentage survives a restart (gap G5 read path). EnablePersistence opens
	// the bootstrapped pg_subtrans/ directory (created by initdb) for write-through
	// of every RegisterSubXid; RestoreFromSLRU reloads the previously-persisted
	// parent links back into memory before any query can run; SetSubxactMap makes
	// the Manager route all subxact registration/resolution through it. Unlike PG
	// (which zeroes pg_subtrans on startup) goopg restores it for durable subxact
	// resolution by an attached standby / 2PC / post-backend-exit readers.
	subxactMap := transam.NewSubxactMap()
	if err := subxactMap.EnablePersistence(filepath.Join(abs, "pg_subtrans")); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: enable pg_subtrans slru: %w", err)
	}
	if _, err := subxactMap.RestoreFromSLRU(); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: restore pg_subtrans: %w", err)
	}
	txnMgr.SetSubxactMap(subxactMap)
	txnMgr.SetMultiXacts(mxStore)
	cat.SetDatabaseHorizons(func(dbOid uint32) (storage.TransactionID, multixact.MultiXactId) {
		ids := executor.DatabaseFrozenIDs(pool, txnMgr, dbOid)
		return ids.XID, ids.Multi
	})
	// C3-S3 blocker fix B: storage.TupleDeadToAll (prune / VACUUM / the
	// index kill oracle) must only treat a deleter as dead-making when it
	// COMMITTED — an aborted DELETE's xmax stamp survives physically and
	// the oldestXmin horizon advances past aborted xids freely (PG's
	// HeapTupleSatisfiesVacuum checks TransactionIdDidCommit). Same
	// injection pattern as storage.ResolveMultiUpdater (storage cannot
	// import mvcc). XIDs below the CLOG truncation horizon are committed
	// by contract (OldestClogXid doc).
	xidHooksOwner.Store(clog)
	storage.XidCommitted = func(xid storage.TransactionID) bool {
		if oldest := clog.OldestClogXid(); oldest != 0 && storage.XIDPrecedes(xid, oldest) {
			return true
		}
		return clog.DidCommit(xid, subxactMap.Parent)
	}
	// Only a recorded abort counts, also for a subtransaction through its
	// parent: an unrecorded status may be a transaction still running.
	// P0-E15.
	storage.XidAborted = func(xid storage.TransactionID) bool {
		if oldest := clog.OldestClogXid(); oldest != 0 && storage.XIDPrecedes(xid, oldest) {
			return false
		}
		return clog.DidAbort(xid, subxactMap)
	}
	// commitStampMu is goopg's DELAY_CHKPT_START analog (C2-S3 review
	// MUST-FIX; PG RecordTransactionCommit marks the record-insert →
	// CLOG-update span so CreateCheckPoint waits it out). Every xact-marker
	// invocation holds RLock across [WAL append → CLOG stamp]; the
	// checkpointer's CLOG flush takes Lock+Unlock as a pure barrier first
	// (see FlushCLOGFn below), so by the time FlushAll scans dirty pages,
	// every commit whose record predates the scan has stamped its lane —
	// no acked commit can fall between the CLOG flush and the checkpoint
	// record with only an in-memory lane. Commits that start after the
	// barrier have records above the already-published redo, which the
	// redo-anchored replay (wal.replayStart) re-stamps after a crash.
	var commitStampMu sync.RWMutex
	txnMgr.SetXactMarkerLogger(func(xid storage.TransactionID, kind transam.XactMarker, waitLocalFlush bool) error {
		commitStampMu.RLock()
		defer commitStampMu.RUnlock()
		var payload []byte
		var perr error
		// xact_time: the transaction's stop timestamp
		// (GetCurrentTransactionStopTimestamp), taken as its end record is
		// written.
		stopTime := xlog.TimestampTzNow()
		finishedPrepared := false
		// The replication origin whose changes the transaction applies.
		var origin transam.TxnOrigin
		var finishedSubs []storage.TransactionID
		var abortSubs, commitSubs []storage.TransactionID
		switch kind {
		case transam.XactCommit:
			// The relations the transaction dropped go into the commit record
			// (XACT_XINFO_HAS_RELFILELOCATORS); their files are removed once
			// the record is written (transam pending_rel_delete.go).
			dropped := txnMgr.PendingRelDeletes(xid)
			// The stats entries of the objects it dropped go in too
			// (XACT_XINFO_HAS_DROPPED_STATS, pgstat_get_transactional_drops),
			// so a standby drops them when it replays the commit. M0149-0032b.
			// nrels > 0 (RecordTransactionCommit): the files go right after the
			// commit, so its record must be on disk, or a crash leaves a table
			// without its old and its new file.
			waitLocalFlush = waitLocalFlush || len(dropped) > 0
			droppedStats := txnMgr.PendingStatsDrops(xid, true)
			// The committed subtransactions go into the record
			// (XACT_XINFO_HAS_SUBXACTS), so replay stamps them committed with
			// their parent (TransactionIdCommitTree). Without them, catalog
			// rows an ALTER wrote inside a SAVEPOINT were lost after a crash.
			// M0149-0006.
			// If the transaction wrote to a nailed catalog relation (pg_class,
			// pg_attribute, pg_proc, or pg_type), emit a commit-with-inval
			// record and unlink both pg_internal.init files so the next backend
			// reloads fresh relcache descriptors. Mirrors PG's commit-path
			// AtEOXact_Inval → RelationCacheInitFilePreInvalidate sequence.
			// M0106-0010 batched-31.
			// A prepared transaction finishes with COMMIT PREPARED: the
			// record names it in xl_xact_twophase (RecordTransactionCommitPrepared).
			prepEntry, twoPhase := txnMgr.TakeTwoPhaseEntry(xid)
			finishedPrepared = twoPhase
			// A transaction applying a subscription's changes names its
			// replication origin in the commit record (XACT_XINFO_HAS_ORIGIN
			// + XLOG_INCLUDE_ORIGIN), which pgoutput's origin = none filters
			// on. M0149-0062a.
			origin, _ = txnMgr.TxnOriginOfXID(xid)
			commitSubs = txnMgr.SubxidsOf(xid, true)
			if twoPhase {
				commitSubs = mergeSubxids(prepEntry.Subxacts, commitSubs)
				finishedSubs = commitSubs
			}
			if txnMgr.TakeRelcacheInvalPending() {
				// A6: PG xl_xact_commit with HAS_INVALS (xid in the header).
				if twoPhase {
					payload, perr = xlog.EncodeXactCommitPreparedPGWithOriginAt(stopTime, xid, commitSubs, dropped, true, origin, xlog.XactAELocks)
				} else {
					payload, perr = xlog.EncodeXactCommitPGWithOriginAt(stopTime, xid, commitSubs, dropped, droppedStats, true, origin, xactAELockOpts(txnMgr, xid)...)
				}
				_ = catalog.WithRelCacheInitLock(func() error {
					if err := catalog.RelcacheInitFileUnlink(abs, catalog.DefaultDBOid); err != nil {
						return err
					}
					// M0114: co-invalidate the goopg catalog cache whenever
					// pg_internal.init is unlinked so both files track the same
					// invalidation epoch. The cache is rebuilt on the next startup.
					// Use cat.DBOID() rather than DefaultDBOid — the resolved OID
					// may differ when the postgres DB carries a non-default OID.
					UnlinkCatalogCache(abs, cat.DBOID())
					// Regenerate pg_internal.init immediately after unlinking
					// so the primary always has fresh copies for pg_basebackup.
					// The nailed-rel lists are static (system catalogs only).
					// M0106-0010 batched-35.
					return bootstrapRelcacheInitFiles(abs)
				})
			} else if twoPhase {
				payload, perr = xlog.EncodeXactCommitPreparedPGWithOriginAt(stopTime, xid, commitSubs, dropped, false, origin, xlog.XactAELocks)
			} else {
				payload, perr = xlog.EncodeXactCommitPGWithOriginAt(stopTime, xid, commitSubs, dropped, droppedStats, false, origin, xactAELockOpts(txnMgr, xid)...)
			}
		case transam.XactAbort:
			// The relations the transaction created go into the abort record;
			// their files are removed once it is written (XactLogAbortRecord).
			// A prepared transaction finishes with ABORT PREPARED.
			if prepEntry, ok := txnMgr.TakeTwoPhaseEntry(xid); ok {
				finishedPrepared = true
				// Only ROLLBACK PREPARED advances the origin. Any other abort
				// is a failed apply, whose changes must be sent again
				// (start_apply resets the origin first). M0149-0081b.
				origin, _ = txnMgr.TxnOriginOfXID(xid)
				finishedSubs = mergeSubxids(prepEntry.Subxacts, txnMgr.SubxidsOf(xid, false))
				payload, perr = xlog.EncodeXactAbortPreparedPGWithOriginAt(stopTime, xid, finishedSubs, txnMgr.PendingAbortRelDeletes(xid), origin, xlog.XactAELocks)
			} else {
				abortSubs = txnMgr.SubxidsOf(xid, false)
				payload, perr = xlog.EncodeXactAbortPGWithStatsAt(stopTime, xid, abortSubs, txnMgr.PendingAbortRelDeletes(xid), txnMgr.PendingStatsDrops(xid, false), xactAELockOpts(txnMgr, xid)...)
			}
		default:
			return fmt.Errorf("goopg: unknown xact marker %v", kind)
		}
		if perr != nil {
			return perr
		}
		_, endLSN, err := walWriter.Append(payload)
		if err != nil {
			return err
		}
		// Synchronous commit (M0042-0003): flush the commit WAL record to
		// disk before returning to the client so the transaction is durable
		// across a server crash. Mirrors upstream's synchronous_commit = on
		// default. Aborts are not flushed (they're discarded on replay).
		// M0117-0007 Part B: skipped when waitLocalFlush is false
		// (synchronous_commit=off) — durability is instead guaranteed by the
		// CLOG async-commit write barrier below (SetCommittedWithLSN
		// associates endLSN with this XID's CLOG page, and
		// flushWALBeforeWriteLocked flushes the WAL up to it the moment that
		// page is written back to disk, whenever that happens).
		if waitLocalFlush && (kind == transam.XactCommit || kind == transam.XactAbort) {
			// C2-S3: a synchronous COMMIT waits for its flush — it is never
			// acked with the commit record unflushed (PG's XLogFlush blocks
			// the committer; design 02 §4 adversarial F3: post-cut the WAL
			// record is the ONLY durability for the acked commit —
			// replayCLogFromWAL cannot reconstruct a record that never
			// reached disk, and MarkUnknownAsAborted would leave the acked
			// txn aborted). An acked ROLLBACK is flushed too — a goopg
			// deviation from PG (RecordTransactionAbort never XLogFlushes):
			// PG survives an unflushed abort because every record carries
			// xl_xid and redo advances nextXid past it; goopg's native
			// records don't, so a crashed unflushed abort could leave the
			// XID unknown AND un-advanced — its rolled-back rows resurrect
			// when the XID is reused or Unknown falls through to committed
			// (adversarial review MUST-FIX 2). The durable abort record
			// makes replay re-stamp Aborted and advance NextXID past it.
			//
			// The old code swallowed ErrLSNNotWritten; that was
			// underwritten by the eager pg_xact write-back this slice
			// removes. The sentinel is NOT rare: Append(endLSN) has
			// returned while the writer's position accounting momentarily
			// lags (M0099 Path A) — a c=50 pgbench probe hit it on 42/50
			// clients — so treating it as fatal aborts live transactions.
			// Resolution per §4's "or forces a real flush" arm: retry until
			// the accounting catches up (guaranteed: our Append returned).
			// Any other error is fatal — no ack, txn stays in-progress
			// (Manager.finish propagates before the active-set removal).
			warned := false
			for attempt := 0; ; attempt++ {
				werr := walWriter.FlushUpTo(endLSN)
				if werr == nil {
					break
				}
				if !errors.Is(werr, xlog.ErrLSNNotWritten) {
					return fmt.Errorf("goopg: sync %v flush xid=%d lsn=%d: %w", kind, xid, endLSN, werr)
				}
				if attempt < 100 {
					runtime.Gosched()
				} else {
					if !warned && attempt > 5000 { // ~1s of 200µs sleeps: diagnose a wedged writer
						slog.Warn("sync xact flush retrying on ErrLSNNotWritten", "xid", xid, "lsn", endLSN, "attempts", attempt)
						warned = true
					}
					time.Sleep(200 * time.Microsecond)
				}
			}
		}
		// replorigin_session_advance(replorigin_session_origin_lsn,
		// XactLastRecEnd). M0149-0081b.
		if origin.ID != 0 {
			txnMgr.AdvanceReplOrigin(origin.ID, origin.LSN, endLSN)
		}
		// Persist commit/abort status in clog (M0030-0007). Non-fatal: the
		// WAL XactCommit record is the primary durability mechanism (or, for
		// an async commit, the CLOG write barrier — see above).
		// RecordTransactionCommitPrepared / AbortPrepared stamp the whole
		// tree (TransactionIdCommitTree / AbortTree): a prepared
		// transaction's children were kept out of the startup sweep while it
		// was prepared, and a restored one has no live subtransaction
		// tracking to fall back on, so they get their clog status here
		// (M0149-0016a).
		if finishedPrepared {
			for _, sub := range finishedSubs {
				if kind == transam.XactCommit {
					_ = clog.SetCommittedWithLSN(sub, endLSN)
				} else {
					_ = clog.SetAborted(sub)
				}
			}
		}
		switch kind {
		case transam.XactCommit:
			// C2 (S2..S4): sync and async commits stamp identically —
			// endLSN is associated with the CLOG page (D2: arms the SLRU
			// write barrier for the eviction/checkpoint write-back; on the
			// sync path the record is already durable — the retry loop
			// above never falls through — so the barrier fast-exits). The
			// stamp is memory-only; durability rides on checkpoint/
			// eviction/replay (C2-S3).
			_ = clog.SetCommittedWithLSN(xid, endLSN)
			// TransactionIdCommitTree: the subtransactions commit with it.
			// Left unrecorded, VACUUM could not tell that their rows
			// committed, and after a crash a start that no longer replays the
			// commit record's WAL counted them as aborted. P0-E15.
			for _, sub := range commitSubs {
				_ = clog.SetCommittedWithLSN(sub, endLSN)
			}
		case transam.XactAbort:
			_ = clog.SetAborted(xid)
			// RecordTransactionAbort → TransactionIdAbortTree: the
			// subtransactions abort with it. Without this a reader that
			// does not walk the subxact map (an index or bitmap heap
			// fetch, the unique check) took a rolled-back transaction's
			// savepoint rows as committed. M0149-0066.
			for _, sub := range abortSubs {
				_ = clog.SetAborted(sub)
			}
		}
		// FinishPreparedTransaction: the state file goes once the
		// COMMIT/ABORT PREPARED record is written (RemoveTwoPhaseFile).
		if finishedPrepared {
			txnMgr.RemoveTwoPhaseFile(xid)
		}
		return nil
	})
	// M0106-0013: advance the catalog OID counter to match pg_control's
	// checkPointCopy.nextOid from the most recent checkpoint. This ensures
	// the OID counter survives a crash (pg_control is durably updated at
	// every checkpoint).
	if pgCtrl, pce := control.ReadControlFile(abs); pce == nil && pgCtrl != nil {
		// perf-optimize3-dash/03: seed the pool's published redo pointer from
		// the last checkpoint so the first post-restart FPI epoch is anchored
		// at the same point crash recovery replays from. Without this seed
		// (redo=0), pages whose pd_lsn already exceeds 0 would skip their
		// first-touch image for the whole first checkpoint interval. The
		// pd_lsn<=redo test is self-healing across restarts within an epoch:
		// replay-from-redo always encounters each page's original image
		// before any of its incrementals.
		pool.PublishRedoRecPtr(pgCtrl.CheckPointCopyRedo)
		cat.AdvanceNextOIDPast(pgCtrl.CheckPointCopyNextOid)
		// M0131-S21a: pg_control's nextOid is only as fresh as the last
		// checkpoint. PG WAL-logs every fresh OID block it allocates
		// (XLOG_NEXTOID) precisely so a crash between checkpoints does not
		// rewind the counter, so a cluster PG crashed on can carry a higher
		// nextOid in its WAL tail than in its control file. Without this the
		// OIDs of catalog rows PG created after its last checkpoint would be
		// handed out again to new objects.
		if walNextOID, oerr := replayNextOIDFromWAL(filepath.Join(abs, "pg_wal")); oerr == nil {
			cat.AdvanceNextOIDPast(walNextOID)
		} else {
			slog.Warn("initdb.Open: XLOG_NEXTOID scan failed; OID counter seeded from pg_control only", "err", oerr)
		}
		// M0106-0013: also advance txnMgr.NextXID from the checkpoint's
		// nextXid so snapshots taken after restart have Xmax >= the
		// last-checkpointed NextXID. The low 32 bits of the FullTransactionId
		// field hold the raw XID (epoch is in the high 32 bits; epoch ≠ 0
		// is not yet used in goopg v0).
		if pgCtrl.CheckPointCopyNextXid != 0 {
			checkpointNextXid := storage.TransactionID(uint32(pgCtrl.CheckPointCopyNextXid))
			txnMgr.SetNextXID(checkpointNextXid)
		}
	}
	cat.SetDBOID(detectCatalogDBOID(abs))
	// Upgrade path: if the clog is empty (old cluster started before M0030-0007
	// landed), initialize all prior XIDs as committed so loadUserTablesFromHeap
	// doesn't reject their rows.
	// Recovery-window ReadAll memoization (perf-optimize2 fix-05). Hoisted
	// above the IsEmpty branch (C2-S3) so walHasXactRecords shares the
	// decode with every replay pass below; nothing appends to the WAL in
	// this window.
	xlog.BeginRecoveryCache(filepath.Join(abs, "pg_wal"))
	defer xlog.EndRecoveryCache()
	// StartupReplicationOrigin: the origins' progress saved by the last
	// checkpoint, which the commit records replayed below move on.
	// M0149-0056d.
	if oerr := txnMgr.StartupReplicationOrigin(abs); oerr != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: %w", oerr)
	}
	// C2-S3 (review MUST-FIX): IsEmpty alone no longer implies "no txn
	// history" — post-cut, a crashed cluster that never reached its first
	// checkpoint has an all-zero on-disk pg_xact. Any xact record in the
	// WAL proves history and forces the crash-recovery sweep branch;
	// misrouting into the upgrade branch would stamp crashed in-flight
	// XIDs Committed (row resurrection).
	hasXactHistory, xerr := walHasXactRecords(filepath.Join(abs, "pg_wal"))
	if xerr != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: scan wal for xact history: %w", xerr)
	}
	// M0146-0152: a cluster this binary initialised is never an old one, so
	// an empty commit log with no xact record in the WAL only means nothing
	// has committed yet — run the crash-recovery sweep, which stamps any xid
	// that crashed in progress Aborted.
	if clog.IsEmpty() && !hasXactHistory && !readGoopgFeatures(abs)[clogCompleteHistoryFeature] {
		if uerr := clog.InitializeAsCommitted(txnMgr.NextXID()); uerr != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: clog upgrade: %w", uerr)
		}
	} else {
		// C2-S3 (review MUST-FIX rework): re-stamp CLOG from durable WAL
		// commit/abort records FIRST — post-cut, runtime lanes are
		// memory-only, so the on-disk SLRU can lag arbitrarily and every
		// acked transaction's status must be reconstructed from its WAL
		// record BEFORE the implicit-abort sweep below and before any
		// catalog load consults the clog. (The pre-C2 order — sweep first,
		// replay later — relied on the eager lane flush having already
		// persisted committed DDL lanes; without it the sweep stamped an
		// acked DDL commit Aborted and loadUserTablesFromHeap dropped the
		// table.) The sweep stays Unknown-only, so it cannot clobber these
		// replayed stamps; replay also advances NextXID past every durable
		// record's XID, tightening the sweep bound.
		if rerr := replayCLogFromWAL(filepath.Join(abs, "pg_wal"), clog, txnMgr); rerr != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: clog replay from WAL: %w", rerr)
		}
		// restoreTwoPhaseData + the PREPARE records after redo: prepared
		// transactions come back in progress before the sweep below, which
		// must not abort them (M0149-0015a).
		sb, _ := IsStandby(abs)
		restored, terr := restoreTwoPhaseData(abs, txnMgr, sb)
		if terr != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: restore prepared transactions: %w", terr)
		}
		recoveredPrepared = restored
		// (M0106-0011) Crash-recovery implicit abort: WAL replay
		// restored the on-disk pg_class / pg_attribute heap pages,
		// but the JSON catalog snapshot at last clean shutdown does
		// not necessarily cover xids that were allocated after it,
		// so txnMgr.NextXID() alone is not a reliable upper bound.
		// Scan the catalog heap relfiles for the highest xmin/xmax
		// actually present on disk and mirror PG's CLOG semantics:
		// any of those xids whose clog slot is still TxnStatusUnknown
		// must have crashed in progress (no commit/abort marker ever
		// reached the clog), so stamp them Aborted before
		// loadUserTablesFromHeap runs. This is the implicit-abort
		// counterpart to the explicit-rollback filter added in
		// M0106-0011 loop 30.
		//
		// Basebackup-attached clusters must call InitializeAsCommitted
		// with the upstream nextXid before this point so upstream xids
		// stay Committed (see CLog.MarkUnknownAsAborted comment).
		highXID, herr := highestCatalogXID(mgr, cat)
		if herr != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: scan catalog xids: %w", herr)
		}
		if highXID >= txnMgr.NextXID() {
			txnMgr.SetNextXID(highXID + 1)
		}
		//
		// Before P0-E15 a commit did not stamp its subtransactions, so one
		// whose parent committed may come back Unknown: it committed with the
		// parent, since ROLLBACK TO stamps its own aborts.
		keep := func(xid storage.TransactionID) bool {
			if txnMgr.IsPreparedXID(xid) {
				return true
			}
			parent := subxactMap.Parent(xid)
			return parent != storage.InvalidTransactionID && parent != xid && !subxactMap.IsAborted(xid) &&
				clog.DidCommit(parent, subxactMap.Parent) && clog.SetCommitted(xid) == nil
		}
		if aerr := clog.MarkUnknownAsAbortedExcept(txnMgr.NextXID(), keep); aerr != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: clog implicit-abort sweep: %w", aerr)
		}
	}
	// M0106-0013: advance NextXID past the highest committed/aborted XID
	// recorded in the clog (loaded from SLRU above via EnablePGSLRUMirror
	// or stamped by replayCLogFromWAL below). This ensures that any
	// snapshot taken by the first post-restart session has Xmax large
	// enough to see all pre-crash committed rows — even when the catalog
	// heap (highestCatalogXID) only covers DDL transactions and not
	// user-table INSERT XIDs.
	if highClogXID := clog.HighestKnownXID(); highClogXID > 0 {
		txnMgr.SetNextXID(highClogXID + 1)
	}
	// Register system catalog heap tables (pg_type, pg_attribute) if their
	// relfiles exist. Safe to skip on old clusters without the M0030-0001 relfiles.
	if err := loadSystemCatalogsIfPresent(abs, cat); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: system catalog load: %w", err)
	}
	// fix-05 (analysis/perf-optimize2): the ~30 catalog-recovery passes below
	// each scan the entire pg_wal for their own record kinds. The WAL is
	// immutable here (the writer starts only after recovery), so memoize the
	// decode: read+decode the WAL once and share it across every pass instead
	// of ~20 full re-reads (the dominant startup allocation). Bracketed tightly
	// around the recovery block; the deferred End is a safety net for the error
	// return paths, and an explicit End (below, after the last pass) frees the
	// decoded records promptly.

	// B1.1 (doc 02c §1): restore user-created schemas from the pg_namespace
	// HEAP — the generic reload replacing the retired replaySchemaDDLRecords
	// scanner (schema DDL now journals real heap rows; RecordKinds
	// 34/35/100/101 are gone). Still runs BEFORE loadUserTablesFromHeap /
	// loadUserIndexesFromHeap so those passes can reverse-map a recovered
	// pg_class.relnamespace OID back to the schema name (cat.SchemaNameForOID).
	if err := reloadUserSchemasFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_namespace reload: %w", err)
	}
	// B4.1e: restore user (in-place) tablespaces from the pg_tablespace SHARED
	// heap (global/1213), replacing the retired replayTablespaceDDLRecords WAL
	// scan (RecordKinds 124/125). Must run before loadUserTablesFromHeap /
	// loadUserIndexesFromHeap reconstruct their (now-durable) reltablespace
	// OIDs, so a table/index pointing at a user tablespace doesn't transiently
	// look orphaned.
	if err := reloadUserTablespacesFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_tablespace reload: %w", err)
	}
	// B3.4: the foreign-data trio (pg_foreign_data_wrapper / pg_foreign_server
	// / pg_user_mapping) reloads from its HEAPS below, near the other
	// B-phase reloads — after the role registry loads, so a user mapping's
	// umuser OID reverses to a role name. Replaced replayForeignServerDDL
	// Records / replayUserMappingDDLRecords (kinds 126-129, retired).
	// B3.1: transforms reload from the pg_transform HEAP (generic scan, doc
	// 02a §2) — replaced replayTransformDDLRecords' bespoke WAL scan (kinds
	// 36/37, retired). Order relative to schema replay does not matter —
	// transforms are keyed by (type, language), not by schema OID.
	if err := reloadUserTransformsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_transform reload: %w", err)
	}
	// DU-002 restart-persistence follow-up: restore CREATE/DROP CAST objects
	// (pg_cast) from the WAL the same way. Order relative to transform/schema
	// replay does not matter — casts are keyed by (source type, target
	// type), not by schema OID.
	// B2.2 slice 4: the conversion replay that historically ran here moved
	// to reloadUserConversionsFromHeap (after the routines reload — the
	// conproc name fallback re-derives from the routines registry); kinds
	// 40/41/130-132 retired.
	// B3.5: text search dictionaries reload from the pg_ts_dict HEAP (generic
	// scan, doc 02a §2) — replaced replayTSDictDDLRecords' bespoke WAL scan
	// (kinds 104/105/114/115/116, retired). Schema-scoped, so this runs after
	// replaySchemaDDLRecords above has repopulated the schema OID map. (Text
	// search CONFIGURATION — pg_ts_config/config_map, kinds 106-113 — stays on
	// its bespoke records below until B3.6.)
	if err := reloadUserTSDictsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_ts_dict reload: %w", err)
	}
	// B3.6: text search configurations reload from the pg_ts_config +
	// pg_ts_config_map HEAPS (generic scan) — replaced replayTSConfigDDLRecords
	// (kinds 106-113, retired). Runs after the pg_ts_dict reload above so a
	// mapping's mapdict references a known dictionary; schema-scoped, so it
	// also runs after replaySchemaDDLRecords.
	if err := reloadUserTSConfigsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_ts_config reload: %w", err)
	}
	// B2.2 slice 4: the collation replay that historically ran here moved to
	// reloadUserCollationsFromHeap (grouped with the other B-phase heap
	// reloads); kinds 42-45/93 retired.
	// B2.2 slice 2: the aggregate replay that historically ran here moved
	// to reloadUserAggregatesFromHeap (after the routines reload below) —
	// kinds 46-49 retired.

	// Load user tables from the pg_class/pg_attribute heap files (M0030-0003).
	// This is the sole catalog recovery path: DDL writes rows here via
	// syncTableToCatalogHeap, and WAL replay restores them after a crash.
	// Safe on old clusters — skips if pg_class relfile is absent.
	// The clog is passed to filter rows whose xmin was never committed (M0030-0007).
	//
	// M0141-S2a-fix2r-c / M0146-0151: the M0114 JSON fast-start cache that
	// used to pre-empt this scan is retired. It stored each column's type
	// as a bare name, so a cache-hit restart registered every table without
	// its typmods, array flags, identity, tablespace or database: an int4[]
	// column read back as a scalar, char(n) lost its length, and the
	// planner sized TPC-DS char(16) at 32 bytes. PG reads user relations
	// from the catalogs every time (pg_internal.init caches only the nailed
	// system relations). A cache file an older binary left is removed.
	if abs != "" {
		UnlinkCatalogCache(abs, cat.DBOID())
	}
	// Role/auth restart persistence (B4.5, was root-0021): reload the catalog
	// role registry from the pg_authid heap (global/1260). Roles now journal
	// as real XLOG_HEAP_INSERT/DELETE on 1260 (redo reconstructs the page
	// before this runs), so a generic heap scan through the buffer pool — the
	// same crash-consistent path B4.1-B4.4 use — replaces the retired raw-file
	// LoadRolesFromAuthidHeap + WAL-tail replayRoleDDLRecords (kinds 67/68/72).
	//
	// Roles come before the user tables.
	if err := reloadRolesFromAuthidHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_authid reload: %w", err)
	}

	// Collations come before the types: an attribute of a composite type names
	// its collation by OID (P0-E26). They need the schemas only.
	if err := reloadUserCollationsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_collation reload: %w", err)
	}
	if cat != nil {
		if err := reloadUserTypesFromHeap(mgr, cat, clog, cat.DBOID(), false); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: user types: %w", err)
		}
	}
	if err := loadUserTablesFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: user table heap load: %w", err)
	}

	// M0106-0013: after loading user tables from heap, advance the OID
	// counter past every OID seen in the heap pages. This ensures the
	// counter never re-uses an OID already present on disk.
	// The pg_control read earlier covers the checkpoint-based advance;
	// this covers the residual gap between the last checkpoint and the crash.
	for _, tbl := range cat.AllTables() {
		if tbl.OID >= catalog.FirstUserOID {
			cat.AdvanceNextOIDPast(tbl.OID)
		}
	}

	// B4.6 Stage 3 (was M0054-0001): reload the database registry from the
	// pg_database heap (global/1262). CREATE/DROP DATABASE now journal a real
	// pg_database heap row (Stage 1) + an RM_DBASE XLOG_DBASE_CREATE_WAL_LOG /
	// DROP record for the physical directory (redo'd by physical replay above),
	// so a generic heap scan through the buffer pool — the same crash-consistent
	// path B4.1-B4.5 use — replaces the retired goopg-private
	// replayDatabaseDDLRecords (RecordKinds 18/19). Must run before
	// loadUserTablesFromHeap (the source of the per-DB dbOid list).
	if err := reloadDatabasesFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_database reload: %w", err)
	}

	// Per-database schemas, as soon as the database list exists. The earlier
	// reloadUserSchemasFromHeap could only read the connecting catalog's own
	// pg_namespace heap, because it has to run before the ts_dict/ts_config
	// passes that resolve schema OIDs — which is before this point. Without
	// this second pass a CREATE SCHEMA inside a CREATE DATABASEd database
	// disappears across a restart.
	if err := ReloadUserDatabaseSchemasFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: per-database pg_namespace reload: %w", err)
	}
	// System relations REINDEX moved to a new relfilenode (M0095-0004n2e1).
	if err := ReloadCatalogRelFileNodes(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: catalog relfilenode reload: %w", err)
	}

	// M0122-0007 4e follow-up 39: load each distinct-dbOid database's user
	// tables from its OWN per-database pg_class/pg_attribute heap
	// (base/<dbOid>/1259|1249, written by syncTableToCatalogHeap's
	// tableCatalogHeapDBOid routing) into that database's catalog namespace.
	// Must run after replayDatabaseDDLRecords (the database registry is the
	// source of the dbOid list) and before the view/matview/column-default
	// replay passes below (they restore state onto these tables by OID).
	// Bootstrap rows (postgres/template0/template1) report DatabaseOid 0 and
	// are skipped, as is the shared DefaultDBOid namespace and the detected
	// mirror DBOID (both already loaded above). Runs regardless of the M0114
	// catalog-cache fast path — the cache only snapshots cat.DBOID()'s tables.
	// template1 owns its own catalog namespace and storage directory
	// (catalog.Template1NamespaceDBOid, base/2) instead of sharing postgres'
	// DefaultDBOid one (0119-0006bv, Option A). A cluster initialised before
	// that has no base/2: lay down the same template0 catalog image a CREATE
	// DATABASE gets. Idempotent — existing files are never overwritten.
	if abs != "" {
		if err := CreatePerDatabaseScaffolding(abs, catalog.Template1NamespaceDBOid); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: template1 scaffolding: %w", err)
		}
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		// The attributes of a composite type name their collation by OID.
		if err := reloadUserCollationsFromHeap(mgr, cat, clog, dbOid); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: collations (db %q oid %d): %w", dbName, dbOid, err)
		}
		if err := reloadUserTypesFromHeap(mgr, cat, clog, dbOid, false); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: user types (db %q oid %d): %w", dbName, dbOid, err)
		}
		if err := loadUserTablesFromHeapForDB(mgr, cat, clog, dbOid, dbOid); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: user table heap load (db %q oid %d): %w", dbName, dbOid, err)
		}
	}

	// The kinds read above for the connecting database, before the database list
	// existed. A configuration's mappings name its dictionaries. M0146-0160.
	if err := forEachUserDatabase(cat, func(heapDBOid uint32) error {
		for _, reload := range []func(*storage.Manager, *catalog.InMemory, *transam.CLog, uint32) error{
			reloadUserTransformsFromHeap, reloadUserTSDictsFromHeap, reloadUserTSConfigsFromHeap,
		} {
			if err := reload(mgr, cat, clog, heapDBOid); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: per-database catalog reload: %w", err)
	}

	// M0143-0002f: register each distinct-dbOid database's OWN
	// pg_type/pg_attribute heap tables (base/<dbOid>/1247|1249) into that
	// database's catalog namespace, mirroring the loadUserTablesFromHeapForDB
	// loop directly above. Must run here (after reloadDatabasesFromHeap
	// populated cat.ListDatabases(), the source of the per-DB dbOid list) —
	// loadSystemCatalogsIfPresent's call further up in this function only
	// covers the shared DefaultDBOid pass, since ListDatabases() is still
	// empty at that point on every restart.
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadSystemCatalogsIfPresentForDB(abs, cat, dbOid, dbOid); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: system catalog load (db %q oid %d): %w", dbName, dbOid, err)
		}
	}

	// B4.2: restore ALTER DATABASE/ROLE SET overrides from the pg_db_role_setting
	// SHARED heap (global/2964), replacing the retired replayDatabaseConfigRecords
	// + replayRoleConfigRecords WAL scans (RecordKinds 73-78). Each row carries
	// its own (setdatabase, setrole) key, so ordering relative to database/role
	// DDL replay does not matter.
	if err := reloadDbRoleSettingsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_db_role_setting reload: %w", err)
	}

	// M0112: restore per-column planner statistics from pg_statistic.
	// Non-fatal: if absent or malformed, the planner uses defaults until
	// the next ANALYZE run.
	if err := loadStatisticsFromHeap(mgr, cat, clog); err != nil {
		slog.Warn("loadStatisticsFromHeap failed", "err", err)
	}

	// M0113 / B5 Slice A: recover user indexes from the pg_index heap (2610) +
	// pg_class (relkind='i'), the PG18-canonical path — reconstructs the full
	// in-memory index (indkey/unique/primary/indrelid/opclass/collation/
	// indoption/predicate). This replaced the goopg-private
	// RecordKindCreateIndex(20)/DropIndex(21)/RenameIndex(94) records (retired in
	// B5 Slice A): CREATE/DROP/RENAME INDEX now journal only real heap
	// inserts/deletes/updates on pg_class + pg_index, which a real PG standby
	// replays. Must run AFTER loadUserTablesFromHeap so the owning table is
	// already registered.
	if err := loadUserIndexesFromHeap(mgr, cat, clog); err != nil {
		slog.Warn("loadUserIndexesFromHeap failed", "err", err)
	}

	// Sequence / SERIAL restart persistence: re-register sequences from
	// RecordKindSequenceState WAL records and restore the owning columns'
	// serial/identity catalog markers. Must run AFTER loadUserTablesFromHeap
	// (the owning tables have to be registered so the column markers can be
	// applied) — the heap-reloaded serial columns read back as their base
	// integer type because pg_attribute stores the PG-canonical atttypid.
	// See internal/initdb/sequence_ddl_recovery.go.
	// B1.3b: sequences reload from the HEAPS + the physical sequence page —
	// definition from pg_sequence, counter from the XLOG_SEQ_LOG-replayed
	// page, OWNED BY from pg_depend, identity from attidentity. Replaced
	// replaySequenceDDLRecords' bespoke WAL scan (kinds 65/66, retired) and
	// folds in the former reloadSequenceHeapTIDs TID seeding.
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadSequencesFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: sequence heap reload: %w", err)
		}
	}
	// M0149-0003: the reloaded UNLOGGED relations write without WAL again
	// (RelationNeedsWAL), as they did before the restart.
	if cat != nil {
		for _, rel := range cat.UnloggedRelFileNodes() {
			pool.SetRelUnlogged(rel, true)
		}
	}

	// B5 Slice B: column DEFAULT persistence via real pg_attrdef HEAP rows
	// (base/<dbOid>/2604), replacing the retired goopg-private
	// RecordKindColumnDefaults(69) WAL scan (replayColumnDefaultsRecords). The
	// reloaded catalog cannot rebuild DefaultExpr ASTs from pg_attribute (only
	// atthasdef survives), so syncTableToCatalogHeap writes one pg_attrdef row
	// per defaulted column carrying the expression as SQL text; this pass
	// re-parses them. Runs as a STANDALONE UNCONDITIONAL pass (not inside
	// loadUserTablesFromHeap, which the M0114 catalog cache bypasses) AFTER
	// every table-load pass so both the main DB and each user DB's tables are
	// registered. A real PG standby replays the heap inserts (no rmid-128).
	if err := loadColumnDefaultsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_attrdef reload: %w", err)
	}

	// root-0031: table INHERITANCE persistence from the pg_inherits HEAP rows
	// (base/<dbOid>/2611) written by writeInheritsRow. Runs immediately after the
	// pg_attrdef pass and for the same reason — a STANDALONE UNCONDITIONAL pass
	// AFTER every table-load pass, since the parent and the child may reload in
	// either order and both must already be registered before the edge is
	// restored. Without it a restart dropped every inheritance relationship.
	// Partition keys first (pg_partitioned_table), so the pg_inherits pass
	// can tell a partition edge from an inheritance edge. M0149-0061k.
	if err := loadPartitionKeysFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_partitioned_table reload: %w", err)
	}
	if err := loadInheritanceFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_inherits reload: %w", err)
	}

	// R126: FOREIGN KEY persistence from the pg_constraint HEAP rows
	// (base/<dbOid>/2606, contype='f') written by the DDL funnel. Placed here
	// for the SAME reason as the pg_inherits pass above and with the same
	// shape — a foreign key is an EDGE, and the referenced table may reload
	// after the referencing one, so both must already be registered.
	//
	// Until this pass existed, catalog.Table.ForeignKeys was rebuilt by
	// nothing, so every FK vanished at the first restart — and that took
	// runtime referential integrity with it, not just the planner's FK
	// selectivity arm: enforcement reads the same field (operators_fk.go:118,
	// :170), so an orphan INSERT was silently accepted post-restart.
	if err := loadForeignKeysFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_constraint FK reload: %w", err)
	}

	// M0143-0003b: table-level CHECK constraint persistence from the same
	// pg_constraint HEAP (contype='c', conrelid<>0), written by
	// writeCheckConstraintRow. Before this pass, catalog.Table.
	// CheckConstraints/NamedChecks was rebuilt by nothing, so every CHECK
	// constraint on every table silently stopped being ENFORCED — not merely
	// hidden from pg_constraint — after any restart (copy.go/operators_fk.go/
	// operators_storage.go all gate enforcement on len(CheckConstraints) > 0).
	if err := loadCheckConstraintsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_constraint CHECK reload: %w", err)
	}

	// M0143-0003d: named NOT NULL constraint metadata persistence from the
	// same pg_constraint HEAP (contype='n', conrelid<>0), written by
	// writeNotNullConstraintRow. Column.NotNull itself (actual attnotnull
	// ENFORCEMENT) already reloads correctly via pg_attribute above — before
	// this pass, only the pg_constraint 'n' rows (name, conislocal,
	// coninhcount, connoinherit, convalidated) were rebuilt by nothing and so
	// vanished from pg_constraint/pg_dump after every restart.
	if err := loadNotNullConstraintsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_constraint NOT NULL reload: %w", err)
	}
	// M0143-0003c: restore catalog.Index.IsConstraint (and Deferrable/
	// InitiallyDeferred) for UNIQUE (non-PRIMARY-KEY) constraint-backed
	// indexes from the pg_constraint HEAP written by writeUniqueConstraintRow.
	// Before this, an ADD CONSTRAINT ... UNIQUE index was indistinguishable
	// from a bare CREATE UNIQUE INDEX after a restart — both have
	// indisunique=true, and only a pg_constraint row whose conindid points
	// back at the index (real PG's own signal) tells them apart.
	if err := loadUniqueConstraintsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_constraint UNIQUE reload: %w", err)
	}
	// M0143-0003e: restore catalog.Index.IsExclusion (and ExclusionOp/
	// Deferrable/InitiallyDeferred) for EXCLUDE-constraint-backed indexes from
	// the pg_constraint HEAP written by writeExclusionConstraintRow. Same
	// shape as the UNIQUE reload directly above — see
	// loadExclusionConstraintsFromHeap's doc comment for why the flag being
	// lost silently disabled runtime exclusion-check enforcement, not just
	// pg_dump visibility.
	if err := loadExclusionConstraintsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_constraint EXCLUDE reload: %w", err)
	}

	// After the constraints: they decide which index belongs to which.
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error {
			if names := executor.LinkPartitionedIndexes(cat, catalog.NamespaceDBOid(heapDBOid)); len(names) > 0 {
				slog.Warn("indexes of partitioned tables are invalid because an earlier version of the server did not create them on all partitions; look for duplicate keys and attach an index for each partition named",
					"indexes", strings.Join(names, "; "))
			}
			return nil
		}); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, err
		}
	}

	// B5 Slice C: view / materialized-view query persistence from the pg_rewrite
	// HEAP _RETURN rules (base/<dbOid>/2618) written by writeViewRewriteRow,
	// replacing the retired RecordKindCreateMatView(102)/RecordKindCreateView(103)
	// WAL scans (replayMatViewRecords/replayViewRecords). Re-parses each rule's
	// ev_action SQL text to rebuild the view AST. STANDALONE UNCONDITIONAL pass
	// (not inside loadUserTablesFromHeap, which the M0114 cache bypasses) AFTER
	// every table-load pass so the owning relkind-tagged relation is registered.
	// A real PG standby replays the heap inserts (no rmid-128).
	if err := loadViewsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_rewrite reload: %w", err)
	}

	// pg_database.datacl stores role OIDs while the virtual pg_database reader
	// consults the name-keyed ACL registry. Reload it only after pg_authid has
	// restored every role, or grants to a user role would rehydrate as dangling
	// numeric grantees. M0122-0008a.
	if err := reloadDatabaseACLsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_database datacl reload: %w", err)
	}
	if err := reloadObjectACLsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: object ACL reload: %w", err)
	}

	// M0119-0004-ACLHEAP (GRANT/REVOKE ROLE membership): replay GRANT/REVOKE
	// ROLE WAL records into pg_auth_members. Must run AFTER
	// LoadRolesFromAuthidHeap/replayRoleDDLRecords immediately above: those
	// calls load role OIDs preserved from before the crash (RegisterRoleWithOID)
	// and can advance the catalog's nextOID counter well past its
	// pre-replay value, so running this pass first (which mints a FRESH OID
	// per membership row via GrantRoleMembership -> AllocOID, since
	// pg_auth_members.oid is not dumped by pg_dump/pg_dumpall and so has no
	// stability requirement of its own) risks a numeric OID collision with a
	// role OID loaded afterward.
	// B4.3: restore role memberships from the pg_auth_members SHARED heap
	// (global/1261), replacing the retired replayRoleMembershipRecords WAL scan
	// (RecordKinds 79/80). Unlike the old scan (which minted fresh OIDs via
	// GrantRoleMembership), the heap reload preserves each row's original OID
	// (RegisterRoleMembershipDuringRecovery) — still kept after role load so its
	// nextOID advance cannot collide with a role OID loaded afterward.
	if err := reloadRoleMembershipsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_auth_members reload: %w", err)
	}

	// M0106-0013: stamp the clog from WAL commit/abort records and advance
	// txnMgr.NextXID past any XIDs recorded in WAL but not yet in the
	// SLRU/flat-file (the narrow window between WAL fsync and clog writes).
	// This is the authoritative clog-from-WAL path that mirrors PG's
	// StartupXLOG xact_redo_commit behaviour. Non-fatal: physical replay
	// already succeeded. C2-S3: the replay itself moved EARLY — it now runs
	// inside the crash-recovery branch above, BEFORE the implicit-abort
	// sweep and every catalog load (post-cut it is the sole reconstructor
	// of acked lanes, and it is fatal on error there). This late site only
	// keeps the on-disk-lane NextXID re-advance for basebackup-attached
	// clusters whose SLRU was shipped populated.
	if abs != "" {
		if highClogXID := clog.HighestKnownXID(); highClogXID > 0 {
			txnMgr.SetNextXID(highClogXID + 1)
		}
	}

	// M0106-0011 follow-up (b): regenerate pg_internal.init files after
	// WAL recovery completes. Crash recovery replays commit records
	// carrying the HAS_INVALS chunk, which UNLINK the init files
	// (mirrors PG's standby-side redo) but does not regenerate them.
	// Without this, PG standbys that attach via pg_basebackup after a
	// crash restart would find missing init files until the first DDL
	// commit. Non-fatal: the PostCheckpointFn hook regenerates on the
	// next checkpoint as a belt-and-suspenders fallback.
	if abs != "" {
		if err := bootstrapRelcacheInitFiles(abs); err != nil {
			slog.Default().Warn("post-recovery relcache init file regeneration failed", "err", err)
		}
	}

	// G1/G9: install the CLOG truncate WAL hook NOW — after replayCLogFromWAL
	// has finished re-applying any CLOG_TRUNCATE records (which call
	// TruncateCLOG with a nil logger so recovery does not recursively append
	// to the WAL). From here on, every live TruncateCLOG (driven by the
	// checkpointer's TruncateCLOGFn) emits a durable RecordKindClogTruncate so
	// a standby learns the new valid xid and a subsequent crash recovery can
	// re-apply the idempotent truncation. Mirrors PG's WriteTruncateXlogRec
	// (postgres/src/backend/access/transam/clog.c:1029). Best-effort flush:
	// the truncation is durable-ordered after the checkpoint marker, so the
	// record need not block; the next checkpoint/flush persists it.
	if walWriter != nil {
		clog.SetTruncateLogger(func(oldestXid storage.TransactionID) error {
			// A9: emit a PG RM_CLOG xl_clog_truncate record (pageno/oldestXact/
			// oldestXactDb) instead of the goopg-native body. datoid stopgap = 0
			// (goopg's redo uses only pageno+oldestXact; threading the real oldest
			// datfrozenxid db is a follow-up — see deferral ledger). Recovery
			// re-applies the truncation via replayCLogFromWAL's PG-format branch.
			payload, err := xlog.EncodeClogTruncatePG(oldestXid, 0)
			if err != nil {
				return err
			}
			_, endLSN, err := walWriter.Append(payload)
			if err != nil {
				return err
			}
			if ferr := walWriter.FlushUpTo(endLSN); ferr != nil {
				// Non-fatal: the record is in the WAL buffer and the next
				// checkpoint flush will persist it; the physical clog removal
				// already happened durable-ordered after a checkpoint.
				slog.Default().Warn("clog-truncate WAL flush failed", "err", ferr)
			}
			return nil
		})
	}

	// Replication-slot registry. The retention path on the
	// checkpointer (wired below in cmd/goopg start once the GUC
	// values are known) consults this to decide which WAL
	// segments are still pinned by a live standby. Opening the
	// registry here also makes slots available to the
	// CREATE_REPLICATION_SLOT / DROP_REPLICATION_SLOT wire
	// handlers without an extra OpenSlots call from main.
	slotsReg, err := xlog.OpenSlots(abs)
	if err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: replication slots: %w", err)
	}
	// Give logical slots an older goopg wrote their database OID before
	// anything saves them. M0149-0125.
	unresolvedSlots, err := slotsReg.ResolveLegacyDatabases(cat.DatabaseDisplayOIDByName)
	if err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: replication slots: %w", err)
	}
	for _, name := range unresolvedSlots {
		slog.Warn("logical replication slot has no known database", "slot", name)
	}
	// Hold the pruning/truncation horizon back to any active logical slot's
	// catalog_xmin. Wired here (before the CLOG/SLRU truncation horizon below
	// also reads OldestXmin) so heap pruning, VACUUM and CLOG truncation all
	// honour a logical decoder's catalog-tuple retention. See
	// docs/design/0008-0001-logical-decoding-pipeline.md.
	txnMgr.SetCatalogXminSource(slotsReg.MinCatalogXmin)
	// Physical slots' hot_standby_feedback xmin floors every xid horizon
	// (PG's replication_slot_xmin). M0149-0077i.
	txnMgr.SetReplicationSlotXminSource(slotsReg.MinXmin)

	// Replication monitoring registries. Senders are registered by
	// each walsender goroutine on entry; the (single) Receivers
	// entry is registered by the standby's walreceiver. The two
	// virtual views below render whichever entries are live.
	walSenders := xlog.NewSenders()
	walReceivers := xlog.NewReceivers()
	walSubscribers := xlog.NewSubscribers()
	syncRep := xlog.NewSyncRep()

	defaultGUC := xlog.DefaultGUCParameters()
	// Pre-register the checkpointer background slot (M0122-0003 writeback
	// simplification 3 follow-up) so Run's OnLoopStart/OnLoopEnd hooks below
	// can track its goroutine identity the same way walProcNum tracks the
	// WAL writer's. TrackIOTiming is seeded once from the boot-time GUC and
	// never updated afterward: unlike a client backend, a background
	// worker has no per-session `SET track_io_timing` to react to.
	//
	// Previously cmd/goopg/main.go registered a "cp-0" backend via
	// act.Register (the regular, numeric-PID-keyed path), which silently
	// collided with walProcNum: procNumForPID treats every non-numeric PID
	// as bgBase, the exact slot RegisterBackground(WalWriterIdx, ...)
	// above already claims, so the checkpointer's Register call was
	// clobbering the WAL writer's activitySlot. RegisterBackground(
	// CheckpointerIdx, ...) claims its own reserved slot instead.
	checkpointerProcNum := act.RegisterBackground(activity.CheckpointerIdx, &activity.Backend{
		PID:         "cp-0",
		BackendType: "checkpointer",
		State:       "active",
	})
	act.UpdateTrackIOTiming(checkpointerProcNum, opts.TrackIOTiming)
	// M0146-0063: the visibility map (vm, constructed before the heap WAL
	// hooks) exists before the checkpointer, whose flush phase saves its
	// forks (FlushCLOGFn below). It stays empty, and a save writes nothing,
	// until the forks are loaded after replay.
	// vmLogging is set once the map's WAL hook is installed; vmCapability
	// once goopg_features (formerly global/pg_goopg_features) says the map is WAL-logged. The
	// capability is recorded by the first checkpoint that saves the forks
	// with logging on: from then the forks on disk are checksummed and
	// current as of a redo pointer, which a crash start needs before it may
	// load them (a fork an older binary's shutdown wrote is neither).
	var vmLogging, vmCapability atomic.Bool
	vmCapability.Store(readGoopgFeatures(abs)[storage.VMWALLoggedFeature])
	// multisRepaired: repairLostMultiXacts and convertPreparedCTIDs ran. The
	// features that say so are set after a checkpoint, for until then a crash can bring the old pages back.
	var multisRepaired atomic.Bool
	// frozenKnown: the horizons in pg_database can be trusted. frozenRecounted:
	// since this start.
	var frozenKnown, frozenRecounted atomic.Bool
	frozenKnown.Store(readGoopgFeatures(abs)[frozenIDsFeature])
	truncateMultis := multiXactTruncator(pool, txnMgr, mxStore)
	cp := xlog.NewCheckpointer(pool, walWriter, xlog.CheckpointerConfig{
		DataDir:             abs,
		SegmentSize:         walCfg.SegmentSize,
		GUCParams:           defaultGUC,
		PGCompatCheckpoints: true,
		OnLoopStart: func() {
			activity.SetCurrentGoroutine(act, checkpointerProcNum)
		},
		OnLoopEnd: func() {
			activity.ClearCurrentGoroutine()
		},
		// INJECTION_POINT("checkpoint-before-old-wal-removal") (xlog.c
		// CreateCheckPoint); a wait shows on the checkpointer's
		// pg_stat_activity row. An "error" action is logged, not raised:
		// goopg's checkpoint has no ERROR path to abort through.
		// M0149-0079a.
		BeforeOldWALRemoval: func() {
			if _, err := injection.Run("checkpoint-before-old-wal-removal", injection.Reporter{
				WaitStart: func(typ, ev string) {
					// WaitEventInjectionPointNew: the point's name is a
					// custom wait event.
					activity.RegisterCustomWaitEvent(ev)
					act.WaitEventStart(checkpointerProcNum, typ, ev)
				},
				WaitEnd: func() { act.WaitEventEnd(checkpointerProcNum) },
			}); err != nil {
				slog.Warn("checkpoint injection point", "err", err)
			}
		},
		// INJECTION_POINT("restartpoint-before-slot-invalidation")
		// (xlog.c CreateRestartPoint), reported like the point above.
		// M0149-0038.
		BeforeRestartpointSlotInvalidation: func() {
			if _, err := injection.Run("restartpoint-before-slot-invalidation", injection.Reporter{
				WaitStart: func(typ, ev string) {
					activity.RegisterCustomWaitEvent(ev)
					act.WaitEventStart(checkpointerProcNum, typ, ev)
				},
				WaitEnd: func() { act.WaitEventEnd(checkpointerProcNum) },
			}); err != nil {
				slog.Warn("restartpoint injection point", "err", err)
			}
		},
		// M0106-0010 batched-45: refresh checkPointCopy.nextXid into
		// pg_control at every checkpoint from the live mvcc manager.
		// batched-47: DataDir above was previously unset on the runtime
		// construction site, so the pg_control update branch inside
		// runCheckpoint was a silent no-op. Without it the
		// checkPointCopy.nextXid in basebackup pg_control stayed at the
		// initdb-time bootstrap value (3), and a PG standby attached
		// after the basebackup hid every user tuple created by goopg
		// after initdb.
		NextXIDFn: func() uint64 { return uint64(txnMgr.NextXID()) },
		// A9-checkpoint-opcode: supply the live running-transaction snapshot
		// for the XLOG_RUNNING_XACTS record emitted before every ONLINE
		// checkpoint (and CheckPoint.oldestActiveXid). Snapshot semantics
		// map 1:1 onto xl_running_xacts: InProgress = running top-level
		// xids (sorted), Xmin = oldest running (nextXid when none),
		// Xmax-1 = latestCompletedXid.
		RunningXactsFn: func() ([]uint32, uint32, uint32) {
			snap := txnMgr.FreshSnapshot()
			var xids []uint32
			if len(snap.InProgress) > 0 {
				xids = make([]uint32, len(snap.InProgress))
				for i, xid := range snap.InProgress {
					xids[i] = uint32(xid)
				}
			}
			return xids, uint32(snap.Xmin), uint32(snap.Xmax - 1)
		},
		// M0106-0013: wire the catalog's OID counter so each checkpoint
		// embeds the live nextOid into pg_control and the WAL record.
		// A crashed cluster can then recover nextOid from pg_control
		// without depending on pg_catalog.json.
		NextOIDFn: cat.NextOID,
		// M0131-S18.3: the LIVE timeline and full_page_writes setting.
		// Both used to be hardcoded (TLI 1 / always-on) in the checkpoint
		// record AND in pg_control, so the first checkpoint after a
		// promotion rewrote pg_control's checkPointCopy back to timeline 1
		// while pg_wal held segments named for timeline 2 — a real PG then
		// PANICs "could not locate a valid checkpoint record". The pool is
		// the right source for full_page_writes because that is where the
		// runtime GUC lands (cmd/goopg/main.go, Pool.SetFullPageWrites),
		// mirroring upstream's Insert->fullPageWrites sample.
		TimelineIDFn:     walWriter.TimelineID,
		FullPageWritesFn: pool.FullPageWrites,
		MultiXactFn:      mxStore.Counters,
		OldestXidFn: func() (storage.TransactionID, uint32) {
			if all, ok, err := executor.OldestFrozenIDs(pool, txnMgr, mxStore); ok && err == nil {
				return all.XID, all.XIDDatabase
			}
			return recov.oldestXid, recov.oldestXidDB
		},
		// M0106-0011 follow-up (b): regenerate pg_internal.init after
		// each checkpoint so PG standbys can always attach. Uses
		// WithRelCacheInitLock to prevent TOCTOU races with concurrent
		// backend startup reading the init files.
		PostReleaseFn: func() int {
			if mgr == nil {
				return 0
			}
			return mgr.ReleaseForgotten()
		},
		PostCheckpointFn: func() error {
			if abs == "" {
				return nil
			}
			if multisRepaired.CompareAndSwap(true, false) {
				if err := addGoopgFeature(abs, multiXactWALFeature, ctidHalvesFeature); err != nil {
					multisRepaired.Store(true)
					return err
				}
			}
			if frozenRecounted.CompareAndSwap(true, false) {
				if err := addGoopgFeature(abs, frozenIDsFeature); err != nil {
					frozenRecounted.Store(true)
					return err
				}
			}
			return catalog.WithRelCacheInitLock(func() error {
				return bootstrapRelcacheInitFiles(abs)
			})
		},
		// vac_truncate_clog: a transaction before the oldest datfrozenxid is in no
		// table any more, except as committed. Nothing is removed that a snapshot
		// could still ask for.
		TruncateCLOGFn: func() error {
			if !frozenKnown.Load() {
				return nil
			}
			horizon, err := oldestNeededXID(pool, txnMgr, mxStore)
			if err != nil || horizon == storage.InvalidTransactionID {
				return err
			}
			return clog.TruncateCLOG(horizon)
		},
		// The end of a transaction gives its subtransactions their own status in
		// pg_xact. A standby does not know all that still run on the primary.
		TruncateSubtransFn: func() error {
			if !txnMgr.InRecovery() {
				return subxactMap.Truncate(txnMgr.OldestXmin())
			}
			horizon, err := oldestNeededXID(pool, txnMgr, mxStore)
			if err != nil || horizon == storage.InvalidTransactionID {
				return err
			}
			return subxactMap.Truncate(horizon)
		},
		TruncateMultiXactFn: func() error {
			if !frozenKnown.Load() {
				return nil
			}
			return truncateMultis()
		},
		// M0117-0007 Part B continuation: bound how long an async commit's
		// deferred CLOG write-back can stay dirty in memory (see
		// mvcc.CLog.setStatusWithLSN / FlushAll).
		FlushCLOGFn: func() error {
			// DELAY_CHKPT_START barrier (see commitStampMu): drain every
			// in-flight [WAL append → CLOG stamp] section so the FlushAll
			// scan below observes the lane of every commit whose record
			// predates it.
			commitStampMu.Lock()
			//lint:ignore SA2001 empty critical section is the barrier
			commitStampMu.Unlock()
			if err := clog.FlushAll(); err != nil {
				return err
			}
			if !opts.FsyncDisabled {
				if err := mxStore.Sync(); err != nil {
					return fmt.Errorf("sync pg_multixact: %w", err)
				}
			}
			// M0146-0063: the visibility map's forks are saved before the
			// checkpoint record, like every other page the redo pointer
			// covers: replay starts at the redo pointer and applies only the
			// map changes logged after it. A failed save fails the
			// checkpoint, which then leaves the redo pointer where it was.
			if !replayWritesForks.Load() {
				if err := vm.VMSaveForks(abs); err != nil {
					return err
				}
				// PG's checkpoint writes the free space map's buffers as well. No
				// record needs it: a wrong entry costs a page read.
				if err := fsm.FSMSaveForks(abs); err != nil {
					return err
				}
			}
			if vmLogging.Load() && !vmCapability.Load() {
				if err := addGoopgFeature(abs, storage.VMWALLoggedFeature); err != nil {
					// Without the marker a crash start discards the
					// forks: the conservative side.
					slog.Warn("could not record the WAL-logged visibility-map capability", "err", err)
				} else {
					vmCapability.Store(true)
				}
			}
			return nil
		},
	})

	// Surface the M0002 checkpointer counters as the
	// pg_stat_checkpointer virtual table so operators can observe
	// timer-vs-requested cadence and write_time without attaching
	// a debugger. Column shape mirrors PG 18.x's view; the
	// upstream-aligned columns we don't track in v0 (restartpoints*,
	// buffers_written, slru_written) report literal 0.
	// M0149-0007: the checkpointer's chunk of pg_stat/pgstat.stat — restored
	// counters, the snapshot written at shutdown, and
	// pg_stat_reset_shared('checkpointer').
	if rs, ok := executor.RestoredCheckpointerStats(); ok {
		cp.RestoreStats(xlog.Stats{
			NumTimed:     uint64(rs.NumTimed),
			NumRequested: uint64(rs.NumRequested),
			NumDone:      uint64(rs.NumPerformed),
			WriteTimeMs:  uint64(rs.WriteTime),
			StatsResetAt: rs.StatResetTimestamp,
		})
	}
	executor.PgStatCheckpointerSnapshot = func() executor.PgStatCheckpointer {
		st := cp.Stats()
		return executor.PgStatCheckpointer{
			NumTimed:           int64(st.NumTimed),
			NumRequested:       int64(st.NumRequested),
			NumPerformed:       int64(st.NumDone),
			WriteTime:          int64(st.WriteTimeMs),
			StatResetTimestamp: st.StatsResetAt,
		}
	}
	executor.PgStatResetCheckpointer = cp.ResetStats
	installPgStatWal(cat, walWriter)
	// The startup process's WAL reads (pg_stat_io startup/wal/normal): the
	// pages from the redo point to the end of WAL. M0149-0007.
	if abs != "" {
		executor.RecordStartupWALReads(recov.redoLSN, walWriter.WrittenLSN())
	}
	if err := registerStatCheckpointerView(cat, cp); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_replication: one row per active walsender. Backed by
	// the in-process Senders registry — walsender goroutines
	// register themselves on entry and unregister on exit.
	if err := registerStatReplicationView(cat, walSenders, walWriter, syncRep); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_prepared_xacts over the prepared-transaction registry (M0149-0016).
	if err := registerPreparedXactsView(cat, txnMgr); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_wal_receiver: zero or one row depending on whether the
	// standby's walreceiver is currently registered.
	if err := registerStatWalReceiverView(cat, walReceivers); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_aio: one row per AIO engine (v0 has at most one).
	// Backed by aio.Engine.Stats(). Emits zero rows when no
	// engine is attached so a SELECT against the view doesn't
	// surface as a missing-table error. See
	// docs/design/0009-0004-aio-observability.md.
	if err := registerStatAIOView(cat, aioEngine); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_aios: one row per currently-outstanding AIO operation.
	// Backed by aio.Engine.InFlight() (per-handle tracking).
	// Zero rows when no engine is attached or no Ops are
	// in flight.
	if err := registerPgAiosView(cat, aioEngine); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_aio_targets: one row per Op.Target seen
	// (relfile path or WAL segment path) with that target's
	// accumulated I/O counters and latency. Backed by
	// aio.Engine.PerTarget(). Zero rows when no engine is
	// attached or no targets have accumulated.
	if err := registerPgStatAIOTargetsView(cat, aioEngine); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_replication_slots: one row per persistent replication slot
	// (physical or logical). Backed by the *wal.Slots registry.
	if err := registerReplicationSlotsView(cat, slotsReg, walWriter); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	if err := registerStatReplicationSlotsView(cat, slotsReg); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_wal_io: M0010-0003 observability surface. One row
	// when a WAL writer is attached; surfaces direct-I/O write
	// counters and walsender in-memory ring metrics. See
	// docs/design/0010-0003-wal-direct-io-observability-and-operations.md.
	if err := registerStatWALIOView(cat, walWriter); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_proc: M0015 Stage A step 2 — user-defined routine
	// introspection. Empty until CREATE FUNCTION execution lands
	// in a later slice; registering here makes the view present
	// from the first session so `\df` doesn't surface a
	// missing-table error in the meantime.
	if err := registerPgProcView(cat); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_aggregate: CREATE AGGREGATE introspection (DU-002 slice 405).
	// Registering here (like pg_proc above) makes the view present from the
	// first session, both for the 161 built-in aggregates and any later
	// CREATE AGGREGATE.
	if err := registerPgAggregateView(cat); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// Publication / subscription registry + their five virtual
	// catalog views (pg_publication, pg_publication_rel,
	// pg_publication_tables, pg_subscription, pg_subscription_rel).
	// See docs/design/0008-0003-publication-subscription-ddl.md.
	pubsub := catalog.NewPubSub()
	// B4.4: restore subscriptions from the pg_subscription SHARED heap
	// (global/6100), replacing the retired replayPubSubDDLRecords WAL scan
	// (RecordKinds 53/54/55; publications were converted to pg_publication heap
	// rows in B3.3). PubSub is not schema-scoped, so order does not matter.
	if err := reloadSubscriptionsFromHeap(mgr, pubsub, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_subscription reload: %w", err)
	}
	// M0149-0061m: the tablesync state, from each subscription database's
	// pg_subscription_rel heap (written by the PubSub journal hook).
	if err := reloadSubscriptionRelsFromHeap(mgr, pubsub, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_subscription_rel reload: %w", err)
	}
	if err := registerReplicationOriginStatusView(cat, pubsub, txnMgr); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	if err := registerPublicationViews(cat, pubsub); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	if err := registerSubscriptionViews(cat, pubsub); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	// pg_stat_subscription: every subscription, with its running apply,
	// parallel apply and table sync workers from the Subscribers
	// registry (they register on entry and unregister on exit). See
	// docs/design/0008-0005-logical-replication-observability.md.
	if err := registerStatSubscriptionView(cat, pubsub, walSubscribers); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	if err := registerStatSubscriptionStatsView(cat, pubsub); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}

	// B3.2: event triggers reload from the pg_event_trigger HEAP (generic
	// scan, doc 02a §2) — replaced replayEventTriggerDDLRecords' bespoke WAL
	// scan (kinds 56-60, retired). Not schema-scoped, so order relative to
	// schema replay does not matter.
	if err := reloadUserEventTriggersFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_event_trigger reload: %w", err)
	}

	// B3.4: foreign-data trio reload (FDW → server → user-mapping); runs
	// after the role reload so umuser reverses to a role name (kinds 126-129
	// retired).
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadForeignDataFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: foreign-data reload: %w", err)
	}

	// Row-level security policies, onto the tables loaded above. M0149-0122.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadPoliciesFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_policy reload: %w", err)
	}

	// B3.3: publications reload from the pg_publication + pg_publication_rel
	// HEAPS (generic scan, doc 02a §2) — replaced the publication half of
	// replayPubSubDDLRecords' bespoke WAL scan (kinds 50-52, retired;
	// subscription 53-55 stays bespoke for B4). Runs after the table reload
	// above so pg_publication_rel.prrelid resolves to a qualified name.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error {
			return reloadUserPublicationsFromHeap(mgr, cat, pubsub, clog, heapDBOid)
		}); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_publication reload: %w", err)
	}

	// DU-002 restart-persistence follow-up (M0119-0004, loop #71 ledger
	// resume point): restore CREATE/DROP/ALTER FUNCTION/PROCEDURE objects
	// from the WAL. Like event triggers, routines are keyed by a plain
	// schema name string (no NamespaceOID to resolve), so order relative to
	// schema replay does not matter. Runs after event trigger replay so a
	// restored event trigger's evtfoid can (in principle) be cross-checked
	// against a restored routine, though neither replay path validates the
	// other today.
	// B1.2 (doc 02c §2): routines reload from the pg_proc HEAP — the generic
	// reload replacing the retired replayFunctionDDLRecords scanner
	// (RecordKinds 61-64/121-123 are gone). Same pass slot as the scanner.
	if err := reloadUserRoutinesFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_proc reload: %w", err)
	}
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadTriggersFromHeap(mgr, cat, clog, heapDBOid, false) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_trigger reload: %w", err)
	}

	// B2.2 slice 2: aggregates reload from their prokind='a' pg_proc rows
	// — the generic reload replacing the retired replayAggregateDDLRecords
	// scanner (kinds 46-49). Runs directly after the routines reload (which
	// skips prokind='a' rows) so the two consumers of the pg_proc heap stay
	// adjacent and ordered.
	if err := reloadUserAggregatesFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_aggregate reload: %w", err)
	}

	// B3.7: access methods reload from the pg_am HEAP (generic seq-scan, no
	// index) — replaced replayAccessMethodDDLRecords' bespoke WAL scan
	// (kinds 70/71, retired). Keyed by name, so order relative to schema
	// replay does not matter.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserLanguagesFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_language reload: %w", err)
	}
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserAccessMethodsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_am reload: %w", err)
	}

	// B5 Bstat: restore extended-statistics objects from the pg_statistic_ext
	// HEAP rows (base/<dbOid>/3381) written by syncStatisticExtRow, replacing
	// the retired goopg-private RecordKindCreateStatistics(95)/DropStatistics(96)/
	// AlterStatistics{Rename,Owner,SetSchema}(97/98/99) WAL scan
	// (replayStatisticsDDLRecords). Runs as a STANDALONE UNCONDITIONAL pass (not
	// inside loadUserTablesFromHeap, which the M0114 catalog cache bypasses)
	// AFTER every table-load pass so each object's owning table is registered
	// (stxkeys attnums decode back to column names via it). A real PG standby
	// replays the heap inserts (no rmid-128).
	if err := loadStatisticsExtFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_statistic_ext reload: %w", err)
	}

	// B2.2a: casts reload from the pg_cast HEAP (generic scan) — replaced
	// replayCastDDLRecords' bespoke WAL scan (kinds 38/39, retired).
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserCastsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: cast heap reload: %w", err)
		}
	}
	// B2.2 slice 3: operators reload from the pg_operator HEAP (generic
	// scan, doc 02a §2) — replaced replayOperatorDDLRecords' bespoke WAL
	// scan (kinds 83/84, retired). Still runs after schema replay (above)
	// since an operator's registry key embeds its schema name.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserOperatorsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_operator reload: %w", err)
	}

	// M0130-S3: restore runtime CREATE EXTENSION entries from the pg_extension
	// heap so installed extensions are visible after a restart. Per-database
	// since M0119-0006bs (each registered database's base/<oid>/3079 is
	// scanned); runs after reloadDatabasesFromHeap so the database registry
	// is populated. NOTE: this call lived inside the collation error branch
	// above until M0119-0006bs — extension reload never ran on the success
	// path at all.
	if err := reloadUserExtensionsFromHeap(mgr, cat, clog); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_extension reload: %w", err)
	}
	comments := func(heapDBOid uint32) error { return reloadCommentsFromHeap(mgr, cat, clog, heapDBOid, false) }
	if err := errors.Join(comments(0), forEachCatalogDB(cat, comments)); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_description reload: %w", err)
	}
	// B2.2 slice 4: conversions reload from their heap, after the routines (the
	// conproc name fallback) and after the schemas.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserConversionsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_conversion reload: %w", err)
	}

	// B2.2 slice 5: operator families/classes and their pg_amop/pg_amproc
	// members reload from their HEAPS (generic scans, doc 02a §2) —
	// replaced replayOperatorClassDDLRecords' bespoke WAL scan (kinds
	// 85-92, retired). Still runs after the operator reload above (schema
	// replay must have already run, and a class's AS-list OPERATOR entries
	// reference user operators by OID).
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadOpClassFamilyFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: pg_opclass/pg_opfamily reload: %w", err)
	}
	executor.LoadPartitionBounds(cat, opts.TimeZone)
	_ = forEachCatalogDB(cat, func(dbOid uint32) error {
		if l := executor.SearchPathDependents(cat, dbOid); len(l) > 0 {
			slog.Default().Warn("objects made by an older version find relations and functions by the search_path of their reader; create them again, see the upgrade notes",
				"database", dbOid, "count", len(l), "objects", strings.Join(l, "; "))
		}
		return nil
	})

	// fix-05: last WAL-scanning recovery pass done — release the memoized WAL
	// decode now (the deferred EndRecoveryCache remains as a harmless no-op).
	xlog.EndRecoveryCache()

	// pg_sequences: virtual catalog view listing all registered sequences.
	// M0097-0024.
	if err := registerPgSequencesView(cat); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}

	// information_schema.sequences: standard SQL view of sequence metadata.
	// M0097-0068.
	if err := registerInformationSchemaSequencesView(cat); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}

	// pg_stat_activity: M0022 Stage A. Backend-activity registry
	// tracking connection lifecycle, current query, and state.
	// One row per active backend. Backed by *activity.Registry.
	if err := registerPgStatActivityView(cat, act); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}

	// pg_stat_ssl / pg_stat_gssapi — per-client-backend auth-transport views
	// backed by the same activity.Registry as pg_stat_activity. goopg has no
	// TLS/GSSAPI, so both report faithful all-false/NULL rows (M0122-0003).
	if err := registerPgStatSslView(cat, act); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}
	if err := registerPgStatGssapiView(cat, act); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, err
	}

	// Wire AIO + data-file I/O wait-event hooks so pg_stat_activity can
	// report blocking reasons. Wired unconditionally so a runtime `SET
	// track_io_timing` takes effect without a server restart. Probe-audit
	// fix 2026-08-26: wait-event WINDOWS now resolve the calling backend on
	// every firing (LookupCurrentGoroutine) and are emitted regardless of
	// track_io_timing — upstream parity; previously they were silently
	// suppressed whenever track_io_timing was off because the bodies were
	// gated on LookupTrackedGoroutine's fast-path flag. Only *_time
	// accumulations remain gated on that flag (single atomic load when off).
	if opts.TrackIOTiming {
		act.EnableTrackIOTimingFastPath()
	}
	if aioEngine != nil {
		aioEngine.OnWaitStart = func() {
			if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
				reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitAIO)
			}
		}
		aioEngine.OnWaitEnd = func() {
			if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
				reg.WaitEventEnd(procNum)
			}
		}
	}
	mgr.OnReadWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileRead)
		}
	}
	mgr.OnReadDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventEnd(procNum)
		}
	}
	mgr.OnWriteWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileWrite)
		}
	}
	mgr.OnWriteDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventEnd(procNum)
		}
	}
	mgr.OnExtendWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileExtend)
		}
	}
	mgr.OnExtendDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventEnd(procNum)
		}
	}
	mgr.OnSyncWait = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitDataFileSync)
		}
	}
	mgr.OnSyncDone = func() {
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventEnd(procNum)
		}
	}

	// Wire WAL I/O wait-event hooks.
	// M0107-0005: capture walProcNum (int32) for atomic WaitEventStart.
	if walWriter != nil {
		walWriter.OnWALSync = func() {
			// Attribute the wait to the CALLING goroutine's own slot:
			// FlushUpTo runs synchronously on the committing backend's
			// goroutine (backend-driven flush — there is no dedicated
			// writer goroutine), and upstream surfaces exactly this wait as
			// IO:WALSync on the COMMITTER via XLogFlush. Per-goroutine
			// resolution makes every parked committer light up its own
			// pg_stat_activity row instead of collapsing into one shared
			// background entry. Fall back to the fixed walwriter slot for
			// unregistered callers (the background-walwriter loop, tests).
			if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
				reg.WaitEventStart(procNum, activity.WaitTypeIO, activity.WaitWALSync)
				return
			}
			if act != nil {
				act.WaitEventStart(walProcNum, activity.WaitTypeIO, activity.WaitWALSync)
			}
		}
		walWriter.OnWALWriteDone = func() {
			// Balances OnWALWrite (drain/park phases). No fsync_time
			// accumulation here — that clock is the fdatasync barrier only
			// and stays on OnWALSyncDone.
			if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
				reg.WaitEventEnd(procNum)
				return
			}
			if act != nil {
				act.WaitEventEnd(walProcNum)
			}
		}
		walWriter.OnWALSyncDone = func() {
			reg, procNum, ok := activity.LookupCurrentGoroutine()
			if !ok && act != nil {
				reg, procNum = act, walProcNum
			}
			if !ok {
				return
			}
			d := reg.WaitEventEnd(procNum)
			// fsync_time (pg_stat_io): gate on the calling backend's OWN
			// track_io_timing setting (SetCurrentGoroutine was called for
			// it at connection setup — server.go), unlike the old
			// fixed-slot attribution. Mirrors storage.Pool's OnPinDone
			// gating exactly.
			if _, _, tracked := reg.LookupTrackedGoroutine(); tracked {
				walWriter.AddFsyncTimeNanos(int64(d))
			}
		}
	}

	standby, err := IsStandby(abs)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: standby signal: %w", err)
	}
	recovery, err := IsRecovery(abs)
	if err != nil {
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: recovery signal: %w", err)
	}

	// A physical standby may flush replayed pages at a checkpoint boundary,
	// but it must not append its own checkpoint records to the primary-owned
	// WAL stream.  Its reconnect LSN is the received WAL tail, so a local
	// marker would corrupt the stream position after a clean restart.
	//
	// recovery.signal's archive recovery is recovery too: no checkpoint
	// record may be written before it ends — the end-of-crash-recovery
	// checkpoint below becomes a restartpoint flush, and a WAL record
	// written at the local end would sit where the archived copy of that
	// segment (which archive recovery prefers) holds the primary's WAL.
	// The promotion leaves recovery mode before its end-of-recovery
	// checkpoint.
	cp.SetRecoveryMode(standby || recovery)
	replayWritesForks.Store(standby || recovery)
	// CheckPointGuts: CheckPointReplicationOrigin, then CheckPointTwoPhase.
	// The origin file names no commit that is not flushed (XLogFlush of each
	// origin's local_lsn). M0149-0056d.
	cp.SetTwoPhaseCheckpointFn(func(redo uint64) error {
		if err := txnMgr.CheckPointReplicationOrigin(abs, flushOriginCommit(walWriter)); err != nil {
			return err
		}
		return txnMgr.CheckPointTwoPhase(redo)
	})
	cp.SetShutdownSlotsFn(slotsReg.LimitSavedLSNs)

	rt := &Runtime{
		StorageMgr:     mgr,
		Pool:           pool,
		TxnMgr:         txnMgr,
		Catalog:        cat,
		WAL:            walWriter,
		Checkpointer:   cp,
		Slots:          slotsReg,
		SyncRep:        syncRep,
		WalSenders:     walSenders,
		WalReceivers:   walReceivers,
		WalSubscribers: walSubscribers,
		PubSub:         pubsub,
		AIO:            aioEngine,
		Activity:       act,
		DataDir:        abs,
		Standby:        standby,
		Recovery:       recovery,
		MultiXact:      mxStore,
		FSM:            fsm,
		VM:             vm,

		replayWritesForks: replayWritesForks,
	}
	rt.RecoveredPrepared = recoveredPrepared
	xlog.NewDecodingHistory(cat, pubsub, walWriter, slotsReg)
	// M0149-0010b: FSM fork files carry pd_checksum on a checksummed cluster.
	rt.FSM.SetChecksums(checksumsEnabled)

	// M0130-S1: load persistent Visibility Map state from per-relation
	// _vm fork files if present. A missing
	// file is fine — that's the fresh-from-init case OR a cluster
	// from before VM persistence existed. Failure to load is a
	// hard startup error so the operator sees the issue rather
	// than running with empty VM bits (which would still be
	// CORRECT semantically — a cleared VM bit is a conservative
	// "must check heap" — but would degrade index-only-scan
	// performance until the next VACUUM rebuilt the bits).
	//
	// M0146-0063: after a crash (or from an online copy, which starts in
	// crash recovery too) the forks are those of the last CLEAN shutdown,
	// and nothing replayed since cleared the bits of pages modified after
	// it — an index-only scan returned deleted rows. Discard them; the map
	// starts empty, as on a fresh cluster, until VACUUM sets it again.
	//
	// M0146-0063 lifts that for a cluster whose map is WAL-logged
	// (VMWALLoggedFeature): its forks are saved at every checkpoint and
	// replay has just applied every change logged since, so they are loaded
	// as after a clean shutdown. Only a cluster without the capability — its
	// last run predates the logging — still discards after a crash.
	if recov.crashRecovery && !vmCapability.Load() {
		if n, err := storage.DiscardVMForks(rt.DataDir); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: vm discard after crash recovery: %w", err)
		} else if n > 0 {
			slog.Info("discarded visibility-map forks after crash recovery", "forks", n)
		}
	} else if err := rt.VM.VMLoadForks(rt.DataDir, checksumsEnabled); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: vm load: %w", err)
	}
	// M0146-0063: from here every change of the map is WAL-logged as a native
	// RecordKindHeapVisible (replayHeapVisible applies it to the fork). The
	// next checkpoint saves the forks and records the capability (FlushCLOGFn
	// above), after which a crash start may trust them.
	// A set goes out as PG's XLOG_HEAP2_VISIBLE, which a PG standby replays.
	// Plain clears are not logged here at all: the heap record that caused
	// them carries XLH_*_ALL_VISIBLE_CLEARED (VisibilityMap.ClearBlockNoWAL).
	// So does a row lock's frozen-only clear (XLH_LOCK_ALL_FROZEN_CLEARED).
	// The native record remains for what PG logs elsewhere and goopg does not
	// yet: the same clear by a multixact lock, which has no record, a dropped relation's map, and the catalog
	// resync clear that is logged as a full-page image.
	rt.VM.SetWALHook(func(rel storage.RelFileNode, blk storage.BlockNumber, flags uint8) error {
		var payload []byte
		if flags&storage.VMWALSetAllVisible != 0 {
			bits := uint8(storage.VMAllVisible)
			if flags&storage.VMWALSetAllFrozen != 0 {
				bits |= storage.VMAllFrozen
			}
			var err error
			if payload, err = xlog.EncodeHeapVisiblePG(rel, blk, storage.InvalidTransactionID, bits); err != nil {
				return err
			}
		} else {
			payload = xlog.EncodeHeapVisible(xlog.HeapVisiblePayload{Rel: rel, HeapBlk: blk, Flags: flags})
		}
		_, _, err := walWriter.Append(payload)
		return err
	})
	vmLogging.Store(true)

	// Parity bundle E3: publish relallvisible into pg_class view rows.
	catalog.RelAllVisibleFunc = func(dbOid, relOid uint32) int32 {
		return rt.VM.CountAllVisible(storage.RelFileNode{DBOid: dbOid, RelOid: relOid})
	}

	// M0134-0183: real relation sizes for the planner. Existence of a file that
	// is not open is checked with the stat-only Exists first — NBlocks reaches the file through
	// relFile, which opens with O_CREATE and would recreate a removed fork
	// as empty (the pg_amcheck missing-fork scenario).
	relBlocks := func(rel storage.RelFileNode) (int64, bool) {
		if n, ok := pool.CachedNBlocks(rel); ok {
			return int64(n), true
		}
		if !pool.Exists(rel) {
			return 0, false
		}
		n, err := pool.NBlocks(rel)
		if err != nil {
			return 0, false
		}
		return int64(n), true
	}

	catalog.RelNBlocksFunc = relBlocks

	// M0148-0001c2: _bt_getrootheight for the planner's btree descent cost —
	// btm_fastlevel from the metapage (block 0), 0 for a rootless tree.
	catalog.IndexTreeHeightFunc = func(rel storage.RelFileNode) (int, bool) {
		if n, ok := relBlocks(rel); !ok || n == 0 {
			return 0, false
		}
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
		if err != nil {
			return 0, false
		}
		defer pool.Unpin(slot)
		slot.RLock()
		m := nbtree.ParseMeta(slot.Page())
		slot.RUnlock()
		if m.Magic != nbtree.BTreeMagicPG {
			return 0, false
		}
		if m.Root == 0 { // P_NONE
			return 0, true
		}
		return int(m.FastLevel), true
	}

	// M0146-0237: estimate_rel_size's RelationGetNumberOfBlocks for the
	// planner. An open fork answers from its block counter; otherwise the
	// stat-only Exists guards against recreating a removed fork, as above.
	sizeCat := rt.Catalog
	catalog.RelationBlocksFunc = func(tbl *catalog.Table) (int64, bool) {
		if tbl == nil || tbl.Virtual {
			return 0, false
		}
		rel := sizeCat.RelFileNode(tbl)
		if n, ok := pool.CachedNBlocks(rel); ok {
			return int64(n), true
		}
		if !pool.Exists(rel) {
			return 0, false
		}
		n, err := pool.NBlocks(rel)
		if err != nil {
			return 0, false
		}
		return int64(n), true
	}

	// M0146-0233: get_actual_variable_range for the planner's histogram
	// endpoints, reading btree indexes through this runtime's pool and catalog.
	endpointProbe := executor.ActualVariableEndpointProbe(pool, rt.TxnMgr, rt.VM)
	runtimeCat := rt.Catalog
	catalog.ActualVariableRangeFunc = func(tbl *catalog.Table, column string, wantMax bool) (string, bool) {
		return executor.ActualVariableRange(endpointProbe, runtimeCat, tbl, column, wantMax)
	}

	// M0130-S1: load persistent FSM state from per-relation. Same shape /
	// nil-safety as the VM load above. A missing file is the
	// fresh-cluster case; a corrupt one is a hard startup
	// failure (running with stale FSM bits would direct INSERTs
	// to wrong pages and waste time on retries).
	if err := rt.FSM.FSMLoadForks(rt.DataDir); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: fsm load: %w", err)
	}

	if have := readGoopgFeatures(abs); !standby && !recovery && (!have[multiXactWALFeature] || !have[ctidHalvesFeature]) {
		var err error
		if !have[ctidHalvesFeature] && len(txnMgr.PreparedXacts()) > 0 {
			err = convertPreparedCTIDs(abs, pool, txnMgr.IsPreparedXID)
		}
		if err == nil && !have[multiXactWALFeature] {
			err = repairLostMultiXacts(abs, pool, vm, cat, mxStore, txnMgr.IsPreparedXID)
		}
		if err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: rows of an older version: %w", err)
		}
		multisRepaired.Store(true)
	}
	if !standby && !recovery && !frozenKnown.Load() {
		if err := executor.RecountFrozenIDs(pool, txnMgr, mxStore); err != nil {
			_ = pool.Close()
			_ = walWriter.Close()
			_ = mgr.Close()
			return nil, fmt.Errorf("goopg: look for the oldest transaction ids: %w", err)
		}
		frozenKnown.Store(true)
		frozenRecounted.Store(true)
	}

	// Background WAL writer loop (M0042-0003): timer-driven periodic flush
	// so buffered WAL bytes reach disk even when no commits are in flight.
	// Mirrors upstream's walwriter process cadence. Disabled (delay == 0)
	// in tests that don't need background flushing.
	if opts.WalWriterDelay > 0 && walWriter != nil {
		stop := make(chan struct{})
		rt.walwriterStop = stop
		rt.walwriterDelay.Store(int64(opts.WalWriterDelay))
		kick := make(chan struct{}, 1)
		rt.walwriterKick = kick
		go func() {
			// This goroutine is now the walwriter process: register it in the
			// activity registry so pool/AIO hooks attribute its I/O to
			// walProcNum via LookupCurrentGoroutine (M0107-0005). Previously
			// registered on the WAL state-loop goroutine, retired in slice 6 of
			// docs/design/wal-backend-flush/.
			activity.SetCurrentGoroutine(act, walProcNum)
			defer activity.ClearCurrentGoroutine()
			ticker := time.NewTicker(opts.WalWriterDelay)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					// Background pre-write+flush (PG XLogBackgroundFlush):
					// drain and sync the published WAL frontier under the
					// plain WAL write lock so buffered bytes reach disk even
					// with no commits in flight. Fast no-op when nothing was
					// written since the last flush.
					_ = walWriter.BackgroundWrite()
				case <-kick:
					ticker.Reset(time.Duration(rt.walwriterDelay.Load()))
				case <-stop:
					return
				}
			}
		}()
	}

	// Background page-writer goroutine (M0048-0003): proactively flushes
	// dirty buffer-pool pages so eviction rarely needs synchronous I/O.
	// bgwriter_lru_maxpages = 0 keeps the goroutine (it only skips the
	// writes), as PG keeps its bgwriter, so a reload can raise it again.
	if opts.BgwriterDelay > 0 {
		rt.bgwriter = storage.NewBgwriter(pool, opts.BgwriterDelay, opts.BgwriterMaxPages)
		// Pre-register the bgwriter background slot (M0122-0003 writeback
		// simplification 3 follow-up) so OnLoopStart/OnLoopEnd below can
		// track its goroutine identity the same way walProcNum/
		// checkpointerProcNum track theirs. TrackIOTiming is seeded once
		// from the boot-time GUC — a background worker has no
		// per-session `SET track_io_timing` to react to.
		bgwriterProcNum := act.RegisterBackground(activity.BgwriterIdx, &activity.Backend{
			PID: "bgwriter-0",
			// "background writer" (with a space) matches upstream's
			// pg_stat_activity.backend_type / pg_stat_io backend_type
			// literal for this process (see pgstat_io.go's
			// ioBackendTypeNames).
			BackendType: "background writer",
			State:       "active",
		})
		act.UpdateTrackIOTiming(bgwriterProcNum, opts.TrackIOTiming)
		rt.bgwriter.OnLoopStart = func() {
			activity.SetCurrentGoroutine(act, bgwriterProcNum)
		}
		rt.bgwriter.OnLoopEnd = func() {
			activity.ClearCurrentGoroutine()
		}
		rt.bgwriter.Start()
	}

	// M0131-S20.1: crash recovery replayed above; make its result durable
	// with an end-of-recovery checkpoint before the state flips to
	// DB_IN_PRODUCTION, so pg_control's redo pointer describes the
	// recovered cluster rather than the pre-crash one. No-op for a clean
	// start (the common path pays nothing).
	if recov.crashRecovery {
		if endOfRecoveryCheckpoint(rt.Checkpointer, abs) && template1MigrationPending {
			// M0149-0001a1 S3: the checkpoint covers the copied template1.
			if err := finishTemplate1Migration(abs); err != nil {
				slog.Warn("template1 layout migration not finished; it resumes at the next start", "err", err)
			}
		}
	}

	// M0131-S17: the cluster is now live — say so in pg_control BEFORE the
	// first client can be admitted, mirroring upstream's end-of-StartupXLOG
	// stamp (`ControlFile->state = DB_IN_PRODUCTION` then UpdateControlFile,
	// postgres/src/backend/access/transam/xlog.c:6204-6211).
	//
	// Until this landed, NOTHING in the startup path wrote State: initdb
	// stamps DB_SHUTDOWNED and the only runtime writer is the checkpointer,
	// whose first tick is one full checkpoint_timeout (PG default 300 s)
	// after start. A SIGKILL inside that window therefore left pg_control
	// claiming DB_SHUTDOWNED over a WAL tail full of committed work, and a
	// real PG opening the directory took neither of the InRecovery arms at
	// xlogrecovery.c:924-936 — it skipped PerformWalRecovery() entirely and
	// resumed inserting WAL over goopg's tail, with no PANIC and nothing
	// alarming logged. Live data loss; see
	// docs/design/0131-0014-pgcontrol-runtime-state-and-durability.md §S17.
	//
	// A standby stays in archive recovery until promotion: upstream keeps
	// DB_IN_ARCHIVE_RECOVERY for the whole of a standby's life and stamps
	// DB_IN_PRODUCTION only at the end of StartupXLOG, after promotion
	// (M0122-0013). goopg stamped DB_IN_PRODUCTION on a standby too.
	stamp := stampInProduction
	if standby || recovery {
		stamp = stampInArchiveRecovery
	}
	if err := stamp(abs); err != nil {
		_ = pool.Close()
		_ = walWriter.Close()
		_ = mgr.Close()
		return nil, fmt.Errorf("goopg: %w", err)
	}

	return rt, nil
}

// stampInProduction records DB_IN_PRODUCTION plus the current time in
// pg_control, the way upstream does at the end of StartupXLOG
// (xlog.c:6204-6211). Called from Open once replay and storage are up and
// before any client is accepted.
//
// A genuinely absent pg_control is tolerated with a warning rather than
// failing the start: goopg's own `init` always writes one, so this only
// arises for a hand-assembled directory, where the pre-M0131-S17 behaviour
// (start anyway) is the less surprising one. Every other failure — an
// unreadable, short, or unwritable control file — is fatal, because
// continuing would mean serving a cluster whose crash state can never be
// advertised. (Upstream PANICs on the same conditions.)
func stampInProduction(dataDir string) error {
	err := control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		cd.State = control.DBStateInProduction
		cd.Time = time.Now().Unix()
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		slog.Warn("pg_control absent: cluster state not stamped DB_IN_PRODUCTION",
			"dataDir", dataDir,
			"note", "a crash here is indistinguishable from a clean shutdown")
		return nil
	}
	return fmt.Errorf("stamp pg_control DB_IN_PRODUCTION: %w", err)
}

// stampInArchiveRecovery is stampInProduction for a standby: pg_control shows
// DB_IN_ARCHIVE_RECOVERY, upstream's state for the whole of a standby's
// recovery (xlogrecovery.c:946-952), until promotion stamps DB_IN_PRODUCTION.
func stampInArchiveRecovery(dataDir string) error {
	err := control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		cd.State = control.DBStateInArchiveRecovery
		cd.Time = time.Now().Unix()
	})
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("stamp pg_control DB_IN_ARCHIVE_RECOVERY: %w", err)
}

// aioEngineAdapter bridges *aio.Engine to storage.AIOEngine.
// Lives here because internal/storage cannot import internal/aio
// (and shouldn't — keeping storage AIO-agnostic at the type level
// lets tests substitute fake engines without dragging the whole
// package graph along).
type aioEngineAdapter struct {
	eng *aio.Engine
}

// Submit fans the storage-shaped op out to the aio engine.
// The returned aio.*Handle satisfies storage.AIOHandle by
// adapting Wait through aioHandleAdapter. Direction is
// forwarded so writes (Manager.WriteBlockAIO) flow through
// the same submission path as reads (Manager.PrefetchBlock).
func (a aioEngineAdapter) Submit(op storage.AIOSubmitOp) storage.AIOHandle {
	dir := aio.DirRead
	if op.Direction == storage.AIODirWrite {
		dir = aio.DirWrite
	}
	// op.OnComplete releases relFile's per-(rel,block) latch
	// (see storage.AIOSubmitOp.OnComplete). aio.Op.Callback
	// fires on the engine's completion path regardless of
	// method (sync/worker/io_uring) and regardless of when the
	// caller invokes Wait, which is exactly the timing the latch
	// needs — forwarding the Result is unnecessary since the
	// latch release doesn't care whether the I/O succeeded.
	var cb func(aio.Result)
	if op.OnComplete != nil {
		cb = func(aio.Result) { op.OnComplete() }
	}
	return aioHandleAdapter{
		h: a.eng.Submit(aio.Op{
			File:      aioFileAdapter{f: op.File},
			Buffer:    op.Buffer,
			Offset:    op.Offset,
			Direction: dir,
			Target:    op.Target,
			Callback:  cb,
		}),
	}
}

// aioFileAdapter exposes a storage.AIOFile to the aio engine,
// which expects a full aio.File. Both ReadAt (for PrefetchBlock)
// and WriteAt (for WriteBlockAIO) flow through.
type aioFileAdapter struct {
	f storage.AIOFile
}

func (a aioFileAdapter) ReadAt(p []byte, off int64) (int, error) {
	return a.f.ReadAt(p, off)
}

func (a aioFileAdapter) WriteAt(p []byte, off int64) (int, error) {
	return a.f.WriteAt(p, off)
}

// Fd forwards the underlying file's descriptor when the wrapped
// storage.AIOFile exposes one. The io_uring method type-asserts
// for this interface; without it the io_uring path falls back
// to inline pread/pwrite (correct, but no kernel acceleration).
// Returns ^uintptr(0) when the underlying file doesn't surface
// a real fd (e.g. an in-memory test file).
func (a aioFileAdapter) Fd() uintptr {
	if fr, ok := a.f.(interface{ Fd() uintptr }); ok {
		return fr.Fd()
	}
	return ^uintptr(0)
}

// PrepareWrite / VerifyRead implement aio.ChecksumFile by forwarding to the
// wrapped storage.AIOFile when it has the hooks (storage.relFile does).
//
// These exist because Fd() above makes the io_uring method take its raw-fd
// fast path, which hands the kernel a pointer straight into the caller's
// buffer and never calls ReadAt/WriteAt — where relFile does its checksum
// stamping and verification (smgr.go:804-808, :821-823). aio.ChecksumFile is
// the hook the io_uring method offers instead (method_iouring_linux.go:391,
// :591), and it type-asserts on `op.File`, which is THIS adapter, not the
// relFile underneath. Without these two methods the assertion failed and the
// hooks were silently skipped: on an `io_method = io_uring` cluster with data
// checksums enabled, every FlushAllPaced / checkpointer write through
// Manager.WriteBlockAIO (bufpool.go:2635) landed on disk with **no checksum
// stamped**, which the next ReadAt then reports as a ChecksumError — a
// self-inflicted corruption report. No values suite could see it because the
// suites run at the default `io_method = worker`, whose ReadAt/WriteAt path
// checksums correctly.
//
// Forwarding is conditional, so a wrapped file without the hooks (a plain
// *os.File, an in-memory test file) keeps exactly the no-checksum behaviour it
// has on the ReadAt/WriteAt path — the identity PrepareWrite and the nil
// VerifyRead below are what "no checksum handling either way" means.
func (a aioFileAdapter) PrepareWrite(buf []byte, off int64) []byte {
	if cf, ok := a.f.(interface {
		PrepareWrite([]byte, int64) []byte
	}); ok {
		return cf.PrepareWrite(buf, off)
	}
	return buf
}

func (a aioFileAdapter) VerifyRead(buf []byte, off int64) error {
	if cf, ok := a.f.(interface {
		VerifyRead([]byte, int64) error
	}); ok {
		return cf.VerifyRead(buf, off)
	}
	return nil
}

// aioHandleAdapter unwraps the aio.Result struct into the
// (n, err) pair storage.AIOHandle exposes.
type aioHandleAdapter struct {
	h *aio.Handle
}

func (a aioHandleAdapter) Wait() (int, error) {
	r := a.h.Wait()
	return r.N, r.Err
}

// walAIOEngineAdapter bridges *aio.Engine to wal.AIOEngine.
// Same shape as aioEngineAdapter (storage-side) — kept as a
// separate type so the `internal/wal` package can stay free of
// the `internal/aio` import. Both adapters delegate to the same
// underlying *aio.Engine so reads, heap writes, and WAL writes
// flow through one pool.
type walAIOEngineAdapter struct {
	eng *aio.Engine
}

func (a walAIOEngineAdapter) Submit(op xlog.AIOSubmitOp) xlog.AIOHandle {
	dir := aio.DirRead
	if op.Direction == xlog.AIODirWrite {
		dir = aio.DirWrite
	}
	return walAIOHandleAdapter{
		h: a.eng.Submit(aio.Op{
			File:      walAIOFileAdapter{f: op.File},
			Buffer:    op.Buffer,
			Offset:    op.Offset,
			Direction: dir,
			Target:    op.Target,
		}),
	}
}

type walAIOFileAdapter struct {
	f xlog.AIOFile
}

func (a walAIOFileAdapter) ReadAt(p []byte, off int64) (int, error) {
	return a.f.ReadAt(p, off)
}
func (a walAIOFileAdapter) WriteAt(p []byte, off int64) (int, error) {
	return a.f.WriteAt(p, off)
}

// Fd forwards the underlying WAL segment's descriptor — same
// shape as aioFileAdapter.Fd(). io_uring's submit path uses
// this so WAL writes flow through io_uring on Linux instead
// of falling back to inline pwrite.
func (a walAIOFileAdapter) Fd() uintptr {
	if fr, ok := a.f.(interface{ Fd() uintptr }); ok {
		return fr.Fd()
	}
	return ^uintptr(0)
}

type walAIOHandleAdapter struct {
	h *aio.Handle
}

func (a walAIOHandleAdapter) Wait() (int, error) {
	r := a.h.Wait()
	return r.N, r.Err
}

// registerStatCheckpointerView installs the
// `pg_catalog.pg_stat_checkpointer` virtual table backed by
// `Checkpointer.Stats`. Column ordering matches upstream PG 18.x.
func registerStatCheckpointerView(cat *catalog.InMemory, cp *xlog.Checkpointer) error {
	// Column names and types follow system_views.sql's pg_stat_checkpointer
	// (PG 18): bigint counters, double precision times in milliseconds, and a
	// timestamptz stats_reset. M0149-0007.
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_checkpointer",
		Columns: []catalog.Column{
			{Name: "num_timed", Type: catalog.Type{Name: "int8"}},
			{Name: "num_requested", Type: catalog.Type{Name: "int8"}},
			{Name: "num_done", Type: catalog.Type{Name: "int8"}},
			{Name: "restartpoints_timed", Type: catalog.Type{Name: "int8"}},
			{Name: "restartpoints_req", Type: catalog.Type{Name: "int8"}},
			{Name: "restartpoints_done", Type: catalog.Type{Name: "int8"}},
			{Name: "write_time", Type: catalog.Type{Name: "float8"}},
			{Name: "sync_time", Type: catalog.Type{Name: "float8"}},
			{Name: "buffers_written", Type: catalog.Type{Name: "int8"}},
			{Name: "slru_written", Type: catalog.Type{Name: "int8"}},
			{Name: "stats_reset", Type: catalog.Type{Name: "timestamptz"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		s := cp.Stats()
		return [][]string{{
			fmt.Sprintf("%d", s.NumTimed),
			fmt.Sprintf("%d", s.NumRequested),
			fmt.Sprintf("%d", s.NumDone),
			"0", // restartpoints_timed (restartpoints are counted in num_requested)
			"0", // restartpoints_req
			"0", // restartpoints_done
			fmt.Sprintf("%d", s.WriteTimeMs),
			"0", // sync_time (not separated from write_time)
			"0", // buffers_written (per-checkpoint counter not yet wired)
			"0", // slru_written
			s.StatsResetAt.UTC().Format("2006-01-02 15:04:05.999999-07"),
		}}
	}
	return cat.RegisterVirtualTable(tbl)
}

// loadSystemCatalogsIfPresent registers pg_type and pg_attribute as
// real heap-backed catalog tables when their M0030-0001 relfiles are
// present under <dataDir>/base/<DefaultDBOid>/, then repeats the same
// registration for every OTHER already-existing database (M0143-0002e).
//
// On fresh clusters (after goopg init with Phase 1+2 changes), the
// relfiles exist and contain seeded rows.  On old clusters that were
// initialized before M0030-0001, the files are absent and this
// function is a no-op — backward compatible.
//
// The registration uses catalog.RegisterRealTable (non-virtual,
// OID-pre-set), so a SeqScan on these tables reads directly from the
// heap relfile.  The rows are visible to all sessions because they
// were written with xmin=BootstrapTransactionID (1).
//
// M0143-0002e added a per-database companion pass for pg_type/pg_attribute
// (docs/design/0100-0149/m0143-0002d-per-database-type-catalog.md), mirroring
// the identical fix already applied to indexes (loadUserIndexesFromHeap's
// cat.ListDatabases() loop, M0127-P5.6-f-pre). That companion pass lives at
// this function's call site in Open — NOT inside this function — because
// cat.ListDatabases() is empty until reloadDatabasesFromHeap runs, which
// happens well after this function's call site (M0143-0002f fixed an
// ordering bug where the loop lived here and silently iterated zero
// databases on every restart, confirmed live by
// TestDatabaseDDLTypeCatalogReloadAcrossRestart). See the per-DB loop next to
// the loadUserTablesFromHeapForDB one below reloadDatabasesFromHeap.
func loadSystemCatalogsIfPresent(dataDir string, cat *catalog.InMemory) error {
	return loadSystemCatalogsIfPresentForDB(dataDir, cat, cat.DBOID(), catalog.DefaultDBOid)
}

// loadSystemCatalogsIfPresentForDB is loadSystemCatalogsIfPresent restricted
// to ONE database, with the same two-OID split loadUserIndexesFromHeapForDB
// uses: heapDBOid picks the base/<dbOid> directory the relfiles are read
// from, nsDBOid the catalog namespace the Table is registered into. They
// differ only on the main (DefaultDBOid) pass — see loadSystemCatalogsIfPresent.
//
// RegisterSystemCatalogsForDB (exported, called from CREATE DATABASE) is a
// thin wrapper around this with heapDBOid == nsDBOid == dbOid, since a
// freshly created database's scaffolding already copied its own
// base/<dbOid>/1247|1249 files (copyBootstrapCatalogImage) — no reload
// asymmetry to preserve there.
func loadSystemCatalogsIfPresentForDB(dataDir string, cat *catalog.InMemory, heapDBOid, nsDBOid uint32) error {
	base := filepath.Join(dataDir, storage.DatabaseDir(heapDBOid, storage.DatabaseTablespace(heapDBOid)))

	// heapFilePresent returns true only when the file exists AND has at least
	// one full block. The storage manager opens files with O_CREATE, so a
	// 0-byte stub can appear as a side-effect of NBlocks calls (e.g. in
	// highestCatalogXID) even when the relfile was never bootstrapped.
	heapFilePresent := func(path string) bool {
		fi, err := os.Stat(path)
		return err == nil && fi.Size() >= int64(storage.BlockSize)
	}

	// pg_type (OID 1247) — built-in type catalog.
	pgTypeFile := filepath.Join(base, fmt.Sprint(catalog.TypeRelationId))
	if heapFilePresent(pgTypeFile) {
		t := &catalog.Table{
			Schema:  "pg_catalog",
			Name:    "pg_type",
			Columns: catalog.PGTypeColumns(),
			OID:     catalog.TypeRelationId,
		}
		if err := cat.RegisterRealTable(t, nsDBOid); err != nil {
			return fmt.Errorf("register pg_type (db %d): %w", nsDBOid, err)
		}
	}

	// pg_attribute (OID 1249) — column definition catalog.
	pgAttrFile := filepath.Join(base, fmt.Sprint(catalog.AttributeRelationId))
	if heapFilePresent(pgAttrFile) {
		t := &catalog.Table{
			Schema:  "pg_catalog",
			Name:    "pg_attribute",
			Columns: catalog.PGAttributeColumns(),
			OID:     catalog.AttributeRelationId,
		}
		if err := cat.RegisterRealTable(t, nsDBOid); err != nil {
			return fmt.Errorf("register pg_attribute (db %d): %w", nsDBOid, err)
		}
	}

	// pg_largeobject_metadata (OID 2995) — large-object owner and ACL
	// (M0149-0001h1a). A real MVCC heap like PG's, so lo_create / lo_unlink
	// rows commit and roll back with their transaction and a PG node reads
	// them; it replaces the empty virtual placeholder.
	pgLOMetaFile := filepath.Join(base, fmt.Sprint(catalog.LargeObjectMetadataRelationId))
	if heapFilePresent(pgLOMetaFile) {
		t := &catalog.Table{
			Schema:  "pg_catalog",
			Name:    "pg_largeobject_metadata",
			Columns: catalog.PGLargeObjectMetadataColumns(),
			OID:     catalog.LargeObjectMetadataRelationId,
		}
		if err := cat.RegisterRealTable(t, nsDBOid); err != nil {
			return fmt.Errorf("register pg_largeobject_metadata (db %d): %w", nsDBOid, err)
		}
	}

	// pg_largeobject (OID 2613) — large-object data pages, a real MVCC heap
	// like PG's (M0149-0001h1a slice 2).
	pgLOFile := filepath.Join(base, fmt.Sprint(catalog.LargeObjectRelationId))
	if heapFilePresent(pgLOFile) {
		t := &catalog.Table{
			Schema:  "pg_catalog",
			Name:    "pg_largeobject",
			Columns: catalog.PGLargeObjectColumns(),
			OID:     catalog.LargeObjectRelationId,
		}
		if err := cat.RegisterRealTable(t, nsDBOid); err != nil {
			return fmt.Errorf("register pg_largeobject (db %d): %w", nsDBOid, err)
		}
	}

	return nil
}

// RegisterSystemCatalogsForDB registers pg_type/pg_attribute into a single
// newly created database's own catalog namespace (M0143-0002e step 3,
// CREATE DATABASE time). Exported for internal/postmaster's
// tryHandleDatabaseDDL, called right after createDatabasePhysicalDirectory
// provisions the new database's scaffolding (which already copies its own
// base/<dbOid>/1247|1249 from template0 — copyBootstrapCatalogImage — so this
// call is registration-only, no new heap write). A missing relfile (e.g. the
// three built-in databases, which skip scaffolding) is a silent no-op, same
// as the startup reload path.
func RegisterSystemCatalogsForDB(dataDir string, cat *catalog.InMemory, dbOid uint32) error {
	return loadSystemCatalogsIfPresentForDB(dataDir, cat, dbOid, dbOid)
}

// appendCatalogRows appends HeapTuples to the last page of a relfile,
// extending to new pages when the current page is full. Used by the
// catalog migration (M0030-0004) to backfill user-table rows into
// pg_class and pg_attribute without disturbing the existing bootstrap rows.
func appendCatalogRows(mgr *storage.Manager, rel storage.RelFileNode, tuples []storage.HeapTuple) error {
	if len(tuples) == 0 {
		return nil
	}
	nBlocks, err := mgr.NBlocks(rel)
	if err != nil {
		return fmt.Errorf("NBlocks: %w", err)
	}
	if nBlocks == 0 {
		return fmt.Errorf("appendCatalogRows: relfile OID %d has 0 blocks", rel.RelOid)
	}

	page := make(storage.Page, storage.BlockSize)
	curBlk := nBlocks - 1
	if err := mgr.ReadBlock(rel, curBlk, page); err != nil {
		return fmt.Errorf("ReadBlock %d: %w", curBlk, err)
	}

	for _, tup := range tuples {
		if _, addErr := storage.PageAddHeapTuple(page, tup); addErr == nil {
			continue
		}
		// Page full — flush current, extend new page.
		if err := mgr.WriteBlock(rel, curBlk, page); err != nil {
			return fmt.Errorf("WriteBlock %d: %w", curBlk, err)
		}
		for i := range page {
			page[i] = 0
		}
		if err := storage.InitPage(page); err != nil {
			return err
		}
		curBlk, err = mgr.Extend(rel, page)
		if err != nil {
			return fmt.Errorf("Extend: %w", err)
		}
		if _, addErr := storage.PageAddHeapTuple(page, tup); addErr != nil {
			return fmt.Errorf("PageAddHeapTuple on fresh page: %w", addErr)
		}
	}
	return mgr.WriteBlock(rel, curBlk, page)
}

// loadUserTablesFromHeap loads the in-memory catalog with user tables
// found in the pg_class and pg_attribute heap relfiles (M0030-0003). It scans
// all live (xmin≠0, xmax=0) pg_class rows with relkind='r' or 'm' (materialized
// view — has physical storage like a table) and OID ≥ FirstUserOID,
// then collects their column definitions from pg_attribute rows, and calls
// TryRegisterUserTable for each.
//
// This is the sole catalog recovery path: DDL writes rows to the heap via
// syncTableToCatalogHeap, and WAL replay restores them after a crash.
//
// The clog parameter (M0030-0007) filters out rows whose xmin was never
// committed — this handles tables created in transactions that crashed before
// reaching COMMIT. If clog is nil (should not happen after M0030-0007 landed)
// the scan falls back to the old xmax-only check.
//
// The scan is safe on old clusters (pre-M0030-0001) that have no pg_class relfile.
// highestCatalogXID scans the on-disk pg_class and pg_attribute heap pages
// and returns the highest xmin/xmax found across all live tuples. Used by
// Open()'s implicit-abort sweep (M0106-0011) to size the clog so xids
// allocated after the last clean catalog-snapshot save (and therefore not
// covered by the snapshot's NextXID) are still seen and Aborted-stamped if
// they never reached commit. Returns 0 when the catalog heap is empty or
// absent (fresh initdb).
func highestCatalogXID(mgr *storage.Manager, cat *catalog.InMemory) (storage.TransactionID, error) {
	var maxXID storage.TransactionID
	observe := func(xid storage.TransactionID) {
		if xid != storage.InvalidTransactionID && xid > maxXID {
			maxXID = xid
		}
	}
	scan := func(relOID uint32) error {
		rel := storage.RelFileNode{DBOid: cat.DBOID(), RelOid: relOID, Fork: storage.MainFork}
		nblocks, err := mgr.NBlocks(rel)
		if err != nil || nblocks == 0 {
			return nil
		}
		page := make(storage.Page, storage.BlockSize)
		for blk := storage.BlockNumber(0); blk < nblocks; blk++ {
			if err := mgr.ReadBlock(rel, blk, page); err != nil {
				return fmt.Errorf("highestCatalogXID: read rel %d blk %d: %w", relOID, blk, err)
			}
			count, err := storage.PageLinePointerCount(page)
			if err != nil {
				continue
			}
			for slot := uint16(1); slot <= uint16(count); slot++ {
				ht, err := storage.PageGetHeapTuple(page, slot)
				if err != nil {
					continue
				}
				observe(ht.Header.Xmin)
				observe(ht.Header.Xmax)
			}
		}
		return nil
	}
	if err := scan(catalog.RelationRelationId); err != nil {
		return 0, err
	}
	if err := scan(catalog.AttributeRelationId); err != nil {
		return 0, err
	}
	return maxXID, nil
}

func loadUserTablesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	return loadUserTablesFromHeapForDB(mgr, cat, clog, cat.DBOID(), 0)
}

// loadUserTablesFromHeapForDB is loadUserTablesFromHeap parameterized by
// database (M0122-0007 4e follow-up 39): heapDBOid selects which database
// directory's pg_class/pg_attribute heap files are scanned, and nsDBOid
// selects the catalog namespace the recovered tables register into (0 keeps
// the historical DefaultDBOid registration and leaves Table.DBOid unset).
// A distinct-dbOid database passes its own oid for both, so a table created
// under CREATE DATABASE reloads into that database's namespace with its
// data-file routing (Table.DBOid → base/<dbOid>/<relOid>) intact.
func loadUserTablesFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32) error {
	return loadUserTablesFromHeapForDBMode(mgr, cat, clog, heapDBOid, nsDBOid, false)
}

// loadUserTablesFromHeapForDBMode is loadUserTablesFromHeapForDB with
// committedOnly: a running standby's refresh (RefreshCatalogAfterReplay) must
// see a relation only once the transaction that created it has committed,
// or a refresh between its pg_class and pg_attribute inserts would register
// it without columns — and registration is idempotent, so it would stay that
// way. Startup keeps the historical rules. M0149-0010b.
func loadUserTablesFromHeapForDBMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32, committedOnly bool) error {
	// B0.1: both scan passes ride the generic catalog-heap reload loop
	// (catalog_heap_reload.go) — the per-tuple walk, xmin/xmax liveness and
	// the M0030-0007/M0106-0010 CLOG rules (aborted-xmin filter for every
	// layout, basebackup out-of-range-xmin pass-through, committed-xmin
	// requirement for legacy-layout pg_class rows only) now live in
	// catalogRowLive/scanCatalogHeapRows. Behavior is unchanged; doc 02a
	// §2.3 is the normative statement of the rules.
	type recoveredPGClassRow struct {
		row      catalog.PGClassRow
		physical bool
	}
	classRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.RelationRelationId,
		Fork:   storage.MainFork,
	}

	// Pass 1: collect user table rows from pg_class.
	classRows, err := scanCatalogHeapRows(mgr, classRel, clog, "pg_class",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			// The PG-physical decoder first, as deleteCatalogRowsForOID
			// does: the goopg logical decoder reads a PG-physical row
			// whose oid has a 0x00 low byte (16384, the first user oid)
			// as its null-flag prefix and returns garbage without an
			// error, so a table a PG primary created vanished from a
			// goopg standby's catalog (M0149-0028a, the pg_attribute
			// twin is M0149-0010b).
			physicalRow := true
			row, err := catalog.DecodePGClassPhysicalRow(ht.Data)
			if err != nil {
				physicalRow = false
				row, err = catalog.DecodePGClassRow(ht.Data)
				if err != nil {
					return nil, false, err
				}
			}
			if physicalRow {
				// DecodePGClassPhysicalRow only covers the fixed-offset
				// prefix; reloptions (attnum 33) is a varlena column past
				// it, so re-decode the full PG18-canonical row with the
				// general PG-tuple decoder to recover it. A decode failure
				// here just leaves RelOptions empty (best-effort — the
				// fixed fields above already succeeded). M0119-0004.
				natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
				cols := executor.PGClassColumnsPG18()
				decoded := make(executor.Row, len(cols))
				if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr == nil {
					const reloptionsOrdinal = 32
					if reloptionsOrdinal < len(decoded) && !decoded[reloptionsOrdinal].IsNull() {
						row.RelOptions = decoded[reloptionsOrdinal].StringValue()
					}
					// reltype (attnum 4): the rowtype CreateTable reserved.
					// M0149-0001h1a34.
					if len(decoded) > 3 && !decoded[3].IsNull() {
						row.RelType = uint32(decoded[3].Int)
					}
					if len(decoded) > 4 && !decoded[4].IsNull() { // reloftype. P0-E26
						row.RelOfType = uint32(decoded[4].Int)
					}
					// relpartbound: a partition's bound, re-parsed into
					// PartitionBounds below. M0149-0061k.
					for i, c := range cols {
						if c.Name == "relpartbound" && i < len(decoded) && !decoded[i].IsNull() {
							row.RelPartBound = decoded[i].StringValue()
						}
						if c.Name == "reltoastrelid" && i < len(decoded) && !decoded[i].IsNull() {
							row.RelToastRelid = uint32(decoded[i].Int)
						}
					}
				}
			}
			// Dead versions too: WAL written before a rewrite names the
			// table by its old file, and logical decoding still reads it.
			if row.RelFileNode != 0 && row.RelFileNode != row.OID {
				cat.NoteRelfilenumber(heapDBOid, row.RelFileNode, row.OID)
				cat.NoteRelfilenumber(heapDBOid, catalog.ToastRelOID(row.RelFileNode), catalog.ToastRelOID(row.OID))
				cat.AdvanceNextOIDPast(row.RelFileNode)
			}
			// Legacy-layout rows require a locally-committed xmin
			// (requireCommittedXmin = !physicalRow); PG18-canonical rows
			// keep the basebackup pass-through.
			return recoveredPGClassRow{row: row, physical: physicalRow}, !physicalRow || committedOnly, nil
		})
	if err != nil {
		return fmt.Errorf("loadUserTablesFromHeap: %w", err)
	}
	toastFileNodes := map[uint32]uint32{}
	var userTableRows []recoveredPGClassRow
	for _, r := range classRows {
		rec := r.(recoveredPGClassRow)
		// 'f' (foreign table) joined this set in M0122-0015: its pg_class row
		// was previously skipped outright, so a foreign table vanished from the
		// catalog across a restart. reloadForeignTablesFromHeap re-attaches the
		// server name and options afterwards, from pg_foreign_table.
		// M0146-0039: a TEMP relation ('t') belonged to a backend that no
		// longer exists after a restart. PG never shows such a relation to
		// another session (its pg_temp_N namespace is private, and
		// RemoveTempRelations drops leftovers when the namespace is next
		// taken), so it is not reloaded — before this it came back as a
		// permanent public table holding the old rows.
		if rec.row.RelPersistence == "t" {
			continue
		}
		// 'p' (partitioned table, no storage) joined the set in M0149-0061k:
		// its row was skipped, so every partitioned table vanished across a
		// restart and its partitions came back as standalone tables.
		// loadPartitionsFromHeap restores the key and the partition links.
		// TOAST relations (relkind 't'): their relfilenodes, for the
		// tables whose pg_class row names a real one. M0149-0029c.
		if rec.row.RelKind == "t" {
			toastFileNodes[rec.row.OID] = rec.row.RelFileNode
		}
		if (rec.row.RelKind == "r" || rec.row.RelKind == "p" || rec.row.RelKind == "m" || rec.row.RelKind == "v" || rec.row.RelKind == "S" || rec.row.RelKind == "f") && rec.row.OID >= catalog.FirstUserOID {
			userTableRows = append(userTableRows, rec)
		}
	}
	if len(userTableRows) == 0 {
		return nil // no user tables in heap
	}

	// Pass 2: collect pg_attribute rows for user tables. The pg_attribute
	// scan never applies the committed-xmin branch (requireCommittedXmin
	// always false) — see the pg_class decode comment for the rationale.
	attrRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.AttributeRelationId,
		Fork:   storage.MainFork,
	}
	attrRows2, err := scanCatalogHeapRows(mgr, attrRel, clog, "pg_attribute",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			// PG-physical decoder first, as the executor's siblings
			// (deleteCatalogRowsForOID and its attribute twin) do: the
			// goopg logical decoder misreads a PG-physical row whose
			// attrelid's first byte is 0x00 as its null-flag prefix and
			// returns garbage without an error — a PG primary's column
			// then vanished from a goopg standby's catalog. M0149-0010b.
			row, err := catalog.DecodePGAttributePhysicalRow(ht.Data)
			if err != nil {
				row, err = catalog.DecodePGAttributeRow(ht.Data)
				if err != nil {
					return nil, false, err
				}
			} else if !row.AttIsDropped && row.AttRelID >= catalog.FirstUserOID && hasAttributeTail(ht) {
				if err := readAttributeTail(&row, ht); err != nil {
					slog.Warn("cannot read the nullable columns of pg_attribute; the column loses its options and rows older than it read NULL",
						"relation", row.AttRelID, "column", row.AttName, "err", err)
				}
			}
			return row, committedOnly, nil
		})
	if err != nil {
		return fmt.Errorf("loadUserTablesFromHeap: %w", err)
	}
	if len(attrRows2) == 0 {
		return nil // no attributes — can't reconstruct columns
	}
	attrByRelOID := map[uint32][]catalog.PGAttributeRow{}
	hasDropped := map[uint32]bool{}
	for _, r := range attrRows2 {
		row := r.(catalog.PGAttributeRow)
		if row.AttIsDropped && row.AttNum > 0 {
			hasDropped[row.AttRelID] = true
		}
		if !row.AttIsDropped && row.AttRelID >= catalog.FirstUserOID && row.AttNum > 0 {
			attrByRelOID[row.AttRelID] = append(attrByRelOID[row.AttRelID], row)
		}
	}

	// Pass 3: register each user table with its heap-recovered column definitions.
	for _, recovered := range userTableRows {
		tr := recovered.row
		attrRows := attrByRelOID[tr.OID]
		sort.Slice(attrRows, func(i, j int) bool {
			return attrRows[i].AttNum < attrRows[j].AttNum
		})
		// ALTER SEQUENCE ... RENAME of an earlier version wrote the rows of the
		// tables using the sequence a second time.
		attrRows = slices.CompactFunc(attrRows, func(a, b catalog.PGAttributeRow) bool { return a.AttNum == b.AttNum })

		cols := make([]catalog.Column, len(attrRows))
		for i, ar := range attrRows {
			colType, declared := columnTypeFromCatalog(cat, ar.AttTypID, int64(ar.AttTypMod))
			cols[i] = catalog.Column{
				Name:    ar.AttName,
				Type:    colType,
				NotNull: ar.AttNotNull,
				Ordinal: i,
				LoadedHasDef:   ar.AttHasDef,
				// B1.3b: attidentity round-trips through the heap (the
				// retired kind-65 IdentityKind marker's replacement).
				IdentityColumn: ar.AttIdentity != 0,
				IdentityAlways: ar.AttIdentity == 'a',
				// The expression follows from pg_attrdef
				// (loadColumnDefaultsFromHeap). M0149-0100.
				GeneratedAlways:  ar.AttGenerated != 0,
				GeneratedVirtual: ar.AttGenerated == 'v',
				// The domain, whose constraints INSERT and UPDATE check. P0-E25.
				DeclaredTypeName: declared,
				Collation:        columnCollation(cat, ar),
				StatTarget:       ar.StatTarget,
				Options:          optionsFromLiteral(ar.Options),
				FDWOptions:       optionsFromLiteral(ar.FDWOptions),
			}
			if ar.MissingVal != "" {
				if mv, ok := executor.MissingValueFromCatalog([]byte(ar.MissingVal), colType); ok {
					cols[i].MissingValue = mv
				} else {
					slog.Warn("attmissingval is not a one-element array of the column's type; rows older than the column read NULL",
						"relation", tr.RelName, "column", ar.AttName, "type", colType.Name)
				}
			}
		}

		schema := ""
		if tr.RelNamespace == catalog.PGCatalogNamespaceOID {
			schema = "pg_catalog"
		} else if recovered.physical && tr.RelNamespace == catalog.PublicNamespaceOID {
			schema = "public"
		} else if name := cat.SchemaNameForOID(tr.RelNamespace); name != "" {
			// M0110-0003: a user table created in a CREATE SCHEMA namespace
			// carries that schema's OID in relnamespace (written by
			// syncTableToCatalogHeap via namespaceOIDForSchema). The schema
			// registry was restored above (replaySchemaDDLRecords), so reverse-map
			// the OID back to the schema name to reload the table in its schema.
			schema = name
		}

		tbl := &catalog.Table{
			Schema:  schema,
			Name:    tr.RelName,
			Columns: cols,
			OID:     tr.OID,

			ForeignDroppedColumn: hasDropped[tr.OID],
			// M0125-0043: the sibling of the CREATE-TABLE site in
			// internal/executor/operators_ddl.go — this used to reload
			// `SmallDimension` from the literal relation names "region" /
			// "nation". The planner derives the property from the relation's
			// size now (internal/planner/small_dimension.go), so nothing is
			// restored here and a reloaded table gets the same answer as a
			// freshly created one.
			// IsMatView from relkind alone; View/ViewDef are restored afterward
			// by loadViewsFromHeap re-parsing the pg_rewrite _RETURN rule's
			// ev_action (B5 Slice C). matview IsPopulated defaults to populated on
			// reload (a documented deferral).
			IsMatView: tr.RelKind == "m",
			// B1.3b: sequences (relkind 'S') register as virtual sequence
			// relations; reloadSequencesFromHeap re-wires the SELECT-able
			// VirtualRows closure + the counter afterwards.
			IsSequence: tr.RelKind == "S",
			// A plain view (relkind='v') has no physical heap storage — mirror
			// catalog.InMemory.CreateView's Virtual=true. View/ViewDef are
			// restored afterward by loadViewsFromHeap (B5 Slice C, from the
			// pg_rewrite heap — the AST has no pg_class representation).
			Virtual: tr.RelKind == "v" || tr.RelKind == "S",
			// relpersistence 'u': an UNLOGGED table stays unlogged across a
			// restart. It came back permanent, so a FOR ALL TABLES
			// publication then published it (100_bugs.pl) and its pages
			// were WAL-logged. M0149-0073a.
			Unlogged: tr.RelPersistence == "u",
		}
		if tr.RelFileNode != 0 && tr.RelFileNode != tr.OID {
			tbl.RelFileNodeOID = tr.RelFileNode
		}
		// A partition's bound (relpartbound); its parent link is restored
		// from pg_inherits by loadPartitionsFromHeap. M0149-0061k.
		// LoadPartitionBounds reads the text when the partition keys are known.
		if tr.RelPartBound != "" {
			tbl.PartitionBounds = []catalog.PartitionBound{{Stored: tr.RelPartBound, ChildName: tr.RelName}}
		}
		// loadPartitionKeysFromHeap replaces this by the key.
		if tr.RelKind == "p" {
			executor.SetUnreadablePartitionKey(tbl)
		}
		// Restore pg_class.reltablespace (M0122-0007 tablespace-restart-
		// durability follow-up) — otherwise a CREATE/ALTER TABLE ... TABLESPACE
		// silently reverted to the database default across every restart.
		// RelTablespace is 0 (the correct default) for both a table that never
		// had a non-default tablespace and a legacy-format row predating this
		// field.
		tbl.Tablespace = tr.RelTablespace
		tbl.RelFrozenXID, tbl.RelMinMXID = storage.TransactionID(tr.RelFrozenXID), multixact.MultiXactId(tr.RelMinMXID)
		// Restore an explicit table access method (pg_class.relam): a
		// partitioned table's relam is only ever set explicitly, and a
		// storage relation's is explicit when it is not heap. M0110-0001d.
		switch tr.RelKind {
		case "p":
			tbl.AccessMethodOID = tr.RelAm
		case "r", "m":
			if tr.RelAm != catalog.HeapTableAMOID {
				tbl.AccessMethodOID = tr.RelAm
			}
		}
		// Restore matview populated state from pg_class.relispopulated (02e item
		// A). Only the physical decoder reads byte 129; the legacy path leaves it
		// Go-zero false, so guard on `physical` to never demote a matview. For a
		// non-matview IsPopulated is unused, so the physical-only assignment is
		// harmless there.
		if recovered.physical && tbl.IsMatView {
			tbl.IsPopulated = tr.RelIsPopulated
		}
		// Restore pg_class.relreplident: it fell back to DEFAULT at every
		// restart, so UPDATE and DELETE on a published table without a
		// primary key were refused. Only relations that can have a replica
		// identity (ATExecReplicaIdentity's targets). M0149-0080h.
		if recovered.physical && (tr.RelKind == "r" || tr.RelKind == "p" || tr.RelKind == "m") {
			switch tr.RelReplIdent {
			case "d", "f", "n", "i":
				tbl.ReplicaIdentity = tr.RelReplIdent
			}
		}
		// Restore the row security flags; the apply worker refuses tables by
		// them (applyworker_privilege.go). M0149-0122.
		if recovered.physical && (tr.RelKind == "r" || tr.RelKind == "p") {
			tbl.RowSecurity, tbl.ForceRowSecurity = tr.RelRowSecurity, tr.RelForceRowSecurity
		}
		// Restore pg_class.relowner: every relation came back owned by the
		// bootstrap superuser, so its owner lost access to it at each
		// restart. M0146-0162.
		if recovered.physical {
			tbl.Owner = tr.RelOwner
		}
		// Restore storage parameters (fillfactor, autovacuum_*, and for
		// views security_barrier/security_invoker/check_option) from the
		// heap-persisted reloptions column — otherwise they silently
		// reverted to defaults across every restart. M0119-0004.
		if tr.RelOptions != "" {
			catalog.ApplyTableReloptions(tbl, tr.RelOptions)
		}
		// A real TOAST relation named by the row (a PG-origin table on a
		// goopg standby) replaces the synthetic parent+offset identity, so
		// detoasting and pg_class read PG's TOAST file. M0149-0029c.
		if tr.RelToastRelid != 0 && tr.RelToastRelid != catalog.ToastRelOID(tr.OID) {
			tbl.PGToastRelOID = tr.RelToastRelid
			tbl.PGToastRelFileNode = toastFileNodes[tr.RelToastRelid]
		}
		tbl.OfTypeOID = tr.RelOfType
		if tr.RelType >= catalog.FirstUserOID {
			tbl.RowTypeOID = tr.RelType
			cat.AdvanceNextOIDPast(tr.RelType)
		}
		// A running standby's refresh: a table it already knows keeps its
		// entry (registration is idempotent), but a replayed relfilenode
		// change — VACUUM FULL, CLUSTER or TRUNCATE on the primary swapped
		// its files — must reach it, or the standby keeps reading the old,
		// removed file. M0149-0029g.
		if committedOnly && recovered.physical && tr.RelFileNode != 0 {
			var known *catalog.Table
			toastFile := toastFileNodes[tr.RelToastRelid]
			if nsDBOid != 0 {
				known = cat.SetRelFileNodeDuringRecovery(tr.OID, tr.RelFileNode, tr.RelToastRelid, toastFile, nsDBOid)
			} else {
				known = cat.SetRelFileNodeDuringRecovery(tr.OID, tr.RelFileNode, tr.RelToastRelid, toastFile)
			}
			if known != nil {
				registerPGToastOverride(cat, known)
				continue
			}
		}
		if nsDBOid != 0 {
			// Distinct-dbOid database (follow-up 39): register into the
			// database's own namespace and stamp DBOid so the table's data
			// files keep routing to base/<dbOid>/<relOid> after the reload
			// (catalog.InMemory.RelFileNode routes by Table.DBOid).
			tbl.DBOid = nsDBOid
			if err := cat.TryRegisterUserTable(tbl, nsDBOid); err != nil {
				return fmt.Errorf("loadUserTablesFromHeap: register %q (db %d): %w", tr.RelName, nsDBOid, err)
			}
			registerPGToastOverride(cat, tbl)
			continue
		}
		if err := cat.TryRegisterUserTable(tbl); err != nil {
			return fmt.Errorf("loadUserTablesFromHeap: register %q: %w", tr.RelName, err)
		}
		registerPGToastOverride(cat, tbl)
	}
	return nil
}

// registerPGToastOverride points the executor's TOAST storage for tbl at the
// real TOAST relation its pg_class row names, when it has one. M0149-0029c.
func registerPGToastOverride(cat *catalog.InMemory, tbl *catalog.Table) {
	if tbl.PGToastRelOID == 0 {
		return
	}
	executor.RegisterToastRelOverride(cat.RelFileNode(tbl), tbl.ToastFileOID())
}

func detectCatalogDBOID(dataDir string) uint32 {
	const postgresDatabaseOID = 1262
	path := filepath.Join(dataDir, "global", fmt.Sprint(postgresDatabaseOID))
	data, err := os.ReadFile(path)
	if err != nil {
		return catalog.DefaultDBOid
	}
	for off := 0; off+storage.BlockSize <= len(data); off += storage.BlockSize {
		page := storage.Page(data[off : off+storage.BlockSize])
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			continue
		}
		for slot := uint16(1); slot <= uint16(count); slot++ {
			ht, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue
			}
			if ht.Header.Xmin == storage.InvalidTransactionID {
				continue
			}
			if ht.Header.Xmax != storage.InvalidTransactionID {
				continue
			}
			dbOid, name, err := decodePGDatabasePhysicalRow(ht.Data)
			if err != nil {
				continue
			}
			if name == "postgres" {
				return dbOid
			}
		}
	}
	return catalog.DefaultDBOid
}

func decodePGDatabasePhysicalRow(data []byte) (uint32, string, error) {
	const (
		pgNameDataLen    = 64
		pgDatabaseMinLen = 4 + pgNameDataLen
	)
	if len(data) < pgDatabaseMinLen {
		return 0, "", fmt.Errorf("pg_database physical row too short: len=%d", len(data))
	}
	nameBytes := data[4 : 4+pgNameDataLen]
	end := bytes.IndexByte(nameBytes, 0)
	if end < 0 {
		end = len(nameBytes)
	}
	name := string(nameBytes[:end])
	if name == "" {
		return 0, "", fmt.Errorf("pg_database.datname: empty")
	}
	return binary.LittleEndian.Uint32(data[0:4]), name, nil
}

// SaveCatalog persists catalog metadata needed to survive a restart.
// The catalog schema is durably stored in the pg_class/pg_attribute heap
// relfiles by syncTableToCatalogHeap on every DDL; this call only updates
// pg_control's nextOid so the OID counter is not re-used after a restart.
func (r *Runtime) SaveCatalog() error {
	if r == nil || r.Catalog == nil || r.DataDir == "" || r.immediateShutdown {
		return nil
	}
	cat, ok := r.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	nextOid := cat.NextOID()
	if werr := control.UpdateControlFile(r.DataDir, func(cd *control.ControlFileData) {
		if nextOid > cd.CheckPointCopyNextOid {
			cd.CheckPointCopyNextOid = nextOid
		}
	}); werr != nil {
		slog.Warn("SaveCatalog: pg_control nextOid update failed", "err", werr)
	}
	return nil
}

func (r *Runtime) recoveryOwnsForks() bool {
	return r.replayWritesForks != nil && r.replayWritesForks.Load()
}

// ReloadForkMaps reads the visibility and free space maps again at the end of a
// recovery that ran with the server up: replay kept the forks up to date, and
// from now on a change that the maps do not know would not reach them (a
// database copied by CREATE DATABASE, for example).
func (r *Runtime) ReloadForkMaps() error {
	if r.VM == nil || r.FSM == nil || r.StorageMgr == nil {
		return nil
	}
	if err := r.VM.VMLoadForks(r.DataDir, r.StorageMgr.ChecksumsEnabled()); err != nil {
		return err
	}
	if err := r.FSM.FSMLoadForks(r.DataDir); err != nil {
		return err
	}
	if r.replayWritesForks != nil {
		r.replayWritesForks.Store(false)
	}
	return nil
}

// SaveVM writes the changed visibility-map forks, for a server that has no
// shutdown checkpoint to do it. After an immediate stop replay brings the forks
// of the last checkpoint up to date.
func (r *Runtime) SaveVM() error {
	if r == nil || r.VM == nil || r.immediateShutdown || r.recoveryOwnsForks() {
		return nil
	}
	return r.VM.VMSaveForks(r.DataDir)
}

// SaveFSM is SaveVM for the free space map.
func (r *Runtime) SaveFSM() error {
	if r == nil || r.FSM == nil || r.immediateShutdown || r.recoveryOwnsForks() {
		return nil
	}
	return r.FSM.FSMSaveForks(r.DataDir)
}

// frozenIDsFeature says that the horizons in pg_class and pg_database are right.
const frozenIDsFeature = "frozen-ids"

// oldestNeededXID is the oldest transaction whose status can be asked for, or
// InvalidTransactionID if that is not known.
func oldestNeededXID(pool *storage.Pool, mgr *transam.Manager, mxs *multixact.Store) (storage.TransactionID, error) {
	all, ok, err := executor.OldestFrozenIDs(pool, mgr, mxs)
	if err != nil || !ok {
		return storage.InvalidTransactionID, err
	}
	horizon := all.XID
	if x := mgr.OldestXmin(); storage.XIDPrecedes(x, horizon) {
		horizon = x
	}
	return horizon, nil
}

// multiXactTruncator returns what truncates pg_multixact at a checkpoint. A
// transaction may have read a MultiXactId from a row just before VACUUM removed
// it there, so it lets those that run when it sees a horizon end first.
func multiXactTruncator(pool *storage.Pool, mgr *transam.Manager, mxs *multixact.Store) func() error {
	var before transam.Running
	var agreed executor.ClusterFrozenIDs
	return func() error {
		all, ok, err := executor.OldestFrozenIDs(pool, mgr, mxs)
		if err != nil || !ok {
			return err
		}
		if before == nil && multixact.Precedes(mxs.Counters().Oldest, all.Multi) {
			agreed, before = all, mgr.RunningNow()
		}
		if before == nil || !before.Ended() {
			return nil
		}
		before = nil
		return mxs.Truncate(agreed.Multi, agreed.MultiDatabase)
	}
}

// xidHooksOwner is the commit log behind storage.XidCommitted and
// storage.XidAborted: that of the cluster opened last in this process.
var xidHooksOwner atomic.Pointer[transam.CLog]

// Close releases the runtime's storage handles. Safe to call
// multiple times — subsequent calls are no-ops.
func (r *Runtime) Close() error {
	if r == nil || r.Pool == nil && r.StorageMgr == nil {
		return nil
	}
	// M0089-0002: synchronous final checkpoint while all
	// background goroutines + the buffer pool are still attached.
	// This is the load-bearing durability boundary: by the time
	// Runtime.Close is called from main.go's defer, server.Run has
	// already returned, all client connections are gone, and all
	// in-flight transactions have committed/aborted. Any dirty
	// pages remaining in the buffer pool reflect either (a) commits
	// that landed AFTER the M0089-0003 OnStop checkpoint completed
	// (the OnStop runCancel is asynchronous — workers can keep
	// inserting until they observe the cancel), or (b) heap pages
	// that the bgwriter never had time to flush.
	//
	// Without this checkpoint:
	//  - Pool.Close calls FlushAll which pwrites dirty slots but
	//    does NOT fsync the data files (M0089-0001's SyncAll is
	//    wired into Checkpointer.runCheckpoint, not into Pool.Close).
	//  - main.go persists FSM/VM state to disk AFTER all this,
	//    capturing in-memory block references for pages whose
	//    content lives only in the OS page cache. A subsequent
	//    open finds the FSM pointing at blocks the heap file is
	//    too short to contain — surfacing as `ERROR: short read
	//    at block` on the next workload.
	//
	// Errors here are logged but do not abort Close — file handles
	// must still be released so the process can exit cleanly.
	if r.Checkpointer != nil && r.immediateShutdown {
		// Immediate shutdown (`goopg stop -mode immediate`): skip the
		// final checkpoint entirely so pg_control's State stays at
		// DB_IN_PRODUCTION — which Open's own startup stamp
		// (stampInProduction, M0131-S17) is what establishes. Before
		// that stamp existed this comment asserted a postcondition the
		// code did not have: on a cluster younger than
		// checkpoint_timeout that never crossed max_wal_size, no
		// checkpoint had ever run and the byte was still initdb's
		// DB_SHUTDOWNED. External tools (pg_resetwal/pg_rewind/
		// pg_controldata) then see an unclean cluster that needs
		// recovery, and goopg's own next start replays WAL. Mirrors
		// upstream's immediate (SIGQUIT) shutdown. (M0110-0004 / RW-002 b.)
		slog.Default().Info("immediate shutdown: skipping final checkpoint",
			"note", "pg_control state left as it was; recovery on next start")
	} else if r.Checkpointer != nil && r.shutdownCheckpointDone {
		executor.WritePgStatFile(r.DataDir)
	} else if r.Checkpointer != nil {
		// Use the shutdown variant so pg_control's State lands on
		// DB_SHUTDOWNED — this is the final durable checkpoint of a clean
		// shutdown, after which no further WAL is written. External tools
		// (pg_resetwal/pg_rewind/pg_controldata) read this byte to decide
		// whether the cluster needs recovery (M0110-0004 / RW-002). The
		// earlier OnStop checkpoint deliberately stays DB_IN_PRODUCTION so
		// a crash in the OnStop→Close window is still flagged as unclean.
		r.WriteSequenceCounters()
		if err := r.Checkpointer.CheckpointShutdown(); err != nil {
			slog.Default().Warn(
				"final shutdown checkpoint failed",
				"err", err,
				"note", "data files may not be fully durable on disk",
			)
		}
		// M0149-0007: after the shutdown checkpoint the checkpointer writes
		// the cumulative statistics (pgstat_before_server_shutdown →
		// pgstat_write_statsfile).
		executor.WritePgStatFile(r.DataDir)
	}
	// Stop the background page-writer before draining the pool (M0048-0003).
	if r.bgwriter != nil {
		r.bgwriter.Stop()
		r.bgwriter = nil
	}
	// The hooks are process-wide: left installed, they would judge the next
	// cluster's transactions by this one's commit log. P0-E15.
	if r.TxnMgr != nil && xidHooksOwner.CompareAndSwap(r.TxnMgr.CLog(), nil) {
		storage.XidCommitted, storage.XidAborted = nil, nil
	}
	// Stop the background WAL writer loop before draining the pool so the
	// loop can't issue FlushUpTo calls that race with the final WAL close.
	if r.walwriterStop != nil {
		close(r.walwriterStop)
		r.walwriterStop = nil
	}
	var firstErr error
	if r.Pool != nil {
		if err := r.Pool.Close(); err != nil {
			firstErr = err
		}
		r.Pool = nil
	}
	if r.WAL != nil {
		if err := r.WAL.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		r.WAL = nil
	}
	if r.StorageMgr != nil {
		if err := r.StorageMgr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		r.StorageMgr = nil
	}
	if r.AIO != nil {
		// Close after the storage manager so any AIO handles
		// the manager held drain cleanly. The engine's own
		// Close is idempotent and waits for worker goroutines
		// to join before returning.
		if err := r.AIO.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		r.AIO = nil
	}
	return firstErr
}

// verifyInitialized fails fast when the target directory is missing
// or wasn't laid out by goopg init. The check is intentionally
// shallow — we look for PG_VERSION and an exact match of the
// catalog version we shipped — so that an operator hasn't pointed
// the server at someone else's data directory by accident.
func verifyInitialized(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("goopg: data directory %q does not exist (run 'goopg init -D %s' first)", dir, dir)
		}
		return fmt.Errorf("goopg: stat %q: %w", dir, err)
	}
	if !st.IsDir() {
		return fmt.Errorf("goopg: %q is not a directory", dir)
	}
	pv, err := os.ReadFile(filepath.Join(dir, "PG_VERSION"))
	if err != nil {
		return fmt.Errorf("goopg: %q is not initialized (run 'goopg init -D %s' first)", dir, dir)
	}
	got := strings.TrimSpace(string(pv))
	if got != CatalogVersion {
		return fmt.Errorf("goopg: data directory catalog version %q does not match this binary (%q)", got, CatalogVersion)
	}
	return nil
}

// loadUserIndexesFromHeap recovers user-defined index catalog entries from the
// pg_index heap table (OID 2610). Called after loadUserTablesFromHeap so the
// owning tables are already registered (M0113).
//
// For each index found in pg_class (relkind='i', OID >= FirstUserOID), a
// matching pg_index row is sought to obtain indrelid and indkey (the column
// attnum vector). Column names are resolved via the already-loaded pg_attribute
// data for the parent table.
//
// Non-fatal: if pg_index is absent or malformed, this function returns an error
// and the caller falls back to WAL-replay-based index recovery.
func loadUserIndexesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	// The main pass keeps its historical asymmetry: it READS base/<cat.DBOID()>
	// (which detects as 5/"postgres" on any modern data dir, and receives the
	// default namespace's rows through mirrorTouchedCatalogsToPostgresDB) while
	// REGISTERING into the DefaultDBOid namespace, where the default database's
	// tables live.
	if err := loadUserIndexesFromHeapForDB(mgr, cat, clog, cat.DBOID(), catalog.DefaultDBOid); err != nil {
		return err
	}
	// M0127-P5.6-f-pre: every OTHER database's indexes reload from its own
	// base/<dbOid>/1259|2610 pair — the same per-DB sweep (and the same skip
	// set) as Open's loadUserTablesFromHeapForDB loop and
	// loadStatisticsFromHeap's, both of which must already have run so the
	// owning tables and their OIDs resolve.
	//
	// Without this pass an index created on a distinct-dbOid database was
	// durable NOWHERE: B5 Slice A retired RecordKindCreateIndex(20)/
	// DropIndex(21) on the premise that this heap reload replaced them, but
	// the reload only ever scanned one database. The TPC-H bench cluster is
	// the measured casualty — all 16 HammerDB-created indexes on db `tpch`
	// (including the composite `partsupp_pk` that PG's own Q9 plan turns on)
	// were absent from the catalog after its first restart.
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadUserIndexesFromHeapForDB(mgr, cat, clog, dbOid, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadUserIndexesFromHeapForDB is loadUserIndexesFromHeap restricted to ONE
// database's catalog heaps, with the same two-OID split
// loadUserTablesFromHeapForDB uses: `heapDBOid` picks the base/<dbOid>
// directory the pg_class / pg_index pages are read from, `nsDBOid` the catalog
// namespace the owning table is resolved in and the recovered index is
// registered into. They differ only on the main pass — see its call site.
func loadUserIndexesFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32) error {
	// --- Pass 1: collect index rows from pg_class ---
	classRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.RelationRelationId,
		Fork:   storage.MainFork,
	}
	nClassBlocks, err := mgr.NBlocks(classRel)
	if err != nil || nClassBlocks == 0 {
		return nil
	}

	page := make(storage.Page, storage.BlockSize)

	type indexClassRow struct {
		oid        uint32
		name       string
		nsp        uint32
		relOptions string
		tablespace uint32
		filenode   uint32 // pg_class.relfilenode (M0095-0004n2b)
		method     string
	}
	var indexRows []indexClassRow

	for blk := storage.BlockNumber(0); blk < nClassBlocks; blk++ {
		if err := mgr.ReadBlock(classRel, blk, page); err != nil {
			continue
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			continue
		}
		for slot := uint16(1); slot <= uint16(count); slot++ {
			ht, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue
			}
			// P0-E5/B0.2: catalogRowLive is the single source of truth for
			// xmax/xmin liveness (an inline "any non-zero xmax = dead" copy
			// here had the same bug scanCatalogHeapRows's own pre-filter did
			// — see catalog_heap_reload.go).
			if !catalogRowLive(clog, ht, false) {
				continue
			}
			row, err := catalog.DecodePGClassPhysicalRow(ht.Data)
			if err != nil {
				continue
			}
			// M0146-0039: an index on a leftover TEMP table goes with it.
			if (row.RelKind == "i" || row.RelKind == "I") && row.RelPersistence != "t" && row.OID >= catalog.FirstUserOID {
				// reloptions (attnum 33) is a varlena column past the fixed-offset
				// prefix DecodePGClassPhysicalRow decodes, same gap
				// loadUserTablesFromHeap works around for tables/views — re-decode
				// the full PG18-canonical row with the general PG-tuple decoder to
				// recover an index's fillfactor/fastupdate/etc. (M0119-0004
				// index-reloptions follow-up). Best-effort: a decode failure here
				// just leaves relOptions empty.
				relOptions := ""
				natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
				cols := executor.PGClassColumnsPG18()
				decoded := make(executor.Row, len(cols))
				if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr == nil {
					const reloptionsOrdinal = 32
					if reloptionsOrdinal < len(decoded) && !decoded[reloptionsOrdinal].IsNull() {
						relOptions = decoded[reloptionsOrdinal].StringValue()
					}
				}
				// goopg has no data in indexes of these methods; as a btree the
				// planner would read them. (Its hash indexes are btrees.)
				method := "btree"
				if m, ok := catalog.AccessMethodNameByOID(row.RelAm); ok && m != "hash" && m != "heap" {
					method = m
				}
				indexRows = append(indexRows, indexClassRow{method: method, oid: row.OID, name: row.RelName, nsp: row.RelNamespace, relOptions: relOptions, tablespace: row.RelTablespace, filenode: row.RelFileNode})
			}
		}
	}
	if len(indexRows) == 0 {
		return nil
	}

	// --- Pass 2: scan pg_index for matching rows ---
	pgIndexRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.IndexRelationId,
		Fork:   storage.MainFork,
	}
	nIndexBlocks, err := mgr.NBlocks(pgIndexRel)
	if err != nil || nIndexBlocks == 0 {
		return nil
	}

	type recoveredIndex struct {
		indexRelid       uint32
		indRelid         uint32
		indKey           []int16
		indNKeyAtts      int16
		indCollation     []uint32
		indClass         []uint32
		indOption        []int16
		isUnique         bool
		isPrimary        bool
		isReplIdent      bool
		isClustered      bool
		nullsNotDistinct bool
		hasPred          bool
		predText         string
		exprsText        string
		isValid          bool
		isReady          bool
		checkXmin        storage.TransactionID
	}
	byIndexRelid := make(map[uint32]recoveredIndex, len(indexRows))

	for blk := storage.BlockNumber(0); blk < nIndexBlocks; blk++ {
		if err := mgr.ReadBlock(pgIndexRel, blk, page); err != nil {
			continue
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			continue
		}
		for slot := uint16(1); slot <= uint16(count); slot++ {
			ht, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue
			}
			// P0-E5/B0.2: see the pg_class scan above — same fix.
			if !catalogRowLive(clog, ht, false) {
				continue
			}
			row, err := catalog.DecodePGIndexPhysicalRow(ht.Data, ht.Bitmap)
			if err != nil {
				continue
			}
			if row.IndexRelid >= catalog.FirstUserOID {
				byIndexRelid[row.IndexRelid] = recoveredIndex{
					indexRelid:       row.IndexRelid,
					indRelid:         row.IndRelid,
					indKey:           row.IndKey,
					indNKeyAtts:      row.IndNKeyAtts,
					indCollation:     row.IndCollation,
					indClass:         row.IndClass,
					indOption:        row.IndOption,
					isUnique:         row.IndIsUnique,
					isPrimary:        row.IndIsPrimary,
					isReplIdent:      row.IndIsReplIdent,
					isClustered:      row.IndIsClustered,
					nullsNotDistinct: row.IndNullsNotDistinct,
					hasPred:          row.IndHasPred,
					predText:         row.IndPred,
					exprsText:        row.IndExprs,
					isValid:          row.IndIsValid,
					isReady:          row.IndIsReady,
				}
				if row.IndCheckXmin {
					r := byIndexRelid[row.IndexRelid]
					r.checkXmin = ht.Header.Xmin
					byIndexRelid[row.IndexRelid] = r
				}
			}
		}
	}

	// An earlier version did not load the indexes of partitioned tables, so
	// that one could be created again. Of two with one name the newer counts.
	type indexName struct {
		nsp  uint32
		name string
	}
	newest := map[indexName]uint32{}
	usable := func(ir indexClassRow) bool {
		row, ok := byIndexRelid[ir.oid]
		if ok {
			_, ok = cat.LookupTableByOID(row.indRelid, nsDBOid)
		}
		return ok
	}
	for _, ir := range indexRows {
		if n := (indexName{ir.nsp, ir.name}); usable(ir) {
			newest[n] = max(newest[n], ir.oid)
		}
	}
	indexRows = slices.DeleteFunc(indexRows, func(ir indexClassRow) bool {
		newer := newest[indexName{ir.nsp, ir.name}]
		if !usable(ir) || ir.oid == newer {
			return false
		}
		cat.SupersedeIndex(newer, ir.oid)
		return true
	})

	// --- Pass 3: for each index row, resolve column names and register ---
	emptied := map[*catalog.Table]bool{}
	var misplaced []indexClassRow
	var damaged []indexClassRow
	conKeys, err := constraintIndexKeys(mgr, clog, heapDBOid)
	if err != nil {
		return err
	}
	defer func() {
		var names []string
		for _, ir := range misplaced {
			if idx, ok := cat.LookupIndexByOID(ir.oid, nsDBOid); ok {
				idx.OutdatedRow = true
				executor.CheckIndexOrder(mgr, cat, idx)
				names = append(names, idx.Schema+"."+idx.Name)
			}
		}
		if len(names) > 0 {
			slog.Warn("an earlier version of the server recorded a wrong collation for indexes on serial columns; run REINDEX INDEX on each. Until then the first use of such an index reads all of it", "indexes", strings.Join(names, " "))
		}
		for _, ir := range damaged {
			row := byIndexRelid[ir.oid]
			tbl, _ := cat.LookupTableByOID(row.indRelid, nsDBOid)
			if slices.ContainsFunc(cat.IndexesOnTable(tbl, nsDBOid), func(i *catalog.Index) bool { return i.Name == ir.name }) {
				continue // created again since
			}
			columns, _ := fkColumnNames(tbl, conKeys[ir.oid])
			slog.Warn("an index is not used because an earlier DROP COLUMN left it on the wrong columns; look for duplicate keys and create it again",
				"index", ir.name, "table", tbl.Schema+"."+tbl.Name, "primary", row.isPrimary, "unique", row.isUnique, "columns", strings.Join(columns, ", "))
		}
		for tbl := range emptied {
			for _, idx := range cat.IndexesOnTable(tbl, nsDBOid) {
				idx.Invalid = true
			}
			slog.Warn("the indexes of a table are not used because a column type was changed without rebuilding them; repair them with REINDEX TABLE", "table", tbl.Schema+"."+tbl.Name)
		}
	}()
	for _, ir := range indexRows {
		pgIdx, ok := byIndexRelid[ir.oid]
		if !ok {
			// No pg_index row yet — this cluster predates M0113; WAL fallback handles it.
			continue
		}
		tbl, ok := cat.LookupTableByOID(pgIdx.indRelid, nsDBOid)
		if !ok {
			continue
		}
		// Map attnum → column name, carrying each key column's ASC/DESC +
		// NULLS FIRST/LAST ordering (indoption, M0122-0006) along in lockstep
		// so a filtered-out attnum doesn't desynchronize the two slices.
		// indKey holds key columns first, then INCLUDE columns
		// (indNKeyAtts splits the two — M0122-0006 follow-up 2 of 2); indoption
		// only covers the key-column prefix, matching real PG.
		nKeyAtts := int(pgIdx.indNKeyAtts)
		if nKeyAtts < 0 || nKeyAtts > len(pgIdx.indKey) {
			nKeyAtts = len(pgIdx.indKey)
		}
		if !indexKeyFits(tbl, pgIdx.indKey, nKeyAtts, pgIdx.isPrimary, conKeys[ir.oid]) {
			// DROP COLUMN of an earlier version left the old column numbers in
			// the row. Under any guess at the columns the index would refuse
			// good rows, so it is as if it had been dropped.
			damaged = append(damaged, ir)
			continue
		}
		colNames := make([]string, 0, nKeyAtts)
		colDescending := make([]bool, 0, nKeyAtts)
		colNullsFirst := make([]bool, 0, nKeyAtts)
		// ColOpClasses/ColCollations: reverse-resolve each key column's
		// decoded indclass/indcollation OID back to a name string via the
		// same catalog.Catalog resolvers the live pg_index VirtualRows
		// renderer and buildUserPGIndexRow's write side share (M0122-0006
		// follow-up 3 — previously always nil here, so a checkpointed
		// restart silently reverted every index's opclass/collation to the
		// column type's plain default).
		methodOID := catalog.AccessMethodOIDByName(ir.method)
		colOpClasses := make([]string, 0, nKeyAtts)
		colCollations := make([]string, 0, nKeyAtts)
		// indkey 0 marks an expression key whose expression is the next
		// entry of indexprs (as in PG's RelationGetIndexExpressions). Before
		// M0148-0001c3a8 these were skipped, so a restart dropped an
		// all-expression index and rebuilt (a, abs(b), c) as (a, c).
		var exprKeys []executor.IndexExprKey
		if strings.HasPrefix(pgIdx.exprsText, "({") && !catalog.ExpressionIndexTupleKeys() {
			// PostgreSQL's index in a cluster that an earlier version opened:
			// goopg would write keys in its own format into it.
			slog.Warn("an index of a PostgreSQL server is neither used nor kept up to date; create it again", "index", ir.name, "table", tbl.QualifiedName())
			continue
		}
		if pgIdx.exprsText != "" {
			ek, err := executor.ParseIndexExprsText(pgIdx.exprsText, tbl)
			if err != nil {
				slog.Warn("index expressions not restored", "index", ir.name, "indexprs", pgIdx.exprsText, "err", err)
				continue
			}
			exprKeys = ek
		}
		var colExprs []*parser.Expr
		var colExprStrings []string
		nextExpr := 0
		exprsBad := false
		for i, attnum := range pgIdx.indKey[:nKeyAtts] {
			var col catalog.Column
			var exprKey *executor.IndexExprKey
			if attnum == 0 {
				if nextExpr >= len(exprKeys) {
					exprsBad = true
					break
				}
				exprKey = &exprKeys[nextExpr]
				nextExpr++
				col = catalog.Column{Type: catalog.Type{Name: exprKey.TypeName}}
			} else if attnum < 0 || int(attnum) > len(tbl.Columns) {
				continue
			} else {
				col = tbl.Columns[attnum-1]
			}
			if exprKey != nil || colExprs != nil {
				for len(colExprs) < len(colNames) {
					colExprs = append(colExprs, nil)
					colExprStrings = append(colExprStrings, "")
				}
				if exprKey != nil {
					colExprs = append(colExprs, exprKey.Expr)
					colExprStrings = append(colExprStrings, exprKey.Text)
				} else {
					colExprs = append(colExprs, nil)
					colExprStrings = append(colExprStrings, "")
				}
			}
			colNames = append(colNames, col.Name)
			var opt int16
			if i < len(pgIdx.indOption) {
				opt = pgIdx.indOption[i]
			}
			colDescending = append(colDescending, opt&0x0001 != 0)
			colNullsFirst = append(colNullsFirst, opt&0x0002 != 0)
			var classOID, collOID uint32
			if i < len(pgIdx.indClass) {
				classOID = pgIdx.indClass[i]
			}
			if i < len(pgIdx.indCollation) {
				collOID = pgIdx.indCollation[i]
			}
			// ALTER COLUMN TYPE of an earlier version left the old type's
			// class in the row, and all indexes of the table empty.
			if exprKey == nil && ir.method == "btree" && !catalog.OpclassAcceptsType(classOID, col.Type.Name) {
				emptied[tbl] = true
				classOID = 0
			}
			colOpClasses = append(colOpClasses, cat.ResolveIndexColumnOpclassName(classOID, col.Type.Name, methodOID))
			// M0130-S11.6: indcollation is no longer "nonzero iff explicit
			// COLLATE" — it now carries the key column's own collation for
			// every collatable key, because a real PG 18.3 cannot compare an
			// index key without it (42P22). So an OID that merely repeats the
			// column's collation is NOT an explicit clause and must reverse-
			// resolve to "", or a checkpointed restart would invent a
			// `COLLATE "default"` that pg_get_indexdef/\d/pg_dump then print.
			// That is upstream's own test in pg_get_indexdef_worker
			// (ruleutils.c): print COLLATE only when indcollation differs from
			// the column's collation.
			collName := ""
			if exprKey != nil {
				collName = cat.ResolveIndexColumnCollationName(collOID)
				if collOID == 100 {
					collName = "" // the expression's own collation, not a COLLATE clause
				}
			} else if own := executor.IndexKeyColumnCollationOID(cat, tbl, col.Name); collOID != 0 && own == 0 {
				// Written by an earlier version for a serial column. It
				// searched the index with a text comparison after a restart.
				if n := len(misplaced); ir.method == "btree" && (n == 0 || misplaced[n-1].oid != ir.oid) {
					misplaced = append(misplaced, ir)
				}
			} else if collOID != own && collOID != 0 {
				collName = cat.ResolveIndexColumnCollationName(collOID)
			}
			colCollations = append(colCollations, collName)
		}
		if exprsBad || nextExpr != len(exprKeys) {
			slog.Warn("index expressions do not match indkey", "index", ir.name, "indexprs", pgIdx.exprsText)
			continue
		}
		for len(colExprs) > 0 && len(colExprs) < len(colNames) {
			colExprs = append(colExprs, nil)
			colExprStrings = append(colExprStrings, "")
		}
		if len(colNames) == 0 {
			continue
		}
		var includeColNames []string
		for _, attnum := range pgIdx.indKey[nKeyAtts:] {
			if attnum <= 0 || int(attnum) > len(tbl.Columns) {
				continue
			}
			includeColNames = append(includeColNames, tbl.Columns[attnum-1].Name)
		}
		schema := ""
		if ir.nsp == catalog.PGCatalogNamespaceOID {
			schema = "pg_catalog"
		} else if ir.nsp == catalog.PublicNamespaceOID {
			schema = "public"
		} else if name := cat.SchemaNameForOID(ir.nsp); name != "" {
			// M0110-0003: reverse-map a user schema's namespace OID (sibling of
			// the loadUserTablesFromHeap path) so a user-schema index reloads in
			// its schema.
			schema = name
		}
		// ColOpClasses/ColCollations are now reverse-resolved above from the
		// heap-decoded indclass/indcollation OIDs (M0122-0006 follow-up 3).
		// Fillfactor/DeduplicateItems are restored via the separate
		// ApplyIndexReloptions call just below (reads pg_class.reloptions
		// text), not through this call.
		cat.RegisterIndexDuringRecoveryForDB(nsDBOid, schema, ir.name, pgIdx.indRelid, colNames, pgIdx.isUnique, ir.method, pgIdx.isPrimary, ir.oid, colDescending, colNullsFirst, pgIdx.hasPred, pgIdx.predText, includeColNames, colOpClasses, colCollations, 0, nil, pgIdx.nullsNotDistinct, ir.tablespace)
		if !pgIdx.isValid || !pgIdx.isReady {
			// indisvalid / indisready survive the restart (M0148-0001c3a8a).
			if idx, ok := cat.LookupIndexByOID(ir.oid, nsDBOid); ok {
				idx.Invalid = !pgIdx.isValid
				idx.NotReady = !pgIdx.isReady
			}
		}
		if idx, ok := cat.LookupIndexByOID(ir.oid, nsDBOid); ok {
			if xid := pgIdx.checkXmin; xid != storage.InvalidTransactionID {
				idx.CheckXmin = xid
				if xid >= storage.FirstNormalTransactionID {
					cat.HoldIndexUntil(xid)
				}
			}
			executor.SetStoredIndexExprs(idx, tbl, pgIdx.exprsText, pgIdx.predText)
		}
		if colExprs != nil {
			if idx, ok := cat.LookupIndexByOID(ir.oid, nsDBOid); ok && idx.ColExprs == nil {
				idx.ColExprs = colExprs
				idx.ColExprStrings = colExprStrings
			}
		}
		// Restore fillfactor/deduplicate_items/fastupdate/gin_pending_list_limit/
		// pages_per_range/autosummarize from the heap-persisted pg_class row —
		// without this they silently revert to defaults across every restart
		// (M0119-0004 index-reloptions follow-up, sibling of loadUserTablesFromHeap's
		// catalog.ApplyTableReloptions call for tables/views).
		if newIdx, ok := cat.LookupIndexByOID(ir.oid, nsDBOid); ok {
			// A REINDEX gave the index a file named other than its OID.
			// M0095-0004n2b.
			if ir.filenode != 0 && ir.filenode != ir.oid {
				newIdx.RelFileNodeOID = ir.filenode
				// The number came from the OID counter
				// (GetNewRelFileNumber): no later OID may name that file.
				cat.AdvanceNextOIDPast(ir.filenode)
			}
			if ir.relOptions != "" {
				catalog.ApplyIndexReloptions(newIdx, ir.relOptions)
			}
			// REPLICA IDENTITY USING INDEX (pg_index.indisreplident).
			// M0149-0080h.
			newIdx.IsReplicaIdentity = pgIdx.isReplIdent
			newIdx.IsClustered = pgIdx.isClustered // M0149-0122
		}
	}
	return nil
}

// constraintIndexKeys reads the conkey of the UNIQUE and EXCLUDE constraints
// by the OID of their index.
func constraintIndexKeys(mgr *storage.Manager, clog *transam.CLog, heapDBOid uint32) (map[uint32][]int16, error) {
	cols := executor.PGConstraintColumnsPG18()
	keys := map[uint32][]int16{}
	_, err := scanCatalogHeapRows(mgr, storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}, clog, "pg_constraint",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			row := make(executor.Row, len(cols))
			if err := executor.DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil); err != nil {
				return nil, false, err
			}
			if t := row[3].StringValue(); t == "u" || t == "x" {
				keys[uint32(row[10].Int)] = fkAttnumsFromArrayText(row[20].StringValue())
			}
			return nil, false, errSkipBuiltinRow
		})
	return keys, err
}

// indexKeyFits reports whether an index's column numbers can be right: they
// name columns of the table, those of its constraint if that is known, and for
// a primary key columns that are NOT NULL.
func indexKeyFits(tbl *catalog.Table, indKey []int16, nKeyAtts int, primary bool, conKey []int16) bool {
	for i, n := range indKey {
		if n < 0 || int(n) > len(tbl.Columns) {
			return false
		}
		if n > 0 && primary && i < nKeyAtts && !tbl.Columns[n-1].NotNull {
			return false
		}
	}
	return len(conKey) == 0 || slices.Equal(conKey, indKey[:nKeyAtts])
}

// loadStatisticsFromHeap restores planner statistics for EVERY database:
// first the shared default namespace from base/<DefaultDBOid>, then each
// distinct-dbOid database's own base/<dbOid>/2619 +
// pg_goopg_relstats/<dbOid>/9410 pair reloads into that database's namespace — the same
// per-DB sweep (and the same skip set) as the loadUserTablesFromHeapForDB
// loop in Open, which MUST have run first so the relids resolve. Before
// M0125-0029 only the main pass existed, and since the writer also routes
// per-DB now (persistStatsToPGStatistic), a tpch/tpcds ANALYZE would have
// been written to a heap no reload pass ever scanned.
func loadStatisticsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	// The main pass reads base/<DefaultDBOid>, NOT base/<cat.DBOID()>: the
	// writer routes a default-namespace connection's stats to DefaultDBOid
	// (tableCatalogHeapDBOid), while cat.DBOID() detects as 5 ("postgres")
	// on any data dir whose pg_database heap lists that database — i.e. on
	// every modern dir. pg_class survives that split only because DDL
	// mirrors its pages to base/5 (mirrorTouchedCatalogsToPostgresDB);
	// pg_statistic was never mirrored, so reading cat.DBOID() here meant
	// the default database's stats reload has been DEAD in practice since
	// M0112 — measured by TestAnalyzeStatsSurviveRestartDefaultDatabase,
	// which fails in exactly this direction with cat.DBOID() restored.
	// M0125-0029.
	if err := loadStatisticsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadStatisticsFromHeapForDB(mgr, cat, clog, dbOid, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadStatisticsFromHeapForDB restores one database's per-column planner
// statistics from its pg_statistic heap (OID 2619) and the relation sizes
// (RowCount/Pages) from the goopg-private sidecar heap beside it
// (catalog.GoopgRelStatsRelationId — see that constant for the mechanism
// decision and the PG-faithfulness waiver). Called during startup after user
// tables are loaded (M0112 / M0125-0029). Non-fatal: a missing or corrupt
// file is silently ignored; the planner falls back to hard-coded defaults
// until the next ANALYZE run. heapDBOid picks the base/<dbOid> directory,
// nsDBOid the catalog namespace the relids resolve in.
func loadStatisticsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32) error {
	statRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.StatisticRelationId,
		Fork:   storage.MainFork,
	}
	nBlocks, err := mgr.NBlocks(statRel)
	if err != nil || nBlocks == 0 {
		return nil
	}

	page := make(storage.Page, storage.BlockSize)

	// Collect the most recent live stat row per (starelid, staattnum).
	// Multiple rows can exist if ANALYZE was run multiple times; the last
	// live tuple wins (highest slot number in the highest block).
	type statKey struct {
		relid  uint32
		attnum int16
		inh    bool
	}
	statMap := make(map[statKey]catalog.PGStatisticRow)

	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		if err := mgr.ReadBlock(statRel, blk, page); err != nil {
			continue
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			continue
		}
		for slot := uint16(1); slot <= uint16(count); slot++ {
			ht, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue
			}
			// P0-E5/B0.2: see the pg_class scan above — same fix.
			if !catalogRowLive(clog, ht, false) {
				continue
			}
			row, err := catalog.DecodePGStatisticPhysicalRow(ht.Data, ht.Bitmap)
			if err != nil {
				continue
			}
			if row.StaRelid >= catalog.FirstUserOID && row.StaAttNum > 0 {
				statMap[statKey{relid: row.StaRelid, attnum: row.StaAttNum, inh: row.StaInherit}] = row
			}
		}
	}

	// Relation sizes from the goopg-private sidecar heap beside pg_statistic
	// (M0125-0029). Same last-live-tuple-wins convention: scanCatalogHeapRows
	// yields block/slot ascending order, so overwriting the map entry keeps
	// the most recent ANALYZE's counts.
	type relSize struct {
		rowCount int64
		pages    int64
		// allVisible is the stored relallvisible; -1 when the row carries
		// none (written before M0146-0216, or NULL).
		allVisible int64
	}
	sizeMap := make(map[uint32]relSize)
	relStatsRel := storage.RelFileNode{
		DBOid:  heapDBOid,
		RelOid: catalog.GoopgRelStatsRelationId,
		Fork:   storage.MainFork,
	}
	relStatsCols := executor.GoopgRelStatsColumns()
	sizeRows, _ := scanCatalogHeapRows(mgr, relStatsRel, clog, "goopg_relstats",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(relStatsCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, relStatsCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			allVisible := int64(-1)
			if natts > 3 && !decoded[3].IsNull() {
				allVisible = decoded[3].Int
			}
			return [4]int64{decoded[0].Int, decoded[1].Int, decoded[2].Int, allVisible}, false, nil
		})
	for _, r := range sizeRows {
		v := r.([4]int64)
		if v[0] >= int64(catalog.FirstUserOID) {
			sizeMap[uint32(v[0])] = relSize{rowCount: v[1], pages: v[2], allVisible: v[3]}
		}
	}

	if len(statMap) == 0 && len(sizeMap) == 0 {
		return nil
	}

	// Group rows by table OID and apply stats to the in-memory catalog. A
	// sidecar size row without any pg_statistic rows (every column at SET
	// STATISTICS 0) must still restore, so the sidecar's relids join the set.
	byRelid := make(map[uint32][]catalog.PGStatisticRow)
	for _, row := range statMap {
		byRelid[row.StaRelid] = append(byRelid[row.StaRelid], row)
	}
	for relid := range sizeMap {
		if _, ok := byRelid[relid]; !ok {
			byRelid[relid] = nil
		}
	}

	for relid, rows := range byRelid {
		tbl, ok := cat.LookupTableByOID(relid, nsDBOid)
		if !ok {
			continue
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].StaAttNum < rows[j].StaAttNum })

		colStats := make([]catalog.ColumnStats, len(tbl.Columns))
		var inhStats []catalog.ColumnStats
		own := false
		for _, sr := range rows {
			idx := int(sr.StaAttNum) - 1
			if idx < 0 || idx >= len(colStats) {
				continue
			}
			// PG's sign convention: a negative stadistinct is a fraction of the
			// relation's rows, a positive one a count. The fraction stays a
			// fraction (ledger pq-P6); the conversion is shared with
			// pg_restore_attribute_stats.
			distinctVal, distinctFrac := catalog.ColumnStatsDistinct(float64(sr.StaDistinct))
			cs := catalog.ColumnStats{
				NDistinct:     distinctVal,
				NDistinctFrac: distinctFrac,
				NullFrac:      float64(sr.StaNullFrac),
				AvgWidth:      float64(sr.StaWidth),
				// Restored from stakind3/stanumbers3. Without it every index
				// scan on a restarted server was priced at `max_IO_cost` —
				// `cost_index` interpolates its two I/O bounds by correlation
				// squared, so zero means "assume every heap page is a random
				// seek". ANALYZE has always computed this; it simply had no
				// persisted slot.
				Correlation: float64(sr.Correlation),
			}
			// MCV
			if len(sr.MCVFreqs) > 0 && len(sr.MCVValues) > 0 {
				n := len(sr.MCVFreqs)
				if len(sr.MCVValues) < n {
					n = len(sr.MCVValues)
				}
				cs.MCV = make([]catalog.MCVEntry, n)
				for i := 0; i < n; i++ {
					cs.MCV[i] = catalog.MCVEntry{Value: sr.MCVValues[i], Frequency: float64(sr.MCVFreqs[i])}
				}
			}
			// Histogram
			if len(sr.HistBounds) > 0 {
				cs.Histogram = append([]string(nil), sr.HistBounds...)
			}
			if sr.StaInherit {
				if inhStats == nil {
					inhStats = make([]catalog.ColumnStats, len(tbl.Columns))
				}
				inhStats[idx] = cs
				continue
			}
			colStats[idx], own = cs, true
		}
		if !own {
			colStats = nil // only the size, or the statistics of the tree
		}
		// Analyzed is true regardless of whether a sidecar size row exists:
		// the presence of pg_statistic rows proves an ANALYZE ran. A heap
		// written before M0125-0029 (or by a real PG) has no sidecar, so
		// RowCount/Pages fall back to zero there — the pre--0029 behaviour
		// (ledger row pq-P6). Without Analyzed the planner's relation-size
		// fallback would read an analyzed-then-restarted relation as "never
		// analyzed" and apply upstream's 10-page floor to it. M0125-0003.
		stats := &catalog.TableStats{Columns: colStats, InhColumns: inhStats, Analyzed: true}
		if sz, ok := sizeMap[relid]; ok {
			if sz.rowCount < 0 {
				// pg_class's reltuples=-1 sentinel persisted by TRUNCATE
				// (RelationSetNewRelfilenode's new-relation state): the
				// relation is unanalyzed, so Analyzed flips back off and
				// RowCount stays 0 — the planner's 10-page probe floor fires,
				// on the restored column widths, exactly as PG probes a
				// TRUNCATEd relation.
				stats.Analyzed = false
			} else {
				stats.RowCount = sz.rowCount
			}
			stats.Pages = int(sz.pages)
			if sz.allVisible >= 0 {
				stats.AllVisible, stats.AllVisibleSet = int32(sz.allVisible), true
			}
		}
		cat.SetTableStats(tbl, stats)
	}
	return nil
}

// pgStatWalState is the WAL kind of the cumulative statistics: the counters
// a clean shutdown saved (base) plus what this writer appended since startup
// or the last pg_stat_reset_shared('wal') (live minus liveBase). M0149-0007.
type pgStatWalState struct {
	mu                         sync.Mutex
	base                       executor.PgStatWal
	liveBaseRecs, liveBaseByts int64
}

// installPgStatWal seeds the WAL stats from the restored chunk (or starts
// them, with stats_reset now, after a crash or on a fresh cluster) and wires
// pg_stat_wal, the shutdown snapshot and the reset.
func installPgStatWal(cat *catalog.InMemory, w *xlog.Writer) {
	st := &pgStatWalState{}
	if rs, ok := executor.RestoredWalStats(); ok {
		st.base = rs
	}
	if st.base.StatResetTimestamp.IsZero() {
		st.base.StatResetTimestamp = time.Now()
	}
	st.liveBaseRecs, st.liveBaseByts = w.WalRecords(), w.WalBytes()
	snapshot := func() executor.PgStatWal {
		st.mu.Lock()
		defer st.mu.Unlock()
		out := st.base
		out.Records += w.WalRecords() - st.liveBaseRecs
		out.Bytes += w.WalBytes() - st.liveBaseByts
		return out
	}
	executor.PgStatWalSnapshot = snapshot
	executor.PgStatResetWal = func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.base = executor.PgStatWal{StatResetTimestamp: time.Now()}
		st.liveBaseRecs, st.liveBaseByts = w.WalRecords(), w.WalBytes()
	}
	catalog.PgStatWalRowFunc = func() []string {
		s := snapshot()
		return []string{
			strconv.FormatInt(s.Records, 10),
			strconv.FormatInt(s.FPI, 10),
			strconv.FormatInt(s.Bytes, 10),
			strconv.FormatInt(s.BuffersFull, 10),
			s.StatResetTimestamp.UTC().Format("2006-01-02 15:04:05.999999-07"),
		}
	}
}

// flushOriginCommit is CheckPointReplicationOrigin's XLogFlush(local_lsn).
// A commit whose record a concurrent appender has not finished writing
// (ErrLSNNotWritten) is waited for, as the commit path does. M0149-0056d.
func flushOriginCommit(w *xlog.Writer) func(lsn uint64) error {
	return func(lsn uint64) error {
		for attempt := 0; ; attempt++ {
			err := w.FlushUpTo(lsn)
			if err == nil || !errors.Is(err, xlog.ErrLSNNotWritten) || attempt >= 5000 {
				return err
			}
			time.Sleep(200 * time.Microsecond)
		}
	}
}

// xactAELockOpts is XactLogCommitRecord / XactLogAbortRecord's
// XACT_FLAGS_ACQUIREDACCESSEXCLUSIVELOCK test: when the transaction logged an
// AccessExclusiveLock (XLOG_STANDBY_LOCK), its commit or abort record carries
// XACT_XINFO_HAS_AE_LOCKS so a hot standby releases the lock. COMMIT /
// ROLLBACK PREPARED always carry it, as twophase.c does. M0149-0031a.
func xactAELockOpts(txnMgr *transam.Manager, xid storage.TransactionID) []xlog.XactOption {
	if txnMgr.TakeAccessExclusiveLocked(xid) {
		return []xlog.XactOption{xlog.XactAELocks}
	}
	return nil
}

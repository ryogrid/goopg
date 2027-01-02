package storage

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/port/runtimeshim"
	"github.com/goopg/goopg/internal/utils/activity/stats"
	"runtime"
	"time"
)

// Slot state bit layout (single 64-bit atomic word):
//
//	bits  0..21  pinCount    (22 bits → 4 M concurrent pins max)
//	bits 22..29  usageCount  (8 bits, saturating clock-sweep counter)
//	bit      30  dirty       (page has been mutated since last flush)
//	bit      31  valid       (slot holds a valid page for its tag)
//	bit      32  ioInflight  (a disk read is in progress for this slot)
//	bits 33..47  gen         (15 bits, bumped on eviction; ABA guard)
//	bits 48..63  reserved
const (
	slotPinMask    = uint64((1 << 22) - 1) // bits 0..21
	slotUsageShift = 22
	slotUsageMask  = uint64(((1 << 8) - 1) << slotUsageShift)
	slotDirtyBit   = uint64(1 << 30)
	slotValidBit   = uint64(1 << 31)
	slotIOBit      = uint64(1 << 32)
	slotGenShift   = 33
	slotGenMask    = uint64(((1 << 15) - 1) << slotGenShift)
	maxUsageCount  = 5
	maxPinCount    = (1 << 22) - 1
)

// slotState helpers — extract fields from a packed state word.
func statePin(st uint64) uint64   { return st & slotPinMask }
func stateUsage(st uint64) uint64 { return (st & slotUsageMask) >> slotUsageShift }
func stateGen(st uint64) uint32   { return uint32((st & slotGenMask) >> slotGenShift) }
func stateValid(st uint64) bool   { return st&slotValidBit != 0 }
func stateDirty(st uint64) bool   { return st&slotDirtyBit != 0 }
func stateIO(st uint64) bool      { return st&slotIOBit != 0 }

// Slot is one buffer-pool entry holding one Page. Callers receive
// *Slot from Pin and return it via Unpin. Direct field access is
// permitted under contentMu (held implicitly by the pin guarantee
// for single-writer flows).
type Slot struct {
	page Page // alias into the arena

	// idx is this slot's fixed index into Pool.slots, set once in
	// NewPool. Lets MarkDirty* (which only receive a *Slot) address
	// Pool.slotEvents without pointer arithmetic. See DebugTraceSlotEvents.
	idx int32

	// Tag identifies the (rel, fork, block) the slot currently holds.
	// Written only while ioInflight is set in state; readable once valid.
	tag BufferTag

	// state packs pinCount, usageCount, dirty, valid, ioInflight, gen
	// into a single 64-bit atomic word for lock-free Pin/Unpin.
	state atomic.Uint64

	// nativeImageLSN is the end-LSN of the last NATIVE full-page image
	// (RecordKindPageImage via logFPI, or the multi-page-image records the
	// MarkDirtyWithLSN* callers log) emitted for the page occupying this
	// slot; 0 on load/reuse. The FPI decision keys on THIS token — not on
	// pd_lsn — because pd_lsn is stamped by BOTH record families: a
	// canonical record's stamp would otherwise satisfy the test and
	// suppress the native image the native-family replay depends on (the
	// cross-family poisoning class rejected as F1 in the C1 design review;
	// rediscovered as a live S2 regression by the S3a crash-sim tests).
	// Slot-keyed: eviction/reload re-arms conservatively (extra image).
	nativeImageLSN atomic.Uint64

	// contentMu guards the Page bytes for read/write. The pool does
	// not hold any global lock while this is taken.
	contentMu sync.RWMutex
}

// Page returns the Page-typed view of the slot's storage. The caller
// must hold a pin on the slot.
func (s *Slot) Page() Page { return s.page }

// Tag returns the (rel, fork, block) the slot currently holds.
func (s *Slot) Tag() BufferTag { return s.tag }

// Lock acquires the page's exclusive content lock.
func (s *Slot) Lock() {
	latchTake(s)
	s.contentMu.Lock()
}

func (s *Slot) Unlock() {
	latchDrop(s)
	s.contentMu.Unlock()
}

func (s *Slot) RLock() {
	latchTake(s)
	s.contentMu.RLock()
}

func (s *Slot) RUnlock() {
	latchDrop(s)
	s.contentMu.RUnlock()
}

// TryRLock attempts the shared content lock without blocking, reporting
// whether it was taken (the caller must RUnlock on true). It exists so a
// caller can ASSERT that some other code path is holding a page's exclusive
// latch — the b-tree page-deletion protocol (M0130-S11.5d-3b) is only correct
// if the pages named by an unlink record are still latched when the record is
// emitted, and that is otherwise unobservable.
func (s *Slot) TryRLock() bool {
	if !s.contentMu.TryRLock() {
		return false
	}
	latchTook(s)
	return true
}

// TryLock is Lock if that does not have to wait.
func (s *Slot) TryLock() bool {
	if !s.contentMu.TryLock() {
		return false
	}
	latchTook(s)
	return true
}

// valid is a read helper for tests/internal callers.
func (s *Slot) isValid() bool { return stateValid(s.state.Load()) }

// dirty is a read helper for tests/internal callers.
func (s *Slot) isDirty() bool { return stateDirty(s.state.Load()) }

// getPinCount returns the current pin count.
func (s *Slot) getPinCount() int32 { return int32(statePin(s.state.Load())) }

// Pool is the buffer manager. It is goroutine-safe. All pools that ForStatement and
// ForWorker make of one are the same pool, and differ in what they count.
type Pool struct {
	*poolState
	usage *BufferUsage // nil if only the server counts
}

type poolState struct {
	// unloggedRels holds the main-fork RelFileNodes of UNLOGGED relations,
	// whose changes are not WAL-logged (RelationNeedsWAL). M0149-0003.
	unloggedRels sync.Map
	// createLogged: relations whose XLOG_SMGR_CREATE LogRelationCreate
	// already wrote; PinNew does not write it again for their block 0.
	createLogged sync.Map

	mgr   *Manager
	arena *arena
	slots []Slot
	wal   WALFlusher
	// logFPI emits a full-page-image WAL record and returns the
	// record's end LSN. nil disables FPI emission.
	logFPI func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error)
	// logBtreeSplit emits an atomic B-tree split WAL record.
	logBtreeSplit LogBtreeSplitFunc
	// logHeapInsert emits a logical heap-insert WAL record.
	logHeapInsert LogHeapInsertFunc
	// logHeapMultiInsert emits one record for several tuples of a page.
	logHeapMultiInsert LogHeapMultiInsertFunc
	// logBtreeInsert emits a logical B-tree non-split insert WAL record.
	logBtreeInsert LogBtreeInsertFunc
	// logBtreeInsertUpper emits the internal-page insert record that also
	// finishes a child split (XLOG_BTREE_INSERT_UPPER).
	logBtreeInsertUpper LogBtreeInsertUpperFunc
	// logHeapDelete emits a logical heap-delete WAL record.
	logHeapDelete LogHeapDeleteFunc
	// logHeapLock emits a logical heap-lock WAL record.
	logHeapLock LogHeapLockFunc
	// logHeapVacuum emits a logical heap-vacuum WAL record.
	logHeapVacuum LogHeapVacuumFunc
	// logBtreeVacuum emits a logical btree-vacuum WAL record.
	logBtreeVacuum LogBtreeVacuumFunc
	// M0079-0003 logical records.
	logBtreeUnlinkPage       LogBtreeUnlinkPageFunc
	logBtreeNewRoot          LogBtreeNewRootFunc
	logBtreeMarkPageHalfDead LogBtreeMarkPageHalfDeadFunc
	// btreeRecycleHorizon is the b-tree page-deletion XID horizon source
	// (M0130-S11.5d-3c). Set after construction rather than through PoolConfig
	// because the transaction manager that answers it is created after the
	// pool. See BtreeRecycleHorizonFunc.
	btreeRecycleHorizon atomic.Pointer[BtreeRecycleHorizonFunc]
	// M0080-0001 logical record for VACUUM FREEZE.
	logHeapFreeze LogHeapFreezeFunc
	// logHeapHotUpdate emits an atomic HOT-update WAL record.
	logHeapHotUpdate LogHeapHotUpdateFunc
	// logHeapUpdate emits an atomic non-HOT heap-update WAL record (B0.2).
	logHeapUpdate LogHeapUpdateFunc
	// logHeapPruneOpt emits an opportunistic page-pruning WAL record.
	logHeapPruneOpt LogHeapPruneOptFunc
	// logHeapVacuumCleanup emits VACUUM's second-heap-pass record.
	logHeapVacuumCleanup LogHeapVacuumCleanupFunc
	// logSmgrTruncateTo emits the truncate-to-N WAL record (parity E2).
	logSmgrTruncateTo func(rel RelFileNode, keep BlockNumber) error
	// logSmgrCreate emits a relation-file creation WAL record. A9: carries the
	// creating transaction's xid (0 for bootstrap/non-transactional creates) so
	// the PG xl_smgr_create record is byte-faithful and routes to decoded replay.
	logSmgrCreate func(rel RelFileNode, xid TransactionID) error
	// logChangeRecord emits a pre-encoded change record.
	logChangeRecord func(payload []byte) (LSN, error)
	// logHintFPI writes an XLOG_FPI_FOR_HINT record; hintsNeedWAL is
	// XLogHintBitIsNeeded (SetWALLogHints).
	logHintFPI   func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error)
	hintsNeedWAL atomic.Bool

	// fullPageWrites gates FPI emission.
	fullPageWrites atomic.Bool

	// redoRecPtr is the published checkpoint redo pointer gating FPI
	// emission (see PublishRedoRecPtr). Zero until seeded/published.
	redoRecPtr atomic.Uint64

	// fpiPublishMu interlocks redo publication with in-flight FPI
	// decisions (the goopg analog of PG's fpw_lsn recheck under the WAL
	// insert locks, xlog.c XLogInsertRecord). Writers hold RLock across
	// needsImage -> record append inside the MarkDirty* variants; the
	// checkpointer's PublishRedoBarrier takes Lock, so by the time the new
	// redo is sampled+stored every straddling writer has completed its
	// append — its record LSN is below the sampled frontier and therefore
	// below the new redo, closing the decide->append window (adversarial
	// review F1 of perf-optimize3-dash S2).
	fpiPublishMu sync.RWMutex

	// hotStandby, staleBlocks: see SetHotStandby.
	hotStandby  atomic.Bool
	staleMu     sync.Mutex
	staleBlocks []BufferTag

	// hintFlushBarrier (C3-S3 review MUST-FIX: async-commit durability):
	// unlogged hint marks (LP_DEAD) depend on facts — the deleter's commit
	// record — that pd_lsn does NOT cover (MarkDirtyHint never bumps it,
	// by D7 design). Before ANY page write-back, WAL is flushed up to
	// max(page pd_lsn, this barrier); MarkDirtyHint CAS-maxes it to the
	// WAL frontier at mark time, so a persisted hint can never outlive a
	// crash that loses the commit record it was derived from (goopg's
	// analog of PG SetHintBits' XLogNeedsFlush guard, deferred to
	// write-back). Coarse (pool-wide, not per-slot) but conservative.
	hintFlushBarrier atomic.Uint64
	// walFrontier returns the WAL writer's current written frontier
	// (wired to Writer.WrittenLSN by initdb.Open); nil in harnesses
	// without WAL — MarkDirtyHint then leaves the barrier untouched and
	// KillItems refuses to mark anyway (vacuous D7 token guard).
	walFrontier func() uint64

	// evictedImageLSN preserves a page's nativeImageLSN watermark across
	// slot eviction. The watermark lives on the Slot, so without this a
	// hot page cycling through the pool re-arms first-touch imaging on
	// every reload and emits a fresh 8KB FPI per write — a WAL storm
	// (observed: one sys-catalog page imaged 19k times in one regress
	// run, 97.5% of WAL). Entries are stashed when a slot is re-tagged
	// away from a page, consumed when that page is re-tagged back in,
	// deleted on PinNew (a truncated-then-re-extended block must re-arm),
	// and cleared wholesale at PublishRedoBarrier (a new redo forces
	// re-imaging regardless, so stale entries only waste memory).
	// Guarded by evictedImageMu.
	evictedImageMu  sync.Mutex
	evictedImageLSN map[BufferTag]uint64

	// logger surfaces non-fatal FPI failures.
	logger *slog.Logger

	// asyncFlushBatchSize controls FlushAllPaced batching.
	asyncFlushBatchSize atomic.Int32

	// bm is the lock-free buffer-tag → slot-index hash table.
	// Fast path (cache hit): lock-free Lookup + CAS on slot state.
	// Slow path (cache miss / IO-inflight wait): must hold pinMu.
	bm *bufmap

	// pinMu serialises the slow path: cache-miss eviction + insert.
	// The fast path (pin of a valid cached slot) never acquires this.
	// pinMu also serialises waits on IO-in-progress so only the right
	// goroutines get woken and re-check the correct slot.
	pinMu sync.Mutex

	// clockHand is the atomic clock-sweep hand for victim selection.
	clockHand atomic.Int64
	// numAllocs counts the buffers claimed since the bgwriter looked last
	// (StrategyControl->numBufferAllocs).
	numAllocs atomic.Int64

	// sharedHitCount / sharedReadCount tally shared-buffer cache hits vs.
	// disk reads across the pool's lifetime, mirroring PgBufferUsage's
	// shared_blks_hit / shared_blks_read (postgres/src/backend/utils/
	// misc/pgstat_wal.c neighbour, actually tracked in executor/instrument.c
	// BufferUsageAccumDiff). EXPLAIN (ANALYZE, BUFFERS) reads these via
	// BufferCounters() and diffs a before/after snapshot per plan node
	// (see internal/executor/instrument.go). Only Pin()'s two decision
	// points increment these; PinNew (new-block allocation) and the rare
	// tryPinSlot race-recovery calls inside pinLoad/PinNew are not counted
	// here (deferred — see .ralph/deferral_ledger.md M0122-0003 BUFFERS row).
	sharedHitCount  atomic.Int64
	sharedReadCount atomic.Int64

	// sharedDirtiedCount / sharedWrittenCount extend the pair above to
	// mirror PgBufferUsage's shared_blks_dirtied / shared_blks_written.
	// dirtiedCount increments exactly once per clean->dirty transition,
	// at every MarkDirty* call site (mirrors bufmgr.c's MarkBufferDirty /
	// MarkBufferDirtyHint: "if the buffer was not dirty already, do
	// vacuum accounting"). writtenCount increments only when evictVictim
	// flushes a dirty victim to make room for this pool's own Pin/PinNew
	// (the FlushBuffer() call site bufmgr.c increments from) — NOT the
	// bgwriter's WriteDirtyPages or the checkpointer's FlushAll/
	// FlushAllPaced, since upstream's pgBufferUsage is per-backend and
	// those run as separate processes with their own counter instance;
	// counting them here into this pool-wide counter would attribute
	// background/checkpoint IO to whichever query happens to be running.
	sharedDirtiedCount atomic.Int64
	sharedWrittenCount atomic.Int64

	// sharedReadTimeNanos accumulates real wall-clock time spent in the
	// pinLoad disk read (the exact span OnPinWait/OnPinDone bracket),
	// backing pg_stat_io's read_time / EXPLAIN's I/O Timings columns
	// (M0122-0003 track_io_timing follow-up: "actual per-wait-event
	// timing collection"). Only accumulated when the reading backend has
	// track_io_timing on — see initdb.Open's OnPinDone wiring, which only
	// calls AddReadTimeNanos when ActivityRegistry.LookupTrackedGoroutine
	// reports ok (itself gated on the backend's flag), matching upstream's
	// "these will be zero if track_io_timing is not enabled" semantics
	// without this package needing to know about the activity registry.
	sharedReadTimeNanos atomic.Int64

	// sharedWriteTimeNanos is sharedReadTimeNanos's write-side sibling: real
	// wall-clock time spent in evictVictim's dirty-victim flushSlot call
	// (the exact span the OnFlushWait/OnFlushDone bracket covers), backing
	// pg_stat_io's write_time column. Only accumulated when the evicting
	// backend has track_io_timing on (see initdb.Open's OnFlushDone wiring,
	// which mirrors OnPinDone's AddReadTimeNanos call exactly).
	sharedWriteTimeNanos atomic.Int64

	// sharedEvictionCount / sharedExtendCount back pg_stat_io's evictions /
	// extends columns (M0122-0003 follow-up: "the remaining five op
	// counters"). evictionCount increments once per real victim eviction
	// (evictVictim, only when a valid tag is actually displaced — an empty
	// slot is not an eviction), regardless of whether the victim was dirty,
	// mirroring pgBufferUsage's shared_blks_evicted accounting in bufmgr.c's
	// StrategyGetBuffer/BufferAlloc. extendCount increments once per
	// successful PinNew relation extension (the pool's sole smgr Extend
	// call site), mirroring shared_blks_extend.
	sharedEvictionCount atomic.Int64
	sharedExtendCount   atomic.Int64

	// sharedExtendTimeNanos is sharedWriteTimeNanos's relation-extension
	// sibling: real wall-clock time spent in PinNew's mgr.Extend call (the
	// exact span the OnExtendWait/OnExtendDone bracket covers), backing
	// pg_stat_io's extend_time column. Only accumulated when the extending
	// backend has track_io_timing on (see initdb.Open's OnExtendDone
	// wiring, which mirrors OnFlushDone's AddWriteTimeNanos call exactly).
	sharedExtendTimeNanos atomic.Int64

	// checkpointFlushAfterBlocks / bgwriterFlushAfterBlocks /
	// backendFlushAfterBlocks mirror upstream's checkpoint_flush_after /
	// bgwriter_flush_after / backend_flush_after GUCs (in BLCKSZ-page
	// units; 0 disables writeback for that context). Defaulted in NewPool
	// to upstream's DEFAULT_CHECKPOINT_FLUSH_AFTER/DEFAULT_BGWRITER_FLUSH_AFTER/
	// DEFAULT_BACKEND_FLUSH_AFTER (32/64/0) so a Pool built without server
	// wiring (e.g. tests) still exhibits real Linux behaviour; overridden
	// from the live GUC values at startup (initdb.Open).
	// backendFlushAfterBlocks specifically is the process-wide fallback for
	// accountBackendWrite — a per-session `SET backend_flush_after` value
	// (upstream's GUC is PGC_USERSET) takes precedence via
	// BackendFlushAfterOverride when the calling backend has one.
	checkpointFlushAfterBlocks atomic.Int32
	bgwriterFlushAfterBlocks   atomic.Int32
	backendFlushAfterBlocks    atomic.Int32

	// The blocks that each context has written since its last write-back
	// (WritebackContext).
	checkpointWriteback writebackContext
	bgwriterWriteback   writebackContext
	backendWriteback    writebackContext

	// sharedCheckpointWritebackCount / sharedBgwriterWritebackCount /
	// sharedBackendWritebackCount back pg_stat_io's writeback column for
	// the (checkpointer|background writer|client backend, relation,
	// normal) rows respectively — a real sync_file_range(2) hint issued
	// once the corresponding *FlushAfterBlocks threshold is crossed (see
	// writeback.go's accountCheckpointerWrite/accountBgwriterWrite/
	// accountBackendWrite). *WritebackTimeNanos are their real wall-clock
	// time siblings (writeback_time), gated on track_io_timing exactly
	// like sharedWriteTimeNanos above (backend: OnBackendWritebackDone
	// gated per-goroutine via ActivityRegistry.LookupTrackedGoroutine;
	// bgwriter/checkpointer: gated on the boot-time track_io_timing value,
	// since those are singleton background goroutines with no per-session
	// SET semantics to look up — see initdb.Open's wiring).
	sharedCheckpointWritebackCount     atomic.Int64
	sharedCheckpointWritebackTimeNanos atomic.Int64
	sharedBgwriterWritebackCount       atomic.Int64
	sharedBgwriterWritebackTimeNanos   atomic.Int64
	sharedBackendWritebackCount        atomic.Int64
	sharedBackendWritebackTimeNanos    atomic.Int64

	// sharedCheckpointWrittenCount / sharedBgwriterWrittenCount back
	// pg_stat_io's writes column for the (checkpointer|background writer,
	// relation, normal) rows — the background-writer/checkpointer sibling
	// of sharedWrittenCount above, which upstream's per-backend
	// pgBufferUsage deliberately excludes (M0122-0003 writeback follow-up,
	// "background writer / checkpointer rows' own writes/write_bytes/
	// write_time cells are still an honest 0" simplification, now closed).
	// Incremented once per real dirty-slot write each context performs:
	// checkpointer in flushBatch (FlushAllPaced, also driven by Pool.Close's
	// final shutdown flush — upstream attributes a shutdown checkpoint's
	// writes to the checkpointer too), bgwriter in WriteDirtyPages.
	// *WriteTimeNanos are their real wall-clock time siblings (write_time),
	// gated on track_io_timing exactly like the writeback counters above.
	sharedCheckpointWrittenCount   atomic.Int64
	sharedCheckpointWriteTimeNanos atomic.Int64
	sharedBgwriterWrittenCount     atomic.Int64
	sharedBgwriterWriteTimeNanos   atomic.Int64

	// OnCheckpointerWritebackWait/Done, OnBgwriterWritebackWait/Done, and
	// OnBackendWritebackWait/Done bracket each context's real
	// SyncFileRangeHint call (mirrors OnFlushWait/OnFlushDone), one
	// distinct pair per context for the same per-backend-type attribution
	// reason OnExtendWait/OnExtendDone is distinct from
	// Manager.OnExtendWait/OnExtendDone.
	OnCheckpointerWritebackWait func()
	OnCheckpointerWritebackDone func()
	OnBgwriterWritebackWait     func()
	OnBgwriterWritebackDone     func()
	OnBackendWritebackWait      func()
	OnBackendWritebackDone      func()

	// OnCheckpointerWriteWait/Done and OnBgwriterWriteWait/Done bracket
	// each context's real dirty-page write (mirrors OnFlushWait/OnFlushDone,
	// the backend-eviction analogue), backing write_time for the
	// (checkpointer|background writer, relation, normal) rows.
	OnCheckpointerWriteWait func()
	OnCheckpointerWriteDone func()
	OnBgwriterWriteWait     func()
	OnBgwriterWriteDone     func()

	// BackendFlushAfterOverride, when set, resolves the calling backend's
	// own per-session backend_flush_after value (upstream's GUC is
	// PGC_USERSET — independently settable per session via `SET
	// backend_flush_after`), returning ok=false when the caller isn't a
	// tracked backend (e.g. the bgwriter/checkpointer goroutines, or a
	// Pool used without server wiring in tests) so accountBackendWrite
	// falls back to backendFlushAfterBlocks (initdb.Open's wiring: see
	// deferral ledger's "backend_flush_after applied process-wide, not
	// per-session" simplification, now closed).
	BackendFlushAfterOverride func() (int32, bool)

	// bgwriterHand is the bgwriter's independent scan cursor.
	// Protected by bgwriterMu.
	bgwriterMu   sync.Mutex
	bgwriterHand int

	// compactMu serialises the rare tombstone-compaction rebuild.
	compactMu sync.Mutex

	// tombstones counts tombstone entries in bm; used to trigger compaction.
	tombstones atomic.Int64

	// slotSema is a parallel []uint32 array (len == len(slots)) used as
	// per-slot runtime semaphores for IO-in-progress waits.
	// A goroutine waiting for slot i's IO calls runtimeshim.SemaAcquire(&slotSema[i]).
	// The loader releases slotWaiters[i] times when IO completes.
	slotSema []uint32

	// slotWaiters tracks the number of goroutines currently waiting on
	// each slot's IO via SemaAcquire. Written under pinMu so the loader
	// can read an exact count before releasing the sema.
	slotWaiters []atomic.Int32

	// OnPinWait is called when Pool.Pin issues a disk read.
	OnPinWait func()

	// OnPinDone is called after the disk read finishes.
	OnPinDone func(*Pool)

	// OnFlushWait is called when evictVictim is about to flush a dirty
	// victim's page to disk (write_time's OnPinWait analogue).
	OnFlushWait func()

	// OnFlushDone is called after that flush finishes.
	OnFlushDone func(*Pool)

	// OnFlushSnapshot is an M-NIGHTLY investigation aid
	// (AI-20260708-064334-001, 8th loop; re-anchored post-write in the 9th
	// loop), nil by default (zero cost when unset). When set, flushSlot
	// calls it immediately AFTER the WriteBlock call succeeds, with the
	// exact tag and bytes just durably written to disk — letting a caller
	// (e.g. btree.BTree.RecordFlushSnapshot) capture "what a dirty-page
	// flush actually wrote" so it can be compared against the last
	// known-good in-memory snapshot recorded for the same block by an
	// independent, higher-layer log. Post-write placement (not pre-write,
	// as the 8th loop originally had it) matters for Seq-ordered
	// cross-referencing against OnBlockReload, which fires post-read: both
	// hooks now log "operation durably completed" time, so Seq comparisons
	// between the two logs reflect real IO ordering instead of "intent to
	// write" vs "read completed". Fires for every flushSlot call
	// regardless of caller (evictVictim's dirty branch, WriteDirtyPages,
	// checkpoint flushBatch), not just eviction-triggered flushes. Remove
	// once the M-NIGHTLY root cause is fixed.
	OnFlushSnapshot func(tag BufferTag, page Page)

	// OnBlockReload is an M-NIGHTLY investigation aid
	// (AI-20260708-064334-001, 9th loop), nil by default (zero cost when
	// unset). When set, pinLoad's cache-miss branch calls it immediately
	// after Manager.ReadBlock completes successfully, while s.contentMu is
	// still held and before the slot is published for Pin — letting a
	// caller (e.g. btree.BTree.RecordReloadSnapshot) capture "what bytes a
	// disk reload actually served" so it can be compared against the last
	// flush-snapshot recorded for the same block by OnFlushSnapshot. Remove
	// once the M-NIGHTLY root cause is fixed.
	OnBlockReload func(tag BufferTag, page Page)

	// OnBufmapInsert/OnBufmapDelete are M-NIGHTLY investigation aids
	// (AI-20260708-064334-001, 14th loop), nil by default (zero cost when
	// unset). Every one of this Pool's bm.Insert/bm.Delete calls is routed
	// through bmInsert/bmDelete below, which invoke these hooks while still
	// holding bufmap's own internal mu — so, unlike OnFlushSnapshot/
	// OnBlockReload (whose Seq is stamped by a later, separately-locked
	// call into btree's insertLogMu and can therefore drift from true
	// completion order under scheduling jitter, per the 11th loop's
	// finding), a caller's hook here observes bufmap mutations in their
	// TRUE serialization order relative to every other Insert/Delete on
	// the same bufmap. Exists to let btree.BTree record a per-tag
	// ownership timeline and directly prove or refute whether two
	// different slots ever simultaneously believe they own the same
	// BufferTag (the one invariant never yet checked with live
	// instrumentation across 13 prior loops on this task — see
	// .ralph/fix_plan.md's M-NIGHTLY / pgbench/nightly-reopen-20260708
	// entry). Remove once the M-NIGHTLY root cause is fixed.
	OnBufmapInsert func(tag BufferTag, slotIdx int32, gen uint32, ok bool)
	OnBufmapDelete func(tag BufferTag, slotIdx int32)

	// OnExtendWait is called when PinNew is about to extend rel via the
	// pool's sole smgr Extend call (extend_time's OnFlushWait analogue).
	// Deliberately a distinct pair from storage.Manager's own
	// OnExtendWait/OnExtendDone (smgr.go) rather than a reuse: the
	// Manager-level hooks fire for every Extend/ExtendBatch call
	// regardless of caller, while this pool-level pair — like
	// OnFlushWait/OnFlushDone versus Manager.OnWriteWait/OnWriteDone —
	// exists to attribute IO time to pg_stat_io's per-backend-type
	// extend_time column, which upstream's pgBufferUsage tracks
	// per-backend, not per-smgr-call.
	OnExtendWait func()

	// OnExtendDone is called after that extend finishes.
	OnExtendDone func(*Pool)

	// OnBufferIOWait is called when a goroutine waits for an in-flight read.
	OnBufferIOWait func()

	// OnFlushAll is called at the start of FlushAll/FlushAllPaced.
	OnFlushAll func()

	// Dirty-victim instrumentation (M0048-0003).
	// Per-P sharded counters (no cache-line bouncing under concurrent
	// foreground eviction); cold-path Sum reads only feed the bgwriter
	// DoD ratio and ResetVictimStats.
	dirtyVictimCount stats.Counter
	totalVictimCount stats.Counter

	// DebugValidateCleanEvictions is an M-NIGHTLY investigation aid
	// (AI-20260708-064334-001), off by default (zero cost when false).
	// When true, every "clean" (non-dirty) eviction re-reads its block
	// from disk and compares it byte-for-byte against the in-memory
	// page, logging an Error on any mismatch — a mismatch is definitive
	// proof that the dirty bit was wrong at eviction time (the eviction
	// silently discarded unflushed content). See
	// TestVerifyBtreeEngineSilentOnRealConcurrentContended in
	// internal/amcheck, which sets this to reproduce the bug in ~1s.
	// Remove this field once the eviction-race root cause is fixed.
	DebugValidateCleanEvictions bool

	// DebugReadFault, when non-nil, is consulted on every buffer-pool disk
	// read just before the read is issued; a non-nil return makes the read
	// fail exactly as a real I/O error would, with no file to corrupt and no
	// fake Manager to write.
	//
	// E-19 S2. §4.2's leak test has three arms — scan to EOF, mid-scan Close,
	// and an INJECTED READ ERROR — and the third was unwritable: OnPinWait /
	// OnPinDone are timing hooks with no error return, and the alternatives
	// (a fake Manager, a deliberately truncated file) both change the thing
	// under test. Off by default and nil-checked, so it costs one predicted
	// branch per miss and nothing per hit.
	DebugReadFault func(tag BufferTag) error

	// DebugTraceSlotEvents is an M-NIGHTLY investigation aid
	// (AI-20260708-064334-001), off by default (zero cost when false: the
	// only always-paid cost is the per-slot ring buffer allocation in
	// NewPool). When true, every dirty-mark call and every claim/evict/
	// publish/release state transition is appended to a bounded per-slot
	// ring (slotEvents), so a debugValidateCleanEviction mismatch can dump
	// the exact sequence of events that led to a slot's dirty bit reading
	// false when unflushed content says it should have read true. Remove
	// alongside DebugValidateCleanEvictions once the root cause is fixed.
	DebugTraceSlotEvents bool
	slotEvents           []slotEventRing
	slotEventSeq         atomic.Uint64
}

// slotEventKind identifies which state-transition site produced a
// slotEvent. See DebugTraceSlotEvents.
type slotEventKind uint8

const (
	evMarkDirty slotEventKind = iota
	evMarkDirtyWithLSNLocked
	evMarkDirtyChangeRecord
	evClaimVictim
	evEvictVictimClean
	evEvictVictimDirty
	evPinLoadPublish
	evPinNewPublish
	evReleaseVictimSlot
	evInvalidateGenBump
)

func (k slotEventKind) String() string {
	switch k {
	case evMarkDirty:
		return "MarkDirty"
	case evMarkDirtyWithLSNLocked:
		return "MarkDirtyWithLSNLocked"
	case evMarkDirtyChangeRecord:
		return "MarkDirtyChangeRecord"
	case evClaimVictim:
		return "claimVictim"
	case evEvictVictimClean:
		return "evictVictim(clean)"
	case evEvictVictimDirty:
		return "evictVictim(dirty)"
	case evPinLoadPublish:
		return "pinLoad-publish"
	case evPinNewPublish:
		return "PinNew-publish"
	case evReleaseVictimSlot:
		return "releaseVictimSlot"
	case evInvalidateGenBump:
		return "invalidateGenBump"
	default:
		return "unknown"
	}
}

// slotEvent is one recorded state transition. See DebugTraceSlotEvents.
type slotEvent struct {
	seq      uint64
	kind     slotEventKind
	tag      BufferTag
	oldState uint64
	newState uint64
}

// slotEventRingSize bounds memory and dump size; large enough to cover
// several full occupancy cycles of a slot under heavy churn.
const slotEventRingSize = 64

// slotEventRing is a lock-free (single monotonic-counter) ring buffer of
// the most recent slotEventRingSize events for one slot. Writers use
// pos.Add(1)-1 as their slot index; a torn read racing a wraparound write
// is acceptable for a best-effort debug dump.
type slotEventRing struct {
	events [slotEventRingSize]slotEvent
	pos    atomic.Uint64
}

// traceSlotEvent records one state transition for slotIdx when
// DebugTraceSlotEvents is enabled; a no-op otherwise.
func (p *Pool) traceSlotEvent(slotIdx int32, kind slotEventKind, tag BufferTag, oldSt, newSt uint64) {
	if !p.DebugTraceSlotEvents {
		return
	}
	seq := p.slotEventSeq.Add(1)
	ring := &p.slotEvents[slotIdx]
	i := ring.pos.Add(1) - 1
	ring.events[i%slotEventRingSize] = slotEvent{seq: seq, kind: kind, tag: tag, oldState: oldSt, newState: newSt}
}

// dumpSlotEvents logs the recorded event history for slotIdx, oldest
// first. Used by debugValidateCleanEviction to explain a mismatch.
func (p *Pool) dumpSlotEvents(slotIdx int32) {
	ring := &p.slotEvents[slotIdx]
	pos := ring.pos.Load()
	start := uint64(0)
	if pos > slotEventRingSize {
		start = pos - slotEventRingSize
	}
	for i := start; i < pos; i++ {
		e := ring.events[i%slotEventRingSize]
		p.logger.Error("slot-event (M-NIGHTLY AI-20260708-064334-001)",
			"seq", e.seq, "slotIdx", slotIdx, "kind", e.kind.String(), "tag", e.tag,
			"oldState", fmt.Sprintf("%#016x", e.oldState), "newState", fmt.Sprintf("%#016x", e.newState))
	}
}

// PoolConfig controls Pool sizing.
type PoolConfig struct {
	Slots int

	// WAL, when non-nil, is asked to flush up to the page's pd_lsn
	// before any dirty page is written to data files.
	WAL WALFlusher

	// LogPageImage, when non-nil, is invoked by MarkDirty on the
	// first mutation of each page after every checkpoint to emit
	// a full-page-image WAL record.
	LogPageImage func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error)

	// LogHintPageImage writes an XLOG_FPI_FOR_HINT record (MarkDirtyHint).
	LogHintPageImage func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error)

	// FullPageWrites mirrors upstream's full_page_writes GUC.
	FullPageWrites bool

	LogBtreeSplit            LogBtreeSplitFunc
	LogHeapInsert            LogHeapInsertFunc
	LogHeapMultiInsert       LogHeapMultiInsertFunc
	LogBtreeInsert           LogBtreeInsertFunc
	LogBtreeInsertUpper      LogBtreeInsertUpperFunc
	LogHeapDelete            LogHeapDeleteFunc
	LogHeapLock              LogHeapLockFunc
	LogHeapVacuum            LogHeapVacuumFunc
	LogBtreeVacuum           LogBtreeVacuumFunc
	WALFrontier              func() uint64
	LogBtreeUnlinkPage       LogBtreeUnlinkPageFunc
	LogBtreeNewRoot          LogBtreeNewRootFunc
	LogBtreeMarkPageHalfDead LogBtreeMarkPageHalfDeadFunc
	LogHeapFreeze            LogHeapFreezeFunc
	LogHeapHotUpdate         LogHeapHotUpdateFunc
	LogHeapUpdate            LogHeapUpdateFunc
	LogHeapPruneOpt          LogHeapPruneOptFunc
	LogSmgrCreate            func(rel RelFileNode, xid TransactionID) error
	// LogHeapVacuumCleanup emits VACUUM's second-heap-pass record
	// (M0145-0008v). nil falls back to MarkDirty.
	LogHeapVacuumCleanup LogHeapVacuumCleanupFunc
	// LogSmgrTruncateTo emits the truncate-to-N WAL record BEFORE the
	// physical file shrink (WAL-first, upstream XLOG_SMGR_TRUNCATE order).
	LogSmgrTruncateTo func(rel RelFileNode, keep BlockNumber) error
	LogChangeRecord   func(payload []byte) (LSN, error)

	// Logger receives FPI emission failures. nil means slog.Default().
	Logger *slog.Logger
}

// WALFlusher is the minimal WAL contract the buffer pool needs to
// enforce write-ahead ordering.
type WALFlusher interface {
	FlushUpTo(lsn uint64) error
	// WalRecords returns the lifetime total WAL records appended (M0122-0003).
	WalRecords() int64
	// WalBytes returns the lifetime total WAL record payload bytes (M0122-0003).
	WalBytes() int64
}

// The Log*Func hooks that take images receive the full-page images the record
// must carry, by block reference (Pool.LogChange); nil or missing: none.

// LogBtreeSplitFunc emits one atomic WAL record covering a B-tree page split.
// On a non-rightmost split sibBlk is the old right sibling whose btpo_prev is
// relinked to rightBlk and sibPage its post-relink image, so the relink is
// crash-atomic with the split; on a rightmost split sibBlk is
// InvalidBlockNumber and sibPage is nil.
//
// childBlk (M0130-S11.5b-3) is upstream's backup block 3: on an INTERNAL split
// it is the page one level down whose incomplete-split flag this insertion
// finishes, so redo can clear that flag under the same record. It is
// InvalidBlockNumber on a leaf split, where upstream has no cbuf either.
//
// prePage and newItem (M0130-S11.5b-2) describe the left half INCREMENTALLY:
// prePage is the split page as it stood before the rewrite and newItem the raw
// item whose insertion caused the split, which together let the encoder log
// "these items, cut here, with this one spliced in" instead of a page-sized
// image. Both may be nil — the encoder then logs the image, as it also does
// when the two cannot reproduce the page the primary wrote.
type LogBtreeSplitFunc func(rel RelFileNode, leftBlk, rightBlk BlockNumber, prePage, leftPage, rightPage Page, newItem []byte, sibBlk BlockNumber, sibPage Page, childBlk BlockNumber, images ...Page) (LSN, error)

// LogHeapInsertFunc emits one logical heap-insert redo record. initPage marks
// the first tuple on a freshly-initialised page (XLOG_HEAP_INIT_PAGE) so a
// heterogeneous PG standby PageInit's the page before applying (A9).
type LogHeapInsertFunc func(rel RelFileNode, blk BlockNumber, lineSlot uint16, tuple []byte, initPage bool, images ...Page) (LSN, error)

// LogHeapMultiInsertFunc emits one record for tuples that were added to a page
// together (XLOG_HEAP2_MULTI_INSERT). They have one xmin. offsets are their line
// numbers, last says that the caller has no more of them.
type LogHeapMultiInsertFunc func(rel RelFileNode, blk BlockNumber, offsets []uint16, tuples [][]byte, initPage, last bool, images ...Page) (LSN, error)

// LogBtreeInsertFunc emits one logical B-tree non-split insert redo record.
// `offnum` is the physical 1-based offset number the item was placed at, which
// replay re-inserts at verbatim (upstream xl_btree_insert.offnum; M0130-S11.4
// slice 3b-2c-ii-B2-b-ii). It is not a convenience: recovery cannot re-derive
// the slot by key, because that needs the index's comparison semantics and
// recovery holds a relfilenode with no catalog to resolve them from.
// A postingOff other than 0 says that the item, given as it was before, split
// the posting list at offnum-1 there (XLOG_BTREE_INSERT_POST).
type LogBtreeInsertFunc func(rel RelFileNode, blk BlockNumber, offnum, postingOff uint16, item []byte, images ...Page) (LSN, error)

// LogBtreeInsertUpperFunc emits the record for a downlink inserted into an
// internal page without a split: the parent insert at offnum plus clearing
// childBlk's incomplete-split flag, in one record (XLOG_BTREE_INSERT_UPPER).
type LogBtreeInsertUpperFunc func(rel RelFileNode, blk BlockNumber, offnum uint16, item []byte, childBlk BlockNumber, images ...Page) (LSN, error)

// TupleXmax is the xmax of a tuple as the records of delete, update and lock have
// it, and the transaction that writes the record. The xmax can be a MultiXactId.
// Moved says that an UPDATE has moved the row to another partition.
type TupleXmax struct {
	Xid, Xmax            TransactionID
	Infomask, Infomask2 uint16
	Moved                bool
}

// PageTupleXmax reads the xmax that xid has set. The caller holds the page's lock.
func PageTupleXmax(p Page, slot uint16, xid TransactionID) (TupleXmax, error) {
	tup, err := PageGetHeapTupleNoCopy(p, slot)
	return TupleXmax{xid, tup.Header.Xmax, tup.Header.Infomask, tup.Header.Infomask2, IsMovedToAnotherPartition(tup.Header.CTID)}, err
}

// LogHeapDeleteFunc emits one logical heap-delete (xmax stamp) redo record.
type LogHeapDeleteFunc func(rel RelFileNode, blk BlockNumber, lineSlot uint16, xmax TupleXmax, oldTuple []byte, images ...Page) (LSN, error)

// LogHeapLockFunc emits one row-lock WAL record.
type LogHeapLockFunc func(rel RelFileNode, blk BlockNumber, lineSlot uint16, xmax TupleXmax, images ...Page) (LSN, error)

// LogHeapVacuumFunc emits one logical heap-vacuum (page prune) redo record.
type LogHeapVacuumFunc func(rel RelFileNode, blk BlockNumber, deadSlots []uint16) (LSN, error)

// LogBtreeVacuumFunc emits one btree-vacuum redo record (PG's
// xl_btree_vacuum). M0130-S11.5c: the caller passes BOTH pages — the page as it
// was before the rewrite and the page it wrote — plus the physical offset
// numbers it deleted, so the encoder can check that "delete these offsets"
// reproduces the written page and fall back to a full-page image when it does
// not. `prePage` may be nil and `deleted` empty; that asks for the image form
// outright (the dedup-recovery rewrite is a consolidation, not a deletion).
//
// M0149-0033f: `updates` are the posting lists VACUUM shrank in place (PG's
// xl_btree_update array, nupdated); a partly-dead posting list is rewritten
// over its surviving TIDs, never deleted.
type LogBtreeVacuumFunc func(rel RelFileNode, blk BlockNumber, prePage, page Page, deleted []uint16, updates []BtreePostingUpdate, images ...Page) (LSN, error)

// BtreePostingUpdate is one xl_btree_update paired with the page offset number
// it applies to (nbtxlog.h). DeleteTIDs index the posting list's own TID array
// (0-based), not the page. It lives here, not in nbtree, so the WAL hook type
// can name it; nbtree.PostingUpdate is an alias.
type BtreePostingUpdate struct {
	Offset     uint16
	DeleteTIDs []uint16
}

// BtreeUnlinkPageRequest is the PHASE 2 half of btree page deletion — upstream's
// xl_btree_unlink_page (M0130-S11.5d-3b-2). It carries PAGES, not link fields:
// the encoder reads leftsib/rightsib/level off the target image and
// leafleftsib/leafrightsib/leaftopparent off the half-dead leaf's dummy high
// key, so the record cannot describe a page differently from the page the
// primary wrote (the discipline S11.5a established, and the reason the old
// native record's advisory control fields — including ParentRemoveSlot — are
// gone).
type BtreeUnlinkPageRequest struct {
	// TargetBlk / TargetPage are the page being unlinked. TargetPage is the
	// POST-mutation image: goopg relinks the nearest LIVE siblings rather than
	// the target's own btpo_prev/btpo_next (a vacuum pass marks a whole
	// adjacent run dead before unlinking any of it), so the pre-mutation links
	// on the page are not the blocks this record relinks.
	TargetBlk  BlockNumber
	TargetPage Page
	// SafeXid is the FullTransactionId BTPageSetDeleted stamps — the XID from
	// which the block becomes recyclable. Read from the cluster XID counter at
	// deletion time via Pool.BtreeRecycleHorizon (M0130-S11.5d-3c); 0 when no
	// horizon source is wired, which means "recyclable immediately".
	SafeXid uint64
	// LeafBlk / LeafPage are the half-dead leaf at the bottom of the subtree.
	// LeafBlk == TargetBlk (and LeafPage nil) for the single-page deletion
	// goopg performs; a deeper subtree registers the leaf as block 3.
	LeafBlk  BlockNumber
	LeafPage Page
	// MetaBlk / MetaPage select the _META variant; MetaBlk is
	// InvalidBlockNumber when the metapage is untouched.
	MetaBlk  BlockNumber
	MetaPage Page
	// Images are the full-page images to attach, by block reference.
	Images []Page
}

// LogBtreeUnlinkPageFunc emits the phase-2 page-deletion redo record.
type LogBtreeUnlinkPageFunc func(rel RelFileNode, req BtreeUnlinkPageRequest) (LSN, error)

// LogBtreeNewRootFunc emits the root-replacement record. A8: the record carries
// the new root page (backup block 0) and the updated metapage (backup block 2),
// so the caller passes both mutated pages rather than the (rootBlk, level,
// items) projection. M0130-S11.5a: they now ride as PG block DATA rather than
// full-page images (see wal.EncodeBtreeNewRootPG), which adds `leftChildBlk` —
// upstream's backup block 1, the child whose incomplete-split flag redo clears.
// Pass InvalidBlockNumber when the new root is a level-0 (leaf) root, which has
// no children; the encoder rejects the inconsistent combinations.
type LogBtreeNewRootFunc func(rel RelFileNode, rootBlk BlockNumber, rootPage Page, leftChildBlk BlockNumber, metaBlk BlockNumber, metaPage Page, images ...Page) (LSN, error)

// BtreeMarkPageHalfDeadRequest is the PHASE 1 half of btree page deletion —
// upstream's xl_btree_mark_page_halfdead (M0130-S11.5d-3b-2). Like its phase-2
// twin it passes the leaf PAGE: the record's leftblk/rightblk are read off it,
// never accepted from the caller.
type BtreeMarkPageHalfDeadRequest struct {
	LeafBlk  BlockNumber
	LeafPage Page
	// ParentBlk / POffset locate the downlink being retargeted-and-deleted.
	// POffset is a PHYSICAL OffsetNumber, and is never 0: upstream registers
	// the parent unconditionally and its redo reads it unconditionally.
	ParentBlk BlockNumber
	POffset   uint16
	// TopParent is the root of the subtree being deleted, or
	// InvalidBlockNumber when that is the leaf itself (goopg's only case so
	// far — it deletes one page at a time).
	TopParent BlockNumber
	// Images are the full-page images to attach, by block reference.
	Images []Page
}

// LogBtreeMarkPageHalfDeadFunc emits the phase-1 half-dead transition record.
type LogBtreeMarkPageHalfDeadFunc func(rel RelFileNode, req BtreeMarkPageHalfDeadRequest) (LSN, error)

// LogHeapFreezeFunc emits the M0080-0001 heap-freeze redo record.
// page is the page after the freeze: the PG record's freeze plans carry the
// frozen tuples' header fields (M0149-0002).
type LogHeapFreezeFunc func(rel RelFileNode, blk BlockNumber, page Page, frozenSlots []uint16, image Page) (LSN, error)

// LogHeapHotUpdateFunc emits one atomic HOT-update redo record. newSlot is the
// line-pointer slot the new tuple version landed at (PG's xl_heap_update
// new_offnum), and xmax the old version's.
type LogHeapHotUpdateFunc func(rel RelFileNode, blk BlockNumber, oldSlot, newSlot uint16, xmax TupleXmax, tupleBytes, oldTuple []byte, images ...Page) (LSN, error)

// LogHeapUpdateFunc emits one atomic NON-HOT heap-update redo record (B0.2,
// catalog ALTERs): old version at (oldBlk, oldSlot) gets xmax + forward ctid,
// new version lands at (newBlk, newSlot); oldBlk may equal newBlk.
type LogHeapUpdateFunc func(rel RelFileNode, oldBlk BlockNumber, oldSlot uint16, newBlk BlockNumber, newSlot uint16, xmax TransactionID, tupleBytes []byte, initPage bool, images ...Page) (LSN, error)

// LogHeapPruneOptFunc emits one page-pruning redo record: the redirected, the
// now-LP_DEAD and the now-unused line pointers (PruneResult's three lists).
type LogHeapPruneOptFunc func(rel RelFileNode, blk BlockNumber, redirects [][2]uint16, dead, unused []uint16, horizon TransactionID, image Page) (LSN, error)

// LogHeapVacuumCleanupFunc emits one VACUUM second-heap-pass record: the
// LP_DEAD items set LP_UNUSED once their index entries were removed.
type LogHeapVacuumCleanupFunc func(rel RelFileNode, blk BlockNumber, unused []uint16, image Page) (LSN, error)

// NewPool allocates a Pool of cfg.Slots fixed buffers backed by a
// Go-heap arena.
func NewPool(mgr *Manager, cfg PoolConfig) (*Pool, error) {
	if cfg.Slots <= 0 {
		return nil, fmt.Errorf("pool: Slots must be > 0, got %d", cfg.Slots)
	}
	a, err := newArena(cfg.Slots)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Pool{poolState: &poolState{
		mgr:                      mgr,
		arena:                    a,
		slots:                    make([]Slot, cfg.Slots),
		wal:                      cfg.WAL,
		logFPI:                   cfg.LogPageImage,
		logHintFPI:               cfg.LogHintPageImage,
		logBtreeSplit:            cfg.LogBtreeSplit,
		logHeapInsert:            cfg.LogHeapInsert,
		logHeapMultiInsert:       cfg.LogHeapMultiInsert,
		logBtreeInsert:           cfg.LogBtreeInsert,
		logBtreeInsertUpper:      cfg.LogBtreeInsertUpper,
		logHeapDelete:            cfg.LogHeapDelete,
		logHeapLock:              cfg.LogHeapLock,
		logHeapVacuum:            cfg.LogHeapVacuum,
		logBtreeVacuum:           cfg.LogBtreeVacuum,
		walFrontier:              cfg.WALFrontier,
		logBtreeUnlinkPage:       cfg.LogBtreeUnlinkPage,
		logBtreeNewRoot:          cfg.LogBtreeNewRoot,
		logBtreeMarkPageHalfDead: cfg.LogBtreeMarkPageHalfDead,
		logHeapFreeze:            cfg.LogHeapFreeze,
		logHeapHotUpdate:         cfg.LogHeapHotUpdate,
		logHeapUpdate:            cfg.LogHeapUpdate,
		logHeapPruneOpt:          cfg.LogHeapPruneOpt,
		logHeapVacuumCleanup:     cfg.LogHeapVacuumCleanup,
		logSmgrTruncateTo:        cfg.LogSmgrTruncateTo,
		logSmgrCreate:            cfg.LogSmgrCreate,
		logChangeRecord:          cfg.LogChangeRecord,
		logger:                   logger,
		bm:                       newBufmap(cfg.Slots),
		slotSema:                 make([]uint32, cfg.Slots),
		slotWaiters:              make([]atomic.Int32, cfg.Slots),
		slotEvents:               make([]slotEventRing, cfg.Slots),
	}}

	p.fullPageWrites.Store(cfg.FullPageWrites)
	p.SetWALLogHints(false)
	// Upstream defaults (pg_config_manual.h): DEFAULT_CHECKPOINT_FLUSH_AFTER=32,
	// DEFAULT_BGWRITER_FLUSH_AFTER=64, DEFAULT_BACKEND_FLUSH_AFTER=0 (never
	// enabled by default). initdb.Open overrides these from the live GUCs;
	// this keeps a bare NewPool (e.g. in tests) behaviourally real too.
	p.checkpointFlushAfterBlocks.Store(32)
	p.bgwriterFlushAfterBlocks.Store(64)
	// Initialise per-slot page pointers.
	for i := range p.slots {
		p.slots[i].page = a.slot(i)
		p.slots[i].idx = int32(i)
	}
	return p, nil
}

// LogBtreeSplit returns the configured atomic split-record hook.
//
// This hook and those for a new root, an internal insert and a page deletion
// are called directly, not through MarkDirtyChangeRecord, so they check
// themselves that the relation is logged. A temporary or unlogged index
// logged its splits but not the inserts before them, and recovery stopped at
// the first split: the server could not start after a crash.
func (p *Pool) LogBtreeSplit() LogBtreeSplitFunc {
	if p.logBtreeSplit == nil {
		return nil
	}
	return func(rel RelFileNode, leftBlk, rightBlk BlockNumber, prePage, leftPage, rightPage Page, newItem []byte, sibBlk BlockNumber, sibPage Page, childBlk BlockNumber, images ...Page) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logBtreeSplit(rel, leftBlk, rightBlk, prePage, leftPage, rightPage, newItem, sibBlk, sibPage, childBlk, images...)
	}
}

// LogPageImage returns the configured full-page-image hook.
func (p *Pool) LogPageImage() func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error) {
	if p.logFPI == nil {
		return nil
	}
	return func(rel RelFileNode, blk BlockNumber, page Page) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logFPI(rel, blk, page)
	}
}

// SetRelUnlogged marks rel (any fork; the relation is meant) as UNLOGGED, or
// clears the mark. Its main, FSM and VM forks are then written without WAL,
// as PG does for a relation whose RelationNeedsWAL is false; its init fork is
// still logged, because a crash restart rebuilds the relation from it.
// M0149-0003.
func (p *Pool) SetRelUnlogged(rel RelFileNode, on bool) {
	if p == nil {
		return
	}
	key := rel.Canonical()
	key.Fork = MainFork
	if on {
		p.unloggedRels.Store(key, struct{}{})
	} else {
		p.unloggedRels.Delete(key)
	}
}

// SetRelTemp marks rel as a temporary relation of backend: its files are
// named t<backend>_<relfilenode> (Manager.SetRelTemp) and, as
// RelationNeedsWAL is false for RELPERSISTENCE_TEMP, its changes are written
// without WAL. Call it before the relation's first file is created.
// M0149-0006a.
func (p *Pool) SetRelTemp(rel RelFileNode, backend uint32) {
	if p == nil {
		return
	}
	p.Manager().SetRelTemp(rel, backend, true)
	p.SetRelUnlogged(rel, true)
}

// RelUnlogged reports whether rel was marked by SetRelUnlogged or SetRelTemp.
func (p *Pool) RelUnlogged(rel RelFileNode) bool { return p.relSkipsWAL(rel) }

// relSkipsWAL reports whether a change to rel is written without WAL: any
// fork but the init fork of an UNLOGGED relation.
func (p *Pool) relSkipsWAL(rel RelFileNode) bool {
	if rel.Fork == InitFork {
		return false
	}
	key := rel.Canonical()
	key.Fork = MainFork
	_, ok := p.unloggedRels.Load(key)
	return ok
}

// RelNeedsWAL is RelationNeedsWAL: false for a temporary or unlogged relation.
func (p *Pool) RelNeedsWAL(rel RelFileNode) bool { return !p.relSkipsWAL(rel) }

// LogHeapInsert returns the configured heap-insert change-record hook.
func (p *Pool) LogHeapInsert() LogHeapInsertFunc { return p.logHeapInsert }

// LogHeapMultiInsert returns the hook for several tuples on one page.
func (p *Pool) LogHeapMultiInsert() LogHeapMultiInsertFunc { return p.logHeapMultiInsert }

// LogSmgrCreate emits XLOG_SMGR_CREATE for rel (its fork included), for a
// caller that creates a fork file without pinning a new block, such as an
// unlogged heap's empty init fork (heap_create_init_fork). No-op without a
// hook. M0149-0003.
func (p *Pool) LogSmgrCreate(rel RelFileNode, xid TransactionID) error {
	if p == nil || p.logSmgrCreate == nil {
		return nil
	}
	return p.logSmgrCreate(rel.Canonical(), xid)
}

// LogRelationCreate is RelationCreateStorage's log_smgrcreate for a relation
// whose empty main-fork file was created with the relation (CREATE TABLE,
// CREATE INDEX, a TOAST table, a SET TABLESPACE copy): XLOG_SMGR_CREATE at
// creation, so a standby has the file even if no row ever reaches it. A
// relation written without WAL (unlogged, temporary) is skipped, as PG skips
// it (RelationNeedsWAL). Once logged, PinNew does not log the create again
// for the relation's first block. M0149-0031a (recovery/t/031: a PG standby
// of a goopg primary could not open an empty table's file).
func (p *Pool) LogRelationCreate(rel RelFileNode, xid TransactionID) error {
	if p == nil || p.logSmgrCreate == nil {
		return nil
	}
	key := rel.Canonical()
	key.Fork = MainFork
	if p.relSkipsWAL(key) {
		return nil
	}
	// A relation already extended (an index build writes its metapage before
	// the caller registers the storage) had its create logged by PinNew.
	if n, err := p.mgr.NBlocks(key); err == nil && n > 0 {
		return nil
	}
	if _, loaded := p.createLogged.LoadOrStore(key, struct{}{}); loaded {
		return nil
	}
	return p.logSmgrCreate(key, xid)
}

// LogChangeRecord appends a pre-encoded WAL change record.
func (p *Pool) LogChangeRecord(payload []byte) (LSN, error) {
	if p == nil || p.logChangeRecord == nil {
		return 0, nil
	}
	return p.logChangeRecord(payload)
}

// LogBtreeInsert returns the configured btree non-split insert change-record hook.
func (p *Pool) LogBtreeInsert() LogBtreeInsertFunc { return p.logBtreeInsert }

// LogBtreeInsertUpper returns the configured internal-page insert hook.
func (p *Pool) LogBtreeInsertUpper() LogBtreeInsertUpperFunc {
	if p.logBtreeInsertUpper == nil {
		return nil
	}
	return func(rel RelFileNode, blk BlockNumber, offnum uint16, item []byte, childBlk BlockNumber, images ...Page) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logBtreeInsertUpper(rel, blk, offnum, item, childBlk, images...)
	}
}

// LogHeapDelete returns the configured heap-delete change-record hook.
func (p *Pool) LogHeapDelete() LogHeapDeleteFunc { return p.logHeapDelete }

// LogHeapLock returns the configured row-lock change-record emitter.
func (p *Pool) LogHeapLock() LogHeapLockFunc { return p.logHeapLock }

// LogHeapVacuum returns the configured heap-vacuum change-record hook.
func (p *Pool) LogHeapVacuum() LogHeapVacuumFunc { return p.logHeapVacuum }

// ErrWALAccountingLag is the storage-visible identity of the WAL writer's
// "requested LSN is beyond written WAL" sentinel (wal.ErrLSNNotWritten
// aliases it — wal imports storage, not vice versa). It signals a
// TRANSIENT position-accounting lag (an Append has returned but the
// writer's written-position mirror has not caught up, M0099 Path A) — a
// hint flush barrier captured from the WrittenLSN frontier can race it.
// Flush paths RETRY on it; treating it as fatal aborted eviction victims
// under scale-500 buffer pressure (C3-S3 hint-barrier regression).
var ErrWALAccountingLag = errors.New("wal: requested LSN is beyond written WAL")

// flushWALWithRetry drives p.wal.FlushUpTo(lsn), retrying the transient
// accounting-lag sentinel (bounded spin then micro-sleeps, mirroring the
// sync-commit path's loop in initdb.Open). Any other error is returned.
func (p *Pool) flushWALWithRetry(lsn uint64) error {
	for attempt := 0; ; attempt++ {
		err := p.wal.FlushUpTo(lsn)
		if err == nil || !errors.Is(err, ErrWALAccountingLag) {
			return err
		}
		if attempt < 100 {
			runtime.Gosched()
		} else {
			time.Sleep(200 * time.Microsecond)
		}
	}
}

// HasWALFrontier reports whether the hint flush-barrier source is wired
// (see hintFlushBarrier) — a precondition for LP_DEAD marking.
func (p *Pool) HasWALFrontier() bool { return p.walFrontier != nil }

// LogBtreeVacuum returns the configured btree-vacuum kept-items change-record emitter.
func (p *Pool) LogBtreeVacuum() LogBtreeVacuumFunc { return p.logBtreeVacuum }

// LogBtreeUnlinkPage returns the configured atomic page-deletion change-record emitter.
func (p *Pool) LogBtreeUnlinkPage() LogBtreeUnlinkPageFunc {
	if p.logBtreeUnlinkPage == nil {
		return nil
	}
	return func(rel RelFileNode, req BtreeUnlinkPageRequest) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logBtreeUnlinkPage(rel, req)
	}
}

// LogBtreeNewRoot returns the configured root-replacement change-record emitter.
func (p *Pool) LogBtreeNewRoot() LogBtreeNewRootFunc {
	if p.logBtreeNewRoot == nil {
		return nil
	}
	return func(rel RelFileNode, rootBlk BlockNumber, rootPage Page, leftChildBlk BlockNumber, metaBlk BlockNumber, metaPage Page, images ...Page) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logBtreeNewRoot(rel, rootBlk, rootPage, leftChildBlk, metaBlk, metaPage, images...)
	}
}

// LogBtreeMarkPageHalfDead returns the configured leaf-only half-dead transition emitter.
func (p *Pool) LogBtreeMarkPageHalfDead() LogBtreeMarkPageHalfDeadFunc {
	if p.logBtreeMarkPageHalfDead == nil {
		return nil
	}
	return func(rel RelFileNode, req BtreeMarkPageHalfDeadRequest) (LSN, error) {
		if p.relSkipsWAL(rel) {
			return 0, nil
		}
		return p.logBtreeMarkPageHalfDead(rel, req)
	}
}

// LogHeapFreeze returns the configured heap-freeze change-record emitter.
func (p *Pool) LogHeapFreeze() LogHeapFreezeFunc { return p.logHeapFreeze }

// LogHeapHotUpdate returns the configured HOT-update change-record hook.
func (p *Pool) LogHeapHotUpdate() LogHeapHotUpdateFunc { return p.logHeapHotUpdate }

// LogHeapUpdate returns the configured non-HOT heap-update change-record hook.
func (p *Pool) LogHeapUpdate() LogHeapUpdateFunc { return p.logHeapUpdate }

// LogHeapPruneOpt returns the configured opportunistic-pruning change-record hook.
func (p *Pool) LogHeapPruneOpt() LogHeapPruneOptFunc { return p.logHeapPruneOpt }

// LogHeapVacuumCleanup returns the VACUUM second-heap-pass record hook.
func (p *Pool) LogHeapVacuumCleanup() LogHeapVacuumCleanupFunc { return p.logHeapVacuumCleanup }

// BtreeRecycleHorizonFunc reports the two FullTransactionIds b-tree page
// deletion needs (M0130-S11.5d-3c):
//
//   - next: upstream's `ReadNextFullTransactionId()`, stamped into the deleted
//     page as its BTDeletedPageData.safexid;
//   - oldestVisible: the boundary `GlobalVisCheckRemovableFullXid` tests
//     against — the oldest XID any live snapshot can still see, below which a
//     deleted page can no longer be reached by an in-flight scan.
//
// Both are epoch-0 FullTransactionIds (goopg's 32-bit XID space widened; see
// btree.PGPageIsRecyclable).
type BtreeRecycleHorizonFunc func() (next, oldestVisible uint64)

// SetBtreeRecycleHorizon installs the page-deletion XID horizon source. Called
// once during startup wiring, after the transaction manager exists. When unset,
// b-tree deletion stamps safexid 0 and recycles blocks immediately — the
// pre-S11.5d-3c behaviour that throwaway pools in tests rely on.
func (p *Pool) SetBtreeRecycleHorizon(fn BtreeRecycleHorizonFunc) {
	if fn == nil {
		p.btreeRecycleHorizon.Store(nil)
		return
	}
	p.btreeRecycleHorizon.Store(&fn)
}

// BtreeRecycleHorizon returns the configured horizon source, or nil.
func (p *Pool) BtreeRecycleHorizon() BtreeRecycleHorizonFunc {
	if fn := p.btreeRecycleHorizon.Load(); fn != nil {
		return *fn
	}
	return nil
}

// SetFullPageWrites toggles full-page-image emission at runtime.
func (p *Pool) SetFullPageWrites(on bool) { p.fullPageWrites.Store(on) }

// FullPageWrites reports the current setting.
func (p *Pool) FullPageWrites() bool { return p.fullPageWrites.Load() }

// PublishRedoRecPtr publishes the checkpoint redo pointer that gates
// full-page-image emission (perf-optimize3-dash/03, option (b) — PG's
// CreateCheckPoint semantics): a page needs a fresh image iff its pd_lsn is
// <= the published redo, i.e. its last WAL-logged change predates the redo
// point crash recovery (or a standby restartpoint) will replay from.
// Publication IS the epoch boundary — there is no separately-timed per-slot
// reset to race, which is what closed the image-less replay window the old
// fpiSinceCheckpoint sweep left open (adversarial review F-1).
//
// Called by the checkpointer at checkpoint START (before the buffer flush),
// and by initdb.Open at startup with pg_control's checkPointCopy.redo so the
// first post-restart epoch is anchored correctly. Checkpoints are serialized,
// so a plain store suffices; the seed and the first checkpoint publication
// are monotone by construction.
func (p *Pool) PublishRedoRecPtr(redo uint64) {
	p.redoRecPtr.Store(redo)
}

// PublishRedoBarrier atomically (with respect to in-flight FPI decisions)
// samples the redo pointer via the caller-supplied closure and publishes it.
// The exclusive lock waits for every writer currently inside a
// needsImage->append critical section (RLock held by the MarkDirty*
// variants), so a record decided against the OLD redo always has
// LSN < the frontier the closure samples — i.e. < the NEW redo — and is
// covered by the previous epoch's image on any replay that starts at the new
// redo's checkpoint. sample must not acquire pool or slot locks (the
// checkpointer passes a WAL-frontier read). Returns the published redo.
func (p *Pool) PublishRedoBarrier(sample func() uint64) uint64 {
	p.fpiPublishMu.Lock()
	redo := sample()
	p.redoRecPtr.Store(redo)
	p.fpiPublishMu.Unlock()
	// Stale evicted watermarks are all <= the old redo frontier; against
	// the new redo they would force a re-image anyway, so drop them
	// rather than let the map grow across epochs.
	p.evictedImageMu.Lock()
	p.evictedImageLSN = nil
	p.evictedImageMu.Unlock()
	return redo
}

// stashEvictedImageLSN saves the slot's current page watermark under its
// current tag, so a later reload of the same page inherits it instead of
// re-arming first-touch imaging. Call BEFORE re-tagging the slot.
func (p *Pool) stashEvictedImageLSN(s *Slot) {
	lsn := s.nativeImageLSN.Load()
	if lsn == 0 || s.tag == (BufferTag{}) {
		return
	}
	p.evictedImageMu.Lock()
	if p.evictedImageLSN == nil {
		p.evictedImageLSN = make(map[BufferTag]uint64)
	}
	p.evictedImageLSN[s.tag] = lsn
	p.evictedImageMu.Unlock()
}

// takeEvictedImageLSN consumes (returns and deletes) the stashed watermark
// for tag; zero if none.
func (p *Pool) takeEvictedImageLSN(tag BufferTag) uint64 {
	p.evictedImageMu.Lock()
	lsn := p.evictedImageLSN[tag]
	if lsn != 0 {
		delete(p.evictedImageLSN, tag)
	}
	p.evictedImageMu.Unlock()
	return lsn
}

// dropEvictedImageLSN removes any stashed watermark for tag (fresh-page
// creation: a truncated-then-re-extended block must re-arm imaging).
func (p *Pool) dropEvictedImageLSN(tag BufferTag) {
	p.evictedImageMu.Lock()
	delete(p.evictedImageLSN, tag)
	p.evictedImageMu.Unlock()
}

// RedoRecPtr returns the currently published redo pointer (0 on a fresh
// cluster before any checkpoint — every page images on first touch, the safe
// direction).
func (p *Pool) RedoRecPtr() uint64 { return p.redoRecPtr.Load() }

// needsImage is the per-record FPI decision: the slot's last NATIVE image
// predates the published redo, so the page's first post-redo native-family
// modification must carry a fresh image (torn-page anchor for
// replay-from-redo). Callers hold fpiPublishMu.RLock (see
// PublishRedoBarrier); the read is a plain atomic — no page-byte access.
//
// Deliberately NOT pd_lsn: pd_lsn is stamped by both record families, and a
// canonical record's stamp must not suppress the native image (cross-family
// poisoning — see Slot.nativeImageLSN).
//
// LSN-base note: nativeImageLSN carries 1-based writer LSNs while the
// published redo is the 0-based redoLSN0 of the PG checkpoint record
// (= frontier pos + page-header leading). The mismatch errs only toward
// EXTRA images (every pre-publication LSN <= pos <= pos+leading); a needed
// image is never skipped. Do not renormalize one side alone.
func (p *Pool) needsImage(s *Slot) bool {
	return s.nativeImageLSN.Load() <= p.redoRecPtr.Load()
}

// Close flushes every dirty slot through smgr and releases the arena.
func (p *Pool) Close() error {
	flushErr := p.FlushAll()
	closeErr := p.arena.close()
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}

// NBlocks reports the number of blocks currently in rel.
func (p *Pool) NBlocks(rel RelFileNode) (BlockNumber, error) {
	rel = rel.Canonical()
	return p.mgr.NBlocks(rel)
}

// Exists reports whether rel's backing fork file is present on disk without
// creating it (mirrors smgrexists). See Manager.Exists.
// CachedNBlocks reports an already-open fork's size without a file-system
// call (see Manager.CachedNBlocks).
func (p *Pool) CachedNBlocks(rel RelFileNode) (BlockNumber, bool) {
	rel = rel.Canonical()
	return p.mgr.CachedNBlocks(rel)
}

func (p *Pool) Exists(rel RelFileNode) bool {
	rel = rel.Canonical()
	return p.mgr.Exists(rel)
}

// CreateFile eagerly creates rel's main-fork file on disk with zero blocks
// (mirrors smgrcreate). See Manager.CreateFile.
func (p *Pool) CreateFile(rel RelFileNode) error {
	rel = rel.Canonical()
	return p.mgr.CreateFile(rel)
}

// RelPath returns rel's fork path relative to the data directory (e.g.
// "base/5/16407"), for building the upstream-verbatim missing-file message.
func (p *Pool) RelPath(rel RelFileNode) string {
	rel = rel.Canonical()
	return p.mgr.RelPath(rel)
}

// Manager exposes the underlying storage manager.
func (p *Pool) Manager() *Manager { return p.mgr }

// BufferCounters returns the pool-wide cumulative shared-buffer hit/read
// tallies. EXPLAIN (ANALYZE, BUFFERS) diffs a before/after snapshot of this
// pair per plan node (internal/executor/instrument.go) to render PG's
// "Buffers: shared hit=N read=N" line — mirrors BufferUsage.shared_blks_hit /
// shared_blks_read (postgres/src/include/executor/instrument.h).
func (p *Pool) BufferCounters() (hit, read, dirtied, written int64) {
	return p.sharedHitCount.Load(), p.sharedReadCount.Load(), p.sharedDirtiedCount.Load(), p.sharedWrittenCount.Load()
}

// WalCounters returns the WAL writer's cumulative record and byte counters.
// EXPLAIN (WAL) diffs a before/after snapshot (M0122-0003).
// Returns 0,0 when WAL is nil (e.g. in tests that don't wire it).
func (p *Pool) WalCounters() (records, bytes int64) {
	if p.wal == nil {
		return 0, 0
	}
	return p.wal.WalRecords(), p.wal.WalBytes()
}

// AddReadTimeNanos accumulates n nanoseconds of real disk-read wait time
// into the pool-wide read-time tally. Called only from the OnPinDone hook
// when the pinning backend has track_io_timing enabled (see
// sharedReadTimeNanos's doc comment).
func (p *Pool) AddReadTimeNanos(n int64) {
	if n > 0 {
		p.sharedReadTimeNanos.Add(n)
		if p.usage != nil {
			p.usage.ReadTime.Add(n)
		}
	}
}

// ReadTimeNanos returns the pool-wide cumulative real time spent in disk
// reads by backends with track_io_timing on, backing pg_stat_io's
// read_time column (milliseconds) and EXPLAIN's I/O Timings.
func (p *Pool) ReadTimeNanos() int64 {
	return p.sharedReadTimeNanos.Load()
}

// AddWriteTimeNanos accumulates n nanoseconds of real dirty-victim flush
// wait time into the pool-wide write-time tally. Called only from the
// OnFlushDone hook when the evicting backend has track_io_timing enabled
// (see sharedWriteTimeNanos's doc comment).
func (p *Pool) AddWriteTimeNanos(n int64) {
	if n > 0 {
		p.sharedWriteTimeNanos.Add(n)
		if p.usage != nil {
			p.usage.WriteTime.Add(n)
		}
	}
}

// WriteTimeNanos returns the pool-wide cumulative real time spent flushing
// dirty victims by backends with track_io_timing on, backing pg_stat_io's
// write_time column (milliseconds).
func (p *Pool) WriteTimeNanos() int64 {
	return p.sharedWriteTimeNanos.Load()
}

// TotalPinCount returns the sum of every slot's pin count, plus the number of
// slots holding at least one pin. Both are sampled slot-by-slot without any
// pool-wide lock, so the pair is only exact on a quiesced pool — which is
// precisely the condition the leak test asserts under (before a scan, after
// the scan has finished or been closed).
//
// E-19 S2. §4.2 hazard 1 — "a prefetch that pins and never unpins" — is a
// surface no values suite can see: a leaked pin is not a wrong answer, it is a
// buffer that can never be evicted again. Asserting the balance needs the sum,
// and before this the only exported readers were SlotPinCount(tag) (which
// needs a tag the test would have to guess) and Capacity(). getPinCount is
// unexported, so a test in internal/executor could not compute it at all.
func (p *Pool) TotalPinCount() (total int64, slotsPinned int) {
	for i := range p.slots {
		if n := statePin(p.slots[i].state.Load()); n != 0 {
			total += int64(n)
			slotsPinned++
		}
	}
	return total, slotsPinned
}

// EvictionCount returns the pool-wide cumulative count of real victim
// evictions (backs pg_stat_io's evictions column).
func (p *Pool) EvictionCount() int64 {
	return p.sharedEvictionCount.Load()
}

// ExtendCount returns the pool-wide cumulative count of relation extensions
// (backs pg_stat_io's extends / extend_bytes columns).
func (p *Pool) ExtendCount() int64 {
	return p.sharedExtendCount.Load()
}

// AddExtendTimeNanos accumulates n nanoseconds of real relation-extension
// wait time into the pool-wide extend-time tally. Called only from the
// OnExtendDone hook when the extending backend has track_io_timing enabled
// (see sharedExtendTimeNanos's doc comment).
func (p *Pool) AddExtendTimeNanos(n int64) {
	if n > 0 {
		p.sharedExtendTimeNanos.Add(n)
		if p.usage != nil {
			p.usage.WriteTime.Add(n)
		}
	}
}

// ExtendTimeNanos returns the pool-wide cumulative real time spent
// extending relations by backends with track_io_timing on, backing
// pg_stat_io's extend_time column (milliseconds).
func (p *Pool) ExtendTimeNanos() int64 {
	return p.sharedExtendTimeNanos.Load()
}

// SetCheckpointFlushAfter sets the checkpointer's writeback threshold, in
// BLCKSZ pages (mirrors checkpoint_flush_after; <= 0 disables writeback for
// checkpointer-issued writes).
func (p *Pool) SetCheckpointFlushAfter(n int) {
	p.checkpointFlushAfterBlocks.Store(int32(n))
}

// SetBgwriterFlushAfter sets the bgwriter's writeback threshold, in BLCKSZ
// pages (mirrors bgwriter_flush_after; <= 0 disables writeback for
// bgwriter-issued writes).
func (p *Pool) SetBgwriterFlushAfter(n int) {
	p.bgwriterFlushAfterBlocks.Store(int32(n))
}

// CheckpointFlushAfter and BgwriterFlushAfter report the live thresholds.
func (p *Pool) CheckpointFlushAfter() int { return int(p.checkpointFlushAfterBlocks.Load()) }
func (p *Pool) BgwriterFlushAfter() int   { return int(p.bgwriterFlushAfterBlocks.Load()) }

// SetBackendFlushAfter sets the writeback threshold applied to a backend's
// own dirty-victim-eviction writes, in BLCKSZ pages (mirrors
// backend_flush_after; <= 0, the upstream default, disables it).
func (p *Pool) SetBackendFlushAfter(n int) {
	p.backendFlushAfterBlocks.Store(int32(n))
}

// CheckpointWritebackCount / CheckpointWritebackTimeNanos back pg_stat_io's
// (checkpointer, relation, normal) writeback / writeback_time cells.
func (p *Pool) CheckpointWritebackCount() int64 { return p.sharedCheckpointWritebackCount.Load() }
func (p *Pool) CheckpointWritebackTimeNanos() int64 {
	return p.sharedCheckpointWritebackTimeNanos.Load()
}

// BgwriterWritebackCount / BgwriterWritebackTimeNanos back pg_stat_io's
// (background writer, relation, normal) writeback / writeback_time cells.
func (p *Pool) BgwriterWritebackCount() int64 { return p.sharedBgwriterWritebackCount.Load() }
func (p *Pool) BgwriterWritebackTimeNanos() int64 {
	return p.sharedBgwriterWritebackTimeNanos.Load()
}

// BackendWritebackCount / BackendWritebackTimeNanos back pg_stat_io's
// (client backend, relation, normal) writeback / writeback_time cells.
func (p *Pool) BackendWritebackCount() int64 { return p.sharedBackendWritebackCount.Load() }
func (p *Pool) BackendWritebackTimeNanos() int64 {
	return p.sharedBackendWritebackTimeNanos.Load()
}

// AddCheckpointWritebackTimeNanos / AddBgwriterWritebackTimeNanos /
// AddBackendWritebackTimeNanos accumulate real wall-clock time spent in a
// context's SyncFileRangeHint call. Called only from the matching
// On*WritebackDone hook (see writeback.go / initdb.Open's wiring).
func (p *Pool) AddCheckpointWritebackTimeNanos(n int64) {
	if n > 0 {
		p.sharedCheckpointWritebackTimeNanos.Add(n)
	}
}

func (p *Pool) AddBgwriterWritebackTimeNanos(n int64) {
	if n > 0 {
		p.sharedBgwriterWritebackTimeNanos.Add(n)
	}
}

func (p *Pool) AddBackendWritebackTimeNanos(n int64) {
	if n > 0 {
		p.sharedBackendWritebackTimeNanos.Add(n)
	}
}

// CheckpointWrittenCount / CheckpointWriteTimeNanos back pg_stat_io's
// (checkpointer, relation, normal) writes / write_time cells.
func (p *Pool) CheckpointWrittenCount() int64 { return p.sharedCheckpointWrittenCount.Load() }
func (p *Pool) CheckpointWriteTimeNanos() int64 {
	return p.sharedCheckpointWriteTimeNanos.Load()
}

// BgwriterWrittenCount / BgwriterWriteTimeNanos back pg_stat_io's
// (background writer, relation, normal) writes / write_time cells.
func (p *Pool) BgwriterWrittenCount() int64 { return p.sharedBgwriterWrittenCount.Load() }
func (p *Pool) BgwriterWriteTimeNanos() int64 {
	return p.sharedBgwriterWriteTimeNanos.Load()
}

// AddCheckpointWriteTimeNanos / AddBgwriterWriteTimeNanos accumulate real
// wall-clock time spent in a context's dirty-page write. Called only from
// the matching On*WriteDone hook (see initdb.Open's wiring).
func (p *Pool) AddCheckpointWriteTimeNanos(n int64) {
	if n > 0 {
		p.sharedCheckpointWriteTimeNanos.Add(n)
	}
}

func (p *Pool) AddBgwriterWriteTimeNanos(n int64) {
	if n > 0 {
		p.sharedBgwriterWriteTimeNanos.Add(n)
	}
}

// SyncAllDataFiles fdatasyncs every open data file.
func (p *Pool) SyncAllDataFiles() error {
	if p.mgr == nil {
		return nil
	}
	return p.mgr.SyncAll()
}

// SetAsyncFlushBatchSize controls how many dirty slots FlushAllPaced batches.
func (p *Pool) SetAsyncFlushBatchSize(n int) {
	if n > MaxFlushBatchSize {
		n = MaxFlushBatchSize
	}
	if n < 0 {
		n = 0
	}
	p.asyncFlushBatchSize.Store(int32(n))
}

// MaxFlushBatchSize caps the per-batch dirty-slot count.
const MaxFlushBatchSize = 256

// flushBatchSize returns the effective batch size for FlushAllPaced.
func (p *Pool) flushBatchSize() int {
	n := int(p.asyncFlushBatchSize.Load())
	if n < 1 {
		return 1
	}
	return n
}

// NOTE: the Pool has no Prefetch hint. It had one until 2026-09-06 —
// `Pool.Prefetch(tag)` allocated a fresh 8 KiB buffer, handed it to
// Manager.PrefetchBlock and then DROPPED it, so the read could never serve
// the following Pin and its only effect was warming the OS page cache. It
// measured at 63.8% of allocation objects and 90.1% of allocation bytes on a
// serial TPC-H Q6, and removing it was 11.2% faster on a COLD page cache as
// well as 11.1% warm. Upstream reaches the same conclusion normatively:
// postgres/src/include/storage/read_stream.h:30-36 ("Explicit advice is known
// to perform worse than letting the kernel (at least Linux) detect sequential
// access") and heapam.c:1220 passes READ_STREAM_SEQUENTIAL from exactly the
// sequential heap scan that was this hint's only caller — and goopg's data
// files are plain buffered (smgr.go:616, no O_DIRECT), so Linux readahead is
// active. The smgr-level seam Manager.SetAIO/Manager.PrefetchBlock is KEPT:
// it is the entry point for a real StartReadBuffers/WaitReadBuffers-shaped
// prefetch, which is what a RANDOM-access caller (bitmap heap scan, or an
// index scan on a low-correlation index) would need. See
// docs/design/storage-prefetch-buffer/DESIGN.md.

// InvalidateRel evicts every slot currently bound to rel.
// TruncateRelationTail drops all blocks >= keep for rel: WAL-first (when the
// LogSmgrTruncateTo hook is wired), then buffer invalidation for the removed
// range, then the physical smgr truncate. Idempotent when the relation is
// already <= keep blocks.
func (p *Pool) TruncateRelationTail(rel RelFileNode, keep BlockNumber) error {
	rel = rel.Canonical()
	oldN, err := p.NBlocks(rel)
	if err != nil {
		return err
	}
	if keep >= oldN {
		return nil
	}
	if p.logSmgrTruncateTo != nil && !p.relSkipsWAL(rel) {
		if err := p.logSmgrTruncateTo(rel, keep); err != nil {
			return err
		}
	}
	for b := keep; b < oldN; b++ {
		p.invalidateBlock(BufferTag{Rel: rel, Block: b}, true)
	}
	return p.mgr.TruncateRelationTo(rel, keep)
}

func (p *Pool) InvalidateRel(rel RelFileNode) {
	rel = rel.Canonical()
	p.invalidateRel(rel, false)
}

// InvalidateRelForTruncate is InvalidateRel for a caller that holds the
// relation exclusively (TRUNCATE's AccessExclusiveLock): a slot still pinned
// can only be a transient pin — the bgwriter, the checkpointer, an
// autovacuum pass — so, as PG's DropRelationBuffers → InvalidateBuffer does,
// it waits for the pin to drop and discards the page instead of skipping it.
// InvalidateRel keeps skipping pinned slots: its other callers (rewrites,
// rollback, index builds) may hold a pin of their own.
func (p *Pool) InvalidateRelForTruncate(rel RelFileNode) {
	rel = rel.Canonical()
	p.invalidateRel(rel, true)
}

// DropRelBuffers is DropRelationBuffers (bufmgr.c) for a relation whose file is
// about to be removed: no page of it may be written afterwards. It waits for a
// pin to go away; a page still pinned after that stays in the pool but is no
// longer dirty. Left dirty, it made every later checkpoint fail, as its block
// does not exist.
func (p *Pool) DropRelBuffers(rel RelFileNode) {
	rel = rel.Canonical()
	p.invalidateRel(rel, true)
	for i := range p.slots {
		s := &p.slots[i]
		if s.tag.Rel != rel {
			continue
		}
		s.contentMu.Lock()
		for {
			st := s.state.Load()
			if s.tag.Rel != rel || !stateValid(st) || stateIO(st) {
				break
			}
			if s.state.CompareAndSwap(st, st&^slotDirtyBit) {
				slog.Warn("page of a dropped relation is still pinned", "rel", rel, "block", s.tag.Block, "pins", statePin(st))
				break
			}
		}
		s.contentMu.Unlock()
	}
}

// DropDatabaseBuffers discards every buffer of database dbOid without
// writing it (bufmgr.c DropDatabaseBuffers). The caller has checkpointed
// and holds the database exclusively (movedb), so no page is dirty and a
// pin can only be transient. M0149-0030a.
func (p *Pool) DropDatabaseBuffers(dbOid uint32) {
	dbOid = StorageDBOid(dbOid)
	match := func(t BufferTag) bool { return t.Rel.DBOid == dbOid }
	for i := range p.slots {
		s := &p.slots[i]
		if !match(s.tag) {
			continue
		}
		p.invalidateSlot(s, int32(i), match, true, true)
	}
}

func (p *Pool) invalidateRel(rel RelFileNode, waitPins bool) {
	for i := range p.slots {
		s := &p.slots[i]
		if s.tag.Rel != rel {
			continue
		}
		p.invalidateSlot(s, int32(i), func(t BufferTag) bool { return t.Rel == rel }, waitPins, true)
	}
}

// invalidateWaitLimit bounds how long invalidateSlot waits for a pinned
// slot to be released before giving up on it. PG's InvalidateBuffer waits
// without bound (bufmgr.c: "this could be an infinite loop if the refcount
// is messed up"); a goopg pin leak must not hang a TRUNCATE forever.
var invalidateWaitLimit = 10 * time.Second

// invalidateSlot is InvalidateBuffer (bufmgr.c) for one slot whose tag
// matches: it retries until the slot is discarded, no longer holds a
// matching page, or (in flight) has been told to discard. A pinned slot is
// waited out when waitPins is set and skipped otherwise. The former
// single-shot version also dropped a slot whose state CAS lost a race, so
// a concurrent state change (usage-count bump, clock-sweep decrement) — or,
// for TRUNCATE, a transient pin (bgwriter, checkpointer, autovacuum) — left
// the truncated relation's dirty page valid under its old tag; once the
// relation was re-extended past it, that page's eviction flush wrote a
// block past the new end — "flush victim: write … blk 677: out of range
// (nblocks=50)" in the 2026-11-03 nightly (AI-20261103-004134-005).
//
// With waitWrite it returns only when no write of the discarded page is under way. The
// bgwriter, the checkpointer and an evicting backend hold the slot's content
// lock, not a pin, from their last check of the slot to the end of the write;
// InvalidateBuffer waits for that I/O (WaitIO). Without the wait the page
// landed after the caller had truncated and rebuilt the file: a ROLLBACK of
// TRUNCATE + INSERT then lost the rows of a restored page. M0146-0205.
func (p *Pool) invalidateSlot(s *Slot, idx int32, match func(BufferTag) bool, waitPins, waitWrite bool) {
	var deadline time.Time
	backoff := 10 * time.Microsecond
	for {
		st := s.state.Load()
		tag := s.tag
		if !match(tag) {
			return
		}
		if stateIO(st) {
			// In-flight eviction flush / pin-load of this relation's page.
			// PG's DropRelationBuffers takes the buffer content lock (which
			// waits out the I/O) and DISCARDS the dirty page of the
			// invalidated relation without writing it. A claim has already
			// cleared valid+dirty, so the plain bit-clear below cannot reach
			// the slot; bumping the generation instead makes the in-flight
			// flush discard itself (see the claimGen check in evictVictim).
			if p.bumpSlotGen(s, tag, st) {
				if waitWrite {
					s.waitForWriter()
				}
				return
			}
			continue
		}
		if !stateValid(st) {
			return
		}
		if statePin(st) > 0 {
			if !waitPins {
				return
			}
			// PG: "We assume the reason for it to be pinned is that ...
			// someone else is flushing the page out. Wait for the IO to
			// finish" and retry.
			if deadline.IsZero() {
				deadline = time.Now().Add(invalidateWaitLimit)
			} else if time.Now().After(deadline) {
				return
			}
			time.Sleep(backoff)
			if backoff < time.Millisecond {
				backoff *= 2
			}
			continue
		}
		newSt := st &^ (slotValidBit | slotDirtyBit)
		if s.state.CompareAndSwap(st, newSt) {
			p.bmDelete(tag, idx)
			p.tombstones.Add(1)
			if waitWrite {
				s.waitForWriter()
			}
			return
		}
	}
}

// waitForWriter returns once whoever held the slot's content lock has let go.
func (s *Slot) waitForWriter() {
	s.contentMu.Lock()
	s.contentMu.Unlock() //nolint:staticcheck // only the wait matters
}

// bumpSlotGen stamps a generation bump onto a slot observed in st, used to
// signal in-flight claim holders (evictVictim/pin-load) that their page's
// relation was invalidated underneath them. Best-effort CAS: a concurrent
// state change means its owner already observed something newer; callers
// that must deliver the signal retry on false.
func (p *Pool) bumpSlotGen(s *Slot, tag BufferTag, st uint64) bool {
	g := stateGen(st)
	newSt := (st &^ slotGenMask) | (uint64((g+1)&0x7FFF) << slotGenShift)
	ok := s.state.CompareAndSwap(st, newSt)
	p.traceSlotEvent(s.idx, evReleaseVictimSlot, tag, st, newSt)
	return ok
}

// InvalidateBlock evicts the slot bound to tag if it exists and is unpinned
// (retrying a CAS that loses a race; an in-flight slot is told to discard). It
// does not wait for a write of the block: the writer itself calls it, from
// Manager.OnBlockWritten, while it holds the slot's content lock.
func (p *Pool) InvalidateBlock(tag BufferTag) { p.invalidateBlock(tag, false) }

func (p *Pool) invalidateBlock(tag BufferTag, waitWrite bool) {
	tag.Rel = tag.Rel.Canonical()
	slotIdx, _ := p.bm.Lookup(tag)
	if slotIdx < 0 {
		return
	}
	slot := &p.slots[slotIdx]
	p.invalidateSlot(slot, slotIdx, func(t BufferTag) bool { return t == tag }, false, waitWrite)
	if p.hotStandby.Load() && stateValid(slot.state.Load()) && slot.tag == tag {
		p.staleMu.Lock()
		p.staleBlocks = append(p.staleBlocks, tag)
		p.staleMu.Unlock()
	}
}

// ReplayTruncated discards, on a hot standby, the pages from n on of a fork that
// replay truncated (smgrtruncate's DropRelationBuffers). An index page left
// behind led queries to rows of before the TRUNCATE. The replayed lock keeps
// queries away, so a pin can only be transient.
func (p *Pool) ReplayTruncated(rel RelFileNode, n BlockNumber) {
	if !p.hotStandby.Load() {
		return
	}
	rel = rel.Canonical()
	match := func(t BufferTag) bool { return t.Rel == rel && t.Block >= n }
	for i := range p.slots {
		if s := &p.slots[i]; match(s.tag) {
			p.invalidateSlot(s, int32(i), match, true, true)
		}
	}
}

// SetHotStandby tells the pool that WAL replay, which writes the data files
// directly, is changing pages under the queries that read through the pool.
//
// PostgreSQL's replay changes the shared buffer itself, so there is one copy
// of a page. Here a query can hold a page pinned while replay rewrites its
// block, and InvalidateBlock has to leave a pinned slot alone. Two rules keep
// the copies from drifting apart:
//   - hint bits set by a query do not make the page dirty (MarkDirtyHint), so
//     the background writer never puts an old copy over a replayed page;
//   - a slot that was pinned gets the new content from RefreshStaleBlocks,
//     which replay calls after each record.
//
// Without them the standby lost replayed rows and then stopped replaying for
// good. M0146-0161.
func (p *Pool) SetHotStandby(on bool) { p.hotStandby.Store(on) }

// RefreshStaleBlocks rereads the blocks replay rewrote while a query had them
// pinned, under the content lock. Only the replaying goroutine writes the
// files of a standby, and it is the caller, so what it reads is current.
func (p *Pool) RefreshStaleBlocks() {
	p.staleMu.Lock()
	tags := p.staleBlocks
	p.staleBlocks = nil
	p.staleMu.Unlock()
	for _, tag := range tags {
		s, ok := p.TryPin(tag)
		if !ok {
			continue // evicted meanwhile: the next pin reads the file
		}
		page := make(Page, BlockSize)
		if err := p.mgr.ReadBlock(tag.Rel, tag.Block, page); err == nil {
			s.Lock()
			copy(s.page, page)
			s.Unlock()
		}
		p.Unpin(s)
	}
}

// ErrNoBuffer is returned when every slot is pinned and the clock
// sweep can't find a victim.
var ErrNoBuffer = errors.New("no available buffer (all pinned)")

// bmInsert and bmDelete are the sole call sites that touch p.bm.Insert/
// p.bm.Delete (M-NIGHTLY AI-20260708-064334-001, 14th loop) — routing
// every bufmap mutation through these two funcs lets OnBufmapInsert/
// OnBufmapDelete observe every (tag, slotIdx) ownership change in bufmap's
// own true lock order, with no extra synchronization of their own (the
// hook runs synchronously inside bufmap's Insert/Delete call, still
// holding bufmap's internal mu). Zero cost when both hooks are nil.
func (p *Pool) bmInsert(tag BufferTag, slotIdx int32, gen uint32) bool {
	ok := p.bm.Insert(tag, slotIdx, gen)
	if p.OnBufmapInsert != nil {
		p.OnBufmapInsert(tag, slotIdx, gen, ok)
	}
	return ok
}

func (p *Pool) bmDelete(tag BufferTag, slotIdx int32) {
	p.bm.Delete(tag, slotIdx)
	if p.OnBufmapDelete != nil {
		p.OnBufmapDelete(tag, slotIdx)
	}
}

// tryPinSlot attempts to increment the pin count on slotIdx atomically,
// verifying the slot is valid, not in IO, and has the expected generation.
// Returns the slot on success, or nil on failure (caller should retry/fallback).
func (p *Pool) tryPinSlot(slotIdx int32, gen uint32) *Slot {
	s := &p.slots[slotIdx]
	for {
		old := s.state.Load()
		if !stateValid(old) || stateIO(old) {
			return nil
		}
		if stateGen(old) != gen {
			return nil // ABA
		}
		pinCount := statePin(old)
		if pinCount >= maxPinCount {
			return nil
		}
		usage := stateUsage(old)
		if usage < maxUsageCount {
			usage++
		}
		newSt := (old &^ (slotPinMask | slotUsageMask)) | (pinCount + 1) | (usage << slotUsageShift)
		if s.state.CompareAndSwap(old, newSt) {
			return s
		}
	}
}

// releaseVictimSlot returns a victim slot back to the free pool when we
// decide not to use it (e.g., because we found the tag already published
// by another goroutine). MUST be called with pinMu held.
// Wakes any goroutines waiting on this slot's IO via per-slot semaphore.
func (p *Pool) releaseVictimSlot(victimIdx int) {
	n := p.slotWaiters[victimIdx].Load()
	s := &p.slots[victimIdx]
	prevSt := s.state.Load()
	s.state.Store(0)
	p.traceSlotEvent(int32(victimIdx), evReleaseVictimSlot, s.tag, prevSt, 0)
	for i := int32(0); i < n; i++ {
		runtimeshim.SemaRelease(&p.slotSema[victimIdx])
	}
}

// claimVictim finds a victim slot using clock-sweep and atomically sets
// ioInflight, clearing valid+dirty. Returns (idx, wasDirty, oldTag, claimGen).
// claimGen is the generation stamped by the successful claim; evictVictim
// re-checks it before flushing: a concurrent InvalidateRel/InvalidateBlock
// bumps it, signaling the flush to discard (PG DropRelationBuffers parity).
// MUST be called with pinMu held.
func (p *Pool) claimVictim() (victimIdx int, wasDirty bool, oldTag BufferTag, claimGen uint32, err error) {
	n := len(p.slots)
	if n == 0 {
		return 0, false, BufferTag{}, 0, ErrNoBuffer
	}
	maxProbes := n * (maxUsageCount + 2)
	for probe := 0; probe < maxProbes; probe++ {
		i := int(p.clockHand.Add(1)-1) % n
		s := &p.slots[i]
		old := s.state.Load()

		if statePin(old) != 0 {
			continue // pinned
		}
		if stateIO(old) {
			continue // another goroutine is evicting this slot
		}

		usage := stateUsage(old)
		if usage > 0 {
			// Decrement usage (second-chance). Best-effort.
			newSt := (old &^ slotUsageMask) | ((usage - 1) << slotUsageShift)
			s.state.CompareAndSwap(old, newSt)
			continue
		}

		wasValid := stateValid(old)
		dirty := stateDirty(old)

		// Track dirty-victim stats.
		if wasValid {
			p.totalVictimCount.Add(1)
			if dirty {
				p.dirtyVictimCount.Add(1)
			}
		}

		// Claim: set ioInflight, bump gen to invalidate in-flight fast-path CAS.
		curGen := stateGen(old)
		newGen := (curGen + 1) & 0x7FFF
		newSt := slotIOBit | (uint64(newGen) << slotGenShift)
		if s.state.CompareAndSwap(old, newSt) {
			tag := s.tag
			if !wasValid {
				tag = BufferTag{}
			}
			p.numAllocs.Add(1)
			p.traceSlotEvent(int32(i), evClaimVictim, tag, old, newSt)
			return i, wasValid && dirty, tag, newGen, nil
		}
		// Another goroutine modified this slot concurrently; try next.
	}
	return 0, false, BufferTag{}, 0, ErrNoBuffer
}

// evictVictim flushes (if dirty) and removes the old tag from bufmap.
// MUST be called with pinMu held.
func (p *Pool) evictVictim(victimIdx int, wasDirty bool, oldTag BufferTag, claimGen uint32) error {
	if oldTag == (BufferTag{}) {
		return nil // slot was free
	}
	p.sharedEvictionCount.Add(1)
	if !wasDirty {
		// M-NIGHTLY investigation aid (AI-20260708-064334-001): the
		// "clean" fast path below assumes on-disk content already
		// matches in-memory content. When DebugValidateCleanEvictions is
		// set, verify that assumption directly; a mismatch is definitive
		// proof the dirty bit was wrong at eviction time. Off by default
		// (zero cost). See TestVerifyBtreeEngineSilentOnRealConcurrentContended.
		if p.DebugValidateCleanEvictions {
			p.debugValidateCleanEviction(victimIdx, oldTag)
		}
		// Nothing to flush: the on-disk content already matches, so it's
		// safe to retire the tag immediately.
		st := p.slots[victimIdx].state.Load()
		p.traceSlotEvent(int32(victimIdx), evEvictVictimClean, oldTag, st, st)
		p.bmDelete(oldTag, int32(victimIdx))
		p.tombstones.Add(1)
		p.maybeCompact()
		return nil
	}
	s := &p.slots[victimIdx]
	p.traceSlotEvent(int32(victimIdx), evEvictVictimDirty, oldTag, s.state.Load(), s.state.Load())
	// Release pinMu while doing IO so other goroutines can proceed.
	p.pinMu.Unlock()
	s.contentMu.Lock()
	if p.OnFlushWait != nil {
		p.OnFlushWait()
	}
	// A concurrent InvalidateRel/InvalidateBlock (TRUNCATE / DROP / vacuum
	// tail truncate) bumps this slot's generation while our claim is in
	// flight (the claim cleared valid+dirty, so the invalidation's plain
	// bit-CAS cannot reach the slot). PG's DropRelationBuffers takes the
	// content lock and DISCARDS the dirty page of the invalidated relation
	// — it never writes it. Mirror that: on a generation mismatch skip the
	// flush and retire the slot as if the page were clean. Writing the
	// stale image can land past a concurrent TRUNCATE's new end, and
	// goopg's smgr rejects writes beyond nblocks (smgr.go writeBlock):
	// the nightly pgbench "flush victim: write … blk N: out of range
	// (nblocks=0)" abort of the client's next statement (AI-20261031-
	// 002109-005) was exactly this race — pgbench's per-workload
	// `truncate pgbench_history` racing the eviction of a dirty history
	// page from the previous workload.
	if stateGen(s.state.Load()) != claimGen {
		p.traceSlotEvent(int32(victimIdx), evInvalidateGenBump, oldTag, s.state.Load(), s.state.Load())
		s.contentMu.Unlock()
		p.pinMu.Lock()
		p.bmDelete(oldTag, int32(victimIdx))
		p.tombstones.Add(1)
		p.maybeCompact()
		return nil
	}
	recordIOTrace(oldTag, "preFlush", s.page)
	flushErr := p.flushSlot(oldTag, s.page)
	if p.OnFlushDone != nil {
		p.OnFlushDone(p)
	}
	s.contentMu.Unlock()
	p.pinMu.Lock()
	// Delete from bufmap only AFTER the flush has durably landed: the
	// slot's IO-inflight bit (set by claimVictim) keeps a concurrent
	// Pin(oldTag) waiting on this slot's semaphore for the whole flush,
	// so deleting earlier let such a waiter fall through to a bufmap
	// miss and race its own fresh disk read against this write — often
	// winning and caching the pre-flush (stale/virgin) page forever
	// under a different slot (M-NIGHTLY loop 13 root cause). Any
	// waiters that queued up during the flush are released below, by
	// which point the delete is already visible to them.
	p.bmDelete(oldTag, int32(victimIdx))
	p.tombstones.Add(1)
	p.maybeCompact()
	if n := p.slotWaiters[victimIdx].Load(); n > 0 {
		for i := int32(0); i < n; i++ {
			runtimeshim.SemaRelease(&p.slotSema[victimIdx])
		}
	}
	if flushErr != nil {
		// Residual window: the slot's generation was bumped (TRUNCATE/DROP
		// invalidation) between the pre-write gen check above and the
		// write's r.mu acquisition, and the concurrent truncate landed
		// first, so the write correctly failed against storage that is
		// gone. PG's DropRelationBuffers discards this page, so discard
		// it too. A flush failure on an un-invalidated slot is a real
		// defect: propagate it unchanged.
		if stateGen(s.state.Load()) != claimGen {
			p.traceSlotEvent(int32(victimIdx), evInvalidateGenBump, oldTag, s.state.Load(), s.state.Load())
			return nil
		}
		return flushErr
	}
	p.countWritten()
	p.accountBackendWrite(oldTag)
	return nil
}

// debugValidateCleanEviction is an M-NIGHTLY investigation aid
// (AI-20260708-064334-001) gated by DebugValidateCleanEvictions. It
// re-reads oldTag's block from disk and compares it byte-for-byte
// against the slot's in-memory content; a mismatch proves the "clean"
// (non-dirty) eviction path was about to silently discard unflushed
// content. Only called when the flag is set, so it costs nothing by
// default. Remove once the eviction-race root cause is fixed.
func (p *Pool) debugValidateCleanEviction(victimIdx int, oldTag BufferTag) {
	diskCopy := make(Page, BlockSize)
	if err := p.mgr.ReadBlock(oldTag.Rel, oldTag.Block, diskCopy); err != nil {
		return
	}
	mem := p.slots[victimIdx].page
	if bytes.Equal(diskCopy, mem) {
		return
	}
	firstDiff, lastDiff, ndiff := -1, -1, 0
	for i := 0; i < len(diskCopy) && i < len(mem); i++ {
		if diskCopy[i] != mem[i] {
			if firstDiff < 0 {
				firstDiff = i
			}
			lastDiff = i
			ndiff++
		}
	}
	p.logger.Error("BUG: clean-eviction content mismatch (M-NIGHTLY AI-20260708-064334-001)",
		"tag", oldTag, "slotIdx", victimIdx, "firstDiffByte", firstDiff,
		"lastDiffByte", lastDiff, "ndiffBytes", ndiff,
		"diskLSN", MustHeader(diskCopy).LSN(), "memLSN", MustHeader(mem).LSN())
	if p.DebugTraceSlotEvents {
		p.dumpSlotEvents(int32(victimIdx))
		p.dumpCrossSlotEventsForTag(oldTag)
	}
}

// dumpCrossSlotEventsForTag is a one-shot M-NIGHTLY investigation aid
// (AI-20260708-064334-001): scans every slot's event ring for any event
// touching tag, to check whether two different physical slots ever both
// recorded activity for the same tag concurrently (which bufmap's Insert
// mutex is supposed to make impossible). Only called from the already
// DebugTraceSlotEvents-gated debugValidateCleanEviction path.
func (p *Pool) dumpCrossSlotEventsForTag(tag BufferTag) {
	for slotIdx := range p.slotEvents {
		ring := &p.slotEvents[slotIdx]
		pos := ring.pos.Load()
		start := uint64(0)
		if pos > slotEventRingSize {
			start = pos - slotEventRingSize
		}
		for i := start; i < pos; i++ {
			e := ring.events[i%slotEventRingSize]
			if e.tag != tag {
				continue
			}
			p.logger.Error("cross-slot-event (M-NIGHTLY AI-20260708-064334-001)",
				"seq", e.seq, "slotIdx", slotIdx, "kind", e.kind.String(), "tag", e.tag,
				"oldState", fmt.Sprintf("%#016x", e.oldState), "newState", fmt.Sprintf("%#016x", e.newState))
		}
	}
}

// DumpEventsForTag is the exported, string-returning sibling of
// dumpCrossSlotEventsForTag (M-NIGHTLY AI-20260708-064334-001, 5th loop): scans
// every slot's event ring for any event touching tag and returns them as
// formatted lines, oldest first across all slots, for a caller outside this
// package (e.g. a btree-layer investigation test) to log/cross-reference
// against its own write-path trace. Requires DebugTraceSlotEvents to have
// been true for the events to exist; returns nil otherwise.
func (p *Pool) DumpEventsForTag(tag BufferTag) []string {
	var out []string
	for slotIdx := range p.slotEvents {
		ring := &p.slotEvents[slotIdx]
		pos := ring.pos.Load()
		start := uint64(0)
		if pos > slotEventRingSize {
			start = pos - slotEventRingSize
		}
		for i := start; i < pos; i++ {
			e := ring.events[i%slotEventRingSize]
			if e.tag != tag {
				continue
			}
			out = append(out, fmt.Sprintf("seq=%d slotIdx=%d kind=%s tag=%v oldState=%#016x newState=%#016x",
				e.seq, slotIdx, e.kind.String(), e.tag, e.oldState, e.newState))
		}
	}
	return out
}

// PinNew pins the next-after-end block of rel for writing without
// reading from disk. Returns the block number the slot represents.
// The smgr-create WAL record (emitted when this creates block 0) carries
// xid=0; transactional relfile creation should use PinNewWithXID so the
// record is PG-faithful and routes to decoded replay (A9).
func (p *Pool) PinNew(rel RelFileNode) (*Slot, BlockNumber, error) {
	rel = rel.Canonical()
	return p.pinNewXID(rel, InvalidTransactionID)
}

// PinNewWithXID is PinNew with the creating transaction's xid stamped onto the
// block-0 smgr-create WAL record. Callers that create a fresh relfile inside a
// transaction (heap/index/TOAST creation) pass ctx.Tx.XID here.
func (p *Pool) PinNewWithXID(rel RelFileNode, createXID TransactionID) (*Slot, BlockNumber, error) {
	rel = rel.Canonical()
	return p.pinNewXID(rel, createXID)
}

func (p *Pool) pinNewXID(rel RelFileNode, createXID TransactionID) (*Slot, BlockNumber, error) {
	rel = rel.Canonical()
	p.pinMu.Lock()

	victimIdx, wasDirty, oldTag, claimGen, err := p.claimVictim()
	if err != nil {
		p.pinMu.Unlock()
		return nil, InvalidBlockNumber, err
	}
	s := &p.slots[victimIdx]

	if err := p.evictVictim(victimIdx, wasDirty, oldTag, claimGen); err != nil {
		p.releaseVictimSlot(victimIdx)
		p.pinMu.Unlock()
		return nil, InvalidBlockNumber, fmt.Errorf("flush victim: %w", err)
	}

	// Initialize page and extend the relation. Release pinMu during IO.
	p.pinMu.Unlock()
	s.contentMu.Lock()
	if err := InitPage(s.page); err != nil {
		s.contentMu.Unlock()
		p.pinMu.Lock()
		p.releaseVictimSlot(victimIdx)
		p.pinMu.Unlock()
		return nil, InvalidBlockNumber, err
	}
	if p.OnExtendWait != nil {
		p.OnExtendWait()
	}
	blk, err := p.mgr.Extend(rel, s.page)
	if p.OnExtendDone != nil {
		p.OnExtendDone(p)
	}
	s.contentMu.Unlock()
	if err != nil {
		p.pinMu.Lock()
		p.releaseVictimSlot(victimIdx)
		p.pinMu.Unlock()
		return nil, InvalidBlockNumber, err
	}
	p.sharedExtendCount.Add(1)
	p.pinMu.Lock()

	// Emit SmgrCreate WAL record on first block creation.
	if blk == 0 && p.logSmgrCreate != nil && !p.relSkipsWAL(rel) && !p.consumeCreateLogged(rel) {
		if emitErr := p.logSmgrCreate(rel, createXID); emitErr != nil {
			p.logger.Error("SmgrCreate WAL emission failed", "rel", rel, "err", emitErr)
		}
	}

	tag := BufferTag{Rel: rel, Block: blk}

	// Publish this slot as valid+dirty+pinned.
	gen := stateGen(s.state.Load())
	prevSt := s.state.Load()
	p.stashEvictedImageLSN(s) // preserve the evicted page's watermark
	s.tag = tag
	s.nativeImageLSN.Store(0)  // fresh page in this slot: re-arm first-touch image
	p.dropEvictedImageLSN(tag) // fresh block: any stale stash must not suppress its image
	newSt := slotValidBit | slotDirtyBit | uint64(1) | (uint64(1) << slotUsageShift) | (uint64(gen) << slotGenShift)
	s.state.Store(newSt)
	p.traceSlotEvent(int32(victimIdx), evPinNewPublish, tag, prevSt, newSt)

	// Insert into bufmap. Under pinMu, no other goroutine can insert the same tag.
	if !p.bmInsert(tag, int32(victimIdx), gen) {
		// Another goroutine published this block while we were inside Extend:
		// the block joins nblocks the instant Extend returns, so a concurrent
		// Pin misses the bufmap and loads it into a slot of its own.
		//
		// We MUST give ours up. Keeping an un-mapped valid+dirty publication
		// (the pre-M0131-S30.3 "fall through" branch) leaves two live slots for
		// one block: the un-mapped one is a normal clock-sweep victim, so its
		// near-empty image is later written back over whatever the mapped slot
		// accumulated, and every subsequent HOT update on the resurrected page
		// re-uses line pointers that the WAL already spent (S30.3's
		// new_off = 2, 3, 4 … signature).
		//
		// Un-publish, then re-acquire through the normal Pin path — unlike a
		// bare tryPinSlot it also waits out the winner's in-flight read instead
		// of failing on stateIO. The page the winner reads is exactly the
		// initialized image Extend just wrote to disk, so nothing is lost.
		p.traceSlotEvent(int32(victimIdx), evReleaseVictimSlot, tag, s.state.Load(), 0)
		s.tag = BufferTag{}
		p.releaseVictimSlot(victimIdx)
		p.pinMu.Unlock()
		existing, err := p.Pin(tag)
		if err != nil {
			return nil, InvalidBlockNumber, err
		}
		return existing, blk, nil
	}

	p.pinMu.Unlock()
	return s, blk, nil
}

// ExtendRelationBatch appends n empty, initialized blocks to rel as a
// single batched smgr write, and returns the block number of the first
// new block; subsequent blocks occupy firstBlk+1 .. firstBlk+n-1.
//
// Unlike PinNew, no buffer slot is pinned and no bufmap entry is
// published — the new pages live on disk only. Subsequent heap-insert
// calls find them via FSM (the caller registers FSM entries for the
// added blocks per
// `docs/design/perf-optimize/07-wal-fsm-insert.md` §3).
//
// If the relation transitions from empty to non-empty (firstBlk == 0)
// the SmgrCreate WAL record is emitted exactly once, matching the
// invariant pinned by PinNew. Foundation 2 of 3 for M0107-0007 slice C;
// the executor consumer (`selectInsertPage`) lands after the third
// foundation (`Pool.SlotPinCount`, blocked on M0107-0006).
func (p *Pool) ExtendRelationBatch(rel RelFileNode, n int) (BlockNumber, error) {
	rel = rel.Canonical()
	return p.ExtendRelationBatchWithXID(rel, n, InvalidTransactionID)
}

// ExtendRelationBatchWithXID is ExtendRelationBatch with the creating
// transaction's xid stamped onto the block-0 smgr-create WAL record (A9).
func (p *Pool) ExtendRelationBatchWithXID(rel RelFileNode, n int, createXID TransactionID) (BlockNumber, error) {
	rel = rel.Canonical()
	if n <= 0 {
		return InvalidBlockNumber, fmt.Errorf("ExtendRelationBatch: n=%d must be > 0", n)
	}
	// One zero-initialized page is reused for every block; the heap-insert
	// caller fills the headers and tuples on the next Pin+MarkDirty cycle.
	page := make([]byte, BlockSize)
	if err := InitPage(page); err != nil {
		return InvalidBlockNumber, err
	}
	first, err := p.mgr.ExtendBatch(rel, page, n)
	if err != nil {
		return InvalidBlockNumber, err
	}
	if first == 0 && p.logSmgrCreate != nil && !p.relSkipsWAL(rel) && !p.consumeCreateLogged(rel) {
		if emitErr := p.logSmgrCreate(rel, createXID); emitErr != nil {
			p.logger.Error("SmgrCreate WAL emission failed",
				"rel", rel, "err", emitErr)
		}
	}
	return first, nil
}

// Pin returns the slot holding tag, reading from disk if necessary.
// The slot's pinCount is incremented; the caller MUST call Unpin.
//
// BM_IO_IN_PROGRESS: when multiple goroutines miss the cache for the same
// tag simultaneously, only one issues a disk read (the winner). The others
// wait via per-slot semaphore until the IO completes, then find the slot valid.
//
// Fast path (cache hit): lock-free Lookup + CAS, no mutex.
// Slow path (cache miss / IO wait): acquires pinMu.
func (p *Pool) Pin(tag BufferTag) (*Slot, error) {
	tag.Rel = tag.Rel.Canonical()
	for {
		// Fast path: tag is cached and valid (no IO in flight).
		slotIdx, gen := p.bm.Lookup(tag)
		if slotIdx >= 0 {
			s := &p.slots[slotIdx]
			old := s.state.Load()

			if stateValid(old) && !stateIO(old) && stateGen(old) == gen {
				// Slot is valid and ready: try CAS to increment pin.
				pinCount := statePin(old)
				if pinCount >= maxPinCount {
					return nil, ErrNoBuffer
				}
				usage := stateUsage(old)
				if usage < maxUsageCount {
					usage++
				}
				newSt := (old &^ (slotPinMask | slotUsageMask)) | (pinCount + 1) | (usage << slotUsageShift)
				if s.state.CompareAndSwap(old, newSt) {
					p.countHit()
					return s, nil
				}
				// CAS failed (concurrent pin/unpin); retry fast path.
				continue
			}
		}

		// Slow path: cache miss, IO in flight, or transient state.
		if s, err := p.pinSlow(tag); s != nil || err != nil {
			return s, err
		}
		// pinSlow returned nil,nil: spurious wakeup or ABA; retry from top.
	}
}

// pinSlow is the slow path for Pin: acquires pinMu, re-checks the bufmap,
// waits for in-flight IO to complete, or performs a full cache-miss eviction+read.
//
// Returns (slot, nil) on success, (nil, err) on hard error,
// (nil, nil) to signal the caller to retry the fast path.
func (p *Pool) pinSlow(tag BufferTag) (*Slot, error) {
	p.pinMu.Lock()
	defer p.pinMu.Unlock()

	for {
		slotIdx, gen := p.bm.Lookup(tag)
		if slotIdx >= 0 {
			s := &p.slots[slotIdx]
			old := s.state.Load()

			if stateIO(old) {
				// IO in flight: wait for it to complete via per-slot semaphore.
				// Increment waiter count under pinMu so the loader sees us.
				p.slotWaiters[slotIdx].Add(1)
				p.pinMu.Unlock()
				if p.OnBufferIOWait != nil {
					p.OnBufferIOWait()
				}
				runtimeshim.SemaAcquire(&p.slotSema[slotIdx])
				p.slotWaiters[slotIdx].Add(-1)
				p.pinMu.Lock()
				continue // re-check after wakeup
			}

			if stateValid(old) && stateGen(old) == gen {
				// Valid: try to pin.
				if s2 := p.tryPinSlot(slotIdx, gen); s2 != nil {
					p.countHit()
					return s2, nil
				}
				// tryPinSlot failed (race): retry
				continue
			}

			// Slot in unexpected state (just evicted?): retry Lookup.
			continue
		}

		// Cache miss: load the page from disk.
		return p.pinLoad(tag)
	}
}

// pinLoad loads tag from disk into a victim slot. Called under pinMu.
// Returns (slot, nil) on success, (nil, err) on error.
func (p *Pool) pinLoad(tag BufferTag) (*Slot, error) {
	// Find a victim.
	victimIdx, wasDirty, oldTag, claimGen, err := p.claimVictim()
	if err != nil {
		return nil, err
	}
	s := &p.slots[victimIdx]

	// Evict the old contents.
	if err := p.evictVictim(victimIdx, wasDirty, oldTag, claimGen); err != nil {
		p.releaseVictimSlot(victimIdx)
		return nil, fmt.Errorf("flush victim: %w", err)
	}

	// Re-check after eviction in case another goroutine already loaded this tag.
	if existingIdx, existingGen := p.bm.Lookup(tag); existingIdx >= 0 {
		if existing := p.tryPinSlot(existingIdx, existingGen); existing != nil {
			p.releaseVictimSlot(victimIdx)
			return existing, nil
		}
	}

	// Publish tag in bufmap with ioInflight set. Any concurrent Lookup will
	// see the slot and wait in the "stateIO" branch above.
	gen := stateGen(s.state.Load())
	p.stashEvictedImageLSN(s) // preserve the evicted page's watermark
	s.tag = tag
	// Slot reused for a different page: inherit the watermark stashed when
	// this page was last evicted (zero if none — first-touch re-arms).
	s.nativeImageLSN.Store(p.takeEvictedImageLSN(tag))
	if !p.bmInsert(tag, int32(victimIdx), gen) {
		// Another goroutine (in a concurrent PinNew?) published this tag.
		p.traceSlotEvent(int32(victimIdx), evReleaseVictimSlot, tag, s.state.Load(), 0)
		s.tag = BufferTag{}
		p.releaseVictimSlot(victimIdx)
		return nil, nil // caller retries
	}

	// Release pinMu during the disk read so other goroutines can proceed.
	p.pinMu.Unlock()
	s.contentMu.Lock()
	if p.OnPinWait != nil {
		p.OnPinWait()
	}
	ioErr := p.readFault(tag)
	if ioErr == nil {
		ioErr = p.mgr.ReadBlock(tag.Rel, tag.Block, s.page)
	}
	if ioErr == nil && p.OnBlockReload != nil {
		p.OnBlockReload(tag, s.page)
	}
	if p.OnPinDone != nil {
		p.OnPinDone(p)
	}
	s.contentMu.Unlock()
	p.pinMu.Lock()

	if ioErr != nil {
		p.bmDelete(tag, int32(victimIdx))
		p.tombstones.Add(1)
		s.tag = BufferTag{}
		p.releaseVictimSlot(victimIdx) // also wakes per-slot sema waiters
		return nil, ioErr
	}

	// Transition to valid+pinned. Read waiter count under pinMu before
	// clearing ioInflight so no new waiters can arrive between read and wake.
	//
	// E-19 S3: this used to be an absolute Store with the pin hard-coded to 1.
	// It is now publishValid(extraPin=1) — a CAS that MERGES — so that this
	// path and ReadOp.Finish (which already holds its caller's pin, taken at
	// claim time) share one publish and cannot drift. Under pinLoad nothing
	// can hold a pin here, so the merge is arithmetically identical to the
	// Store it replaces.
	n := p.slotWaiters[victimIdx].Load()
	p.publishValid(s, gen, 1)
	for i := int32(0); i < n; i++ {
		runtimeshim.SemaRelease(&p.slotSema[victimIdx])
	}
	p.countRead()
	return s, nil
}

// readFault consults the DebugReadFault seam. Always nil in production.
func (p *Pool) readFault(tag BufferTag) error {
	if p.DebugReadFault == nil {
		return nil
	}
	return p.DebugReadFault(tag)
}

// Capacity returns the total number of buffer slots in the pool.
func (p *Pool) Capacity() int { return len(p.slots) }

// TryPin returns the pool slot for tag if it is already cached.
// Returns (nil, false) when the tag is not in the pool.
func (p *Pool) TryPin(tag BufferTag) (*Slot, bool) {
	tag.Rel = tag.Rel.Canonical()
	slotIdx, gen := p.bm.Lookup(tag)
	if slotIdx < 0 {
		return nil, false
	}
	s := &p.slots[slotIdx]
	for {
		old := s.state.Load()
		if !stateValid(old) || stateIO(old) {
			return nil, false
		}
		if stateGen(old) != gen {
			return nil, false
		}
		pinCount := statePin(old)
		if pinCount >= maxPinCount {
			return nil, false
		}
		usage := stateUsage(old)
		if usage < maxUsageCount {
			usage++
		}
		newSt := (old &^ (slotPinMask | slotUsageMask)) | (pinCount + 1) | (usage << slotUsageShift)
		if s.state.CompareAndSwap(old, newSt) {
			return s, true
		}
	}
}

// SlotPinCount returns the current pin count for tag's slot, or 0 if
// tag is not currently mapped. Lock-free; safe for concurrent use.
//
// Consumers outside the Pin/Unpin core (e.g. M0107-0007 FSM hot-page
// avoidance in selectInsertPage) use this helper to avoid inlining
// slotState bit-mask arithmetic.
func (p *Pool) SlotPinCount(tag BufferTag) int32 {
	tag.Rel = tag.Rel.Canonical()
	slotIdx, gen := p.bm.Lookup(tag)
	if slotIdx < 0 {
		return 0
	}
	s := &p.slots[slotIdx]
	st := s.state.Load()
	if !stateValid(st) || stateGen(st) != gen {
		return 0
	}
	return int32(statePin(st))
}

// Cleanup locks (M0145-0008q). PG moves tuple bytes on a heap page (prune,
// vacuum repack) only under a cleanup lock: the exclusive content lock, held
// while the caller's pin is the page's only pin (bufmgr.c
// LockBufferForCleanup / ConditionalLockBufferForCleanup /
// IsBufferCleanupOK). A backend that holds a pin may then keep reading a
// tuple after it drops the content lock, because nothing can compact the page
// under it. A new pin taken while the cleanup lock is held is harmless: the
// new pinner reads nothing until it gets the content lock.
//
// goopg has no per-backend private refcount, so "only pin" is the shared pin
// count equal to 1. A caller that holds two pins on the same page itself
// (a scan's plus an updater's) therefore never gets the cleanup lock, which
// PG's conditional variant also refuses.

// IsCleanupOK reports whether a caller that already holds s's exclusive
// content lock and one pin holds the page's only pin (PG IsBufferCleanupOK).
func (p *Pool) IsCleanupOK(s *Slot) bool {
	return statePin(s.state.Load()) == 1
}

// ConditionalLockForCleanup takes s's cleanup lock without waiting (PG
// ConditionalLockBufferForCleanup). It returns false, holding no content
// lock, when the content lock is busy or another pin exists. The caller
// holds one pin.
func (p *Pool) ConditionalLockForCleanup(s *Slot) bool {
	if !s.contentMu.TryLock() {
		return false
	}
	if p.IsCleanupOK(s) {
		latchTook(s)
		return true
	}
	s.contentMu.Unlock()
	return false
}

// cleanupLockMaxBackoff caps the wait between LockForCleanup retries.
const cleanupLockMaxBackoff = 10 * time.Millisecond

// LockForCleanup takes s's cleanup lock, waiting until the caller's pin is
// the only one (PG LockBufferForCleanup). PG sleeps until the last other
// unpinner signals it (BM_PIN_COUNT_WAITER); this retries with a capped
// backoff instead, dropping the content lock between attempts so the other
// pinners can finish their page. The caller holds one pin and must not hold
// a second pin on s, or this never returns.
func (p *Pool) LockForCleanup(s *Slot) {
	backoff := 50 * time.Microsecond
	for {
		s.contentMu.Lock()
		if p.IsCleanupOK(s) {
			latchTook(s)
			return
		}
		s.contentMu.Unlock()
		time.Sleep(backoff)
		if backoff *= 2; backoff > cleanupLockMaxBackoff {
			backoff = cleanupLockMaxBackoff
		}
	}
}

// Unpin decrements the slot's pin count via CAS.
func (p *Pool) Unpin(s *Slot) {
	for {
		old := s.state.Load()
		pinCount := statePin(old)
		if pinCount == 0 {
			panic(fmt.Sprintf("unpin underflow on tag %v", s.tag))
		}
		newSt := (old &^ slotPinMask) | (pinCount - 1)
		if s.state.CompareAndSwap(old, newSt) {
			return
		}
	}
}

// MarkDirtyHint marks s dirty for a hint (a heap hint bit, an LP_DEAD index
// mark), which has no WAL record of its own: MarkBufferDirtyHint. A crash may
// lose it.
//
// With data checksums (or wal_log_hints) a torn write of such a page would
// fail its checksum with nothing in the WAL to repair it, so the first hint
// after the checkpoint's redo pointer writes an XLOG_FPI_FOR_HINT and moves
// pd_lsn. A page that is dirty already needs none: its first change logged an
// image, or the running checkpoint still writes it under the old redo pointer.
//
// The caller holds the page's exclusive content lock.
//
// On a hot standby the page keeps the hint in memory only (SetHotStandby), as
// MarkBufferDirtyHint does during recovery when hint bits need WAL.
func (p *Pool) MarkDirtyHint(s *Slot) {
	if p.hotStandby.Load() {
		return
	}
	// Raise the pool-wide hint flush barrier to the CURRENT WAL frontier:
	// any commit record the hint's oracle observed is already appended,
	// so flushing up to the frontier before this page reaches disk makes
	// the hint's premises durable first (async-commit hole; see the
	// hintFlushBarrier field doc).
	if p.walFrontier != nil {
		f := p.walFrontier()
		for {
			cur := p.hintFlushBarrier.Load()
			if f <= cur || p.hintFlushBarrier.CompareAndSwap(cur, f) {
				break
			}
		}
	}
	if s.state.Load()&slotDirtyBit != 0 {
		return
	}
	if p.hintsNeedWAL.Load() && p.logHintFPI != nil && p.fullPageWrites.Load() && !p.relSkipsWAL(s.tag.Rel) {
		p.fpiPublishMu.RLock()
		defer p.fpiPublishMu.RUnlock()
		if p.needsImage(s) {
			lsn, err := p.logHintFPI(s.tag.Rel, s.tag.Block, s.page)
			if err != nil {
				// The page stays clean, so the hint is not written.
				p.logger.Warn("hint full-page-image WAL emit failed",
					"rel", s.tag.Rel, "block", s.tag.Block, "err", err)
				return
			}
			MustHeader(s.page).SetLSN(lsn)
			s.nativeImageLSN.Store(uint64(lsn))
		}
	}
	p.setDirty(s, evMarkDirty)
}

// SetWALLogHints is wal_log_hints: hints are logged as with data checksums
// (XLogHintBitIsNeeded).
func (p *Pool) SetWALLogHints(on bool) {
	p.hintsNeedWAL.Store(on || p.mgr.cfg.ChecksumsEnabled)
}

// setDirty sets the dirty bit. For a logged change it is called before
// fpiPublishMu is released: a checkpoint that publishes its redo pointer after
// the record must find the page dirty, or neither the file nor the WAL to
// replay would have the change (MarkBufferDirty comes before XLogInsert).
func (p *Pool) setDirty(s *Slot, ev slotEventKind) {
	for {
		old := s.state.Load()
		if old&slotDirtyBit != 0 {
			return
		}
		newSt := old | slotDirtyBit
		if s.state.CompareAndSwap(old, newSt) {
			p.countDirtied()
			p.traceSlotEvent(s.idx, ev, s.tag, old, newSt)
			return
		}
	}
}

// MarkDirty flags the slot as having been mutated.
func (p *Pool) MarkDirty(s *Slot) {
	// M0131-S26 pd_lsn completeness guard (GOOPG_PDLSN_ASSERT=1, report-only):
	// plain MarkDirty advances pd_lsn only as a side effect of the first-touch
	// FPI, so a caller that emitted a record and came here leaves the page
	// behind its own record. See pdlsn_assert.go for why "plain MarkDirty in a
	// WAL-wired runtime" is the observable form of that invariant, and use
	// MarkDirtyUnlogged for a mutation that deliberately has no record.
	p.reportUnstampedMarkDirty(s, 0)
	p.markDirtyCore(s, "markDirty")
}

// MarkDirtyUnlogged is plain MarkDirty for a mutation that deliberately emits no
// WAL record — the class-B sites of the M0131-S26 audit
// (docs/design/0131-0033): MultiXact lock stamps, whose membership is transient
// in-memory state that a heap-lock record structurally cannot describe, and the
// in-place shared-catalog writes to pg_database. Semantics are identical to
// MarkDirty (first-touch image, dirty bit, no pd_lsn stamp of its own); the
// difference is that naming the reason at the call site both documents the
// exemption and keeps the pd_lsn guard's report down to the sites that still
// need classifying. reason is documentation for the reader — the guard does not
// consume it.
func (p *Pool) MarkDirtyUnlogged(s *Slot, reason string) {
	_ = reason
	p.markDirtyCore(s, "markDirtyUnlogged")
}

func (p *Pool) markDirtyCore(s *Slot, note string) {
	if p.logFPI == nil || !p.fullPageWrites.Load() || p.relSkipsWAL(s.tag.Rel) {
		p.setDirty(s, evMarkDirty)
		return
	}
	p.fpiPublishMu.RLock()
	defer p.fpiPublishMu.RUnlock()
	p.maybeEmitFPI(s)
	p.setDirty(s, evMarkDirty)
}

// MarkDirtyHintBit marks s dirty for a hint-bit-only write (MarkDirtyHint).
func (p *Pool) MarkDirtyHintBit(s *Slot) {
	// Unified with MarkDirtyHint (C3-S3 review: identical CAS twin, and
	// heap hint bits share the same commit-durability dependency — the
	// barrier covers both).
	p.MarkDirtyHint(s)
}

// MarkDirtyWithLSN records an explicit page LSN and marks the slot dirty.
// Callers of the WithLSN variants log their own image-bearing multi-page
// records (e.g. btree split left+right+sibling images), so the LSN also
// advances the native-image watermark.
func (p *Pool) MarkDirtyWithLSN(s *Slot, lsn LSN) {
	s.contentMu.Lock()
	MustHeader(s.page).SetLSN(lsn)
	s.contentMu.Unlock()
	s.nativeImageLSN.Store(uint64(lsn))
	p.markDirtyWithLSNCommon(s)
}

// MarkDirtyWithLSNLocked is the variant for callers that already hold s.contentMu.
func (p *Pool) MarkDirtyWithLSNLocked(s *Slot, lsn LSN) {
	MustHeader(s.page).SetLSN(lsn)
	s.nativeImageLSN.Store(uint64(lsn))
	p.markDirtyWithLSNCommon(s)
}

func (p *Pool) markDirtyWithLSNCommon(s *Slot) {
	p.setDirty(s, evMarkDirtyWithLSNLocked)
}

// MarkDirtyForceFPI emits a fresh full-page image, overriding any stale FPI.
//
// The image is the WAL record of the change (the catalog btree and catalog
// heap writers log their page edits this way), so it is written whatever
// full_page_writes says: PG's REGBUF_FORCE_IMAGE / log_newpage take the image
// even when doPageWrites is false (XLogRecordAssemble, xloginsert.c). Gating
// it on full_page_writes left those edits out of the WAL entirely, and a PG
// standby of a full_page_writes=off goopg primary never saw the pg_proc index
// entries of a CREATE EXTENSION (M0149-0029e).
func (p *Pool) MarkDirtyForceFPI(s *Slot) {
	if p.logFPI == nil || p.relSkipsWAL(s.tag.Rel) {
		p.setDirty(s, evMarkDirty)
		return
	}
	p.fpiPublishMu.RLock()
	defer p.fpiPublishMu.RUnlock()
	tag := s.tag
	pageCopy := make(Page, BlockSize)
	copy(pageCopy, s.page)
	if lsn, err := p.logFPI(tag.Rel, tag.Block, pageCopy); err == nil {
		MustHeader(s.page).SetLSN(lsn)
		s.nativeImageLSN.Store(uint64(lsn))
	}
	p.setDirty(s, evMarkDirty)
}

// ChangeBlock is one page of a change record that registers several.
type ChangeBlock struct {
	Slot *Slot // nil: the record does not register this block
	// WillInit: redo rebuilds the page from the record alone
	// (REGBUF_WILL_INIT), so it never needs an image.
	WillInit bool
}

// LogChange writes one WAL record for a change of several pages. blocks[i] is
// the record's block reference i. As XLogRecordAssemble does, it decides for
// each page alone whether this is its first change since the redo pointer; the
// emitter receives those pages in images (nil for the others) and attaches
// them to the record itself. A separate XLOG_FPI after the record does not do:
// replay would apply the change to the torn page first.
//
// The pages already have the change, and the caller holds their exclusive
// content locks. The emitter must not keep the images: they are the buffers.
func (p *Pool) LogChange(emitter func(images []Page) (LSN, error), blocks ...ChangeBlock) error {
	p.fpiPublishMu.RLock()
	defer p.fpiPublishMu.RUnlock()
	images := make([]Page, len(blocks))
	for i, b := range blocks {
		if b.Slot == nil {
			continue
		}
		if p.relSkipsWAL(b.Slot.tag.Rel) {
			for _, b := range blocks {
				if b.Slot != nil {
					p.setDirty(b.Slot, evMarkDirtyChangeRecord)
				}
			}
			return nil
		}
		if !b.WillInit && p.needsImage(b.Slot) && p.fullPageWrites.Load() {
			images[i] = b.Slot.page
		}
	}
	lsn, err := emitter(images)
	if err != nil {
		return err
	}
	for _, b := range blocks {
		if b.Slot != nil {
			p.stampChange(b.Slot, lsn, b.WillInit)
		}
	}
	return nil
}

// stampChange gives a page the LSN of the record that holds its change, and
// marks it dirty. The caller holds fpiPublishMu.
func (p *Pool) stampChange(s *Slot, lsn LSN, willInit bool) {
	MustHeader(s.page).SetLSN(lsn)
	if willInit || p.needsImage(s) {
		// The record holds the page. With full_page_writes off it counts
		// too, as pd_lsn does in XLogRecordAssemble.
		s.nativeImageLSN.Store(uint64(lsn))
	}
	p.setDirty(s, evMarkDirtyChangeRecord)
}

// MarkDirtyChangeRecordImage is LogChange for a record with one page: image is
// that page when the record must carry it, else nil.
func (p *Pool) MarkDirtyChangeRecordImage(s *Slot, emitter func(image Page) (LSN, error)) error {
	p.fpiPublishMu.RLock()
	defer p.fpiPublishMu.RUnlock()
	if p.relSkipsWAL(s.tag.Rel) {
		p.setDirty(s, evMarkDirtyChangeRecord)
		return nil
	}
	var image Page
	if p.needsImage(s) && p.fullPageWrites.Load() {
		image = s.page
	}
	lsn, err := emitter(image)
	if err != nil {
		return err
	}
	p.stampChange(s, lsn, false)
	return nil
}

// MarkDirtyWillInitRecord is MarkDirtyChangeRecord for a record whose block
// reference re-initialises the whole page (REGBUF_WILL_INIT, e.g.
// XLOG_SEQ_LOG): XLogRecordAssemble never takes a full-page image for such a
// block (REGBUF_WILL_INIT implies REGBUF_NO_IMAGE), because redo rebuilds the
// page from the record alone. So the change record is always written — never
// replaced by a separate XLOG_FPI, which would hide the record's meaning from
// a standby's replay (a replayed XLOG_SEQ_LOG refreshes the standby's sequence
// state) — and it is the page's image watermark. M-NIGHTLY
// AI-20261211-003156-001.
func (p *Pool) MarkDirtyWillInitRecord(s *Slot, emitter func() (LSN, error)) error {
	return p.LogChange(func([]Page) (LSN, error) { return emitter() }, ChangeBlock{Slot: s, WillInit: true})
}

// MarkDirtyChangeRecord is for a change whose record is itself a page image:
// a page that needs an image gets the XLOG_FPI instead of the emitter's record.
// A record that means anything more goes through MarkDirtyChangeRecordImage.
func (p *Pool) MarkDirtyChangeRecord(s *Slot, emitter func() (LSN, error)) error {
	// RLock spans the FPI decision AND the record append so a concurrent
	// redo publication cannot land between them (PublishRedoBarrier).
	p.fpiPublishMu.RLock()
	defer p.fpiPublishMu.RUnlock()
	err := func() error {
		tag := s.tag
		if p.relSkipsWAL(tag.Rel) {
			return nil // RelationNeedsWAL is false: no record (M0149-0003)
		}
		needFPI := p.needsImage(s)

		if needFPI {
			if p.logFPI != nil && p.fullPageWrites.Load() {
				pageCopy := make(Page, BlockSize)
				copy(pageCopy, s.page)
				lsn, err := p.logFPI(tag.Rel, tag.Block, pageCopy)
				if err != nil {
					return err
				}
				MustHeader(s.page).SetLSN(lsn)
				s.nativeImageLSN.Store(uint64(lsn))
			} else if emitter != nil {
				lsn, err := emitter()
				if err != nil {
					return err
				}
				MustHeader(s.page).SetLSN(lsn)
				// Legacy mode (no logFPI): the change record itself is the
				// replay anchor; treat it as the image watermark.
				s.nativeImageLSN.Store(uint64(lsn))
			}
		} else {
			if emitter == nil {
				return fmt.Errorf("MarkDirtyChangeRecord: emitter required after first dirty")
			}
			lsn, err := emitter()
			if err != nil {
				return err
			}
			MustHeader(s.page).SetLSN(lsn)
		}
		return nil
	}()
	if err != nil {
		return err
	}
	p.setDirty(s, evMarkDirtyChangeRecord)
	return nil
}

// maybeEmitFPI runs the FPI side-effect of MarkDirty for the first
// mutation of a page since the published redo pointer. The caller holds
// fpiPublishMu.
func (p *Pool) maybeEmitFPI(s *Slot) {
	if !p.needsImage(s) {
		return
	}

	tag := s.tag

	pageCopy := make(Page, BlockSize)
	copy(pageCopy, s.page)
	lsn, err := p.logFPI(tag.Rel, tag.Block, pageCopy)
	if err != nil {
		p.logger.Warn("full-page-image WAL emit failed",
			"rel", tag.Rel, "block", tag.Block, "err", err)
		return
	}
	MustHeader(s.page).SetLSN(lsn)
	// Advancing the native-image watermark above the published redo is what
	// suppresses further images until the next redo publication.
	s.nativeImageLSN.Store(uint64(lsn))
}

// FlushAll writes every dirty slot and clears the dirty bit.
func (p *Pool) FlushAll() error {
	if p.OnFlushAll != nil {
		p.OnFlushAll()
	}
	return p.FlushAllPaced(nil)
}

// FlushRel writes every dirty slot belonging to rel to its CURRENT on-disk
// location and clears their dirty bits, leaving the slots cached (unlike
// InvalidateRel, which discards dirty content instead of writing it — correct
// for DROP TABLE where the data is being deleted anyway, but wrong here).
// Used by ALTER TABLE/INDEX ... SET TABLESPACE's physical relocation
// (M0122-0007): the relation's file must reflect every buffered write before
// it is copied to the new tablespace path, otherwise the copy would silently
// drop whatever this session (or another) wrote but hasn't been evicted yet.
// Callers still need InvalidateRel afterward to drop the now-clean cached
// slots so the next access re-resolves rel's (possibly changed) tag.
func (p *Pool) FlushRel(rel RelFileNode) error {
	rel = rel.Canonical()
	return p.flushMatching(func(t BufferTag) bool { return t.Rel == rel })
}

// FlushDatabaseBuffers is bufmgr.c's FlushDatabaseBuffers: write every dirty
// buffer of the database. dbase_redo calls it on the source database before
// replaying XLOG_DBASE_CREATE_FILE_COPY, so the file copy sees the pages the
// standby has already replayed. M0149-0029f.
func (p *Pool) FlushDatabaseBuffers(dbOid uint32) error {
	dbOid = StorageDBOid(dbOid)
	return p.flushMatching(func(t BufferTag) bool { return t.Rel.DBOid == dbOid })
}

// flushMatching writes every valid dirty slot whose tag matches, in batches.
func (p *Pool) flushMatching(match func(BufferTag) bool) error {
	type pending struct {
		idx int
		tag BufferTag
	}
	var todo []pending
	for i := range p.slots {
		st := p.slots[i].state.Load()
		if stateValid(st) && stateDirty(st) && match(p.slots[i].tag) {
			todo = append(todo, pending{i, p.slots[i].tag})
		}
	}
	if len(todo) == 0 {
		return nil
	}
	batchSize := p.flushBatchSize()
	for start := 0; start < len(todo); start += batchSize {
		end := start + batchSize
		if end > len(todo) {
			end = len(todo)
		}
		batchSlots := make([]*Slot, 0, end-start)
		batchTags := make([]BufferTag, 0, end-start)
		for _, t := range todo[start:end] {
			batchSlots = append(batchSlots, &p.slots[t.idx])
			batchTags = append(batchTags, t.tag)
		}
		if err := p.flushBatch(batchSlots, batchTags); err != nil {
			return err
		}
	}
	return nil
}

// FlushAllPaced writes every dirty slot and invokes pacer after each batch.
func (p *Pool) FlushAllPaced(pacer func(progress float64) error) error {
	if p.OnFlushAll != nil {
		p.OnFlushAll()
	}
	type pending struct {
		idx int
		tag BufferTag
	}
	var todo []pending
	for i := range p.slots {
		st := p.slots[i].state.Load()
		if stateValid(st) && stateDirty(st) {
			todo = append(todo, pending{i, p.slots[i].tag})
		}
	}

	total := len(todo)
	if total == 0 {
		return nil
	}
	batchSize := p.flushBatchSize()
	for start := 0; start < total; start += batchSize {
		end := start + batchSize
		if end > total {
			end = total
		}
		batchSlots := make([]*Slot, 0, end-start)
		batchTags := make([]BufferTag, 0, end-start)
		for _, t := range todo[start:end] {
			batchSlots = append(batchSlots, &p.slots[t.idx])
			batchTags = append(batchTags, t.tag)
		}
		if err := p.flushBatch(batchSlots, batchTags); err != nil {
			return err
		}
		if pacer != nil {
			progress := float64(end) / float64(total)
			if err := pacer(progress); err != nil {
				return err
			}
		}
	}
	return nil
}

// flushBatch flushes a batch of dirty slots.
func (p *Pool) flushBatch(slots []*Slot, tags []BufferTag) error {
	var written []BufferTag
	defer func() { // after the unlocking below
		for _, tag := range written {
			p.accountCheckpointerWrite(tag)
		}
	}()
	for _, s := range slots {
		s.contentMu.RLock()
	}
	defer func() {
		for _, s := range slots {
			s.contentMu.RUnlock()
		}
	}()

	// FlushAllPaced's dirty-page scan reads each slot's tag via an unlocked
	// state.Load(), well before this batch reaches contentMu.RLock() here.
	// In that gap the slot can be evicted and repurposed for a different
	// relation/block entirely (claimVictim doesn't consult contentMu).
	// contentMu.RLock (held for the rest of this function) blocks any
	// further repurposing once acquired, so re-checking s.tag now is
	// race-free and authoritative for the remainder of the call. A
	// mismatch means tags[i] is stale: skip this slot rather than writing
	// its NEW content to the OLD tag's (rel, block) on disk — that silent
	// cross-relation write is the M-NIGHTLY btree keyLen-mismatch
	// corruption (heap page bytes landing in a btree index file), see
	// .ralph/deferral_ledger.md. Whoever now owns the slot's real tag is
	// responsible for flushing it through its own dirty-bit lifecycle.
	stale := make([]bool, len(slots))
	for i, s := range slots {
		st := s.state.Load()
		// Tag mismatch = slot repurposed (the M-NIGHTLY cross-relation
		// write class). Lost valid/dirty = the page was invalidated under
		// this batch (TRUNCATE/DROP discard): PG's checkpoint never writes
		// a buffer DropRelationBuffers discarded, and writing a block that
		// outlived the truncate's new end fails in smgr. Skip those.
		stale[i] = s.tag != tags[i] || !stateValid(st) || !stateDirty(st)
	}

	var maxLSN LSN
	for i, s := range slots {
		if stale[i] {
			continue
		}
		if lsn := MustHeader(s.page).LSN(); lsn > maxLSN {
			maxLSN = lsn
		}
	}

	flushTo := uint64(maxLSN)
	if b := p.hintFlushBarrier.Load(); b > flushTo {
		flushTo = b // hint marks' premises must be durable first
	}
	if p.wal != nil && flushTo != 0 {
		if err := p.flushWALWithRetry(flushTo); err != nil {
			return fmt.Errorf("flush wal up to %d: %w", flushTo, err)
		}
	}

	if p.OnCheckpointerWriteWait != nil {
		p.OnCheckpointerWriteWait()
	}
	handles := make([]AIOHandle, len(slots))
	for i, s := range slots {
		if stale[i] {
			continue
		}
		h, err := p.mgr.WriteBlockAIO(tags[i].Rel, tags[i].Block, s.page)
		if err != nil {
			for j := 0; j < i; j++ {
				if handles[j] != nil {
					_, _ = handles[j].Wait()
				}
			}
			if p.OnCheckpointerWriteDone != nil {
				p.OnCheckpointerWriteDone()
			}
			return err
		}
		handles[i] = h
	}

	var firstErr error
	for _, h := range handles {
		if h == nil {
			continue
		}
		if _, err := h.Wait(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if p.OnCheckpointerWriteDone != nil {
		p.OnCheckpointerWriteDone()
	}
	if firstErr != nil {
		return firstErr
	}

	// Clear dirty bits where tag still matches.
	for i, s := range slots {
		if stale[i] {
			continue
		}
		if s.tag == tags[i] {
			for {
				old := s.state.Load()
				if old&slotDirtyBit == 0 {
					break
				}
				if s.state.CompareAndSwap(old, old&^slotDirtyBit) {
					break
				}
			}
			p.sharedCheckpointWrittenCount.Add(1)
			written = append(written, tags[i])
		}
	}
	return nil
}

func (p *Pool) flushSlot(tag BufferTag, page Page) error {
	if p.wal != nil {
		flushTo := uint64(MustHeader(page).LSN())
		if b := p.hintFlushBarrier.Load(); b > flushTo {
			flushTo = b // hint marks' premises must be durable first
		}
		if flushTo != 0 {
			if err := p.flushWALWithRetry(flushTo); err != nil {
				return fmt.Errorf("flush wal up to %d: %w", flushTo, err)
			}
		}
	}
	if err := p.mgr.WriteBlockFromPool(tag.Rel, tag.Block, page); err != nil {
		return err
	}
	// OnFlushSnapshot fires AFTER WriteBlock succeeds (M-NIGHTLY
	// AI-20260708-064334-001, 9th loop) so its Seq reflects "durably
	// written" time, matching OnBlockReload's post-ReadBlock placement --
	// firing before the write (as this did through the 8th loop) let a
	// concurrent reload's real ReadAt land before this write's real
	// WriteAt while still being assigned a LOWER Seq, making Seq-ordered
	// flush-vs-reload comparisons unreliable.
	if p.OnFlushSnapshot != nil {
		p.OnFlushSnapshot(tag, page)
	}
	return nil
}

// maybeCompact triggers a tombstone compaction if the tombstone ratio exceeds 25%.
func (p *Pool) maybeCompact() {
	n := int64(len(p.slots))
	ts := p.tombstones.Load()
	if ts*4 < n {
		return
	}
	if !p.compactMu.TryLock() {
		return // another goroutine is already compacting
	}
	defer p.compactMu.Unlock()
	p.bm.compact()
	p.tombstones.Store(0)
}

// DirtyVictimRate returns the fraction of foreground evictions that
// encountered a dirty page.
func (p *Pool) DirtyVictimRate() float64 {
	total := p.totalVictimCount.Sum()
	if total == 0 {
		return 0
	}
	return float64(p.dirtyVictimCount.Sum()) / float64(total)
}

// ResetVictimStats resets the dirty-victim counters to zero.
func (p *Pool) ResetVictimStats() {
	p.dirtyVictimCount.Reset()
	p.totalVictimCount.Reset()
}

// WriteDirtyPages writes up to maxPages dirty slots, however recently they were
// used. The bgwriter uses bgBufferSync; this is for the tests.
func (p *Pool) WriteDirtyPages(maxPages int) int {
	if maxPages <= 0 {
		return 0
	}

	type victim struct {
		idx int
		tag BufferTag
	}
	n := len(p.slots)

	p.bgwriterMu.Lock()
	start := p.bgwriterHand
	p.bgwriterMu.Unlock()

	victims := make([]victim, 0, maxPages)
	scanned := 0
	for i := 0; i < n && len(victims) < maxPages; i++ {
		scanned = i + 1
		idx := (start + i) % n
		s := &p.slots[idx]
		st := s.state.Load()
		if stateValid(st) && stateDirty(st) && statePin(st) == 0 {
			victims = append(victims, victim{idx: idx, tag: s.tag})
		}
	}

	// Advance the scan cursor past the buffers this tick examined, mirroring
	// upstream BgBufferSync's next_to_clean += num_to_scan. This used to be
	// `(start + n) % n`, which is `start` — the cursor never moved, so every
	// tick rescanned the same prefix from the same origin and the bgwriter
	// could never reach the buffers beyond its first maxPages victims
	// (review/260831-2 ST-4).
	p.bgwriterMu.Lock()
	p.bgwriterHand = (start + scanned) % n
	p.bgwriterMu.Unlock()

	written := 0
	for _, v := range victims {
		if p.writeDirtySlot(v.idx, v.tag) {
			written++
		}
	}
	return written
}

// writeDirtySlot writes slot idx if it still holds tag, is dirty and is not
// pinned. It reports whether it wrote the page.
func (p *Pool) writeDirtySlot(idx int, tag BufferTag) (written bool) {
	defer func() {
		if written { // after the unlocking below
			p.accountBgwriterWrite(tag)
		}
	}()
	s := &p.slots[idx]
	s.contentMu.RLock()
	defer s.contentMu.RUnlock()
	st := s.state.Load()
	if !stateValid(st) || s.tag != tag || !stateDirty(st) || statePin(st) != 0 {
		return false
	}
	if p.OnBgwriterWriteWait != nil {
		p.OnBgwriterWriteWait()
	}
	err := p.flushSlot(tag, s.page)
	if p.OnBgwriterWriteDone != nil {
		p.OnBgwriterWriteDone()
	}
	if err != nil || s.tag != tag {
		return false
	}
	for {
		old := s.state.Load()
		if old&slotDirtyBit == 0 || s.state.CompareAndSwap(old, old&^slotDirtyBit) {
			break
		}
	}
	p.sharedBgwriterWrittenCount.Add(1)
	return true
}

// SetLogSmgrTruncateTo installs the truncate-to-N WAL emitter hook (test
// and bootstrap wiring).
func (p *Pool) SetLogSmgrTruncateTo(fn func(rel RelFileNode, keep BlockNumber) error) {
	p.logSmgrTruncateTo = fn
}

// consumeCreateLogged reports whether LogRelationCreate already wrote rel's
// XLOG_SMGR_CREATE, and forgets it: a later re-extension from block 0 (after
// a truncation) logs the create as before.
func (p *Pool) consumeCreateLogged(rel RelFileNode) bool {
	if rel.Fork != MainFork {
		return false
	}
	_, ok := p.createLogged.LoadAndDelete(rel.Canonical())
	return ok
}

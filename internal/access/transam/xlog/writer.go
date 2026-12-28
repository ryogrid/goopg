package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/port/gls"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/activity/stats"

	"github.com/goopg/goopg/internal/storage"
)

// flushErr wraps a flush error for atomic publication in Writer.stickyErr.
type flushErr struct{ err error }

const (
	// DefaultSegmentSize matches PostgreSQL's default WAL segment size.
	DefaultSegmentSize int64 = 16 * 1024 * 1024
)

var (
	ErrClosed = errors.New("wal: writer closed")
	// ErrLSNNotWritten aliases storage.ErrWALAccountingLag so the buffer
	// pool's flush paths can errors.Is-match it without importing wal
	// (C3-S3 hint-barrier fix); same identity, same message.
	ErrLSNNotWritten = storage.ErrWALAccountingLag
	// ErrEmptyPayload guards the EOS sentinel: a zero
	// (len=0, crc=0) header is reserved as "no record here yet"
	// in preallocated segments. See
	// docs/design/0007-0001-wal-segment-preallocation.md.
	ErrEmptyPayload = errors.New("wal: empty payload not allowed")
	// ErrWALFormatMismatch is returned by NewWriter when the
	// existing WAL directory's on-disk format conflicts with the
	// writer's configured `PageHeaders` mode (M0014-0004 step 2):
	// e.g. the data dir holds legacy frames but the operator
	// requested pg-compat output, or vice versa. Mixing the two
	// formats inside one WAL stream would corrupt recovery, so the
	// writer refuses to open. Operators must either match the
	// config to the existing format or migrate the data dir.
	ErrWALFormatMismatch = errors.New("wal: configured format does not match existing data dir")
	// ErrUnsupportedSyncMethod is returned by NewWriter when
	// Config.SyncMethod names a wal_sync_method value this build
	// doesn't implement (open_sync / open_datasync / fsync_writethrough
	// require O_SYNC/O_DSYNC open-time flags or a Windows/macOS-only
	// primitive — see the wal_sync_method GUC registration comment in
	// internal/config/defaults.go). Mirrors internal/aio's
	// ErrUnsupportedMethod precedent for io_method=io_uring.
	ErrUnsupportedSyncMethod = errors.New("wal: unsupported wal_sync_method")
)

// Config controls writer and reader behavior.
type Config struct {
	WALDir      string
	SegmentSize int64

	// CommitDelayUs / CommitSiblings are the backend-driven flush GUCs
	// (docs/design/wal-backend-flush/). CommitDelayUs is PostgreSQL's
	// commit_delay in microseconds (BootVal 0 = no delay); the flush holder
	// sleeps this long, holding the WAL write lock, only when at least
	// CommitSiblings other flushers are in flight, to widen the batch.
	// CommitSiblings is commit_siblings (BootVal 5). Zero values are treated
	// as the PG defaults (0 / 5) by NewWriter.
	CommitDelayUs  int64
	CommitSiblings int

	// WalWriterFlushAfter is wal_writer_flush_after in bytes (BootVal 1MB): the
	// background walwriter's fsync-throttle threshold. Zero disables the throttle
	// (always flush). See Writer.BackgroundWrite.
	WalWriterFlushAfter int64

	// Preallocate, when true, zero-fills new segment files to
	// SegmentSize and fsyncs them at creation time so subsequent
	// commit-path syncs don't pay for inode metadata updates and
	// don't trigger filesystem allocations on the hot path.
	// Mirrors upstream's `wal_init_zero` GUC. Default false keeps
	// the legacy "grow lazily" behaviour for callers that haven't
	// migrated. See docs/design/0007-0001-wal-segment-preallocation.md.
	Preallocate bool

	// AIO is the optional AIO engine seam. When set,
	// state.writeAt submits per-segment writes through it so
	// pg_stat_aio / pg_aios show WAL writes alongside heap
	// writes. nil falls back to direct f.WriteAt — preserving
	// pre-AIO behaviour. The commit-path durability barrier
	// (`flushUpTo` → `dataSync`) remains a synchronous
	// fdatasync regardless of this field. Defined as a narrow
	// interface to avoid the wal → aio import (the engine pulls
	// in a heavier dependency graph that wal can't take on).
	AIO AIOEngine

	// WALBuffers sizes (in bytes) the bounded in-memory WAL
	// buffer Appends land in before they hit segment files.
	// 0 disables the buffer (every Append flows straight
	// through to writeAt — legacy / pre-M0013 behaviour).
	// Mirrors upstream's wal_buffers GUC. See
	// docs/design/0013-0001-wal-buffers-architecture.md.
	WALBuffers int64

	// SenderMemoryBuffer sizes (in bytes) the in-memory ring
	// of recent WAL bytes used by the walsender hot-path.
	// 0 disables the ring entirely; iterators always pread
	// from disk. >0 allocates a fixed-size byte ring that
	// captures every successful state.writeAt — RecordIterator
	// consults the ring before reaching for a segment file.
	// Mirrors the M0010 milestone's `wal_sender_memory_buffer`
	// GUC. Default 0 keeps the legacy disk-only path. See
	// docs/design/0010-0002-walsender-in-memory-wal-handoff.md.
	SenderMemoryBuffer int64

	// PageHeaders flips the writer's append path onto the
	// PG-compatible XLOG layout (M0014-0003): every
	// 8 KiB page boundary gets a 24-byte short page header, every
	// segment boundary gets a 40-byte long page header, and records
	// are framed as XLogRecord headers with xl_prev chaining and a
	// wrapped main-data payload so pg_waldump can parse emitted WAL.
	// Records crossing a page boundary stamp XLP_FIRST_IS_CONTRECORD
	// + xlp_rem_len on the next page. Default false keeps the legacy
	// flat len+CRC32-IEEE stream for pre-M0014 clusters/tests. See
	// docs/design/0014-0001-xlog-page-and-segment-layout-compat.md.
	PageHeaders bool

	// SystemID is the cluster's pg_control system identifier,
	// stamped into every long-form page header's xlp_sysid for
	// pg_waldump cross-check. Caller (cmd/goopg start) plumbs the
	// pg_control value through. Only consulted when PageHeaders=true.
	SystemID uint64

	// TimelineID is the cluster's current timeline, stamped into
	// every page header's xlp_tli. Defaults to 1 when zero — the
	// initial timeline a fresh cluster starts on. Only consulted
	// when PageHeaders=true.
	TimelineID uint32

	// OnWALWrite is an optional hook called before each WAL page
	// write in the state loop.  Set by initdb.Open so the activity
	// registry can report WALWrite wait events.
	OnWALWrite func()

	// Logger, when non-nil, is used to emit INFO-level log lines
	// for each WAL flush (M0057-0001). Defaults to slog.Default()
	// when nil.
	Logger *slog.Logger

	// SyncMethod selects the commit-path durability barrier
	// flushUpTo's dataSync stage uses, mirroring upstream's
	// `wal_sync_method` GUC. "fdatasync" (default, empty string
	// resolves here) skips inode-metadata flushes now that
	// preallocated segments have a fixed size between commits;
	// "fsync" flushes inode metadata too. "open_sync"/"open_datasync"
	// are recognized (upstream allows them on Linux) but not yet
	// implemented — they need O_SYNC/O_DSYNC at segment-open time
	// across every WAL open site, not just this flush barrier — so
	// NewWriter rejects them with ErrUnsupportedSyncMethod, matching
	// internal/aio's io_method=io_uring precedent. See
	// docs/design/0007-0002-fdatasync-commit-path.md.
	SyncMethod string

	// FsyncDisabled mirrors `fsync = off` (inverted so the zero value
	// keeps the durable default): doSync — the per-commit-group
	// durability barrier — becomes a no-op. Ring drains, pwrites, and
	// LSN accounting are unchanged (flushedLSN still advances, exactly
	// like upstream's logFlushResult under fsync=off), so process-crash
	// recovery still replays everything; only host-crash durability is
	// forfeit. Segment-lifecycle syncs (preallocation, dir fsyncs on
	// create/recycle) are deliberately NOT gated: they run once per
	// 16 MiB segment, off the commit path, and keeping them durable
	// costs nothing measurable. Test harnesses only. See
	// ci/design/test-gate-speedups/02-durability-off-for-test-servers.md.
	FsyncDisabled bool

	// MinWALSize mirrors upstream's `min_wal_size` GUC (bytes). It sets
	// the floor on how many WAL segments RemoveOldSegments keeps around
	// as pre-zeroed spares by renaming obsolete segments into fresh
	// future slots (recycle-by-rename) instead of unlinking them —
	// avoiding the create+zero-fill+directory-fsync cost a later
	// openSegment would otherwise pay for a brand-new file. <= 0 (the
	// default) disables recycling entirely: every obsolete segment is
	// unlinked, matching pre-M0122-0009 behaviour. See
	// docs/design/0122-0009-wal-segment-recycling.md.
	MinWALSize int64

	// MaxWALSize mirrors upstream's `max_wal_size` GUC (bytes): the
	// ceiling upstream's XLOGfileslop formula caps recycling at, so a
	// bursty CheckPointDistanceEstimate can never grow the recycled-spare
	// count past this bound. Only consulted by
	// RemoveOldSegmentsWithEstimate (RemoveOldSegments itself never
	// exceeds MinWALSize, so the ceiling has nothing to clamp there).
	// <= 0 (the default) disables the ceiling. See
	// docs/design/0122-0009-wal-segment-recycling.md's "max_wal_size
	// ceiling + CheckPointDistanceEstimate" follow-up.
	MaxWALSize int64
}

// AIOEngine is the wal-side seam onto an AIO engine. Mirrors
// storage.AIOEngine; the adapter in initdb.Open wraps the same
// underlying *aio.Engine so reads, heap writes, and WAL writes
// all flow through one pool.
type AIOEngine interface {
	Submit(op AIOSubmitOp) AIOHandle
}

// AIOSubmitOp is the wal-side op shape — read/write directional
// against an AIOFile + offset. Buffer is the source for writes
// (and the destination for reads, though wal currently only
// submits writes).
type AIOSubmitOp struct {
	File      AIOFile
	Buffer    []byte
	Offset    int64
	Direction AIODirection
	// Target is a free-form descriptor (typically the WAL
	// segment path) the engine surfaces through
	// pg_aios.target_desc. Empty leaves the column blank.
	Target string
}

// AIOFile mirrors storage.AIOFile: a pread/pwrite-shaped
// handle. The wal writer passes its underlying *os.File through.
type AIOFile interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
}

// AIOHandle mirrors storage.AIOHandle.
type AIOHandle interface {
	Wait() (n int, err error)
}

// AIODirection mirrors aio.Direction without taking the import.
type AIODirection int

const (
	AIODirRead AIODirection = iota
	AIODirWrite
)

func (c *Config) withDefaults() {
	if c.WALDir == "" {
		c.WALDir = filepath.Join(".", "pg_wal")
	}
	if c.SegmentSize <= 0 {
		c.SegmentSize = WALSegmentSize()
	}
	// A9: the legacy IEEE-CRC frame (encodeRecord/decodeRecord, PageHeaders=false)
	// is retired — goopg always emits the PostgreSQL page-headered stream. Force
	// the flag on regardless of the caller's value; the field is retained only to
	// avoid churning ~40 Config literals.
	c.PageHeaders = true
	if c.TimelineID == 0 {
		c.TimelineID = 1
	}
	if c.SyncMethod == "" {
		c.SyncMethod = "fdatasync"
	}
}

// Writer coordinates WAL writes. Committing backends perform their own
// write+fdatasync under the WAL write lock (writeMu), the background walwriter
// pre-writes via BackgroundWrite, and the slow-append/recycle paths run directly
// in the caller's goroutine — there is no dedicated writer goroutine (the old
// state.loop was retired in slice 6 of docs/design/wal-backend-flush/).
//
// LSN is represented as a 1-based byte position in the WAL stream:
// the first byte written has LSN 1, and the zero value means
// "no WAL record assigned".
type Writer struct {
	// done is closed exactly once by Close to wake parked flush waiters and
	// reject new appends. closeOnce/closeErr make Close idempotent.
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error

	// writeLSNAtomic mirrors state.writeLSN so external observers
	// (notably the checkpointer's max_wal_size trigger) can read
	// the current write position without serialising through the
	// op channel.
	writeLSNAtomic atomic.Uint64

	history atomic.Pointer[DecodingHistory]

	// flushedLSNAtomic mirrors state.flushedLSN — the highest LSN whose
	// bytes have been fdatasync'd to the segment files. Published by the
	// writer goroutine AFTER each sync barrier so a reader that observes
	// lsn <= flushedLSNAtomic knows lsn is durable. FlushUpTo reads it to
	// skip the group-flush queue entirely when the target is already
	// durable — the goopg analog of PG's `record <= LogwrtResult.Flush`
	// fast exit in XLogFlush (analysis/perf-optimize2, fix-03).
	flushedLSNAtomic atomic.Uint64

	// drainedLSNAtomic mirrors state.drainedLSN — the highest LSN whose bytes
	// have been drained from the ring to the segment files (pwritten to the OS
	// cache, not necessarily fdatasync'd). This is the goopg analog of PG's
	// logWriteResult; the background walwriter reads it to decide whether a
	// pre-write round has anything to do (docs/design/wal-backend-flush/, 03/04).
	// Invariant: writeLSNAtomic >= drainedLSNAtomic >= flushedLSNAtomic.
	drainedLSNAtomic atomic.Uint64

	// subscribers receive a non-blocking wake-up after every
	// successful Append. Used by RecordIterator (and walsender
	// goroutines) to block until more WAL is available instead of
	// polling WrittenLSN. Subscribers maintain their own buffer
	// channel; Writer drops the wake-up if the channel is full —
	// the iterator will catch up on the next event or by a manual
	// re-poll.
	subMu       sync.Mutex
	subscribers map[chan<- struct{}]struct{}
	// flushSubscribers are woken when FlushedLSN advances, not on append:
	// readers that stop at the flush position (logical walsenders).
	// Guarded by subMu. M0149-0080b.
	flushSubscribers map[chan<- struct{}]struct{}

	// memRing is shared with state.memRing (one allocation,
	// two pointers). Exposed via MemRing() so the iterator
	// and observability code can read it without serialising
	// through the writer's loop. nil when
	memRing *MemRing

	// --- backend-driven flush (docs/design/wal-backend-flush/, slice 3) ---
	// writeMuOf reaches the state's WAL write lock; flushWaiters counts
	// in-flight FlushUpTo callers (the commit_siblings gate); commitDelayUs /
	// commitSiblings snapshot the GUCs; stickyErr lets losing committers
	// return a flush error without re-acquiring the lock (stampede guard).
	flushWaiters   atomic.Int32
	commitDelayUs  atomic.Int64
	commitSiblings atomic.Int32
	stickyErr      atomic.Pointer[flushErr]

	// walWriterFlushAfter is wal_writer_flush_after (bytes; BootVal 1MB): the
	// background walwriter fsync-throttle threshold. Stored for BackgroundWrite;
	// it only gates a skip once async-LSN early wakeups land (a timer tick always
	// satisfies PG's "≥ wal_writer_delay since last flush" rule and therefore
	// flushes) — see BackgroundWrite (docs/design/wal-backend-flush/ 03 §3.4).
	walWriterFlushAfter atomic.Int64

	// stateRef is a reference to the state struct, needed by
	// Writer.Append to call encodeAndBuffer directly (M0026
	// concurrent append path).
	stateRef *state

	// walBufferCounters shares atomics with state for the
	// M0013-0003 wal_buffers_* columns of pg_stat_wal_io.
	walBufferCounters *walBufferCounters

	// pageHeaders mirrors Config.PageHeaders so RecordIterator
	// (and any other reader holding a *Writer reference) can
	// decide whether to skip page-header bytes when streaming
	// records. Static for the Writer's lifetime.
	pageHeaders bool
	// segmentSize mirrors Config.SegmentSize so iterators can
	// distinguish a long-form (segment-boundary) page header
	// from a short-form one without having to thread cfg in.
	segmentSize int64

	// core is the M0107-0007 slice B WAL-insert striping packaging
	// struct (`docs/design/0107-0007v-wal-stripe-writer-core.md`).
	// Mounted here so the eventual call-site rewrite can replace
	// `state.append`'s body with `s.core.Append(procNum, encoded)`
	// and the drain goroutine's per-tick prelude with
	// `s.core.PublishUpTo(...)` — see
	// `docs/design/0107-0007w-wal-stripe-writer-core-mount.md`. The
	// core is constructed in `NewWriter` after `loadState` so it
	// borrows the same `walBuf` / `memRing` rings as the legacy path
	// (one allocation, two consumers — duplicating the rings would
	// fork on-disk visibility). The append paths reach it through
	// `AppendXLogPayload` since the slice B call-site rewrite
	// (644af04fe); tests reach it through the `stripeCore()` accessor
	// below.
	core *stripeWriterCore

	// OnWALWrite and OnWALSync are optional hooks called before
	// blocking WAL write / fdatasync operations.  The caller
	// (initdb.Open) sets them via activity.LookupGoroutine so
	// pg_stat_activity can report WALWrite / WALSync wait events.
	OnWALWrite func()
	OnWALSync  func()

	// OnWALWriteDone pairs with OnWALWrite — called immediately after the
	// ring→segment drain completes (success or error), mirroring
	// OnWALSyncDone's balance guarantee. Since the probe-audit split, the
	// commit path emits WALWrite for the park/drain phases and WALSync only
	// around the fdatasync barrier (PG WAIT_EVENT_WAL_WRITE /
	// WAIT_EVENT_WAL_SYNC).
	OnWALWriteDone func()

	// OnWALSyncDone pairs with OnWALSync — called immediately after
	// the fdatasync completes (success or error) so observability
	// code can balance every WaitEventStart with a WaitEventEnd.
	// (M0058-0006.)
	OnWALSyncDone func()

	// sharedFsyncTimeNanos accumulates real wall-clock time spent inside
	// FlushUpTo's fdatasync wait, backing pg_stat_io's (client backend,
	// wal, normal) fsync_time column (M0122-0003 track_io_timing
	// follow-up). initdb.Open's OnWALSyncDone hook calls
	// AddFsyncTimeNanos only when the calling backend's own
	// track_io_timing is on (via ActivityRegistry.LookupTrackedGoroutine),
	// mirroring storage.Pool's OnPinDone/AddReadTimeNanos gating exactly —
	// see AddFsyncTimeNanos's doc comment. Plain atomic.Int64 (not a
	// sharded stats.Counter) because fsyncs are already serialised through
	// group commit, unlike per-buffer read/write/extend ops.
	sharedFsyncTimeNanos atomic.Int64

	// walRecords counts the lifetime number of WAL records appended
	// (incremented once per successful Append call). walBytes counts
	// the lifetime total bytes written to WAL (record payload size,
	// not including the xlog record header). Both back EXPLAIN (WAL)
	// output (M0122-0003). Plain atomic.Int64 because the per-stripe
	// locks serialise the counter bumps within Append already.
	walRecords atomic.Int64
	walBytes   atomic.Int64
}

type state struct {
	cfg Config

	// lastRemovedSeg is the newest segment number removed or recycled since
	// startup (0 = none): XLogCtl->lastRemovedSegNo, which
	// UpdateLastRemovedPtr sets before each file goes (xlog.c).
	lastRemovedSeg atomic.Uint64
	// zeroedPage is 1 + the start of the last page that zeroPageRest zeroed.
	// writeMu.
	zeroedPage int64

	writePos   int64
	writeLSN   uint64
	flushedLSN uint64

	// drainedLSN is the last byte position that has been written
	// to a segment file. With wal_buffers > 0, drainedLSN can lag
	// writeLSN by up to walBuf.cap bytes — those bytes live only
	// in walBuf until an overflow drain or flushUpTo Stage 1
	// pushes them to disk. With walBuf nil, drainedLSN tracks
	// writeLSN exactly. See M0013-0001.
	drainedLSN uint64

	// walBuf is the M0013-0001 in-memory WAL buffer. nil when
	// Config.WALBuffers == 0 (legacy behaviour: every Append
	// calls writeAt directly).
	walBuf *walBuffer

	// writeLSNMirror, when non-nil, gets the current writeLSN
	// stored after each successful append. The Writer reads it
	// without locking.
	writeLSNMirror *atomic.Uint64

	// flushedLSNMirror, when non-nil, gets flushedLSN stored after each
	// sync barrier (in flushUpTo, after the fdatasync loop). The Writer
	// reads it in FlushUpTo for the pre-enqueue already-flushed fast exit.
	flushedLSNMirror *atomic.Uint64

	// drainedLSNMirror, when non-nil, gets drainedLSN stored after Stage 1 of
	// xlogWrite (bytes pwritten to segment files). The Writer / walwriter read
	// it via drainedLSNAtomic. Single-writer-at-a-time (the WAL-write-lock
	// holder), so a plain Store is safe.
	drainedLSNMirror *atomic.Uint64

	// writeMu is the WAL write lock (PG WALWriteLock analog): it serialises all
	// segment write+fdatasync and the files/dirty maps across the backend flush
	// holders (docs/design/wal-backend-flush/ 03 §3.1). In slice 3 the flush
	// holder additionally takes appendMu.Lock around its drain (order
	// appendMu→writeMu at the append sites; writeMu→appendMu at the flusher),
	// which quiesces in-flight appenders — the WaitXLogInsertionsToFinish
	// analog — so the loop-side append/recycle paths need not each take writeMu
	// until slice 7 moves the drain off appendMu.
	writeMu *walWriteLock

	// onAppend, when non-nil, is invoked after every successful
	// append to wake subscribers (RecordIterators, walsender
	// goroutines). Non-blocking by contract.
	onAppend func()

	// onFlush, when non-nil, is invoked after flushedLSNMirror is stored, to
	// wake the readers that stop at the flush position. Non-blocking.
	onFlush func()

	files map[uint64]*os.File
	dirty map[uint64]bool

	// aio mirrors Config.AIO so writeAt can submit per-segment
	// writes through the engine. nil → direct f.WriteAt path
	// (legacy / no-engine deployments).
	aio AIOEngine

	// appendMu coordinates access between concurrent tryAppend goroutines
	// and the state-loop's exclusive drain/Path-A paths.
	//
	// RLock (multiple holders OK): tryAppend PG-compat Path B — stripe
	//   writes are internally serialised by per-stripe locks; walBuf
	//   bytes are written to disjoint LSN ranges; head/base are stable.
	// Lock (exclusive): appendPGCompat Path A (direct disk write +
	//   resetPosition), appendPGCompat Path B (may drain walBuf),
	//   appendRaw (may drain + resetPosition), append non-pageHeaders,
	//   DrainedLSN/readBufferedAt readers that observe drainedLSN.
	appendMu sync.RWMutex

	// memRing mirrors recently-written WAL bytes in RAM so
	// walsender's RecordIterator can stream without paying for
	// disk reads. nil when Config.SenderMemoryBuffer == 0.
	memRing *MemRing

	// walBufferCounters mirrors Writer.walBufferCounters via
	// pointer — drainBufferBytes bumps these (M0013-0003).
	walBufferCounters *walBufferCounters

	// pageHeaders, when true, makes state.append interleave
	// PG-compatible page headers into the on-disk byte stream.
	// Mirrors Config.PageHeaders. See M0014-0001 step 2 in
	// docs/design/0014-0001-xlog-page-and-segment-layout-compat.md.
	pageHeaders bool
	// prevRecPtr stores the upstream-style 0-based RecPtr of the
	// most recently appended record (the byte offset where its
	// XLogRecord header begins). Written verbatim into the next
	// record's xl_prev so pg_waldump's prev-link check passes.
	// 0 means "no previous record" (first record on the chain).
	prevRecPtr uint64
	sysID      uint64
	// tli is the timeline new segment names and page headers carry. It is
	// fixed except at promotion, where SwitchTimeline moves it forward
	// (XLogInitNewTimeline); atomic so the append paths read it without a
	// lock.
	tli atomic.Uint32

	// archive is the WAL archiver's hook (SetArchiver): each segment the
	// flush completes is announced (XLogArchiveNotifySeg), and segment
	// removal keeps every segment not yet archived (XLogArchiveCheckDone).
	// archNotified is the number of segments announced or pre-existing.
	// M0149-0018a.
	archive      atomic.Pointer[Archiver]
	archNotified atomic.Uint64


	// core is the slice B stripe writer core, mounted by NewWriter and
	// shared with Writer.core (same pointer). state.append's PG-compat
	// Path B calls core.AppendXLogPayload instead of the old
	// encodeRecordXLog + emitWithPageHeaders + walBuf.append sequence.
	// nil before NewWriter completes; nil-safe across all core methods.
	core *stripeWriterCore

	// eagerMu guards eagerInFlight; eagerWG lets close() wait for any
	// background eager-preallocation goroutines to finish before the
	// writer's files map is torn down. See eagerPreallocSegment.
	eagerMu       sync.Mutex
	eagerInFlight map[uint64]struct{}
	eagerWG       sync.WaitGroup
}

// walBufferCounters holds the lifetime drain counters that
// pg_stat_wal_io's M0013-0003 columns surface. The two drain
// buckets are kept separate so an operator can tell a sizing
// problem (high overflowDrainBytes) from natural commit /
// eviction durability cost (high flushDrainBytes). Single
// allocation owned by Writer; shared with state via pointer.
// Counters are per-P sharded via stats.Counter (M0107-0008
// loop 11) so the lines do not bounce across cores even when
// multiple backend goroutines drive the drain serially under
// state.appendMu.
type walBufferCounters struct {
	overflowDrainBytes stats.Counter
	flushDrainBytes    stats.Counter

	// fsyncCount is the lifetime count of real fdatasync(2) calls made by
	// state.flushUpTo against WAL segment files — pg_stat_io's
	// (client backend, wal, normal, fsyncs) cell (M0122-0003 follow-up).
	// Incremented once per segment actually synced, unconditionally (real
	// op counts are never gated on track_io_timing, only their _time
	// siblings are — see Writer.sharedFsyncTimeNanos).
	fsyncCount stats.Counter

	// segmentsPreallocated and preallocatedBytes are the lifetime count
	// of new WAL segments zero-filled by preallocateSegment and the
	// total bytes written doing so — the "Counters / observability"
	// follow-up deferred by 0007-0001-wal-segment-preallocation.md
	// (wal_segments_preallocated_total / wal_init_zero_bytes_total).
	// Both are bumped together in state.openSegment, only on the
	// wasNew branch (a re-open of an existing segment never
	// preallocates and must not double-count).
	segmentsPreallocated stats.Counter
	preallocatedBytes    stats.Counter
}

// drainReason classifies which counter a drainBufferBytes call
// should bump. Kept inside the package — callers funnel through
// the two top-level helpers (drainBufferBytes /
// drainBufferUpToForFlush) rather than naming the enum directly.
type drainReason int

const (
	drainReasonOverflow drainReason = iota // append-path overflow
	drainReasonFlush                       // flushUpTo Stage 1
)

// NewWriter creates a segmented WAL writer rooted at cfg.WALDir.
func NewWriter(cfg Config) (*Writer, error) {
	cfg.withDefaults()
	switch cfg.SyncMethod {
	case "fdatasync", "fsync":
		// implemented — dispatched in flushUpTo via state.doSync.
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedSyncMethod, cfg.SyncMethod)
	}
	if err := os.MkdirAll(cfg.WALDir, fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("wal: mkdir %s: %w", cfg.WALDir, err)
	}

	st, err := loadState(cfg)
	if err != nil {
		return nil, err
	}

	bufCounters := &walBufferCounters{}
	st.walBufferCounters = bufCounters
	w := &Writer{
		done:              make(chan struct{}),
		memRing:           st.memRing,
		stateRef:          st,
		walBufferCounters: bufCounters,
		pageHeaders:       cfg.PageHeaders,
		segmentSize:       cfg.SegmentSize,
	}
	w.writeLSNAtomic.Store(uint64(st.writePos))
	st.writeLSNMirror = &w.writeLSNAtomic
	w.flushedLSNAtomic.Store(st.flushedLSN)
	st.flushedLSNMirror = &w.flushedLSNAtomic
	w.drainedLSNAtomic.Store(st.drainedLSN)
	st.drainedLSNMirror = &w.drainedLSNAtomic
	st.onAppend = w.notifyAppend
	st.onFlush = w.notifyFlush
	w.OnWALWrite = cfg.OnWALWrite
	w.core = newStripeWriterCore(
		uint64(cfg.SegmentSize),
		uint64(st.writePos),
		st.prevRecPtr,
		st.walBuf,
		st.memRing,
		padLayout{
			pageHeaders: st.pageHeaders,
			segSize:     cfg.SegmentSize,
			sysID:       st.sysID,
			tliRef:      &st.tli,
		},
	)
	st.core = w.core // share core pointer so state.append can call AppendXLogPayload
	st.writeMu = newWALWriteLock()
	// Snapshot the backend-flush GUCs (PG defaults 0 / 5 when unset).
	w.commitDelayUs.Store(cfg.CommitDelayUs)
	sib := int32(cfg.CommitSiblings)
	if sib <= 0 {
		sib = 5
	}
	w.commitSiblings.Store(sib)
	w.walWriterFlushAfter.Store(cfg.WalWriterFlushAfter)
	return w, nil
}

// SetCommitDelayUs / SetCommitSiblings live-update the backend-flush GUCs
// (SIGHUP). commit_delay is in microseconds (0 = no delay); commit_siblings
// clamps to at least 1.
func (w *Writer) SetCommitDelayUs(us int64) { w.commitDelayUs.Store(us) }
func (w *Writer) SetCommitSiblings(n int) {
	if n < 1 {
		n = 1
	}
	w.commitSiblings.Store(int32(n))
}

// SetWalWriterFlushAfter live-updates wal_writer_flush_after (bytes; SIGHUP).
func (w *Writer) SetWalWriterFlushAfter(bytes int64) { w.walWriterFlushAfter.Store(bytes) }

// CommitDelayUs, CommitSiblings and WalWriterFlushAfter report the live
// values the setters above maintain.
func (w *Writer) CommitDelayUs() int64       { return w.commitDelayUs.Load() }
func (w *Writer) CommitSiblings() int        { return int(w.commitSiblings.Load()) }
func (w *Writer) WalWriterFlushAfter() int64 { return w.walWriterFlushAfter.Load() }

// PageHeadersEnabled reports whether the writer is emitting
// PG-compatible XLOG page headers (M0014-0001 step 2). Returns the
// Config.PageHeaders value the writer was constructed with — static
// for the lifetime of the Writer. RecordIterator consults this so
// it knows whether the on-disk segments contain interleaved page
// headers it must skip.
func (w *Writer) PageHeadersEnabled() bool { return w.pageHeaders }

// SegmentSize returns the WAL segment size the writer was constructed with.
func (w *Writer) SegmentSize() int64 { return w.segmentSize }

// TimelineID returns the WAL writer's current timeline ID (M0130-S8).
// This is the TLI stamped into new segment filenames and WAL page headers.
// The TLI is set at construction from Config.TimelineID and is immutable
// for the lifetime of the Writer — no locking needed.
func (w *Writer) TimelineID() uint32 {
	if w.stateRef == nil {
		return 1
	}
	return w.stateRef.tli.Load()
}

// Format returns the active on-disk WAL format the writer is
// emitting. Mirrors the Config.PageHeaders flag the writer was
// constructed with — static for the lifetime of the Writer.
// Surfaced for runtime observability (M0014 DoD #9 — WAL format
// mode/version exposed at runtime).
func (w *Writer) Format() WALFormatVersion {
	// A9: legacy frame retired — always the PG-compat page-headered format.
	return WALFormatPGCompat
}

// MemRing returns the in-memory WAL ring. nil when
// `wal_sender_memory_buffer = 0` (or absent). RecordIterator
// consults this on every read to decide between RAM and disk;
// observability code reads its Hits()/Misses() counters. The
// returned pointer is stable for the writer's lifetime; callers
// must not mutate the ring's internal state.
func (w *Writer) MemRing() *MemRing { return w.memRing }

// WALBuffersCapacity returns the wal_buffers GUC value the writer
// was configured with. 0 when the buffer is disabled. Static for
// the writer's lifetime. Surfaced as
// `wal_buffers_capacity_bytes` in pg_stat_wal_io (M0013-0003).
func (w *Writer) WALBuffersCapacity() int64 {
	// cap is fixed at construction (immutable); read it directly rather than
	// round-tripping through the writer goroutine (slice 5).
	if w.stateRef == nil || w.stateRef.walBuf == nil {
		return 0
	}
	return w.stateRef.walBuf.cap
}

// WALBuffersBytesResident returns the live byte count currently
// held in the in-memory WAL buffer (i.e. not yet drained to a
// segment file). Surfaced as `wal_buffers_bytes_resident` in
// pg_stat_wal_io. resident() reads the ring's head/tail atomics, so it is
// safe to sample directly from any goroutine (slice 5) — an occasionally
// slightly-stale count is acceptable for observability.
func (w *Writer) WALBuffersBytesResident() int64 {
	if w.stateRef == nil || w.stateRef.walBuf == nil {
		return 0
	}
	return w.stateRef.walBuf.resident()
}

// WALBuffersOverflowDrainBytes returns the lifetime total bytes
// drained from the buffer because an Append would have overflowed
// it. High values indicate wal_buffers is too small for the
// workload's append rate. Atomic load — does not enqueue an op.
func (w *Writer) WALBuffersOverflowDrainBytes() uint64 {
	if w.walBufferCounters == nil {
		return 0
	}
	return uint64(w.walBufferCounters.overflowDrainBytes.Sum())
}

// WALBuffersFlushDrainBytes returns the lifetime total bytes
// drained from the buffer by FlushUpTo's Stage 1 (commits,
// eviction, checkpoint). High values are typical and healthy —
// the buffer's natural cost of WAL durability. Atomic load.
func (w *Writer) WALBuffersFlushDrainBytes() uint64 {
	if w.walBufferCounters == nil {
		return 0
	}
	return uint64(w.walBufferCounters.flushDrainBytes.Sum())
}

// FsyncCount returns the lifetime count of real fdatasync(2) calls the
// writer has made against WAL segment files, backing pg_stat_io's
// (client backend, wal, normal) fsyncs column (M0122-0003 follow-up).
// Atomic load — does not enqueue an op.
func (w *Writer) FsyncCount() int64 {
	if w.walBufferCounters == nil {
		return 0
	}
	return w.walBufferCounters.fsyncCount.Sum()
}

// AddFsyncTimeNanos accumulates n nanoseconds of real wall-clock time
// spent waiting on a WAL fdatasync, backing pg_stat_io's fsync_time
// column. Callers must only add real elapsed time measured while the
// calling backend has track_io_timing enabled (see initdb.Open's
// OnWALSyncDone wiring, which mirrors storage.Pool's OnPinDone /
// AddReadTimeNanos gating exactly — "zero unless track_io_timing is
// enabled" pg_stat_io.*_time semantics). Non-positive n is ignored.
func (w *Writer) AddFsyncTimeNanos(n int64) {
	if n > 0 {
		w.sharedFsyncTimeNanos.Add(n)
	}
}

// FsyncTimeNanos returns the cumulative real time spent in WAL
// fdatasync calls by backends with track_io_timing on, backing
// pg_stat_io's fsync_time column. Atomic load.
func (w *Writer) FsyncTimeNanos() int64 {
	return w.sharedFsyncTimeNanos.Load()
}

// SegmentsPreallocated returns the lifetime count of new WAL segments
// zero-filled by preallocateSegment (wal_segments_preallocated_total).
// Zero when Config.Preallocate is off, since openSegment's wasNew
// branch — the only call site — never runs. Atomic load.
func (w *Writer) SegmentsPreallocated() int64 {
	if w.walBufferCounters == nil {
		return 0
	}
	return w.walBufferCounters.segmentsPreallocated.Sum()
}

// PreallocatedBytes returns the lifetime total bytes written by
// preallocateSegment zero-filling new WAL segments
// (wal_init_zero_bytes_total). Atomic load.
func (w *Writer) PreallocatedBytes() int64 {
	if w.walBufferCounters == nil {
		return 0
	}
	return w.walBufferCounters.preallocatedBytes.Sum()
}

// WalRecords returns the lifetime total WAL records appended.
// Atomic load; backs EXPLAIN (WAL) output (M0122-0003).
func (w *Writer) WalRecords() int64 {
	return w.walRecords.Load()
}

// WalBytes returns the lifetime total WAL record payload bytes appended.
// Atomic load; backs EXPLAIN (WAL) output (M0122-0003).
func (w *Writer) WalBytes() int64 {
	return w.walBytes.Load()
}

// WrittenLSN returns the LSN of the last byte the writer has
// appended (durable or not). Cheap and lock-free; suitable for
// the checkpointer's max_wal_size trigger.
func (w *Writer) WrittenLSN() uint64 {
	return w.writeLSNAtomic.Load()
}

// FlushedLSN returns the highest LSN known to be durable (LogwrtResult.Flush):
// a record whose EndLSN is at or below it survives a crash. Lock-free.
func (w *Writer) FlushedLSN() uint64 {
	return w.flushedLSNAtomic.Load()
}

// LastRemovedSegNo is XLogGetLastRemovedSegno: the newest segment number
// removed or recycled since startup, or 0. M0149-0078b.
func (w *Writer) LastRemovedSegNo() uint64 {
	if st := w.stateRef; st != nil {
		return st.lastRemovedSeg.Load()
	}
	return 0
}

// DrainedLSN returns the last byte position already written into segment
// files. Bytes between DrainedLSN and WrittenLSN may still live only in the
// in-memory WAL buffer.
func (w *Writer) DrainedLSN() uint64 {
	if st := w.stateRef; st != nil {
		st.appendMu.Lock()
		defer st.appendMu.Unlock()
		return st.drainedLSN
	}
	return w.WrittenLSN()
}

func (w *Writer) readBufferedAt(pos int64, out []byte) int {
	if len(out) == 0 {
		return 0
	}
	st := w.stateRef
	if st == nil || st.walBuf == nil {
		return 0
	}
	st.appendMu.Lock()
	defer st.appendMu.Unlock()
	return st.walBuf.readAt(pos, out)
}

// Subscribe registers ch to receive a non-blocking wake-up after
// every successful Append. Caller is expected to use a buffered
// channel of capacity ≥ 1 — the Writer drops the wake-up if the
// channel is full, since "WAL has advanced" is an idempotent signal
// (subscribers re-poll WrittenLSN, the actual advance is observable
// regardless of how many wake-ups were collapsed).
func (w *Writer) Subscribe(ch chan<- struct{}) {
	w.subMu.Lock()
	if w.subscribers == nil {
		w.subscribers = map[chan<- struct{}]struct{}{}
	}
	w.subscribers[ch] = struct{}{}
	w.subMu.Unlock()
}

// Unsubscribe removes ch from the wake-up set. Safe to call even if
// ch was never subscribed.
func (w *Writer) Unsubscribe(ch chan<- struct{}) {
	w.subMu.Lock()
	delete(w.subscribers, ch)
	w.subMu.Unlock()
}

// subscribeFlush registers ch to be woken after every advance of
// FlushedLSN, with Subscribe's buffering contract.
func (w *Writer) subscribeFlush(ch chan<- struct{}) {
	w.subMu.Lock()
	if w.flushSubscribers == nil {
		w.flushSubscribers = map[chan<- struct{}]struct{}{}
	}
	w.flushSubscribers[ch] = struct{}{}
	w.subMu.Unlock()
}

// unsubscribeFlush is safe to call even if ch was never registered.
func (w *Writer) unsubscribeFlush(ch chan<- struct{}) {
	w.subMu.Lock()
	delete(w.flushSubscribers, ch)
	w.subMu.Unlock()
}

// notifyFlush wakes the flush subscribers (WalSndWakeupProcessRequests for
// logical walsenders). Sends never block.
func (w *Writer) notifyFlush() {
	w.subMu.Lock()
	for ch := range w.flushSubscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	w.subMu.Unlock()
}

// notifyAppend wakes every active subscriber. Called by the writer
// goroutine after a successful append. Non-blocking sends so a stuck
// subscriber can't back-pressure the WAL writer.
func (w *Writer) notifyAppend() {
	w.subMu.Lock()
	for ch := range w.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	w.subMu.Unlock()
}

// Append writes one record and returns its [startLSN, endLSN].
//
// M0026: when a WAL buffer is configured, the calling goroutine
// encodes and buffers the record directly under state.appendMu,
// bypassing the state-loop goroutine.  This eliminates the
// serial round-trip in the common case (buffer not full).
// When the buffer overflows (uncommon), the call falls back to
// the state-loop path (legacy behaviour).
//
// Empty payloads are rejected because the encoded zero header
// (len=0, crc=0) is reserved as the EOS sentinel in preallocated
// segments — see
// docs/design/0007-0001-wal-segment-preallocation.md. No
// production caller emits empty records.
func (w *Writer) Append(payload []byte) (uint64, uint64, error) {
	if len(payload) == 0 {
		return 0, 0, ErrEmptyPayload
	}

	// Fast path: WAL buffer available — encode and buffer under
	// appendMu, sending an opAppend to the state loop only when
	// the buffer overflows.
	if st := w.stateRef; st != nil && st.walBuf != nil {
		start, end, ok, err := st.tryAppend(payload)
		if err != nil {
			// A burned-reservation error is not a retryable overflow —
			// falling through to the slow path would re-append the record at
			// a new LSN and hide the failure from the caller entirely.
			return 0, 0, err
		}
		if ok {
			w.walRecords.Add(1)
			w.walBytes.Add(int64(len(payload)))
			return start, end, nil
		}
	}

	// Slow path: no WAL buffer, or buffer overflow. Run the append directly in
	// the caller's goroutine (slice 5): the slow-append leaves serialise on
	// writeMu (slice 3), so the dedicated writer goroutine is no longer needed
	// to order writePos mutations, and concurrent slow appends serialise on the
	// lock exactly as they did on the single loop. append encodes synchronously
	// into the ring/segment, so payload need not outlive the call. The
	// best-effort closed-check preserves send()'s ErrClosed-on-shutdown; the
	// real append/close ordering is the caller's lifecycle contract (Close after
	// appenders quiesce), the same discipline the fast path already relies on.
	st := w.stateRef
	if st == nil {
		return 0, 0, ErrClosed
	}
	select {
	case <-w.done:
		return 0, 0, ErrClosed
	default:
	}
	start, end, err := st.append(payload)
	if err == nil {
		w.walRecords.Add(1)
		w.walBytes.Add(int64(len(payload)))
		if st.onAppend != nil {
			st.onAppend()
		}
	}
	return start, end, err
}

// AppendRaw writes an already-encoded WAL byte stream verbatim.
//
// Unlike Append, this does not wrap or re-encode the input as a new
// record. Physical walreceiver uses it to persist PostgreSQL WAL bytes
// exactly as streamed by the primary so the local iterator sees the
// original page headers and record framing.
func (w *Writer) AppendRaw(stream []byte) (uint64, uint64, error) {
	if len(stream) == 0 {
		return 0, 0, ErrEmptyPayload
	}
	// Direct call (slice 5): appendRaw serialises on writeMu; the physical
	// walreceiver is the sole caller and is single-threaded per writer.
	st := w.stateRef
	if st == nil {
		return 0, 0, ErrClosed
	}
	select {
	case <-w.done:
		return 0, 0, ErrClosed
	default:
	}
	start, end, err := st.appendRaw(stream)
	if err == nil && st.onAppend != nil {
		st.onAppend()
	}
	return start, end, err
}

// FlushUpTo persists WAL bytes up to lsn with fdatasync semantics.
// M0098-0002: group-commit path — multiple concurrent callers are
// batched into a single fdatasync by the writer goroutine.
func (w *Writer) FlushUpTo(lsn uint64) error {
	if lsn == 0 {
		return nil
	}
	// Pre-enqueue fast exit (fix-03): if lsn is already durable — the
	// background walwriter (FlushUpTo(WrittenLSN()) every WalWriterDelay) or
	// a prior group-flush already synced past it — skip the flush queue and
	// the channel round-trip entirely. Mirrors PG XLogFlush's
	// `record <= LogwrtResult.Flush` early return. flushedLSNAtomic is
	// published only after the fdatasync loop, so any lsn that passes this
	// check is genuinely durable; a stale (too-low) read merely falls
	// through to the normal queue path. No sync occurs, so the WalSync
	// wait-event hooks are intentionally not fired.
	if lsn <= w.flushedLSNAtomic.Load() {
		return nil
	}
	// Wait-event windows are NOT wrapped around the whole flush here:
	// flushUpToBackend/flushWindows emit the finer-grained upstream split —
	// IO:WALWrite for parking on WAL machinery and the write drain,
	// IO:WALSync for the fdatasync barrier (PG WAIT_EVENT_WAL_WRITE /
	// WAIT_EVENT_WAL_SYNC).
	return w.flushUpToBackend(lsn)
}

// flushUpToBackend is the PG-parity backend-driven flush (slice 3): the calling
// goroutine performs its own write+fdatasync under the WAL write lock; group
// commit is emergent — the holder flushes the aggregate written frontier, and
// losers, woken on release, re-check the durable LSN and usually return with
// zero I/O (docs/design/wal-backend-flush/ 03 §3.3).
func (w *Writer) flushUpToBackend(lsn uint64) error {
	w.flushWaiters.Add(1)
	defer w.flushWaiters.Add(-1)
	st := w.stateRef
	// Compute a published contiguous frontier ≥ lsn BEFORE taking the write
	// lock (PG's WaitXLogInsertionsToFinish-before-WALWriteLock discipline): a
	// stripe insert for an LSN below ours may still be in flight, holding the
	// contiguous tail back below lsn, so we must let it publish first. Done
	// outside writeMu so the flusher never blocks fast-path appends (RLock)
	// while draining — that is what keeps commits batching (04 §4.4).
	// Waiting for in-flight stripe inserts to publish is committer-side WAL
	// wait time; upstream surfaces it as LWLock:WALInsert. writeMu here is
	// not an anonymous mutex — it IS the WAL write lock, so reporting its
	// queue with the real tranche name mirrors upstream exactly (the
	// 03-design §4 no-anonymous-LWLock policy does not apply to named
	// resources).
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
		reg.WaitEventStart(procNum, activity.WaitTypeLWLock, activity.WaitWALInsert)
	}
	frontier := st.waitInsertionsToFinish(lsn)
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
		reg.WaitEventEnd(procNum)
	}
	for {
		if lsn <= w.flushedLSNAtomic.Load() {
			return nil // covered by another holder's flush
		}
		// Parking here = waiting for another committer's write+fdatasync to
		// release the WAL write lock. Upstream shows exactly this as
		// LWLock:WALWriteLock (a named tranche), so emit the real class/name.
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventStart(procNum, activity.WaitTypeLWLock, activity.WaitWALWriteLock)
		}
		held, err := st.writeMu.acquireOrWait(w.done)
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			reg.WaitEventEnd(procNum)
		}
		if err != nil {
			return err // ErrClosed
		}
		if !held {
			// Woken without holding: recheck durability, then the sticky
			// error (a failing disk) so we return without re-acquiring the
			// lock and hammering the device.
			if lsn <= w.flushedLSNAtomic.Load() {
				return nil
			}
			if fe := w.stickyErr.Load(); fe != nil {
				return fe.err
			}
			continue
		}
		return w.flushAsHolder(lsn, frontier)
	}
}

// flushAsHolder runs the holder section under writeMu ONLY (never appendMu, so
// fast-path RLock appenders keep running during the fsync — the drain is safe
// against them via the atomic ring, and writeMu guarantees a single drainer).
// The deferred release is mandatory: goopg recovers backend-goroutine panics
// per connection, so a bare unlock would leak writeMu forever on any panic in
// xlogWrite, permanently wedging every commit (04 §4.7).
func (w *Writer) flushAsHolder(lsn, frontier uint64) (err error) {
	st := w.stateRef
	defer st.writeMu.release()
	if lsn <= st.flushedLSN {
		return nil // covered under the lock
	}
	if d := w.commitDelayUs.Load(); d > 0 && w.flushWaiters.Load() >= w.commitSiblings.Load() {
		// Holder-only sleep, holding the write lock, to widen the batch
		// (PG commit_delay; BootVal 0 → never sleeps).
		time.Sleep(time.Duration(d) * time.Microsecond)
	}
	// Widen the frontier with records published since we computed it — no
	// waiting (publish-only), the group-commit batching step.
	if t := st.publishedFrontier(); t > frontier {
		frontier = t
	}
	err = w.flushWindows(st, writeRqst{write: frontier, flush: frontier})
	if err != nil {
		w.stickyErr.Store(&flushErr{err: err})
		return err
	}
	w.stickyErr.Store(nil)
	if lsn > st.flushedLSN {
		// The caller asked to flush beyond what was ever written.
		return fmt.Errorf("%w: have %d, need %d", ErrLSNNotWritten, st.flushedLSN, lsn)
	}
	return nil
}

// flushWindows performs a holder flush with the two physical phases bracketed
// by separate upstream-style wait events: IO:WALWrite around the ring→segment
// pwrite drain (PG XLogWrite / WAIT_EVENT_WAL_WRITE) and IO:WALSync around the
// fdatasync barrier (WAIT_EVENT_WAL_SYNC). Each hook pair is sequential and
// balanced on every path, including stage errors.
func (w *Writer) flushWindows(st *state, rq writeRqst) error {
	if w.OnWALWrite != nil {
		w.OnWALWrite()
	}
	err := st.walWriteStage(rq)
	if w.OnWALWriteDone != nil {
		w.OnWALWriteDone()
	}
	if err != nil {
		return err
	}
	if w.OnWALSync != nil {
		w.OnWALSync()
	}
	err = st.walSyncStage(rq)
	if w.OnWALSyncDone != nil {
		w.OnWALSyncDone()
	}
	return err
}

// BackgroundWrite is the background walwriter's periodic pre-write+flush, the
// goopg analog of PostgreSQL's XLogBackgroundFlush (walwriter.c). It runs on the
// dedicated walwriter goroutine every wal_writer_delay and is NOT a group-commit
// participant: it takes the WAL write lock with a plain blocking lock() (PG's
// walwriter does a plain LWLockAcquire, not AcquireOrWait), drains the published
// frontier and fdatasyncs it, so buffered WAL reaches disk even when no backend
// is committing.
//
// It flushes the full published contiguous frontier each tick (write == flush).
// PostgreSQL's walwriter throttles fsyncs via wal_writer_flush_after and page-
// rounds its writes, doing a write-only (no fsync) tick when little has
// accumulated; that only fires on an async-LSN early wakeup, because a plain
// timer tick always satisfies the "≥ wal_writer_delay since the last flush"
// rule and therefore flushes. goopg has no async-LSN early-wakeup latch yet, so
// every tick is a timer tick and we flush the whole frontier — matching the
// prior FlushUpTo(WrittenLSN()) durability (async commits are durable within one
// wal_writer_delay) while now going through the plain-lock backend-flush path.
// The wal_writer_flush_after / page-rounding / write-only split activate once
// the early-wakeup latch lands (deferred; see the deferral ledger).
func (w *Writer) BackgroundWrite() error {
	st := w.stateRef
	frontier := st.publishedFrontier()
	if frontier == 0 || frontier <= w.flushedLSNAtomic.Load() {
		return nil // nothing new to make durable
	}
	// Same fine-grained event split as the commit path: flushWindows inside
	// backgroundFlushLocked emits IO:WALWrite / IO:WALSync separately.
	return w.backgroundFlushLocked(frontier)
}

// backgroundFlushLocked takes writeMu with a plain blocking lock (no group-
// commit tri-state — the walwriter is a background pre-writer, not a committer)
// and flushes up to at least frontier. The deferred release is panic-safe:
// leaking writeMu would wedge every commit (04 §4.7).
func (w *Writer) backgroundFlushLocked(frontier uint64) (err error) {
	st := w.stateRef
	st.writeMu.lock()
	defer st.writeMu.release()
	select {
	case <-w.done:
		return nil // Close won the lock and tore down the files; do not touch them
	default:
	}
	if frontier <= st.flushedLSN {
		return nil // a committer flushed past us while we waited for the lock
	}
	// Widen with anything published since we sampled the frontier (publish-only,
	// no waiting) so a late-arriving record rides this same fsync.
	if t := st.publishedFrontier(); t > frontier {
		frontier = t
	}
	err = w.flushWindows(st, writeRqst{write: frontier, flush: frontier})
	if err != nil {
		w.stickyErr.Store(&flushErr{err: err})
		return err
	}
	w.stickyErr.Store(nil)
	return nil
}

// publishedFrontier returns the current published contiguous WAL frontier
// (the highest LSN whose bytes are all safely in the ring/segments), without
// waiting. In pageHeaders mode it is the stripe core's PublishUpTo result; in
// legacy mode appends complete atomically under appendMu, so it is
// writeLSNMirror.
func (s *state) publishedFrontier() uint64 {
	curr, _ := s.core.Load()
	return uint64(s.core.PublishUpTo(int64(curr)))
}

// waitInsertionsToFinish spins until the published contiguous frontier reaches
// lsn (the goopg WaitXLogInsertionsToFinish analog). It is called BEFORE
// acquiring writeMu. The in-flight window is a bounded stripe memcpy, so a
// yield-spin with escalation suffices. Legacy mode has no stripe in-flight
// window (appends publish atomically under appendMu), so it returns the written
// frontier immediately.
func (s *state) waitInsertionsToFinish(lsn uint64) uint64 {
	// An lsn beyond the highest written (reserved) frontier can never become
	// published — return immediately so the caller's ErrLSNNotWritten check
	// fires instead of spinning forever. (A9: this replaces the retired
	// legacy-frame early-return, and is what makes FlushUpTo(unwritten) reject
	// rather than hang now that every writer is page-headered.) Only the
	// atomic mirror is consulted — s.writeLSN is a state-loop-owned plain
	// field and reading it here (before writeMu) would race appendPGCompat.
	// NewWriter always wires the mirror; the nil check covers bare-state
	// unit-test construction, which keeps the pre-guard spin behaviour.
	if s.writeLSNMirror != nil {
		if written := s.writeLSNMirror.Load(); lsn > written {
			return written
		}
	}
	for i := 0; ; i++ {
		if f := s.publishedFrontier(); f >= lsn {
			return f
		}
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(10 * time.Microsecond)
		}
	}
}

// RemoveOldSegments retires any WAL segment file whose contents end
// strictly before the segment that contains keepLSN. The segment
// containing keepLSN — and every segment after it — is preserved, so
// the caller can pass `min(checkpointLSN, min(slot.RestartLSN))` and
// be sure no record needed for crash recovery or for an attached
// standby is removed.
//
// Up to `ceil(Config.MinWALSize/SegmentSize)` of the newest obsolete
// segments are recycled (zero-filled and renamed into fresh future
// segment slots) rather than unlinked, so a later openSegment for
// that slot skips its own create+zero-fill+directory-fsync. The rest
// are unlinked as before. Config.MinWALSize <= 0 disables recycling
// (every obsolete segment is unlinked, the pre-M0122-0009 behaviour).
//
// keepLSN == 0 is a no-op (no records have been written yet).
//
// removeOldSegments takes writeMu so it cannot race an in-flight backend
// flush or slow append. Open file handles for retired segments are closed
// before the unlink/rename and dropped from the writer's cache so subsequent
// writes never re-touch the old file.
//
// Returns the number of segment files unlinked and the number recycled.
func (w *Writer) RemoveOldSegments(keepLSN uint64) (removed, recycled int, err error) {
	return w.sendRemoveOldSegments(keepLSN, 0, 0)
}

// RemoveOldSegmentsWithEstimate is RemoveOldSegments extended with the two
// remaining inputs to upstream's XLOGfileslop formula (xlog.c):
// distanceEstimateBytes (CheckPointDistanceEstimate — the moving average of
// inter-checkpoint WAL volume) and completionTarget
// (checkpoint_completion_target). Together with Config.MinWALSize/MaxWALSize
// they size how many of the newest obsolete segments are recycled, growing
// past the MinWALSize floor under sustained write volume but never past the
// MaxWALSize ceiling. Passing 0 for both reproduces RemoveOldSegments'
// MinWALSize-only floor exactly. See
// docs/design/0122-0009-wal-segment-recycling.md.
func (w *Writer) RemoveOldSegmentsWithEstimate(keepLSN uint64, distanceEstimateBytes, completionTarget float64) (removed, recycled int, err error) {
	return w.sendRemoveOldSegments(keepLSN, distanceEstimateBytes, completionTarget)
}

func (w *Writer) sendRemoveOldSegments(keepLSN uint64, distanceEstimateBytes, completionTarget float64) (removed, recycled int, err error) {
	if keepLSN == 0 {
		return 0, 0, nil
	}
	// Direct call (slice 5): removeOldSegments takes writeMu, serialising its
	// files/dirty mutations against the backend flush holder and slow appends
	// (slice 3); the dedicated writer goroutine is no longer needed. Recycle is
	// checkpoint-driven and the checkpointer is quiesced before Close.
	st := w.stateRef
	if st == nil {
		return 0, 0, ErrClosed
	}
	select {
	case <-w.done:
		return 0, 0, ErrClosed
	default:
	}
	return st.removeOldSegments(keepLSN, distanceEstimateBytes, completionTarget)
}

// Close flushes dirty segments, closes files, and stops the worker.
// Close flushes any remaining WAL, closes the segment files, and wakes every
// parked flush waiter. It is idempotent (safe to call more than once) and must
// be called only after all appenders have quiesced — the caller's lifecycle
// contract, unchanged from when a single writer goroutine owned teardown.
func (w *Writer) Close() error {
	w.closeOnce.Do(func() {
		st := w.stateRef
		// Signal closed first so any flush waiter parked in acquireOrWait wakes
		// with ErrClosed and new appends short-circuit.
		close(w.done)
		if st == nil {
			return
		}
		// Serialise the final flush + file teardown against any in-flight
		// holder (a backend flusher or a racing walwriter tick) via the WAL
		// write lock; BackgroundWrite re-checks done under the lock and bails,
		// so whoever loses the lock never touches torn-down files.
		st.writeMu.lock()
		w.closeErr = st.close()
		st.writeMu.release()
	})
	return w.closeErr
}

func loadState(cfg Config) (*state, error) {
	// M0014-0004 step 2: fail fast if the existing data dir holds
	// WAL in a format the configured writer cannot append to.
	// Detection is read-only and skips CRC validation. Unknown
	// (empty / fresh / unclassifiable) is treated as "no mismatch
	// signal" — both modes can claim the dir, and detectWritePos's
	// later record-level scan will catch any deeper incompatibility.
	detected, _ := DetectWALFormat(cfg.WALDir)
	if detected == WALFormatLegacy {
		// A9: the legacy IEEE-CRC frame is retired — every writer emits the
		// PG-compat page-headered stream. A pre-A9 legacy data dir cannot be
		// appended to; re-init is required (there is no in-place upgrade).
		return nil, fmt.Errorf("%w: data dir contains %s WAL (retired in A9) — re-init required",
			ErrWALFormatMismatch, detected)
	}
	writePos, prevRecPtr, err := detectWritePos(cfg.WALDir, cfg.SegmentSize, cfg.PageHeaders)
	if err != nil {
		return nil, err
	}
	st := &state{
		cfg:         cfg,
		writePos:    writePos,
		writeLSN:    uint64(writePos),
		flushedLSN:  uint64(writePos),
		drainedLSN:  uint64(writePos),
		files:       make(map[uint64]*os.File),
		dirty:       make(map[uint64]bool),
		aio:         cfg.AIO,
		memRing:     NewMemRing(cfg.SenderMemoryBuffer),
		walBuf:      newWALBuffer(cfg.WALBuffers),
		pageHeaders: cfg.PageHeaders,
		prevRecPtr:  prevRecPtr,
		sysID:       cfg.SystemID,
	}
	st.tli.Store(cfg.TimelineID)
	if st.walBuf != nil {
		st.walBuf.reset(writePos)
	}
	// Anchor the MemRing at writePos so ReadAt never returns zeros for WAL
	// positions written to disk by a prior session (e.g. initdb). Without this,
	// after the first Path-B append advances tail past an old segment boundary,
	// ReadAt(oldPos) returns true but yields zeros — the ring was never written
	// at that offset — causing the walsender to serve an all-zero page to PG
	// standbys ("invalid magic number 0000").
	if st.memRing != nil {
		st.memRing.ResetToPos(writePos)
	}
	return st, nil
}

func detectWritePos(walDir string, segSize int64, pageHeaders bool) (int64, uint64, error) {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		return 0, 0, fmt.Errorf("wal: list %s: %w", walDir, err)
	}

	segSizes := make(map[uint64]int64)
	// M0130-S10 blocker #6: the on-disk TLI per segment. parseSegmentName
	// discards the timeline, and every downstream recomposition of the
	// filename used to assume TLI=1 — so goopg refused to start on a base
	// backup taken from a PROMOTED PG (timeline 2, pg_wal full of
	// `00000002…` segments) with "wal: read …/000000010000000000000002: no
	// such file or directory". The reader side has been TLI-tolerant since
	// openSegmentFile's fallback scan; this is its writer-side twin
	// (Hard-won Rule #2 — sibling paths must change together).
	segTLIs := make(map[uint64]uint32)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		// segSize=0 → DefaultSegmentSize, exactly what the previous
		// parseSegmentName call did: segment *names* are always derived
		// from DefaultSegmentSize in this package (FormatSegmentNameTLI),
		// independently of the configured runtime segment size.
		tli, segNo, ok := ParseXLogFileName(e.Name(), 0)
		if !ok {
			continue
		}
		st, err := e.Info()
		if err != nil {
			return 0, 0, fmt.Errorf("wal: stat %s: %w", e.Name(), err)
		}
		if st.Size() < 0 {
			return 0, 0, fmt.Errorf("wal: invalid segment size %d for %s", st.Size(), e.Name())
		}
		// Skip segments whose size doesn't match the configured segment size.
		// This handles the case where goopg init always creates a 16MB bootstrap
		// segment but the server may be configured with a different segment size
		// (e.g. in tests). Pre-fix, parseSegmentName silently skipped PG-format
		// names; now we skip explicitly on size mismatch. M0106-0010 batched-35.
		if st.Size() > segSize {
			continue
		}
		segSizes[segNo] = st.Size()
		// Same segment number present on several timelines (a promoted
		// cluster keeps the pre-switch copy alongside the new one): prefer
		// the highest TLI, mirroring upstream XLogFileReadAnyTLI, which
		// walks expectedTLEs newest-timeline-first
		// (postgres/src/backend/access/transam/xlog.c).
		if tli > segTLIs[segNo] {
			segTLIs[segNo] = tli
		}
	}

	if len(segSizes) == 0 {
		return 0, 0, nil
	}

	segNos := make([]uint64, 0, len(segSizes))
	for seg := range segSizes {
		segNos = append(segNos, seg)
	}
	sort.Slice(segNos, func(i, j int) bool { return segNos[i] < segNos[j] })

	// M0045-0001: Accept a non-zero first segment. Normal WAL
	// retention deletes pre-checkpoint segments, so after one full
	// retention cycle segment 0 is gone. Rejecting any first segment
	// other than 0 contradicts the retention contract.
	//
	// The old check `if segNos[0] != 0 { return error }` is dropped.
	//
	// root-0032: a hole in the retained range is NOT an error either. A
	// crash during a checkpoint's retention pass leaves the oldest obsolete
	// segments on disk below a hole (removeOldSegments walks them
	// newest-first), and treating that as fatal left the cluster permanently
	// unstartable — "wal: gap at segment N" on every subsequent start. Trim
	// to the live run, exactly as the replay-side firstAvailableSegment does,
	// so writer and reader agree on where the stream begins. The contiguity
	// check further down is retained as a defensive invariant; after this
	// trim it can no longer fire.
	if runStart := liveSegmentRunStart(segNos); runStart != segNos[0] {
		for i, seg := range segNos {
			if seg == runStart {
				segNos = segNos[i:]
				break
			}
		}
	}
	firstSegNo := segNos[0]
	// The timeline the retained run lives on. Used only to name a segment
	// that is NOT on disk (the gap diagnostic below), where no filename
	// exists to read a TLI from.
	runTLI := segTLIs[firstSegNo]

	// M0007 eager-lookahead follow-up: state.eagerPreallocSegment can
	// leave a fully zero-filled "future" segment on disk beyond the
	// segment that actually holds the last real record — it
	// preallocates segNo+1 (to full SegmentSize, entirely zero) as
	// soon as segNo is opened for real use, so a crash/restart before
	// the writer ever reaches segNo+1 leaves that file sitting there,
	// completely untouched. Blindly trusting the single
	// highest-numbered file as "the last, possibly-partial segment"
	// (this function's pre-eager-lookahead rule) would then scan that
	// all-zero file and silently treat the genuinely-active segment
	// below it as "fully used" via the non-last size-only fast path,
	// overshooting writePos to the very end of that segment instead
	// of its true last record.
	//
	// Only a segment whose on-disk size equals the full configured
	// SegmentSize can possibly be such a phantom — a real "not yet
	// written" segment in legacy (non-preallocated) mode is always
	// short (0 or partial bytes, handled correctly by the untouched
	// scan-the-literal-last-segment logic below already). So: drop
	// the highest segNo from consideration when it is both full-size
	// AND scans as entirely empty (0 bytes used before the first EOS
	// sentinel), and repeat on the segment below it, until a segment
	// fails that test (real content, or short/legacy) or only one
	// segment remains. At most one such phantom can exist at a time
	// in practice (eager lookahead only ever preallocates a single
	// segment ahead of the one currently in real use), but the loop
	// tolerates more defensively.
	lastIdx := len(segNos) - 1
	for lastIdx > 0 && segSizes[segNos[lastIdx]] == segSize {
		usedBytes, _, scanErr := scanLastSegmentEnd(walDir, segNos[lastIdx], segTLIs[segNos[lastIdx]], segSizes[segNos[lastIdx]], segSize, pageHeaders)
		if scanErr != nil {
			return 0, 0, scanErr
		}
		if usedBytes != 0 {
			break
		}
		lastIdx--
	}
	segNos = segNos[:lastIdx+1]

	// Start writePos at the absolute LSN of the first retained segment
	// so the result is an absolute byte offset, not one relative to
	// segment 0. Without this, the caller would treat the returned
	// position as if it started at byte 0 instead of firstSegNo*segSize.
	var writePos int64 = int64(firstSegNo) * segSize
	var prevRecPtr uint64
	for i := 0; i < len(segNos); i++ {
		expected := firstSegNo + uint64(i)
		if segNos[i] != expected {
			return 0, 0, fmt.Errorf("wal: gap at segment %s", FormatSegmentNameTLI(expected, runTLI))
		}
		sz := segSizes[expected]
		if i < len(segNos)-1 && sz != segSize {
			return 0, 0, fmt.Errorf("wal: non-final segment %s has size %d, expected %d", FormatSegmentNameTLI(expected, segTLIs[expected]), sz, segSize)
		}
		if i < len(segNos)-1 {
			writePos += sz
			continue
		}
		// Last segment: scan for the first EOS sentinel (zero
		// header) to find the actual end of records. Works for
		// both legacy lazy-grown segments (writePos == sz, no
		// trailing zeros) and preallocated full-size segments
		// (writePos < sz, zero-fill tail).
		usedBytes, lastRecPtr, scanErr := scanLastSegmentEnd(walDir, expected, segTLIs[expected], sz, segSize, pageHeaders)
		if scanErr != nil {
			return 0, 0, scanErr
		}
		writePos += usedBytes
		// scanLastSegmentEnd returns the *1-based* start-LSN of the last
		// record (goopg's public RecPtr convention, matching state.append's
		// `start = writePos + leading + 1`). prevRecPtr is the *0-based*
		// RecPtr (the header byte offset written verbatim into the next
		// record's xl_prev), so convert by -1 — exactly mirroring the live
		// append path's `resetPosition(end, start-1)`. Without this, the
		// first record appended after a restart/boot inherits a +1 xl_prev
		// and pg_waldump aborts the chain with "incorrect prev-link"
		// and goopg's own recovery ends there.
		if lastRecPtr > 0 {
			prevRecPtr = lastRecPtr - 1
		} else if prevRecPtr, scanErr = lastRecordBefore(walDir, firstSegNo, expected, segTLIs, segSize); scanErr != nil {
			return 0, 0, scanErr
		}
	}

	return writePos, prevRecPtr, nil
}

// lastRecordBefore returns the start of the last record that begins before
// segment seg, in which no record begins, or 0: the record that continues into
// seg if there is one.
func lastRecordBefore(walDir string, firstSeg, seg uint64, tlis map[uint64]uint32, segSize int64) (uint64, error) {
	continues := func(seg uint64) (bool, error) {
		f, err := os.Open(filepath.Join(walDir, FormatSegmentNameTLI(seg, tlis[seg])))
		if err != nil {
			return false, err
		}
		defer f.Close()
		var buf [SizeOfXLogShortPHD]byte
		if _, err := f.ReadAt(buf[:], 0); err != nil {
			return false, nil // a short file of a test
		}
		h, err := DecodeXLogPageHeader(buf[:])
		return err == nil && h.PageAddr == seg*uint64(segSize) && h.Info&XLPFirstIsContRecord != 0, nil
	}
	for seg > firstSeg {
		cont, err := continues(seg)
		if err != nil {
			return 0, fmt.Errorf("wal: %w", err)
		}
		seg--
		used, last, err := scanLastSegmentEnd(walDir, seg, tlis[seg], segSize, segSize, true)
		if err != nil {
			return 0, err
		}
		if cont && used < segSize {
			return seg*uint64(segSize) + uint64(used), nil
		}
		if last > 0 {
			return last - 1, nil
		}
	}
	return 0, nil
}

// scanLastSegmentEnd reads the last segment from disk and returns
// the byte offset of the first EOS sentinel plus the start-LSN of
// the final complete record found in this segment.
//
// EOS markers:
//   - legacy mode: zero 8-byte record header
//   - page-headers mode: all-zero page header at a page boundary,
//     or zero XLogRecord header mid-page
//
// Used by detectWritePos to recover the true write position from a
// preallocated full-size last segment and to reconstruct xl_prev
// chaining state on restart.
//
// `cfgSegSize` is the configured WAL segment size (controls the
// long-vs-short page header size at segment boundaries).
// `pageHeaders=true` walks the file's interleaved page headers and
// XLogRecord-framed bytes; `false` keeps the legacy flat record-stream
// walk.
//
// `tli` is the timeline the segment file is actually named on, as read off
// disk by detectWritePos — not an assumption. A base backup taken from a
// promoted PG carries `00000002…` segments (M0130-S10 blocker #6); passing 0
// keeps the historical TLI=1 behaviour for callers that have no timeline
// context.
func scanLastSegmentEnd(walDir string, segNo uint64, tli uint32, segSize int64, cfgSegSize int64, pageHeaders bool) (int64, uint64, error) {
	if tli == 0 {
		tli = 1
	}
	path := filepath.Join(walDir, FormatSegmentNameTLI(segNo, tli))
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, fmt.Errorf("wal: read %s: %w", path, err)
	}
	if int64(len(data)) > segSize {
		return 0, 0, fmt.Errorf("wal: segment %s too large: %d > %d", path, len(data), segSize)
	}
	// A9: legacy (non-pageHeaders) scan removed — always the page-aware walk.
	_ = pageHeaders

	// Page-aware walk: at every page boundary skip the page
	// header (or stop on an all-zero header — the preallocated
	// tail). Inside a page, decode records that may continue
	// onto the next page (the next page's header sits between
	// the head and tail of those bytes).
	streamBase := int64(segNo) * cfgSegSize
	off := 0
	var lastRecPtr uint64

	// root-0032, sibling of readAllPageAware's identical skip: a segment's
	// first page carries XLP_FIRST_IS_CONTRECORD when the record being written
	// straddled the segment boundary, and its first MAXALIGN(xlp_rem_len) bytes
	// are that record's tail — not a record header. Decoding them as one fails,
	// and the pre-root-0032 scan then reported the segment as holding just its
	// 40-byte page header, so the writer resumed at the top of the segment and
	// appended OVER the records that followed the straddling record. The stale
	// bytes beyond the new (shorter) write position are what later surfaced as
	// a fatal "wal: decode at offset N: invalid record header: unknown rmid=31"
	// on a subsequent crash restart. Upstream skips xlp_rem_len for the same
	// reason when it picks a page up mid-record (xlogreader.c).
	// M0131-S19: the sibling of readAllPageAware's validator (Hard-won Rule
	// #2). This half is the load-bearing one: a PG-recycled segment scans as
	// non-empty, so without the pageaddr check detectWritePos's phantom-drop
	// loop breaks on the first stale segment and the resume position lands
	// tens of MB past the true end of the stream.
	pv := xlogPageValidator{segSize: cfgSegSize}

	if hsize := pageHeaderSizeAt(streamBase, cfgSegSize); len(data) >= hsize {
		if !isZeroBytes(data[:hsize]) {
			if verr := pv.check(data[:hsize], uint64(streamBase)); verr != nil {
				// Not this segment's own first page — treat the whole
				// segment as holding nothing, which is what lets the
				// phantom-drop loop in detectWritePos step over it.
				return 0, 0, nil
			}
		}
		// M0149-0120: follow a tail that spans several pages, as upstream's
		// XLogFindNextRecord does; the single-page form resumed appending
		// inside the next page's header, over durable records.
		if hdr, derr := DecodeXLogPageHeader(data[:hsize]); derr == nil && hdr.Info&XLPFirstIsContRecord != 0 {
			off = skipLeadingContRecord(data, streamBase, cfgSegSize, &pv)
			if off >= len(data) {
				return int64(len(data)), 0, nil
			}
		}
	}

	for off < len(data) {
		pos := streamBase + int64(off)
		if pos%XLOGBlockSize == 0 {
			hsize := pageHeaderSizeAt(pos, cfgSegSize)
			if off+hsize > len(data) {
				return int64(off), lastRecPtr, nil
			}
			if isZeroBytes(data[off : off+hsize]) {
				return int64(off), lastRecPtr, nil
			}
			// M0131-S19: stale page from an earlier write cycle — the
			// records beyond it are not ours. End of stream.
			if verr := pv.check(data[off:off+hsize], uint64(pos)); verr != nil {
				return int64(off), lastRecPtr, nil
			}
			off += hsize
			continue
		}
		// Mid-page record. In PG-compatible framing the first
		// 24 bytes are the XLogRecord header; zero means EOS.
		if off+xlogRecordHeaderSize > len(data) {
			return int64(off), lastRecPtr, nil
		}
		header, _ := extractRecordBytes(data[off:], pos, cfgSegSize, xlogRecordHeaderSize)
		if len(header) < xlogRecordHeaderSize {
			return int64(off), lastRecPtr, nil
		}
		if isZeroXLogRecordHeader(header) {
			return int64(off), lastRecPtr, nil
		}
		// M0149-0017a: a record whose continuation was replaced by
		// XLOG_OVERWRITE_CONTRECORD is dropped and the scan restarts at the
		// flagged page, as xlogreader.c does on XLP_FIRST_IS_OVERWRITE_CONTRECORD.
		// Checked on the raw xl_tot_len, before header validation: the
		// dropped record's header need not be one this scan accepts.
		if next, ok := overwritePageWithin(data, off, pos, int(binary.LittleEndian.Uint32(header[0:4])), cfgSegSize); ok {
			off = next
			continue
		}
		if lastRecPtr != 0 && prevLinkError(header, lastRecPtr-1) != nil {
			return int64(off), lastRecPtr, nil
		}
		h, err := DecodeXLogRecordHeader(header)
		if err != nil {
			return int64(off), lastRecPtr, nil
		}
		total := int(h.TotLen)
		if total < xlogRecordHeaderSize {
			return int64(off), lastRecPtr, nil
		}
		// Request MAXALIGN-aligned bytes so we also pick up the
		// trailing pad bytes (zero-filled by the encoder). The
		// scanner advances by `consumed` so the next iteration
		// lands on the next record header.
		paddedTotal := maxAlignXLog(total)
		fullBytes, consumed := extractRecordBytes(data[off:], pos, cfgSegSize, paddedTotal)
		if len(fullBytes) < total {
			// Truncated tail — treat as EOS so we don't
			// consume a partially-written record.
			return int64(off), lastRecPtr, nil
		}
		// M0131-S19 (sibling of readAllPageAware's identical call): any page
		// header swallowed by this record was skipped unvalidated by
		// extractRecordBytes.
		if verr := pv.checkSpan(data, off, consumed, uint64(streamBase)); verr != nil {
			return int64(off), lastRecPtr, nil
		}
		decoded, err := decodeRecordXLogDetailed(fullBytes)
		if err != nil || decoded.Consumed != len(fullBytes) {
			// Corrupt record in the last segment —
			// treat as EOS (unclean shutdown).
			return int64(off), lastRecPtr, nil
		}
		lastRecPtr = uint64(pos) + 1
		off += consumed
		// Sibling of readAllPageAware: after XLOG_SWITCH the write position
		// is the next segment boundary. M0149-0076.
		if isXLogSwitchHeader(h) && cfgSegSize > 0 {
			if rem := (streamBase + int64(off)) % cfgSegSize; rem != 0 {
				off += int(cfgSegSize - rem)
			}
		}
	}
	return int64(off), lastRecPtr, nil
}

func (s *state) append(payload []byte) (uint64, uint64, error) {
	// A9: the legacy IEEE-CRC frame is retired; PageHeaders is always true, so
	// append always takes the PG-compat page-headered path.
	return s.appendPGCompat(payload)
}

// appendPGCompat implements state.append for the PG-compat pageHeaders path
// using the slice B stripe writer core (core.AppendXLogPayload). Path A
// (walBuf disabled or record too large) still uses the legacy encode path and
// resyncs the core's posTracker afterwards. Path B uses core.AppendXLogPayload
// and a synchronous PublishUpTo so walBuf.tail stays correct for drain.
//
// Called exclusively when s.pageHeaders == true.
func (s *state) appendPGCompat(payload []byte) (uint64, uint64, error) {
	// Slow (loop) append path: drains the ring and mutates files/dirty/head, so
	// it takes writeMu to serialise against the backend flush holder (slice 3).
	// Order: writeMu → appendMu. The hot fast path (tryAppend) never reaches here.
	s.writeMu.lock()
	defer s.writeMu.release()

	// Worst-case WAL-buffer footprint of this append: pad + record for a
	// segment-boundary crossing is bounded by 2× the maximal emitted size
	// (gap < total; total ≤ predictEmittedSize at a segment-aligned start).
	// The earlier 2*(paddedLen+64) bound assumed a single page header and
	// under-claimed for records spanning ≥3 pages — see
	// walBufferReservationClaim. Path B below goes through
	// AppendXLogPayload too, so it must keep that headroom — otherwise a
	// crossing while the buffer is near-full returns
	// errWALBufferReservedOutOfRange. See tryAppend.
	_, paddedLen := predictXLogRecordLen(payload)
	reserveSize := walBufferReservationClaim(paddedLen, s.cfg.SegmentSize)

	// Path A: walBuf disabled, record physically won't fit in ring, OR the
	// buffer needs draining. The drain case falls here (rather than Path B)
	// so that appendMu.Lock() is held across drain + write: concurrent
	// tryAppend goroutines (RLock) are frozen and cannot consume the freed
	// space between the drain and the write, avoiding errWALBufferReservedOutOfRange.
	needsDrain := s.walBuf != nil && int64(reserveSize) > s.walBuf.free()-s.walBuf.reservedBytes.Load()
	if s.walBuf == nil || !s.walBuf.canHold(reserveSize) || needsDrain {
		// Hold appendMu.Lock() across the ENTIRE Path A critical section —
		// drain, the direct writeAt, the trailing walBuf.reset, and the
		// tracker resync. Path A writes its record straight to the segment
		// file (bypassing the stripe ring) and does NOT reserve its
		// [writePos, end) LSN range in the insertPosTracker. If concurrent
		// fast-path stripe writers (appendMu.RLock) were allowed to run
		// during the writeAt window — as an earlier version that released
		// appendMu before writeAt permitted — they would reserve into that
		// same range from the not-yet-advanced curr, land bytes in the ring,
		// and publish a tail that the trailing walBuf.reset(end) then rewinds.
		// The rewind leaves a stripe's writeReserved landing BELOW the
		// (rewound) drain tail, which the drain goroutine is concurrently
		// reading — a data race caught by TestDrainSafetyStress (M-NIGHTLY
		// AI-20260717-010601-001). Freezing RLock stripe writers for the whole
		// section is the invariant this path's comment always claimed
		// ("appendMu.Lock() is held across drain + write") but the
		// release-before-writeAt code had silently broken. Lock ordering is
		// unchanged (writeMu → appendMu); the exclusive Lock only blocks
		// fast-path appenders for the duration of this uncommon overflow/
		// oversized-record write, and Path A already holds writeMu so no
		// other slow path or flush holder runs concurrently anyway.
		s.appendMu.Lock()
		defer s.appendMu.Unlock()
		// Publish + drain any buffered bytes before the direct write.
		if s.walBuf != nil && s.walBuf.resident() > 0 {
			curr, _ := s.core.Load()
			s.core.PublishUpTo(int64(curr))
			if err := s.drainBufferBytes(s.walBuf.resident(), drainReasonOverflow); err != nil {
				return 0, 0, err
			}
		}
		// Derive writePos and prevRecPtr from the tracker so that
		// concurrent tryAppend goroutines (under RLock) that advanced
		// the tracker before we acquired Lock are accounted for.
		trackerCurr, trackerPrev := s.core.Load()
		writePos := int64(trackerCurr)
		// M0131-S30.6: apply the SAME segment-boundary rule Path B applies.
		// This path used to encode at the tracker cursor and emit straight
		// through emitWithPageHeaders with no crossing check, so it wrote
		// records that straddle a segment boundary while Path B (stripe,
		// production) re-lands the record at the boundary and pads the gap
		// (insertPosTracker.reserveEmittedAndPublish → emitSegmentPad).
		// goopg's WAL byte layout was therefore writer-path-dependent and every
		// consumer had to tolerate both shapes; upstream has one rule, since
		// ReserveXLogInsertLocation reserves in usable-byte space for all
		// inserters alike (postgres/src/backend/access/transam/xlog.c).
		gapStart := writePos
		prevForRecord := trackerPrev
		var padStream []byte
		if segSize := s.cfg.SegmentSize; segSize > 0 {
			boundary := (writePos/segSize + 1) * segSize
			total, _ := predictEmittedSize(paddedLen, writePos, segSize)
			// A record whose emission cannot fit in a whole segment gains
			// nothing from re-landing (it would straddle the NEXT boundary
			// too), so leave it where it is — same bound Path B asserts with
			// its "emitted size exceeds segSize" panic.
			if crossSegmentPadOn.Load() && total > 0 && int64(total) <= segSize && writePos+int64(total) > boundary {
				gapLen := boundary - writePos
				// Mirror emitSegmentPad: the gap is a range of STREAM bytes, so
				// the pad RECORD is the gap minus the page headers the emitter
				// interleaves into it (M0131-S30.1b). Too few record bytes for
				// a well-formed XLOG_NOOP (or the 25-byte case the builder
				// cannot encode) ⇒ zero-fill the gap and leave xl_prev alone,
				// exactly as the composer does for Path B.
				recLen := int(gapLen) - pageHeaderBytesIn(writePos, boundary, segSize)
				if recLen < SizeOfXLogRecord || recLen == SizeOfXLogRecord+1 {
					padStream = make([]byte, gapLen)
				} else {
					pad, perr := buildSegmentPadRecord(recLen, prevForRecord)
					if perr != nil {
						return 0, 0, perr
					}
					padStream, _ = emitWithPageHeaders(pad, recLen, writePos, segSize, s.sysID, s.tli.Load())
					if int64(len(padStream)) != gapLen {
						return 0, 0, fmt.Errorf("wal: appendPGCompat: pad emitted %d bytes for gap [%d,%d) of %d",
							len(padStream), writePos, boundary, gapLen)
					}
					// Path B stamps the re-landed record's xl_prev with the
					// pad's start LSN (reserveEmittedAndPublish: t.prev =
					// startCandidate); match it byte for byte, including the
					// known page-boundary-pad quirk noted there.
					prevForRecord = uint64(writePos)
				}
				writePos = boundary
			}
		}
		record, realRecLen, err := encodeRecordXLog(payload, prevForRecord)
		if err != nil {
			return 0, 0, err
		}
		stream, leading := emitWithPageHeaders(record, realRecLen, writePos, s.cfg.SegmentSize, s.sysID, s.tli.Load())
		start := uint64(writePos) + uint64(leading) + 1
		end := uint64(writePos) + uint64(len(stream))

		// The pad and the record are one contiguous stream write at gapStart
		// so a crash cannot leave the record durable without its pad.
		out, outPos := stream, writePos
		if len(padStream) > 0 {
			out = make([]byte, 0, len(padStream)+len(stream))
			out = append(out, padStream...)
			out = append(out, stream...)
			outPos = gapStart
		}
		if err := s.writeAt(outPos, out); err != nil {
			return 0, 0, err
		}
		s.writePos = int64(end)

		if s.walBuf != nil {
			s.walBuf.reset(int64(end))
		}
		s.memRing.Append(outPos, out)
		s.drainedLSN = end
		s.writeLSN = end
		if s.writeLSNMirror != nil {
			s.writeLSNMirror.Store(end)
		}
		// Resync core posTracker so subsequent stripe Path B appends and
		// concurrent tryAppend goroutines start at the correct position.
		// prevRecPtr field update dropped: tracker prev is authoritative.
		s.core.resetPosition(end, start-1)
		return start, end, nil
	}

	// Path B: stripe-B buffered append. No outer lock needed.
	//
	// drain runs lock-free: the state-loop goroutine is the sole caller of
	// drainBufferBytes → advanceHead (single writer of head/base, now atomic).
	// Concurrent tryAppend goroutines under RLock write to LSN ranges strictly
	// above tail (checked under RLock), which are disjoint from the drain
	// window [head, head+need). The safety argument is in
	// docs/design/0107-0007ai-wal-buffer-head-base-atomic-async-drain.md.
	//
	// AppendXLogPayload acquires its own stripe lock internally (no outer lock).
	// PublishUpTo is an atomic tail advance (no lock).

	// Phase 1+2: atomically claim reserveSize bytes via tryReserve — the same
	// CAS-protected reservedBytes accounting tryAppend's fast path uses — then
	// stripe-locked append. A plain `reserveSize > free()` check here (as this
	// code used to do) races against concurrent tryAppend fast-path callers:
	// they can hold reservedBytes bytes that have not yet advanced tail/resident,
	// so a free()-only check on this (state-loop) path can conclude "enough
	// room" while a fast-path caller's in-flight reservation pushes the actual
	// combined footprint past cap, and AppendXLogPayload's subsequent
	// writeReserved fails with errWALBufferReservedOutOfRange (AI-20260707-000712-001:
	// reproduces reliably under GOMAXPROCS=2 concurrency, where scheduling gaps
	// widen the window between this check and the reservation). tryReserve's
	// CAS loop closes that window: only writers whose combined reservations
	// stay within cap proceed. Loop because a lost CAS or a concurrent
	// fast-path reservation can require another drain pass before there is
	// room to claim.
	procNum := s.stripeNum()
	var start0 uint64
	var total, leading int
	var err error
	for {
		reserved := s.walBuf.reservedBytes.Load()
		need := int64(reserveSize) - (s.walBuf.free() - reserved)
		if need > 0 {
			// Publish pending bytes before draining so drain can read them.
			curr, _ := s.core.Load()
			s.core.PublishUpTo(int64(curr))
			if err := s.drainBufferBytes(need, drainReasonOverflow); err != nil {
				return 0, 0, err
			}
		}
		if rerr := s.walBuf.tryReserve(int64(reserveSize)); rerr != nil {
			// Lost the race to a concurrent reservation (fast-path tryAppend
			// or another retry of this same loop elsewhere is impossible —
			// this is the single state-loop goroutine — but tryAppend callers
			// can claim the space we just drained before our tryReserve
			// runs). Yield so a racing holder's imminent releaseReservation
			// can make progress instead of busy-spinning when there is
			// nothing left to drain.
			runtime.Gosched()
			continue
		}
		start0, _, total, leading, err = s.core.AppendXLogPayload(procNum, payload, s.cfg.SegmentSize, s.sysID, s.tli.Load())
		if errors.Is(err, walBufferCapacityExceeded) {
			// The posMu-level ring-window check refused the reservation
			// before curr committed — nothing was burned, but the physical
			// window is genuinely full past what the claim accounting saw.
			// Release the claim, publish+drain everything outstanding, and
			// retry the loop.
			s.walBuf.releaseReservation(int64(reserveSize))
			curr, _ := s.core.Load()
			s.core.PublishUpTo(int64(curr))
			if derr := s.drainBufferBytes(s.walBuf.resident(), drainReasonOverflow); derr != nil {
				return 0, 0, derr
			}
			// Publish may be capped by a slower active stripe — yield so it
			// can finish rather than busy-spinning on a stuck watermark.
			runtime.Gosched()
			continue
		}
		break
	}
	if err != nil {
		// Same burned-reservation contract as tryAppend: curr already
		// advanced past [start0, start0+total), so zero-fill + publish the
		// range before releasing the claim — otherwise curr - tail exceeds
		// reservedBytes and later writeReserved calls overshoot the ring
		// window (TestPort_IsolationSuite cascade, 2026-09-19).
		if total > 0 {
			_ = s.walBuf.writeReserved(int64(start0), make([]byte, total))
			s.core.PublishUpTo(int64(start0) + int64(total))
		}
		s.walBuf.releaseReservation(int64(reserveSize))
		return 0, 0, err
	}

	// Phase 3: publish (atomic tail advance; no lock), then release the
	// buffer-capacity reservation now that tail covers these bytes (they are
	// counted in resident() rather than reservedBytes from here on).
	s.core.PublishUpTo(int64(start0) + int64(total))
	s.walBuf.releaseReservation(int64(reserveSize))

	// Update state-loop bookkeeping. writePos/writeLSN are state-loop-only
	// fields (plain assignment is safe — no concurrent writes from the state
	// loop). writeLSNMirror uses storeMaxLSN because concurrent tryAppend
	// goroutines under RLock may update it simultaneously.
	s.writePos = int64(start0) + int64(total)
	end := uint64(s.writePos)
	s.writeLSN = end
	if s.writeLSNMirror != nil {
		storeMaxLSN(s.writeLSNMirror, end)
	}
	start := start0 + uint64(leading) + 1 // 1-based record start (goopg convention)
	return start, end, nil
}

func (s *state) appendRaw(stream []byte) (uint64, uint64, error) {
	if len(stream) == 0 {
		return 0, 0, ErrEmptyPayload
	}
	// Walreceiver (standby) append: drains + resets the ring and mutates
	// files/dirty, so it takes writeMu to serialise against the backend flush
	// holder (slice 3). Order: writeMu → appendMu.
	s.writeMu.lock()
	defer s.writeMu.release()

	if s.walBuf == nil || !s.walBuf.canHold(len(stream)) {
		s.appendMu.Lock()
		if s.walBuf != nil && s.walBuf.resident() > 0 {
			if err := s.drainBufferBytes(s.walBuf.resident(), drainReasonOverflow); err != nil {
				s.appendMu.Unlock()
				return 0, 0, err
			}
		}
		// Read writePos from the tracker so concurrent tryAppend goroutines
		// (under RLock) that advanced it before we acquired Lock are accounted for.
		trackerCurr, trackerPrev := s.core.Load()
		writePos := int64(trackerCurr)
		start := uint64(writePos) + 1
		s.writePos = writePos + int64(len(stream))
		end := uint64(s.writePos)
		s.appendMu.Unlock()

		if err := s.writeAt(writePos, stream); err != nil {
			s.appendMu.Lock()
			if s.writePos == writePos+int64(len(stream)) {
				s.writePos = writePos
			}
			s.appendMu.Unlock()
			return 0, 0, err
		}

		s.appendMu.Lock()
		if s.walBuf != nil {
			s.walBuf.reset(int64(end))
		}
		s.memRing.Append(writePos, stream)
		s.drainedLSN = end
		s.writeLSN = end
		if s.writeLSNMirror != nil {
			s.writeLSNMirror.Store(end)
		}
		// Sync the stripe tracker so subsequent tryAppend/AppendXLogPayload
		// calls start at the correct position. Use the pre-write tracker prev
		// (appendRaw bytes are pre-encoded from the primary and bypass the
		// regular xl_prev chain tracking).
		s.core.resetPosition(end, trackerPrev)
		s.appendMu.Unlock()
		return start, end, nil
	}

	s.appendMu.Lock()
	defer s.appendMu.Unlock()

	// Read writePos from the tracker; concurrent tryAppend goroutines under
	// RLock may have advanced it beyond s.writePos since the last Lock path.
	trackerCurr, trackerPrev := s.core.Load()
	writePos := int64(trackerCurr)
	start := uint64(writePos) + 1
	need := int64(len(stream)) - s.walBuf.free()
	if need > 0 {
		if err := s.drainBufferBytes(need, drainReasonOverflow); err != nil {
			return 0, 0, err
		}
	}
	s.walBuf.append(stream)
	s.memRing.Append(writePos, stream)
	s.writePos = writePos + int64(len(stream))
	end := uint64(s.writePos)
	s.writeLSN = end
	if s.writeLSNMirror != nil {
		s.writeLSNMirror.Store(end)
	}
	// Sync the stripe tracker (same reasoning as Path A above).
	s.core.resetPosition(end, trackerPrev)
	return start, end, nil
}

// tryAppend attempts a fast-path append directly on the calling
// goroutine.  Returns ok=true when the record was buffered without
// I/O; returns ok=false when the caller must fall back to the
// state-loop path (buffer overflow or other condition requiring
// disk write).  M0026: this eliminates the state-loop round-trip
// for the common case (buffer not full).
func (s *state) tryAppend(payload []byte) (start, end uint64, ok bool, err error) {
	// PG-compat path: use stripe B.
	if s.pageHeaders {
		// Worst-case WAL-buffer footprint of this one append. When a
		// reservation would straddle a segment boundary, reserveEmittedAndPublish
		// re-lands the record at the boundary AFTER first emitting an XLOG_NOOP
		// pad over the gap [curr, boundary) via emitSegmentPad → writeReserved.
		// The pad and the re-landed record are TWO separate writeReserved calls
		// into the ring, so the claim must cover BOTH: footprint = gap + total,
		// where the crossing predicate (curr+total > boundary) makes the gap
		// strictly smaller than the record's emitted size — i.e. strictly less
		// than 2× the emitted size. The emitted size is bounded by
		// predictEmittedSize at a segment-aligned start (one 40-byte long PHD
		// plus a 24-byte short PHD at every 8 KiB page boundary the record
		// crosses); the earlier 2*(paddedLen+64) bound assumed a single page
		// header and under-claimed for records spanning ≥3 pages — such a
		// record crossing a boundary could reserve LSN space outside the ring
		// window: writeReserved failed with errWALBufferReservedOutOfRange and
		// the orphaned published range let tail overrun head+cap until the next
		// drain's readForDrain panicked (TestPort_IsolationSuite, 2026-09-19).
		// See walBufferReservationClaim. Reserving the worst case
		// unconditionally keeps writeReserved inside the ring window regardless
		// of where the (concurrently-advancing) LSN cursor actually lands —
		// without it, a crossing while the buffer is near-full returns
		// errWALBufferReservedOutOfRange (M0118-0001: tripped ~50% of the
		// multiple-row-versions 1,000,000-row bulk-insert setup).
		_, paddedLen := predictXLogRecordLen(payload)
		reserveSize := walBufferReservationClaim(paddedLen, s.cfg.SegmentSize)
		if s.walBuf == nil || !s.walBuf.canHold(reserveSize) {
			return 0, 0, false, nil // Path A territory; let slow path handle I/O
		}

		// RLock allows multiple concurrent stripe writers in parallel.
		// Lock() paths (Path A, appendRaw) are exclusive and wait for
		// all RLock holders to complete before running.
		s.appendMu.RLock()
		defer s.appendMu.RUnlock()

		// Atomically claim reserveSize bytes in the WAL buffer before
		// reserving LSN space. Multiple concurrent stripe writers under
		// RLock could each see free() > 0 and all proceed to reserve LSN
		// space, collectively overflowing the buffer and causing
		// walBuffer.writeReserved to return errWALBufferReservedOutOfRange.
		// tryReserve uses a CAS loop so that the check-and-claim is
		// atomic: only writers whose combined reservations stay within cap
		// proceed to AppendXLogPayload.
		if rerr := s.walBuf.tryReserve(int64(reserveSize)); rerr != nil {
			return 0, 0, false, nil // overflow; slow path drains then appends
		}

		procNum := s.stripeNum()
		var start0 uint64
		var total, leading int
		start0, _, total, leading, err = s.core.AppendXLogPayload(procNum, payload, s.cfg.SegmentSize, s.sysID, s.tli.Load())
		if errors.Is(err, walBufferCapacityExceeded) {
			// The posMu-level ring-window check refused the reservation
			// before curr committed — nothing was burned. Release the claim
			// and fall to the slow path, which drains then retries.
			s.walBuf.releaseReservation(int64(reserveSize))
			return 0, 0, false, nil
		}
		if err != nil {
			// The LSN reservation is burned: reserveEmittedAndPublish already
			// advanced curr past [start0, start0+total), and peer stripes may
			// have reserved above it — the range cannot be unwound. Releasing
			// the capacity claim without publishing leaves an uncounted hole
			// (curr - tail > reservedBytes), after which tryReserve grants
			// space curr has already consumed — the cascade that wedged the
			// server in TestPort_IsolationSuite (2026-09-19). Zero-fill the
			// range so a subsequent drain writes durable zeros (a clean
			// end-of-WAL for replay, never stale ring bytes that might decode
			// as a record), then publish over it so tail covers the burn and
			// the claim can be released without breaking the invariant.
			if total > 0 {
				_ = s.walBuf.writeReserved(int64(start0), make([]byte, total))
				s.core.PublishUpTo(int64(start0) + int64(total))
			}
			s.walBuf.releaseReservation(int64(reserveSize))
			return 0, 0, false, err
		}

		// Synchronous publish: advance walBuf.tail and memRing.tail so
		// drain goroutine and flushUpTo see these bytes.
		s.core.PublishUpTo(int64(start0) + int64(total))
		// Release the reservation now that tail has advanced: the bytes are
		// now counted in resident() rather than reservedBytes.
		s.walBuf.releaseReservation(int64(reserveSize))

		end = uint64(int64(start0) + int64(total))
		// CAS-max: multiple concurrent RLock holders may call this
		// simultaneously; we want the highest end value to persist.
		if s.writeLSNMirror != nil {
			storeMaxLSN(s.writeLSNMirror, end)
		}
		// s.writePos and s.prevRecPtr are NOT updated here: Lock() paths
		// (appendPGCompat Path A, appendRaw) derive them from core.Load()
		// after all RLock holders have released. s.writeLSN is left for
		// the state loop's own Lock-path tracking (flushUpTo reads the
		// atomic writeLSNMirror instead of s.writeLSN).
		start = start0 + uint64(leading) + 1 // 1-based record start
		if s.onAppend != nil {
			s.onAppend()
		}
		return start, end, true, nil
	}
	// A9: legacy IEEE-CRC frame retired — s.pageHeaders is always true, so the
	// PG-compat block above always returns. Anything reaching here would be a
	// bug; the slow path (appendPGCompat) handles Path-A / oversized records.
	return 0, 0, false, nil
}

// drainBufferBytes writes at least `n` bytes from walBuf's head to
// segment files via state.writeAt, advances walBuf.head, and bumps
// drainedLSN. Drained segments are added to s.dirty (already
// happens inside writeAt via openSegment's dirty-flag bookkeeping)
// so the next flushUpTo's dataSync includes them — the "sync debt"
// the milestone calls out.
//
// The caller has already verified walBuf is non-nil and the record
// being appended is ≤ walBuf.cap. `reason` classifies the drain
// for the M0013-0003 observability counters (overflow vs flush).
func (s *state) drainBufferBytes(n int64, reason drainReason) error {
	if n <= 0 || s.walBuf == nil {
		return nil
	}
	if n > s.walBuf.resident() {
		n = s.walBuf.resident()
	}
	first, second := s.walBuf.readForDrain(n)
	pos := int64(s.drainedLSN)
	if len(first) > 0 {
		if err := s.writeAt(pos, first); err != nil {
			return err
		}
		pos += int64(len(first))
	}
	if len(second) > 0 {
		if err := s.writeAt(pos, second); err != nil {
			return err
		}
		pos += int64(len(second))
	}
	s.walBuf.advanceHead(n)
	s.drainedLSN = uint64(pos)
	if c := s.walBufferCounters; c != nil {
		switch reason {
		case drainReasonOverflow:
			c.overflowDrainBytes.Add(n)
		case drainReasonFlush:
			c.flushDrainBytes.Add(n)
		}
	}
	return nil
}

// stripeNum returns the caller's backend process number for stripe
// selection in core.AppendXLogPayload. It reads a goroutine-local id set
// once per connection (gls.SetBackendID at backend startup) instead of
// deriving the id via runtime.Stack.
//
// Falls back to 0 for goroutines that have no backend id (initdb,
// checkpointer, walwriter/state.loop, walreceiver, tests) — they land on
// stripe 0, which is always valid AND is a required invariant: the
// state.loop slow path (appendPGCompat) runs on the unregistered writer
// goroutine and its cross-segment pad bookkeeping in insertPosTracker
// assumes stripe 0. Delivering the exact procNum (not, e.g., a per-P
// index) preserves today's behavior precisely: registered backends keep
// their stable per-backend stripe and unregistered goroutines keep 0.
//
// The previous implementation obtained the same procNum via
// activity.LookupCurrentGoroutine(), which called runtime.Stack on EVERY
// WAL append — 57% of server CPU under pgbench simple-update (see
// analysis/perf-optimize2, fix-01). gls.BackendID is a pointer load +
// tiny label scan, allocation-free.
func (s *state) stripeNum() int32 {
	if id, ok := gls.BackendID(); ok {
		return id
	}
	return 0
}

// drainBufferUpTo drains every byte from walBuf.head through (but
// not past) targetLSN. Used by flushUpTo's Stage 1 — every byte
// ≤ targetLSN must land in segment files before the dataSync
// barrier runs. No-op if walBuf is nil or already drained past
// targetLSN.
func (s *state) drainBufferUpTo(targetLSN uint64) error {
	if s.walBuf == nil || targetLSN <= s.drainedLSN {
		return nil
	}
	need := int64(targetLSN - s.drainedLSN)
	return s.drainBufferBytes(need, drainReasonFlush)
}

// doSync runs the commit-path durability barrier selected by
// Config.SyncMethod (wal_sync_method). withDefaults/NewWriter
// already normalized+validated the value, so this is a closed
// two-way switch — "fsync" flushes inode metadata too, everything
// else (the "fdatasync" default) skips it.
func (s *state) doSync(f *os.File) error {
	// fsync=off: skip the durability syscall itself (and nothing else),
	// mirroring upstream's pg_fsync/enableFsync short-circuit. The caller's
	// fsyncCount still counts the sync *request*, as upstream's wal_sync
	// stat does.
	if s.cfg.FsyncDisabled {
		return nil
	}
	if s.cfg.SyncMethod == "fsync" {
		return fullSync(f)
	}
	return dataSync(f)
}

// writeRqst describes a WAL write/flush request, the goopg analog of
// PostgreSQL's XLogwrtRqst. `flush == 0` means "write ring bytes to the segment
// files (OS cache) only, do NOT fdatasync" — the walwriter pre-write and the
// ring-overflow-drain path (PG's AdvanceXLInsertBuffer eviction, WriteRqst.Flush
// == 0). A committer always passes flush == write. See
// docs/design/wal-backend-flush/ 03 §3.2 / 04 §4.5.
type writeRqst struct {
	write uint64 // drain ring bytes up to here into segment files (pwrite)
	flush uint64 // additionally fdatasync segments up to here; 0 = write-only
}

// xlogWrite is the goopg analog of PostgreSQL's XLogWrite: Stage 1 drains
// buffered WAL bytes ≤ rq.write from the ring to segment files ("written to the
// OS cache", published via drainedLSNAtomic = PG logWriteResult); Stage 2, only
// when rq.flush > 0, fdatasyncs the dirty segments ≤ rq.flush ("durable",
// published via flushedLSNAtomic = PG logFlushResult, AFTER the sync).
//
// Today it is called only by the writer goroutine with rq.write == rq.flush, so
// it is behavior-identical to the pre-slice-2 flushUpTo. In the backend-driven
// model (slice 3+) the caller holds the WAL write lock and passes a widened
// frontier; the walwriter (slice 4) and the overflow drain pass rq.flush == 0.
// xlogWrite composes the two physical stages; the wait-event-instrumented
// paths call walWriteStage / walSyncStage separately via Writer.flushWindows so
// IO:WALWrite and IO:WALSync are reported distinctly (PG WAIT_EVENT_WAL_WRITE /
// WAIT_EVENT_WAL_SYNC).
func (s *state) xlogWrite(rq writeRqst) error {
	if err := s.walWriteStage(rq); err != nil {
		return err
	}
	return s.walSyncStage(rq)
}

// walWriteStage is Stage 1 of xlogWrite: bound rq.write, drain ring bytes to
// segment files (pwrite), publish the OS-cache frontier (PG logWriteResult).
func (s *state) walWriteStage(rq writeRqst) error {
	if rq.write == 0 {
		return nil
	}
	// Bound rq.write against the written frontier. Use writeLSNMirror (atomic)
	// so LSNs written by concurrent tryAppend goroutines under RLock are visible
	// here without holding appendMu.
	writtenLSN := s.writeLSN
	if s.writeLSNMirror != nil {
		if m := s.writeLSNMirror.Load(); m > writtenLSN {
			writtenLSN = m
		}
	}
	// A record is published before its writer moves the mirror. Its bytes are
	// there, and the frontier of a flush can include it.
	if p := uint64(s.core.PublishedTail()); rq.write > writtenLSN && rq.write <= p {
		writtenLSN = p
		if s.writeLSNMirror != nil {
			storeMaxLSN(s.writeLSNMirror, rq.write)
		}
	}
	if rq.write > writtenLSN {
		return fmt.Errorf("%w: have %d, need %d", ErrLSNNotWritten, writtenLSN, rq.write)
	}

	// (M0013-0001) No-op when walBuf is nil or already drained past rq.write.
	if rq.write > s.drainedLSN {
		if err := s.drainBufferUpTo(rq.write); err != nil {
			return err
		}
	}
	// Single writer at a time (writer goroutine today; the write-lock holder
	// in slice 3+).
	if s.drainedLSNMirror != nil {
		s.drainedLSNMirror.Store(s.drainedLSN)
	}
	return nil
}

// walSyncStage is Stage 2 of xlogWrite: fdatasync dirty segments ≤ rq.flush
// and publish the durable frontier AFTER the sync (PG logFlushResult).
func (s *state) walSyncStage(rq writeRqst) error {
	if rq.write == 0 {
		return nil
	}
	// --- Stage 2: fdatasync dirty segments ≤ rq.flush (skipped when write-only) ---
	if rq.flush == 0 {
		return nil
	}
	if rq.flush <= s.flushedLSN {
		return nil
	}

	targetSeg := segmentForLSN(rq.flush, s.cfg.SegmentSize)
	dirty := make([]uint64, 0, len(s.dirty))
	for seg := range s.dirty {
		if seg <= targetSeg {
			dirty = append(dirty, seg)
		}
	}
	sort.Slice(dirty, func(i, j int) bool { return dirty[i] < dirty[j] })

	for _, seg := range dirty {
		f, err := s.openSegment(seg)
		if err != nil {
			return err
		}
		// wal_sync_method dispatch: fdatasync on Linux (skips inode
		// metadata that hasn't changed thanks to preallocation) is
		// the default; fsync additionally flushes inode metadata.
		// See docs/design/0007-0002-fdatasync-commit-path.md.
		if err := s.doSync(f); err != nil {
			return fmt.Errorf("wal: %s %s: %w", s.cfg.SyncMethod, f.Name(), err)
		}
		if s.walBufferCounters != nil {
			s.walBufferCounters.fsyncCount.Add(1)
		}
		delete(s.dirty, seg)
	}

	s.flushedLSN = rq.flush
	// XLogWrite's finishing_seg arm: a segment whose last byte is now
	// durable is handed to the archiver.
	if a := s.archive.Load(); a != nil && a.Enabled() {
		done := rq.flush / uint64(s.cfg.SegmentSize)
		for seg := s.archNotified.Load(); seg < done; seg++ {
			a.NotifySegment(s.tli.Load(), seg, s.cfg.SegmentSize)
		}
		if done > s.archNotified.Load() {
			s.archNotified.Store(done)
		}
	}
	// Publish the durable LSN AFTER the fdatasync loop above so FlushUpTo's
	// pre-enqueue fast exit only ever observes a genuinely durable value
	// (analysis/perf-optimize2, fix-03).
	if s.flushedLSNMirror != nil {
		s.flushedLSNMirror.Store(rq.flush)
	}
	if s.onFlush != nil {
		s.onFlush()
	}
	// M0057-0001: log each WAL flush so benchmark runs show WAL writer
	// activity. Demoted to Debug (fix-03): at c=50 simple-update this fired
	// ~143×/s on the commit critical path while committers waited on the
	// flush-done channel — a per-barrier structured-log formatting cost.
	l := s.cfg.Logger
	if l == nil {
		l = slog.Default()
	}
	l.Debug("walwriter flush", "lsn", rq.flush, "segments_fsynced", len(dirty))
	return nil
}

// flushUpTo persists WAL bytes up to lsn with fdatasync semantics (write ==
// flush). Thin wrapper over xlogWrite retained for the current writer-goroutine
// caller; the lsn == 0 and already-flushed fast paths preserve the pre-slice-2
// semantics exactly.
func (s *state) flushUpTo(lsn uint64) error {
	if lsn == 0 {
		return nil
	}
	if lsn <= s.flushedLSN {
		return nil
	}
	return s.xlogWrite(writeRqst{write: lsn, flush: lsn})
}

// removeOldSegments retires every segment whose final byte sits
// strictly before the segment containing keepLSN, either by
// unlinking it or — for up to `computeSpareSegments(...)` of the
// newest obsolete segments — recycling it into a fresh future
// segment slot. Runs on the loop goroutine so it serialises with
// append/flush and won't race with openSegment.
//
// distanceEstimateBytes/completionTarget are the two extra
// XLOGfileslop inputs RemoveOldSegmentsWithEstimate threads through;
// RemoveOldSegments passes 0 for both, which computeSpareSegments
// reduces to the original `ceil(Config.MinWALSize/SegmentSize)` floor
// exactly (see computeSpareSegments).
//
// Behaviour notes:
//   - The segment that contains keepLSN is preserved (the standby /
//     recovery still needs to read records inside it).
//   - Open file handles for retired segments are closed and dropped
//     from s.files so a subsequent writeAt that somehow targets a
//     stale segment number reopens fresh (it shouldn't — keepLSN
//     guarantees we only retire fully-superseded segments — but the
//     defensive close keeps the invariant explicit).
//   - dirty flags for retired segments are dropped: the bytes were
//     superseded, no fdatasync owes them anymore.
//   - Missing files are silently skipped so a partially-cleaned
//     directory (e.g. a manual rm during testing) doesn't wedge the
//     loop.
//   - Recycling targets the lowest-numbered free segment slot at or
//     after keepSeg (mirrors upstream InstallXLogFileSegment's
//     find_free scan), so it never clobbers a segment that already
//     exists. As upstream, a recycled file keeps its old records. A reader
//     tells them by the page address in each page header and by xl_prev
//     (xlogPageValidator, prevLinkError); the rest of the page being written
//     is zeroed by writeAt.
func (s *state) removeOldSegments(keepLSN uint64, distanceEstimateBytes, completionTarget float64) (removed, recycled int, err error) {
	if keepLSN == 0 {
		return 0, 0, nil
	}
	keepSeg := segmentForLSN(keepLSN, s.cfg.SegmentSize)
	if keepSeg == 0 {
		return 0, 0, nil
	}

	entries, err := os.ReadDir(s.cfg.WALDir)
	if err != nil {
		return 0, 0, fmt.Errorf("wal: list %s: %w", s.cfg.WALDir, err)
	}

	type staleSeg struct {
		segNo uint64
		name  string
	}
	existing := make(map[uint64]bool, len(entries))
	var stale []staleSeg
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		segNo, ok := parseSegmentName(e.Name())
		if !ok {
			continue
		}
		existing[segNo] = true
		if segNo < keepSeg {
			// XLogArchiveCheckDone: with archiving on, a segment that is
			// not archived yet stays (M0149-0018a).
			if a := s.archive.Load(); a != nil && !a.segmentRemovable(s.cfg.WALDir, e.Name()) {
				continue
			}
			stale = append(stale, staleSeg{segNo, e.Name()})
		}
	}

	spares := computeSpareSegments(s.cfg.MinWALSize, s.cfg.MaxWALSize, s.cfg.SegmentSize, distanceEstimateBytes, completionTarget)

	// Recycle the newest obsolete segments first (mirrors upstream's
	// RemoveOldXlogFiles, which walks toward the retention cutoff from
	// the current end of WAL).
	sort.Slice(stale, func(i, j int) bool { return stale[i].segNo > stale[j].segNo })

	nextTarget := keepSeg
	changed := false
	defer func() {
		// Makes the renames and removals durable. Not under writeMu: it can
		// take long on a busy disk.
		if changed && !s.cfg.FsyncDisabled {
			_ = syncDir(s.cfg.WALDir)
		}
	}()
	for _, o := range stale {
		oldPath := filepath.Join(s.cfg.WALDir, o.name)
		// UpdateLastRemovedPtr: recorded before the file goes.
		for cur := s.lastRemovedSeg.Load(); o.segNo > cur && !s.lastRemovedSeg.CompareAndSwap(cur, o.segNo); cur = s.lastRemovedSeg.Load() {
		}
		for existing[nextTarget] {
			nextTarget++
		}
		done, rerr := s.retireSegment(o.segNo, oldPath, &nextTarget, recycled < spares)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return removed, recycled, rerr
		}
		changed = true
		if done {
			recycled++
		} else {
			if rerr := os.Remove(oldPath); rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					continue
				}
				return removed, recycled, fmt.Errorf("wal: remove %s: %w", oldPath, rerr)
			}
			removed++
		}
		archiveCleanup(s.cfg.WALDir, o.name)
	}
	return removed, recycled, nil
}

// retireSegment closes segment segNo and, if recycle is set, renames it to the
// first free number from *target on, as InstallXLogFileSegment does with
// find_free. writeMu keeps the flush holder away from s.files and s.dirty, and
// from creating the target between the look and the rename; it is held for one
// segment at a time, because all writers wait for it.
func (s *state) retireSegment(segNo uint64, oldPath string, target *uint64, recycle bool) (bool, error) {
	s.writeMu.lock()
	defer s.writeMu.release()
	if f, open := s.files[segNo]; open {
		_ = f.Close()
		delete(s.files, segNo)
	}
	delete(s.dirty, segNo)
	if !recycle {
		return false, nil
	}
	for {
		newPath := filepath.Join(s.cfg.WALDir, FormatSegmentNameTLI(*target, s.tli.Load()))
		if _, err := os.Lstat(newPath); err == nil {
			*target++
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("wal: stat %s: %w", newPath, err)
		}
		if err := os.Rename(oldPath, newPath); err != nil {
			return false, fmt.Errorf("wal: recycle rename %s -> %s: %w", oldPath, newPath, err)
		}
		*target++
		return true, nil
	}
}

// computeSpareSegments decides how many of the newest obsolete WAL
// segments removeOldSegments should recycle (vs. unlink), mirroring
// upstream's XLOGfileslop (postgres/src/backend/access/transam/xlog.c).
// Unlike upstream — which computes absolute minSegNo/maxSegNo/recycleSegNo
// bounds from an absolute LSN — this works entirely in segment counts
// relative to the retention keep-segment, which is behaviourally
// equivalent (both ultimately bound "how many segments past the keep
// point to keep as spares") without needing goopg's 1-based LSN encoding
// to line up bit-for-bit with upstream's 0-based XLogSegNo arithmetic.
//
//   - minWALSize/maxWALSize mirror min_wal_size/max_wal_size (bytes).
//     maxWALSize <= 0 disables the ceiling (matches the pre-existing,
//     MinWALSize-only behaviour when distanceEstimateBytes is also 0).
//   - distanceEstimateBytes mirrors CheckPointDistanceEstimate: the
//     exponential moving average of inter-checkpoint WAL volume
//     (Checkpointer.CheckPointDistanceEstimate). 0 (no estimate yet,
//     e.g. before the first checkpoint cycle completes) contributes
//     nothing beyond the MinWALSize floor.
//   - completionTarget mirrors checkpoint_completion_target, applied via
//     the same "(1 + target) * distance, then +10% for good measure"
//     fudge factor XLOGfileslop uses.
//
// Passing distanceEstimateBytes=0, completionTarget=0 reproduces the
// original `ceil(minWALSize/segmentSize)` floor exactly — the sole
// behaviour RemoveOldSegments (and every test written against it) pins.
func computeSpareSegments(minWALSize, maxWALSize, segmentSize int64, distanceEstimateBytes, completionTarget float64) int {
	if segmentSize <= 0 {
		return 0
	}
	spares := ceilSegs(minWALSize, segmentSize)

	distance := (1.0 + completionTarget) * distanceEstimateBytes
	distance *= 1.10 // upstream: "add 10% for good measure"
	if distSegs := ceilSegs(int64(math.Ceil(distance)), segmentSize); distSegs > spares {
		spares = distSegs
	}

	if maxWALSize > 0 {
		if maxSegs := ceilSegs(maxWALSize, segmentSize); spares > maxSegs {
			spares = maxSegs
		}
	}
	return spares
}

// ceilSegs returns ceil(n/segmentSize) as an int, or 0 when n or
// segmentSize is non-positive (mirrors the "<= 0 disables this" convention
// MinWALSize/MaxWALSize already use elsewhere in this file).
func ceilSegs(n, segmentSize int64) int {
	if n <= 0 || segmentSize <= 0 {
		return 0
	}
	return int((n + segmentSize - 1) / segmentSize)
}

// zeroPageRest zeroes the rest of the page that a write ending at stream
// position end begins or, after a start, goes on with. PostgreSQL writes whole
// pages with a zeroed rest (AdvanceXLInsertBuffer, StartupXLOG); in a recycled
// segment old records would follow the new ones otherwise. It runs before the
// write, so that a crash does not leave the new bytes without it. f is the
// segment that holds the page.
func (s *state) zeroPageRest(f *os.File, end int64) error {
	page := end - end%XLOGBlockSize
	if page == end || s.zeroedPage == page+1 {
		return nil
	}
	n := min(page+XLOGBlockSize-end, s.cfg.SegmentSize-end%s.cfg.SegmentSize)
	if end%s.cfg.SegmentSize != 0 {
		if _, err := f.WriteAt(zeroWALPage[:n], end%s.cfg.SegmentSize); err != nil {
			return fmt.Errorf("wal: write %s at %d: %w", f.Name(), end%s.cfg.SegmentSize, err)
		}
	}
	s.zeroedPage = page + 1
	return nil
}

var zeroWALPage [XLOGBlockSize]byte

func (s *state) writeAt(pos int64, buf []byte) error {
	// NOTE: the IO:WALWrite wait-event window is owned by the Writer level
	// (flushWindows / acquireOrWait park wrappers), which brackets WHOLE
	// drain phases with balanced OnWALWrite/OnWALWriteDone pairs. Firing a
	// bare Start here would be unbalanced and would clobber the outer
	// window's packed slot value.
	for len(buf) > 0 {
		segNo := uint64(pos / s.cfg.SegmentSize)
		segOff := pos % s.cfg.SegmentSize
		space := int(s.cfg.SegmentSize - segOff)
		chunk := len(buf)
		if chunk > space {
			chunk = space
		}

		f, err := s.openSegment(segNo)
		if err != nil {
			return err
		}

		if err := s.zeroPageRest(f, pos+int64(chunk)); err != nil {
			return err
		}

		// Per-segment write. Two dispatch paths:
		//   1. AIO engine attached: pwrite goes through
		//      Engine.Submit + Wait — observable in pg_aios /
		//      pg_stat_aio alongside heap writes.
		//   2. Neither: direct f.WriteAt (buffered by the OS).
		var n int
		if s.aio != nil {
			h := s.aio.Submit(AIOSubmitOp{
				File:      f,
				Buffer:    buf[:chunk],
				Offset:    segOff,
				Direction: AIODirWrite,
				Target:    f.Name(),
			})
			n, err = h.Wait()
		} else {
			n, err = f.WriteAt(buf[:chunk], segOff)
		}
		if err != nil {
			return fmt.Errorf("wal: write %s at %d: %w", f.Name(), segOff, err)
		}
		if n != chunk {
			return fmt.Errorf("wal: short write to %s: %d of %d", f.Name(), n, chunk)
		}

		s.dirty[segNo] = true
		pos += int64(chunk)
		buf = buf[chunk:]
	}
	return nil
}

func (s *state) openSegment(segNo uint64) (*os.File, error) {
	if f, ok := s.files[segNo]; ok {
		return f, nil
	}
	path := filepath.Join(s.cfg.WALDir, FormatSegmentNameTLI(segNo, s.tli.Load()))

	f, err := os.OpenFile(path, os.O_RDWR, fileperm.File())
	if errors.Is(err, os.ErrNotExist) {
		// Another one may have made the file in the meantime.
		if err := s.createSegment(path); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		f, err = os.OpenFile(path, os.O_RDWR, fileperm.File())
	}
	if err != nil {
		return nil, fmt.Errorf("wal: open %s: %w", path, err)
	}
	// Older versions filled a segment under its final name, so a crash could
	// leave a short one; its missing end is zeros.
	if fi, err := f.Stat(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("wal: stat %s: %w", path, err)
	} else if fi.Size() < s.cfg.SegmentSize {
		if err := f.Truncate(s.cfg.SegmentSize); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("wal: extend %s: %w", path, err)
		}
	}

	s.files[segNo] = f
	// Eager next-segment lookahead (M0007 follow-up): kick off
	// background preallocation of segNo+1 now, so that by the time
	// the write head rolls over, openSegment(segNo+1) finds the file
	// already zero-filled instead of paying preallocateSegment's cost
	// synchronously on the commit path. Best-effort and idempotent —
	// see eagerPreallocSegment.
	s.eagerPreallocSegment(segNo + 1)
	return f, nil
}

// eagerPreallocSegment preallocates segNo's file in the background,
// if Config.Preallocate is enabled and no copy of the file exists or
// is already being built. A later synchronous openSegment(segNo)
// simply finds the file already in place (via os.Stat) and skips its
// own zero-fill — so this is a pure latency optimization, never a
// correctness dependency: if the background job is slow, aborts, or
// loses a race, the synchronous path still preallocates segNo itself
// exactly as it always has.
func (s *state) eagerPreallocSegment(segNo uint64) {
	if !s.cfg.Preallocate {
		return
	}
	finalPath := filepath.Join(s.cfg.WALDir, FormatSegmentNameTLI(segNo, s.tli.Load()))
	if _, err := os.Stat(finalPath); err == nil {
		return
	}

	s.eagerMu.Lock()
	if s.eagerInFlight == nil {
		s.eagerInFlight = make(map[uint64]struct{})
	}
	if _, already := s.eagerInFlight[segNo]; already {
		s.eagerMu.Unlock()
		return
	}
	s.eagerInFlight[segNo] = struct{}{}
	s.eagerMu.Unlock()

	s.eagerWG.Go(func() {
		defer func() {
			s.eagerMu.Lock()
			delete(s.eagerInFlight, segNo)
			s.eagerMu.Unlock()
		}()
		s.eagerPreallocWorker(finalPath)
	})
}

// eagerPreallocWorker makes the segment finalPath. An error is harmless: the
// segment exists already, or openSegment will make it and report the error.
func (s *state) eagerPreallocWorker(finalPath string) { _ = s.createSegment(finalPath) }

// tempSegmentPrefix is PostgreSQL's, so its RemoveTempXlogFiles finds the files.
const tempSegmentPrefix = "xlogtemp."

var tempSegmentSeq atomic.Uint64

func tempSegmentPath(walDir string) string {
	return filepath.Join(walDir, fmt.Sprintf("%s%d.%d", tempSegmentPrefix, os.Getpid(), tempSegmentSeq.Add(1)))
}

// createSegment is XLogFileInitInternal: the segment is filled and synced under
// a temporary name first, so that it never exists with a wrong size, whenever the
// server crashes. An existing finalPath is left alone: os.ErrExist.
func (s *state) createSegment(finalPath string) (err error) {
	tmpPath := tempSegmentPath(s.cfg.WALDir)
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, fileperm.File())
	if err != nil {
		return fmt.Errorf("wal: create %s: %w", tmpPath, err)
	}
	defer os.Remove(tmpPath)
	if s.cfg.Preallocate {
		err = preallocateSegment(tf, s.cfg.SegmentSize)
	} else { // wal_init_zero = off
		err = tf.Truncate(s.cfg.SegmentSize)
	}
	if err == nil && !s.cfg.FsyncDisabled { // pg_fsync does nothing with fsync = off
		err = syncNewSegment(tf)
	}
	if cerr := tf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("wal: fill %s: %w", tmpPath, err)
	}
	if err := os.Link(tmpPath, finalPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return err
		}
		// A file system without hard links.
		if _, serr := os.Lstat(finalPath); serr == nil {
			return os.ErrExist
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			return fmt.Errorf("wal: install %s: %w", finalPath, err)
		}
	}
	if s.cfg.Preallocate && s.walBufferCounters != nil {
		s.walBufferCounters.segmentsPreallocated.Add(1)
		s.walBufferCounters.preallocatedBytes.Add(s.cfg.SegmentSize)
	}
	if s.cfg.FsyncDisabled {
		return nil
	}
	return syncDir(s.cfg.WALDir)
}

// syncNewSegment is a variable for the tests.
var syncNewSegment = (*os.File).Sync

// RemoveTempSegments removes the segments that a crashed server had not finished
// (RemoveTempXlogFiles), also those with the names of older versions. No writer
// may be open.
func RemoveTempSegments(walDir string) error {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, tempSegmentPrefix) && !(strings.Contains(n, ".eager") && strings.HasSuffix(n, ".tmp")) {
			continue
		}
		if err := os.Remove(filepath.Join(walDir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// preallocateSegment zero-fills f to size; the caller syncs it. Mirrors
// upstream's XLogFileInitInternal zero-write loop. The simple
// loop is portable across filesystems; posix_fallocate is a
// follow-up optimisation.
func preallocateSegment(f *os.File, size int64) error {
	const chunk = 1 << 16 // 64 KiB
	zero := make([]byte, chunk)
	written := int64(0)
	for written < size {
		n := int64(chunk)
		if size-written < n {
			n = size - written
		}
		if _, err := f.WriteAt(zero[:n], written); err != nil {
			return fmt.Errorf("wal: preallocate %s: %w", f.Name(), err)
		}
		written += n
	}
	return nil
}

// storeMaxLSN atomically advances *ptr to val if val > ptr.Load().
// Required when multiple goroutines holding RLock concurrently update
// writeLSNMirror — plain Store would let a goroutine with a lower LSN
// overwrite a higher one written by a peer that finished first.
func storeMaxLSN(ptr *atomic.Uint64, val uint64) {
	for {
		cur := ptr.Load()
		if val <= cur {
			return
		}
		if ptr.CompareAndSwap(cur, val) {
			return
		}
	}
}

func (s *state) close() error {
	var firstErr error
	closeLSN := s.writeLSN
	if s.writeLSNMirror != nil {
		if m := s.writeLSNMirror.Load(); m > closeLSN {
			closeLSN = m
		}
	}
	if closeLSN > 0 {
		if err := s.flushUpTo(closeLSN); err != nil {
			firstErr = err
		}
	}

	// Wait for any eager next-segment preallocation goroutines to
	// finish before tearing down s.files — they only ever touch their
	// own temp file + one os.Link into the WAL dir, never s.files
	// itself, but waiting here keeps the writer's shutdown
	// deterministic (no goroutine outliving Close, no stray temp file
	// left behind by an abandoned worker). This MUST run after
	// flushUpTo, not before: with Config.WALBuffers > 0, buffered
	// bytes not yet drained to any segment file mean flushUpTo above
	// can be the very first caller of openSegment for some segment,
	// which itself triggers a brand-new eager job for the segment
	// after it — a Wait() only at the top of this function would
	// finish before that job even starts.
	s.eagerWG.Wait()

	for _, f := range s.files {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.files = nil
	s.dirty = nil
	return firstErr
}

// Archiver returns the attached WAL archiver, nil when there is none.
func (w *Writer) Archiver() *Archiver {
	st := w.stateRef
	if st == nil {
		return nil
	}
	return st.archive.Load()
}

// SetArchiver attaches the WAL archiver (M0149-0018a). Segments complete
// before this call are pre-existing and are not announced again; one that
// was never archived gets its .ready when removal checks it
// (XLogArchiveCheckDone).
func (w *Writer) SetArchiver(a *Archiver) {
	st := w.stateRef
	if st == nil {
		return
	}
	st.archNotified.Store(w.FlushedLSN() / uint64(st.cfg.SegmentSize))
	st.archive.Store(a)
}

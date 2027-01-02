package storage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Manager is the storage manager. It owns one open file per loaded
// (RelFileNode) and routes ReadBlock/WriteBlock/Extend through them.
//
// Data files are opened with plain O_RDWR|O_CREATE (buffered I/O);
// durability comes from fdatasync at checkpoint time, not per-write.
// This mirrors upstream PostgreSQL's relation-file I/O model.
//
// The Manager is goroutine-safe.
// AIOEngine is the optional AIO seam. When attached via
// SetAIO, PrefetchBlock submits reads through it so callers
// (read-stream-driven heap scans, ANALYZE sample reads,
// vacuum's free-space-map walk) can pipeline I/O without
// blocking the consumer. Defined here as a narrow interface
// to avoid the storage→aio import (the engine would then
// pull aio.File semantics into bufpool, which already
// imports storage).
type AIOEngine interface {
	Submit(op AIOSubmitOp) AIOHandle
}

// AIOSubmitOp mirrors aio.Op's submit shape. Direction picks
// pread vs pwrite on the underlying File. Keeping this type
// local keeps storage independent of internal/aio.
type AIOSubmitOp struct {
	File   AIOFile
	Buffer []byte
	Offset int64
	// Direction controls read vs write. The zero value
	// (AIODirRead) preserves the original prefetch-only
	// semantics so callers that don't set it explicitly
	// continue to issue reads.
	Direction AIODirection
	// Target is a free-form descriptor (typically the relfile
	// path) the engine surfaces through pg_aios.target_desc.
	// Empty leaves the column blank.
	Target string
	// OnComplete, if set, is called exactly once when this op's
	// I/O actually finishes — on the engine's completion path,
	// independent of whether/when the caller invokes the
	// returned AIOHandle's Wait. Manager.PrefetchBlock and
	// Manager.WriteBlockAIO set this to release the per-(rel,
	// block) latch relFile.lockBlock acquired before Submit, so
	// a concurrent synchronous readBlock/writeBlock (or another
	// AIO op) on the SAME block waits for the real completion,
	// not just until the caller gets around to Wait. See
	// docs/design/0009-0006-aio-io-uring.md.
	OnComplete func()
}

// AIODirection mirrors aio.Direction without taking the import.
// AIODirRead is the zero value so callers that don't care about
// writes get the same behaviour as before this field existed.
type AIODirection int

const (
	AIODirRead AIODirection = iota
	AIODirWrite
)

// AIOFile is the engine's view of the underlying *os.File.
// Implementations expose both pread and pwrite so the engine
// can dispatch on Direction; the storage relfile satisfies it.
type AIOFile interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
}

// AIOHandle is the engine's completion handle. Wait blocks
// until the I/O lands.
type AIOHandle interface {
	Wait() (n int, err error)
}

// Manager provides synchronous file I/O for relation data files.
// Each method blocks until the I/O completes.
type Manager struct {
	cfg ManagerConfig

	mu    sync.Mutex
	files map[RelFileNode]*relFile

	// tempRels maps a temporary relation's main-fork RelFileNode to its
	// backend number, which names its files (SetRelTemp). M0149-0006a.
	tempRels sync.Map

	aio AIOEngine

	// OnReadWait / OnWriteWait / OnExtendWait / OnSyncWait are optional
	// hooks called before blocking I/O operations.  The server sets them
	// from initdb.Open so the activity package can record DataFileRead /
	// DataFileWrite / DataFileExtend / DataFileSync wait events.
	OnReadWait   func()
	OnWriteWait  func()
	OnExtendWait func()
	OnSyncWait   func()

	// OnReadDone / OnWriteDone / OnExtendDone / OnSyncDone are
	// optional hooks called immediately after the corresponding I/O
	// operation completes (including on error). Paired with the
	// `*Wait` hooks so observability code can balance every
	// WaitEventStart with a WaitEventEnd. (M0058-0006.)
	OnReadDone   func()
	OnWriteDone  func()
	OnExtendDone func()
	OnSyncDone   func()

	// OnBlockWritten invalidates any external page cache that shadows
	// data-file writes done directly through smgr (for example WAL replay).
	OnBlockWritten func(rel RelFileNode, blk BlockNumber)

	// OnForkTruncated does the same for a fork cut to n blocks or removed (0).
	OnForkTruncated func(rel RelFileNode, n BlockNumber)
}

// ManagerConfig controls how files are opened.
type ManagerConfig struct {
	// DataDir is the root data directory. Files live at
	// <DataDir>/base/<dbOid>/<relOid>[<fork-suffix>].
	DataDir string

	// ChecksumsEnabled turns on PG-compatible data-page checksums for
	// every block this Manager reads and writes. When false (the
	// default) the read/write path is byte-identical to a checksum-less
	// cluster — no copy, no verification, no overhead. The runtime sets
	// this from pg_control's data_checksum_version (1 ⇒ enabled), which
	// initdb writes from the --data-checksums option. See
	// docs/design/0102-0019-initdb-data-checksums.md.
	ChecksumsEnabled bool

	// IgnoreChecksumFailure, when true, downgrades a checksum mismatch on
	// read from a hard error to a non-fatal event: the page is returned
	// as read and OnChecksumFailure (if set) is invoked. Mirrors the
	// ignore_checksum_failure GUC. Has no effect unless ChecksumsEnabled.
	IgnoreChecksumFailure bool

	// OnChecksumFailure, if set, is invoked when a block fails checksum
	// verification on read (whether or not the failure is fatal). The
	// server wires this to its log / pg_stat checksum-failure counters.
	OnChecksumFailure func(rel RelFileNode, blk BlockNumber)

	// FsyncDisabled mirrors `fsync = off` (inverted so the zero value keeps
	// the durable default): Sync/SyncAll become no-ops. Writes are
	// unchanged; only host-crash durability is forfeit. Test harnesses
	// only. See ci/design/test-gate-speedups/02.
	FsyncDisabled bool
}

// NewManager constructs an empty Manager. Files open lazily on first
// access.
func NewManager(cfg ManagerConfig) *Manager {
	return &Manager{
		cfg:   cfg,
		files: map[RelFileNode]*relFile{},
	}
}

// Close flushes and closes every open file.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for rel, f := range m.files {
		if err := f.close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close %v: %w", rel, err)
		}
	}
	m.files = nil
	return firstErr
}

// CloseAllRelations closes every open file and forgets it, leaving the
// Manager usable: the next access reopens the file and re-reads its size.
// ResetUnloggedRelations replaces main forks underneath open handles, whose
// cached block counts would otherwise be stale (M0149-0003).
func (m *Manager) CloseAllRelations() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for rel, f := range m.files {
		if err := f.close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close %v: %w", rel, err)
		}
		delete(m.files, rel)
	}
	return firstErr
}

// CloseDatabaseRelations closes and forgets every open file of database
// dbOid — smgr's side of movedb's DropDatabaseBuffers: once the database's
// tablespace changes, its relations resolve to new paths, and handles on the
// old directory must not be reused. M0149-0030a.
func (m *Manager) CloseDatabaseRelations(dbOid uint32) error {
	dbOid = StorageDBOid(dbOid)
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for rel, f := range m.files {
		if rel.DBOid != dbOid {
			continue
		}
		if err := f.close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close %v: %w", rel, err)
		}
		delete(m.files, rel)
	}
	return firstErr
}

// DataDir returns the root data directory this Manager was configured with.
func (m *Manager) DataDir() string { return m.cfg.DataDir }

// SetAIO attaches an AIO engine to the manager. PrefetchBlock
// submits through it. nil clears any previously-set engine
// (PrefetchBlock then falls back to a synchronous read).
// Idempotent; safe to call before or after the first ReadBlock.
func (m *Manager) SetAIO(eng AIOEngine) {
	m.mu.Lock()
	m.aio = eng
	m.mu.Unlock()
}

// PrefetchBlock submits a read of block #blk into buf and
// returns an AIOHandle the caller Waits on. With an engine
// attached the read happens off the calling goroutine; without
// one, the read runs synchronously and the returned handle's
// Wait is already complete. buf must be exactly BlockSize
// bytes.
//
// PrefetchBlock does NOT track buf-aliasing across the lifetime
// of the handle: the caller MUST keep buf alive until Wait
// returns. Mirrors the aio.Op contract.
//
// Out-of-range blocks return an already-complete handle whose
// Wait surfaces ErrShortRead, matching ReadBlock's behaviour.
func (m *Manager) PrefetchBlock(rel RelFileNode, blk BlockNumber, buf []byte) (AIOHandle, error) {
	rel = rel.Canonical()
	if len(buf) != BlockSize {
		return nil, fmt.Errorf("PrefetchBlock: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	f, err := m.relFile(rel)
	if err != nil {
		return nil, err
	}
	if blk >= f.nBlocks() {
		return preCompletedHandle{err: ErrShortRead}, nil
	}
	off := int64(blk) * BlockSize

	m.mu.Lock()
	eng := m.aio
	m.mu.Unlock()
	if eng == nil {
		// Synchronous fallback: run the read inline and hand
		// back a pre-completed handle. Keeps callers'
		// Submit/Wait code path identical regardless of
		// whether the engine is attached. readBlock takes its
		// own per-block latch, so no explicit lockBlock here.
		err := f.readBlock(blk, buf)
		var n int
		if err == nil {
			n = BlockSize
		}
		return preCompletedHandle{n: n, err: err}, nil
	}
	// The AIO engine's raw-fd path (methodIOUring) bypasses
	// f.mu entirely, so lockBlock is this op's ONLY
	// serialization against a concurrent synchronous
	// readBlock/writeBlock or another AIO op on the same block.
	// Released by OnComplete when the read actually finishes —
	// not merely when the caller gets around to Wait.
	unlock := f.lockBlock(blk)
	return eng.Submit(AIOSubmitOp{
		File:       f,
		Buffer:     buf,
		Offset:     off,
		Target:     f.path,
		OnComplete: unlock,
	}), nil
}

// preCompletedHandle is the AIOHandle a synchronous-fallback
// PrefetchBlock returns. Wait never blocks.
type preCompletedHandle struct {
	n   int
	err error
}

func (h preCompletedHandle) Wait() (int, error) { return h.n, h.err }

// WriteBlockAIO submits a write of buf as block #blk of rel
// through the AIO engine when one is attached, otherwise falls
// back to a synchronous WriteBlock and returns a pre-completed
// handle. buf must be exactly BlockSize bytes; the block must
// already exist (use Extend to grow the relation). The caller
// MUST keep buf alive until Wait returns.
//
// This is the primary write seam future checkpointer / WAL
// writer caller integrations layer on. Engine-attached
// deployments pipeline writes via the AIO worker pool;
// engine-less ones see the same blocking-pwrite behaviour
// they had before.
func (m *Manager) WriteBlockAIO(rel RelFileNode, blk BlockNumber, buf []byte) (AIOHandle, error) {
	rel = rel.Canonical()
	if len(buf) != BlockSize {
		return nil, fmt.Errorf("WriteBlockAIO: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	f, err := m.relFile(rel)
	if err != nil {
		return nil, err
	}
	if blk >= f.nBlocks() {
		return preCompletedHandle{
			err: fmt.Errorf("WriteBlockAIO %s blk %d: out of range (nblocks=%d)", f.path, blk, f.nBlocks()),
		}, nil
	}
	off := int64(blk) * BlockSize

	m.mu.Lock()
	eng := m.aio
	m.mu.Unlock()
	if eng == nil {
		// writeBlock takes its own per-block latch, so no
		// explicit lockBlock here.
		err := f.writeBlock(blk, buf)
		var n int
		if err == nil {
			n = BlockSize
		}
		return preCompletedHandle{n: n, err: err}, nil
	}
	// See PrefetchBlock's comment: lockBlock is this op's ONLY
	// serialization against a concurrent synchronous access or
	// another AIO op on the same block, since the engine's
	// raw-fd path bypasses f.mu entirely.
	unlock := f.lockBlock(blk)
	return eng.Submit(AIOSubmitOp{
		File:       f,
		Buffer:     buf,
		Offset:     off,
		Direction:  AIODirWrite,
		Target:     f.path,
		OnComplete: unlock,
	}), nil
}

// ErrWritebackUnsupported is returned by SyncFileRangeHint on platforms
// without a kernel write-behind hint (upstream's !HAVE_SYNC_FILE_RANGE
// case). Callers must not count a writeback op when they see this error —
// no real IO happened.
var ErrWritebackUnsupported = errors.New("storage: writeback hint unsupported on this platform")

// SyncFileRangeHint is mdwriteback: it asks the kernel to start writing the
// blocks from first on to the disk, without waiting for it and without a promise
// of durability. A file that is not open is left alone, it may be dropped.
func (m *Manager) SyncFileRangeHint(rel RelFileNode, first BlockNumber, nblocks int) error {
	m.mu.Lock()
	f, ok := m.files[rel.Canonical()]
	m.mu.Unlock()
	if !ok {
		return os.ErrNotExist
	}
	return syncFileRangeHint(f.f, int64(first)*BlockSize, int64(nblocks)*BlockSize)
}

// ReadBlock reads block #blk of rel into buf. buf must be exactly
// BlockSize bytes. Returns ErrShortRead if the file ends before the
// block (i.e. blk is beyond the current relation size).
func (m *Manager) ReadBlock(rel RelFileNode, blk BlockNumber, buf []byte) error {
	rel = rel.Canonical()
	if len(buf) != BlockSize {
		return fmt.Errorf("ReadBlock: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	if m.OnReadWait != nil {
		m.OnReadWait()
	}
	if m.OnReadDone != nil {
		defer m.OnReadDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return err
	}
	return f.readBlock(blk, buf)
}

// MaxIOCombineLimit is the hard ceiling on how many blocks one vectored read
// may cover, mirroring upstream's MAX_IO_COMBINE_LIMIT (= PG_IOV_MAX)
// in postgres/src/include/storage/bufmgr.h:165.
const MaxIOCombineLimit = 128

// DefaultIOCombineLimit is the default run length for a combined read, the
// same 128 kB / BLCKSZ = 16 blocks upstream defaults to
// (DEFAULT_IO_COMBINE_LIMIT, postgres/src/include/storage/bufmgr.h:166).
const DefaultIOCombineLimit = 128 * 1024 / BlockSize

// ReadBlocks reads a RUN of consecutive blocks [first, first+len(bufs)) of rel
// with a single vectored read, filling bufs in order. Each buf must be exactly
// BlockSize. Returns the number of whole blocks filled.
//
// This is E-19 slice S1 and it is the half of upstream's prefetch mechanism
// that goopg was missing entirely: PG's read stream merges adjacent blocks
// into one I/O of up to io_combine_limit
// (postgres/src/backend/storage/aio/read_stream.c:474-477, flushed at the
// limit at :445-450) and issues it as ONE vectored read
// (src/backend/storage/buffer/bufmgr.c:1777). Before this function goopg had
// no vectored read at all — method_iouring_linux.go:43 says so outright — so
// an N-block run cost N syscalls, and the concurrency win a look-ahead window
// buys was the only win available.
//
// Checksums are verified per landed block, exactly as ReadBlock does; the
// verification is inside relFile.ReadvAt so it cannot be bypassed by a caller.
// A run that reaches the end of the relation reports the whole blocks that
// landed and no error — ErrShortRead is reserved for a run that starts beyond
// the relation, matching ReadBlock's contract for a single block.
func (m *Manager) ReadBlocks(rel RelFileNode, first BlockNumber, bufs [][]byte) (int, error) {
	rel = rel.Canonical()
	if len(bufs) == 0 {
		return 0, nil
	}
	if len(bufs) > MaxIOCombineLimit {
		return 0, fmt.Errorf("ReadBlocks: run of %d blocks exceeds MaxIOCombineLimit %d",
			len(bufs), MaxIOCombineLimit)
	}
	for i, b := range bufs {
		if len(b) != BlockSize {
			return 0, fmt.Errorf("ReadBlocks: buf[%d] is %d bytes, want %d", i, len(b), BlockSize)
		}
	}
	if m.OnReadWait != nil {
		m.OnReadWait()
	}
	if m.OnReadDone != nil {
		defer m.OnReadDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return 0, err
	}
	return f.readBlocks(first, bufs)
}

// ChecksumsEnabled says whether the cluster has data-page checksums.
func (m *Manager) ChecksumsEnabled() bool { return m.cfg.ChecksumsEnabled }

// WriteBlock writes buf as block #blk of rel. buf must be BlockSize
// bytes. The block must already exist (i.e. blk < NBlocks); use
// Extend to grow the relation.
func (m *Manager) WriteBlock(rel RelFileNode, blk BlockNumber, buf []byte) error {
	return m.writeBlock(rel, blk, buf, true)
}

// WriteBlockFromPool is WriteBlock for a page the buffer pool writes out of
// its own slot (FlushBuffer): OnBlockWritten, which drops a cached copy a
// write behind the pool's back made stale, must not throw out the very page
// just written — a background write then cost the next read. M0150-0143.
func (m *Manager) WriteBlockFromPool(rel RelFileNode, blk BlockNumber, buf []byte) error {
	return m.writeBlock(rel, blk, buf, false)
}

func (m *Manager) writeBlock(rel RelFileNode, blk BlockNumber, buf []byte, notify bool) error {
	rel = rel.Canonical()
	if len(buf) != BlockSize {
		return fmt.Errorf("WriteBlock: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	if m.OnWriteWait != nil {
		m.OnWriteWait()
	}
	if m.OnWriteDone != nil {
		defer m.OnWriteDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return err
	}
	if err := f.writeBlock(blk, buf); err != nil {
		return err
	}
	if notify && m.OnBlockWritten != nil {
		m.OnBlockWritten(rel, blk)
	}
	return nil
}

// Extend appends buf as a new block at the end of rel and returns the
// block number that was assigned. buf must be BlockSize bytes.
func (m *Manager) Extend(rel RelFileNode, buf []byte) (BlockNumber, error) {
	rel = rel.Canonical()
	if len(buf) != BlockSize {
		return InvalidBlockNumber, fmt.Errorf("Extend: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	if m.OnExtendWait != nil {
		m.OnExtendWait()
	}
	if m.OnExtendDone != nil {
		defer m.OnExtendDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return InvalidBlockNumber, err
	}
	return f.extend(buf)
}

// ExtendBatch appends n contiguous new blocks (each filled with buf) and
// returns the block number of the first new block; subsequent blocks
// occupy firstBlk+1 .. firstBlk+n-1. One smgr-level lock and one WriteAt
// covers the whole batch.
//
// FSM bookkeeping for the new blocks is the caller's responsibility — the
// heap-insert path documented in
// `docs/design/perf-optimize/07-wal-fsm-insert.md` §3 registers blocks
// firstBlk+1 .. firstBlk+n-1 in FSM and uses firstBlk for its own insert.
func (m *Manager) ExtendBatch(rel RelFileNode, buf []byte, n int) (BlockNumber, error) {
	rel = rel.Canonical()
	if n <= 0 {
		return InvalidBlockNumber, fmt.Errorf("ExtendBatch: n=%d must be > 0", n)
	}
	if len(buf) != BlockSize {
		return InvalidBlockNumber, fmt.Errorf("ExtendBatch: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	if m.OnExtendWait != nil {
		m.OnExtendWait()
	}
	if m.OnExtendDone != nil {
		defer m.OnExtendDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return InvalidBlockNumber, err
	}
	return f.extendBatch(buf, n)
}

// NBlocks returns the current size of rel in blocks.
func (m *Manager) NBlocks(rel RelFileNode) (BlockNumber, error) {
	rel = rel.Canonical()
	f, err := m.relFile(rel)
	if err != nil {
		return 0, err
	}
	return f.nBlocks(), nil
}

// Exists reports whether rel's backing fork file is present on disk, mirroring
// PostgreSQL's smgrexists(MAIN_FORKNUM). It must NOT consult the open-file
// cache or go through relFile: relFile opens with O_CREATE and would silently
// recreate a fork that was removed out from under us (e.g. the pg_amcheck
// missing-relation-fork corruption scenario), turning a removed file into an
// empty one. A pure stat of the on-disk path is the faithful test — every open
// relation always has an on-disk file (relFile creates it eagerly), so a
// stat-only check never reports a live relation as absent.
// CachedNBlocks is NBlocks for a fork this manager already has open, without
// touching the file system; ok=false when the fork is not open. The planner
// reads relation sizes on every plan (estimate_rel_size's
// RelationGetNumberOfBlocks), and an open fork's block counter is exact.
func (m *Manager) CachedNBlocks(rel RelFileNode) (BlockNumber, bool) {
	rel = rel.Canonical()
	m.mu.Lock()
	f, ok := m.files[rel]
	m.mu.Unlock()
	if !ok {
		return 0, false
	}
	return f.nBlocks(), true
}

func (m *Manager) Exists(rel RelFileNode) bool {
	rel = rel.Canonical()
	_, err := os.Stat(m.relPath(rel))
	return err == nil
}

// CreateFile eagerly creates rel's main-fork file on disk with zero blocks,
// mirroring PostgreSQL's smgrcreate call inside RelationCreateStorage
// (heap_create_with_catalog, heap.c): every heap relation gets an on-disk
// file at CREATE TABLE time, whether or not any row is ever written. Without
// this, relFile's O_CREATE-on-first-touch semantics leave a genuinely-empty,
// never-written table with NO backing file — indistinguishable from a file
// removed after having data, which made the Exists-based missing-fork check
// (added for the pg_amcheck file-removal corruption scenario) misreport a
// healthy empty table as corrupt. It is idempotent: relFile's cache and
// O_CREATE open both no-op on a file that already exists. M0119-0006.
func (m *Manager) CreateFile(rel RelFileNode) error {
	rel = rel.Canonical()
	_, err := m.relFile(rel)
	return err
}

// RelPath returns rel's fork path relative to the data directory, using forward
// slashes (e.g. "base/5/16407"). It mirrors PostgreSQL's relpath() so callers
// can build the upstream-verbatim `could not open file "%s"` message when a
// fork is found missing (the pg_amcheck heap file-removal corruption scenario).
func (m *Manager) RelPath(rel RelFileNode) string {
	rel = rel.Canonical()
	stem := m.relFileStem(rel)
	base := relDir(rel)
	switch rel.Fork {
	case MainFork:
		return base + "/" + stem
	case FSMFork:
		return base + "/" + stem + "_fsm"
	case VisibilityMapFork:
		return base + "/" + stem + "_vm"
	case InitFork:
		return base + "/" + stem + "_init"
	}
	return base + "/" + fmt.Sprintf("%s_fork%d", stem, rel.Fork)
}

// Sync issues fdatasync(2) on rel's backing file. Used by the
// checkpointer to make sure dirty buffers we already wrote are
// durable before we advance the redo pointer.
func (m *Manager) Sync(rel RelFileNode) error {
	rel = rel.Canonical()
	if m.cfg.FsyncDisabled {
		return nil
	}
	if m.OnSyncWait != nil {
		m.OnSyncWait()
	}
	if m.OnSyncDone != nil {
		defer m.OnSyncDone()
	}
	f, err := m.relFile(rel)
	if err != nil {
		return err
	}
	return f.sync()
}

// SyncAll issues fdatasync(2) on every open data file. Used by the
// checkpointer after FlushAllPaced has pwrite'd dirty buffers, so a
// power-loss between checkpoint completion and the next OS-level
// flush leaves the data files durable. Without this, the pre-fix
// behaviour was: checkpoint wrote dirty pages via buffered pwrite,
// the bytes sat in the OS page cache, and a sudden host loss could
// rewind the heap to its last-fsync'd state — but the WAL had
// already advanced its redo pointer past those records. M0089-0001.
func (m *Manager) SyncAll() error {
	if m.cfg.FsyncDisabled {
		return nil
	}
	if m.OnSyncWait != nil {
		m.OnSyncWait()
	}
	if m.OnSyncDone != nil {
		defer m.OnSyncDone()
	}
	m.mu.Lock()
	files := make(map[RelFileNode]*relFile, len(m.files))
	for rel, f := range m.files {
		files[rel] = f
	}
	m.mu.Unlock()
	var firstErr error
	for rel, f := range files {
		err := f.sync()
		if errors.Is(err, os.ErrClosed) && !m.isOpenAs(rel, f) {
			continue // dropped or moved since the list was made
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("sync %s: %w", f.path, err)
		}
	}
	return firstErr
}

func (m *Manager) isOpenAs(rel RelFileNode, f *relFile) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files[rel] == f
}

// DropRelation closes the open file (if any) and removes it from
// disk. The executor's DROP TABLE path calls this after the catalog
// entry is gone; the buffer pool's InvalidateRel must run beforehand
// to flush any pinned slots.
func (m *Manager) DropRelation(rel RelFileNode) error {
	rel = rel.Canonical()
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[rel]; ok {
		_ = f.f.Close()
		delete(m.files, rel)
	}
	path := m.relPath(rel)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if m.OnForkTruncated != nil {
		m.OnForkTruncated(rel, 0)
	}
	return nil
}

// CloseRelation closes rel's cached open file handle (if any) WITHOUT
// removing the underlying file — unlike DropRelation, which does both. Used
// by ALTER TABLE/INDEX ... SET TABLESPACE's physical relocation (M0122-0007):
// once a relation's file has been copied to its new tablespace-scoped path
// and the catalog durably points there, the OLD RelFileNode's cached handle
// must be forgotten so a subsequent access under the (already-evicted, per
// Pool.FlushRel+InvalidateRel) old tag can't accidentally reopen/reuse it;
// the actual old file removal is a separate best-effort cleanup step the
// caller performs itself (os.Remove), since a failure to clean up an orphan
// is harmless but closing the wrong handle is not.
func (m *Manager) CloseRelation(rel RelFileNode) {
	rel = rel.Canonical()
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[rel]; ok {
		_ = f.f.Close()
		delete(m.files, rel)
	}
}

// TruncateRelation truncates rel's backing file to zero blocks. The
// caller is responsible for invalidating buffer-pool slots that hold
// pages of rel before calling this.
//
// Truncate NEVER creates the file: PG's mdtruncate
// (src/backend/storage/smgr/md.c:1291) walks the relation's already-open
// segment descriptors and does nothing when the relation has none, so a
// relation with no storage (PG's partitioned parents, relfilenode 0, carry
// no file at all) is a no-op here — not a 0-byte file on disk (the
// M-NIGHTLY "0-byte relfilenode file" class). The file-open policy is
// relFileForTruncate.
func (m *Manager) TruncateRelation(rel RelFileNode) error {
	rel = rel.Canonical()
	f, opened, err := m.relFileForTruncate(rel)
	if err != nil || !opened {
		return err
	}
	if m.OnForkTruncated != nil {
		defer m.OnForkTruncated(rel, 0)
	}
	return f.truncateToZero()
}

// TruncateRelationTo truncates rel's backing file down to exactly n blocks.
// Idempotent: a no-op if the file already has n or fewer blocks (mirrors
// TruncateRelation's zero-block idempotency and upstream's
// XLOG_SMGR_TRUNCATE redo, which can be replayed twice on a crash-restart
// loop) and a no-op when the file does not exist, per TruncateRelation's
// mdtruncate parity. The caller is responsible for invalidating
// buffer-pool slots that hold pages of rel at or past n before calling
// this. M0131-S21a-2 part 6.
func (m *Manager) TruncateRelationTo(rel RelFileNode, n BlockNumber) error {
	rel = rel.Canonical()
	f, opened, err := m.relFileForTruncate(rel)
	if err != nil || !opened {
		return err
	}
	if f.nBlocks() <= n {
		return nil
	}
	if m.OnForkTruncated != nil {
		defer m.OnForkTruncated(rel, n)
	}
	return f.truncateTo(n)
}

// relFileForTruncate resolves rel for the truncate paths. A handle already
// open through the read/write paths is returned as-is. A not-yet-open
// relation is opened WITHOUT os.O_CREATE (PG's mdopen/PathNameOpenFile
// carries no O_CREAT; md.c's truncate acts on already-open segments), so a
// missing file returns opened=false rather than materialising an empty
// file. os.MkdirAll is deliberately not called on this path: a missing
// relation directory means the relation has no storage, which is a no-op
// for truncate.
func (m *Manager) relFileForTruncate(rel RelFileNode) (*relFile, bool, error) {
	rel = rel.Canonical()
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[rel]; ok {
		return f, true, nil
	}
	path := m.relPath(rel)
	osFile, err := os.OpenFile(path, os.O_RDWR, fileperm.File())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open %s: %w", path, err)
	}
	st, err := osFile.Stat()
	if err != nil {
		_ = osFile.Close()
		return nil, false, fmt.Errorf("stat %s: %w", path, err)
	}
	f := &relFile{
		f:              osFile,
		path:           path,
		rel:            rel,
		checksums:      m.cfg.ChecksumsEnabled,
		ignoreChecksum: m.cfg.IgnoreChecksumFailure,
		onChecksumFail: m.cfg.OnChecksumFailure,
	}
	f.nblocks.Store(wholeBlocks(st.Size()))
	m.files[rel] = f
	return f, true, nil
}

// wholeBlocks is _mdnblocks (md.c) for a file of size bytes. A partial block at the
// end, which a crash leaves when the file was being extended, is ignored; the next
// extension writes over it.
func wholeBlocks(size int64) uint32 { return uint32(size / BlockSize) }

func (m *Manager) relFile(rel RelFileNode) (*relFile, error) {
	rel = rel.Canonical()
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[rel]; ok {
		return f, nil
	}
	path := m.relPath(rel)
	if err := os.MkdirAll(filepath.Dir(path), fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	flags := os.O_RDWR | os.O_CREATE
	osFile, err := os.OpenFile(path, flags, fileperm.File())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	st, err := osFile.Stat()
	if err != nil {
		_ = osFile.Close()
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	f := &relFile{
		f:              osFile,
		path:           path,
		rel:            rel,
		checksums:      m.cfg.ChecksumsEnabled,
		ignoreChecksum: m.cfg.IgnoreChecksumFailure,
		onChecksumFail: m.cfg.OnChecksumFailure,
	}
	f.nblocks.Store(wholeBlocks(st.Size()))
	m.files[rel] = f
	return f, nil
}

// sharedOrPerDBRelDir returns the "base/<dbOid>" (or, for the shared-catalog
// sentinel dbOid==0, "global") directory a RelFileNode's DBOid resolves to.
// DBOid 0 is never a live database OID (catalog.DefaultDBOid == 1; no
// pg_database row is ever assigned OID 0), so it is free to mean "this is a
// cluster-wide shared catalog" (pg_database, pg_authid, ...) mirroring
// PostgreSQL's relpath() global/ tablespace path. M0117-0008 Part B.
func sharedOrPerDBRelDir(dbOid uint32) string {
	if dbOid == 0 {
		return "global"
	}
	return "base/" + fmt.Sprint(dbOid)
}

// relDir returns the directory (forward-slash-joined, relative to the data
// dir) a RelFileNode's files live under. TblOid==0 (pg_default/pg_global —
// see catalog.Table.Tablespace's "0 means default" convention) keeps the
// pre-existing base/<dbOid> (or global/) layout. A non-zero TblOid routes
// through pg_tblspc/<TblOid>/<version dir>/<dbOid>, mirroring upstream's
// relpath() tablespace branch and the directory execCreateTablespace already
// creates (internal/executor/operators_ddl.go). M0122-0007 tablespace
// physical relocation.
func relDir(rel RelFileNode) string {
	// The goopg-private relation-size sidecar lives outside base/, in every
	// tablespace configuration (relstats_sidecar.go). M0149-0006b.
	if isGoopgRelStatsRel(rel) {
		return GoopgRelStatsDir(rel.DBOid)
	}
	if rel.TblOid == 0 {
		return sharedOrPerDBRelDir(rel.DBOid)
	}
	return "pg_tblspc/" + strconv.FormatUint(uint64(rel.TblOid), 10) + "/" +
		misc.TablespaceVersionDirectory + "/" + fmt.Sprint(rel.DBOid)
}

// RelMainPath is the data-directory-relative path of rel's main fork — the
// string pg_relation_filepath returns (relpathbackend for MAIN_FORKNUM,
// common/relpath.c): global/<n>, base/<db>/<n>, or
// pg_tblspc/<spc>/<version dir>/<db>/<n>. It names the file relPath opens.
func RelMainPath(rel RelFileNode) string {
	rel = rel.Canonical()
	return relDir(rel) + "/" + strconv.FormatUint(uint64(rel.RelOid), 10)
}

func (m *Manager) relPath(rel RelFileNode) string {
	rel = rel.Canonical()
	stem := m.relFileStem(rel)
	base := filepath.Join(m.cfg.DataDir, relDir(rel))
	switch rel.Fork {
	case MainFork:
		return filepath.Join(base, stem)
	case FSMFork:
		return filepath.Join(base, stem+"_fsm")
	case VisibilityMapFork:
		return filepath.Join(base, stem+"_vm")
	case InitFork:
		return filepath.Join(base, stem+"_init")
	}
	return filepath.Join(base, fmt.Sprintf("%s_fork%d", stem, rel.Fork))
}

// ErrShortRead indicates a ReadBlock landed past EOF.
var ErrShortRead = errors.New("short read at block")

// ChecksumError is returned by a read when data-page checksums are enabled
// and a block's stored pd_checksum does not match its recomputed value.
// Mirrors upstream's "page verification failed, calculated checksum %u but
// expected %u" ERRCODE_DATA_CORRUPTED report.
type ChecksumError struct {
	Path  string
	Block BlockNumber
}

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("invalid page in block %d of relation %s: data-page checksum verification failed", e.Block, e.Path)
}

// verifyOnRead checks buf's checksum after a read of block blk. It is a
// no-op unless checksums are enabled. On mismatch it always notifies
// onChecksumFail (if set), then returns a ChecksumError unless
// ignoreChecksum is set (mirrors the ignore_checksum_failure GUC).
func (r *relFile) verifyOnRead(blk BlockNumber, buf []byte) error {
	if !r.checksums {
		return nil
	}
	if VerifyPage(buf, blk) {
		return nil
	}
	if r.onChecksumFail != nil {
		r.onChecksumFail(r.rel, blk)
	}
	if r.ignoreChecksum {
		return nil
	}
	return &ChecksumError{Path: r.path, Block: blk}
}

// checksummedForWrite returns the byte slice to write for block blk: when
// checksums are enabled it is a fresh copy of buf with pd_checksum set (the
// caller's buffer is never mutated), otherwise buf itself (zero-copy, the
// checksum-less fast path).
func (r *relFile) checksummedForWrite(blk BlockNumber, buf []byte) []byte {
	if !r.checksums {
		return buf
	}
	return PageSetChecksumCopy(buf, blk)
}

type relFile struct {
	mu   sync.Mutex
	f    *os.File
	path string
	// nblocks changes under mu only. It is read without mu, so that a session
	// that asks for the size does not wait for the I/O of others.
	nblocks atomic.Uint32

	// rel identifies this file for OnChecksumFailure callbacks.
	rel RelFileNode
	// checksums mirrors ManagerConfig.ChecksumsEnabled: when set, every
	// block written through this file carries a fresh pd_checksum and
	// every block read is verified. When clear the I/O path is
	// byte-identical to a checksum-less cluster.
	checksums      bool
	ignoreChecksum bool
	onChecksumFail func(rel RelFileNode, blk BlockNumber)

	// blockMu guards blockBusy, the per-(rel,block) in-flight
	// registry that serializes an AIO op (which bypasses mu
	// entirely on methodIOUring's raw-fd path — see
	// docs/design/0009-0006-aio-io-uring.md) against a
	// concurrent synchronous readBlock/writeBlock, or another
	// AIO op, on the SAME block. Deliberately separate from mu
	// (which still serializes the whole file's synchronous ops
	// among themselves) so cross-block AIO parallelism is never
	// reduced to file-wide serialization.
	blockMu   sync.Mutex
	blockBusy map[BlockNumber]chan struct{}
}

// lockBlock blocks until no other operation (synchronous or AIO)
// is registered against blk on this relFile, then registers blk
// as busy and returns a release func the caller MUST call exactly
// once to unblock any waiters. readBlock/writeBlock hold it for
// their whole body; Manager.PrefetchBlock/WriteBlockAIO hold it
// from Submit until the AIOSubmitOp's OnComplete fires (the AIO
// op's real completion, not merely the caller's Wait).
func (r *relFile) lockBlock(blk BlockNumber) func() {
	for {
		r.blockMu.Lock()
		ch, busy := r.blockBusy[blk]
		if !busy {
			done := make(chan struct{})
			if r.blockBusy == nil {
				r.blockBusy = make(map[BlockNumber]chan struct{})
			}
			r.blockBusy[blk] = done
			r.blockMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					r.blockMu.Lock()
					delete(r.blockBusy, blk)
					r.blockMu.Unlock()
					close(done)
				})
			}
		}
		r.blockMu.Unlock()
		<-ch
	}
}

// ReadAt is the engine-facing offset-shaped read. The relFile
// itself satisfies storage.AIOFile this way so the engine can
// submit reads against it without smgr exposing *os.File.
// Mirrors os.File.ReadAt's contract: short reads at end-of-
// file surface io.EOF.
func (r *relFile) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.f.ReadAt(p, off)
	if err == nil && r.checksums && n == BlockSize && off%BlockSize == 0 {
		if verr := r.verifyOnRead(BlockNumber(off/BlockSize), p[:n]); verr != nil {
			return n, verr
		}
	}
	return n, err
}

// readBlocks is readBlock's vectored twin: one preadv(2) filling len(bufs)
// consecutive blocks starting at first, with the SAME per-block latching,
// bounds check and checksum verification the single-block path does. Returns
// the number of WHOLE blocks filled.
//
// E-19 S1. It is the goopg counterpart of upstream's combined read — PG merges
// up to io_combine_limit adjacent blocks into one vectored I/O
// (postgres/src/backend/storage/aio/read_stream.c:474-477 →
// src/backend/storage/buffer/bufmgr.c:1777 io_pages[]) and goopg had no
// vectored read anywhere, so a run of N adjacent blocks cost N syscalls.
//
// Three properties it deliberately shares with readBlock, because a vectored
// read that quietly relaxed any of them would be a correctness regression no
// values suite could see:
//
//   - **Per-block latches.** Every block in the run is locked, in ASCENDING
//     order. Ascending is what makes it deadlock-free against a concurrent run
//     (also ascending) and against any single-block reader/writer (trivially
//     ordered). Without this a vectored read could interleave with a
//     writeBlock of a block in its own range and land a torn mixture.
//   - **The bounds check happens under r.mu**, with the read, not before it.
//     Manager.PrefetchBlock reads f.nblocks outside the lock (smgr.go:212)
//     while relFile.extend writes it under the lock; this path does not repeat
//     that.
//   - **Checksums are verified per landed block** and cannot be bypassed by a
//     caller, because verification lives here rather than in Manager.
//
// A run that reaches end-of-relation returns the whole blocks that landed with
// a nil error. Verification runs only over COMPLETE blocks — verifying a
// partially-filled tail would report a checksum error for a page nobody
// claimed was there.
func (r *relFile) readBlocks(first BlockNumber, bufs [][]byte) (int, error) {
	if len(bufs) == 0 {
		return 0, nil
	}
	for i, b := range bufs {
		if len(b) != BlockSize {
			return 0, fmt.Errorf("readBlocks: buf[%d] is %d bytes, want %d", i, len(b), BlockSize)
		}
	}

	// Ascending latch acquisition — see the deadlock note above.
	unlocks := make([]func(), 0, len(bufs))
	for i := range bufs {
		unlocks = append(unlocks, r.lockBlock(first+BlockNumber(i)))
	}
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()

	r.mu.Lock()
	defer r.mu.Unlock()
	if first >= r.nBlocks() {
		return 0, ErrShortRead
	}
	n, err := preadvAt(r.f, bufs, int64(first)*BlockSize)
	full := n / BlockSize
	if err != nil {
		return full, err
	}
	for i := 0; i < full; i++ {
		// Trace parity with readBlock (smgr.go readBlock's recordIOTrace): a
		// vectored read that skipped it would leave the pages the prefetch
		// window brought in out of the I/O trace.
		recordIOTrace(BufferTag{Rel: r.rel, Block: first + BlockNumber(i)}, "postRead", bufs[i])
	}
	if r.checksums {
		for i := 0; i < full; i++ {
			if verr := r.verifyOnRead(first+BlockNumber(i), bufs[i]); verr != nil {
				// Report only the blocks that VERIFIED, so the count never
				// covers a page the caller must not trust. Returning `full`
				// here would tell a caller that reads the count before the
				// error — the natural shape for a partial-progress API — that
				// the corrupt block was successfully filled.
				return i, verr
			}
		}
	}
	return full, nil
}

// WriteAt is the engine-facing offset-shaped write. Mirrors
// os.File.WriteAt's contract; pairs with ReadAt so a single
// relFile satisfies storage.AIOFile end-to-end. Bounds /
// nblocks tracking still happens in writeBlock — callers
// reaching directly through the engine path (Manager.WriteBlockAIO)
// validate against nblocks before submitting.
func (r *relFile) WriteAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checksums && len(p) == BlockSize && off%BlockSize == 0 {
		out := r.checksummedForWrite(BlockNumber(off/BlockSize), p)
		n, err := r.f.WriteAt(out, off)
		// Report the byte count against the caller's buffer length.
		if n > len(p) {
			n = len(p)
		}
		return n, err
	}
	return r.f.WriteAt(p, off)
}

// PrepareWrite implements aio.ChecksumFile (structurally — storage
// deliberately does not import internal/aio, see the AIOEngine
// comment above). The io_uring method's raw-fd write path submits
// straight to the kernel by file descriptor, bypassing WriteAt
// entirely; without this hook a checksummed cluster would write
// blocks through io_uring with a stale/garbage pd_checksum that
// every later checksum-verifying read (including the ordinary
// synchronous ReadAt path) would then reject as corrupt. Mirrors
// WriteAt's own off%BlockSize-aligned, full-block-length gate.
func (r *relFile) PrepareWrite(buf []byte, off int64) []byte {
	if r.checksums && len(buf) == BlockSize && off%BlockSize == 0 {
		return r.checksummedForWrite(BlockNumber(off/BlockSize), buf)
	}
	return buf
}

// VerifyRead implements aio.ChecksumFile, the read-side twin of
// PrepareWrite: the io_uring method's raw-fd read path bypasses
// ReadAt entirely, so without this hook a checksummed cluster
// would silently skip verification (and OnChecksumFailure
// reporting) for every read issued that way. Mirrors ReadAt's own
// off%BlockSize-aligned, full-block-length gate.
func (r *relFile) VerifyRead(buf []byte, off int64) error {
	if r.checksums && len(buf) == BlockSize && off%BlockSize == 0 {
		return r.verifyOnRead(BlockNumber(off/BlockSize), buf)
	}
	return nil
}

// Fd exposes the underlying *os.File's kernel descriptor so an
// AIO method that talks to the kernel directly (notably
// io_uring) can submit ops by fd. The mutex above is the
// userspace serialiser that keeps Extend/Close coherent — the
// fd itself is stable across pread/pwrite. Returns the same
// uintptr for the lifetime of the relFile.
func (r *relFile) Fd() uintptr { return r.f.Fd() }

func (r *relFile) readBlock(blk BlockNumber, buf []byte) error {
	unlock := r.lockBlock(blk)
	defer unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if blk >= r.nBlocks() {
		return ErrShortRead
	}
	off := int64(blk) * BlockSize
	n, err := r.f.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read %s blk %d: %w", r.path, blk, err)
	}
	if n != BlockSize {
		return fmt.Errorf("read %s blk %d: short %d of %d", r.path, blk, n, BlockSize)
	}
	recordIOTrace(BufferTag{Rel: r.rel, Block: blk}, "postRead", buf)
	return r.verifyOnRead(blk, buf)
}

func (r *relFile) writeBlock(blk BlockNumber, buf []byte) error {
	unlock := r.lockBlock(blk)
	defer unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if blk >= r.nBlocks() {
		return fmt.Errorf("write %s blk %d: out of range (nblocks=%d)", r.path, blk, r.nBlocks())
	}
	off := int64(blk) * BlockSize
	written := r.checksummedForWrite(blk, buf)
	n, err := r.f.WriteAt(written, off)
	if err != nil {
		return fmt.Errorf("write %s blk %d: %w", r.path, blk, err)
	}
	if n != BlockSize {
		return fmt.Errorf("write %s blk %d: short %d of %d", r.path, blk, n, BlockSize)
	}
	recordIOTrace(BufferTag{Rel: r.rel, Block: blk}, "postWrite", written)
	return nil
}

func (r *relFile) extend(buf []byte) (BlockNumber, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	blk := r.nBlocks()
	off := int64(blk) * BlockSize
	written := r.checksummedForWrite(blk, buf)
	n, err := r.f.WriteAt(written, off)
	if err != nil {
		return InvalidBlockNumber, fmt.Errorf("extend %s: %w", r.path, err)
	}
	if n != BlockSize {
		return InvalidBlockNumber, fmt.Errorf("extend %s: short %d of %d", r.path, n, BlockSize)
	}
	r.nblocks.Add(1)
	recordIOTrace(BufferTag{Rel: r.rel, Block: blk}, "postExtend", written)
	return blk, nil
}

// extendBatch appends n copies of buf as contiguous new blocks at the end
// of the relation in a single locked WriteAt. Returns the block number of
// the first new block; the remaining blocks occupy firstBlk+1 .. firstBlk+n-1.
// buf must be exactly BlockSize bytes (the same initialized page content is
// written for every block — the heap-insert caller relies on FSM to allocate
// tuples into these pages on subsequent inserts).
func (r *relFile) extendBatch(buf []byte, n int) (BlockNumber, error) {
	if n <= 0 {
		return InvalidBlockNumber, fmt.Errorf("extendBatch: n=%d must be > 0", n)
	}
	if len(buf) != BlockSize {
		return InvalidBlockNumber, fmt.Errorf("extendBatch: buf is %d bytes, want %d", len(buf), BlockSize)
	}
	// Build the batched write buffer once: n copies of the empty page.
	// Typical n=8 → 64 KiB; large bulk-insert callers may pass more.
	big := make([]byte, n*BlockSize)
	for i := 0; i < n; i++ {
		copy(big[i*BlockSize:(i+1)*BlockSize], buf)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	first := r.nBlocks()
	off := int64(first) * BlockSize
	if r.checksums {
		// big is freshly allocated and not shared, so set each block's
		// pd_checksum in place. Block numbers are only known now that the
		// starting block (first) is assigned under the lock.
		for i := 0; i < n; i++ {
			blkBuf := big[i*BlockSize : (i+1)*BlockSize]
			if !IsNew(blkBuf) {
				MustHeader(blkBuf).SetChecksum(PageChecksum(blkBuf, first+BlockNumber(i)))
			}
		}
	}
	w, err := r.f.WriteAt(big, off)
	if err != nil {
		return InvalidBlockNumber, fmt.Errorf("extendBatch %s: %w", r.path, err)
	}
	if w != len(big) {
		return InvalidBlockNumber, fmt.Errorf("extendBatch %s: short %d of %d", r.path, w, len(big))
	}
	r.nblocks.Add(uint32(n))
	for i := 0; i < n; i++ {
		recordIOTrace(BufferTag{Rel: r.rel, Block: first + BlockNumber(i)}, "postExtendBatch", big[i*BlockSize:(i+1)*BlockSize])
	}
	return first, nil
}

func (r *relFile) nBlocks() BlockNumber {
	return BlockNumber(r.nblocks.Load())
}

func (r *relFile) sync() error {
	return file.Sync(r.f) // without mu: reads and extensions go on meanwhile
}

func (r *relFile) truncateToZero() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.f.Truncate(0); err != nil {
		return fmt.Errorf("truncate %s: %w", r.path, err)
	}
	r.nblocks.Store(0)
	return nil
}

// truncateTo shortens the file to exactly n blocks. The caller must already
// have checked n < r.nblocks (a no-op or growing "truncate" is never valid —
// mirrors upstream's ftruncate-based mdtruncate, which is never asked to
// grow a fork). M0131-S21a-2 part 6: the partial-length primitive
// XLOG_SMGR_TRUNCATE needs and plain truncateToZero cannot express.
func (r *relFile) truncateTo(n BlockNumber) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.f.Truncate(int64(n) * BlockSize); err != nil {
		return fmt.Errorf("truncate %s to %d blocks: %w", r.path, n, err)
	}
	r.nblocks.Store(uint32(n))
	return nil
}

func (r *relFile) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// ReleaseForgotten closes cached handles for relations whose backing files
// have disappeared (dropped/deleted since the last checkpoint) and drops
// them from the cache — the parity-bundle D-6 analog of upstream's
// smgrdestroyall (checkpointer.c:488-490). Returns the number released.
func (m *Manager) ReleaseForgotten() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	released := 0
	for rel, f := range m.files {
		if _, err := os.Stat(f.path); os.IsNotExist(err) {
			_ = f.f.Close()
			delete(m.files, rel)
			released++
		}
	}
	return released
}

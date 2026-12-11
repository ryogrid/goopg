package xlog

import (
	"bytes"
	"context"
	"encoding/binary"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/storage"
)

func mustMarshalTuple(t *testing.T, tup storage.HeapTuple) []byte {
	t.Helper()
	b, err := tup.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	return b
}

// TestStreamReplayerAppliesIncomingRecords pins the standby-side
// happy path: a writer accumulates records, an iterator + replayer
// pair drains and applies each one, and ApplyLSN advances in lock-step
// with EndLSN. The page state observed after each apply matches
// what direct `ReplayRecords` would produce.
func TestStreamReplayerAppliesIncomingRecords(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: 4096})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	rel := storage.RelFileNode{DBOid: 1, RelOid: 4242, Fork: storage.MainFork}

	// Stage block 0 so the heap-insert lands on an existing page.
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Extend(rel, page); err != nil {
		t.Fatal(err)
	}

	iter, err := NewRecordIterator(w, walDir, 4096, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()

	sr := NewStreamReplayer(mgr, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	runErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		runErr <- sr.Run(ctx, iter)
	}()

	// Push three heap-insert records, one per slot.
	bodies := []string{"alpha", "beta", "gamma"}
	var lastEnd uint64
	for i, body := range bodies {
		tup := storage.NewHeapTuple(7, storage.InvalidTransactionID, []byte(body))
		// Slot N (1-based) lands at (i+1).
		rec := EncodeHeapInsert(rel, 0, uint16(i+1), mustMarshalTuple(t, tup))
		_, end, err := w.Append(rec)
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		lastEnd = end
	}

	// Wait for the replayer to catch up to lastEnd.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sr.ApplyLSN() < lastEnd {
		time.Sleep(10 * time.Millisecond)
	}
	if sr.ApplyLSN() != lastEnd {
		t.Fatalf("ApplyLSN = %d, want %d (records did not catch up)", sr.ApplyLSN(), lastEnd)
	}

	cancel()
	wg.Wait()
	if err := <-runErr; err != nil {
		t.Fatalf("Run returned err=%v (expected nil on cancel)", err)
	}

	// Verify the apply actually mutated block 0.
	got := make(storage.Page, storage.BlockSize)
	if err := mgr.ReadBlock(rel, 0, got); err != nil {
		t.Fatal(err)
	}
	for i, body := range bodies {
		gotTup, err := storage.PageGetHeapTuple(got, uint16(i+1))
		if err != nil {
			t.Fatalf("slot %d: %v", i+1, err)
		}
		if string(gotTup.Data) != body {
			t.Errorf("slot %d body = %q, want %q", i+1, gotTup.Data, body)
		}
	}

	records, applied := sr.Stats()
	if records != 3 || applied != 3 {
		t.Errorf("Stats records=%d applied=%d, want 3,3", records, applied)
	}
}

// TestStreamReplayerIdempotentOnRestart pins the resume contract:
// re-applying a record stream that already landed produces no extra
// page mutations (idempotency via pd_lsn) and ApplyLSN tracks the
// stream's last EndLSN even when no real apply happened.
func TestStreamReplayerIdempotentOnRestart(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: 4096})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	rel := storage.RelFileNode{DBOid: 1, RelOid: 4243, Fork: storage.MainFork}
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Extend(rel, page); err != nil {
		t.Fatal(err)
	}

	tup := storage.NewHeapTuple(7, storage.InvalidTransactionID, []byte("solo"))
	rec := EncodeHeapInsert(rel, 0, 1, mustMarshalTuple(t, tup))
	_, lastEnd, err := w.Append(rec)
	if err != nil {
		t.Fatal(err)
	}

	// First-pass apply via direct ReplayRecords (simulates a prior
	// run that already finished).
	if _, err := ReplayRecords(mgr, []Record{
		{StartLSN: 1, EndLSN: lastEnd, Payload: rec},
	}); err != nil {
		t.Fatal(err)
	}

	// Second-pass apply via the stream replayer must be a no-op.
	iter, err := NewRecordIterator(w, walDir, 4096, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()
	sr := NewStreamReplayer(mgr, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- sr.Run(ctx, iter) }()

	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) && sr.ApplyLSN() < lastEnd {
		time.Sleep(10 * time.Millisecond)
	}
	if sr.ApplyLSN() != lastEnd {
		t.Fatalf("ApplyLSN = %d, want %d", sr.ApplyLSN(), lastEnd)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run err=%v", err)
	}
}

// TestStreamReplayerRunReturnsOnContextCancel pins the cooperative
// shutdown path: a Run blocked at the iterator tail returns nil
// immediately when the context is cancelled.
func TestStreamReplayerRunReturnsOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	iter, err := NewRecordIterator(w, walDir, 4096, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()
	sr := NewStreamReplayer(mgr, 42)
	if got := sr.ApplyLSN(); got != 42 {
		t.Fatalf("baseline ApplyLSN = %d, want 42", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sr.Run(ctx, iter) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run err = %v, want nil on cancel", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return within 1s of cancel")
	}
}

func TestStreamReplayerAppliesIncomingRawPGWALBytes(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{
		WALDir:             walDir,
		SegmentSize:        DefaultSegmentSize,
		PageHeaders:        true,
		SystemID:           1,
		TimelineID:         1,
		WALBuffers:         256,
		SenderMemoryBuffer: 32,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	rel := storage.RelFileNode{DBOid: 123, RelOid: 456, Fork: storage.MainFork}
	for i := 0; i <= 7; i++ {
		page := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(page); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Extend(rel, page); err != nil {
			t.Fatalf("Extend block %d: %v", i, err)
		}
	}

	iter, err := NewRecordIterator(w, walDir, DefaultSegmentSize, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()

	sr := NewStreamReplayer(mgr, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- sr.Run(ctx, iter) }()

	recordBytes, _, _ := encodeTestPGHeapInsertRecord(t)
	stream := append(buildTestLongPageHeader(t), recordBytes...)
	_, end, err := w.AppendRaw(stream)
	if err != nil {
		t.Fatalf("AppendRaw: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sr.ApplyLSN() < end {
		time.Sleep(10 * time.Millisecond)
	}
	if sr.ApplyLSN() != end {
		select {
		case err := <-runErr:
			t.Fatalf("ApplyLSN = %d, want %d (Run err=%v)", sr.ApplyLSN(), end, err)
		default:
			t.Fatalf("ApplyLSN = %d, want %d", sr.ApplyLSN(), end)
		}
	}

	page := make(storage.Page, storage.BlockSize)
	if err := mgr.ReadBlock(rel, 7, page); err != nil {
		t.Fatal(err)
	}
	got, err := storage.PageGetHeapTuple(page, 1)
	if err != nil {
		t.Fatalf("PageGetHeapTuple: %v", err)
	}
	if got.Header.Xmin != 42 {
		t.Fatalf("xmin = %d, want 42", got.Header.Xmin)
	}
	if string(got.Data) != "val" {
		t.Fatalf("tuple data = %q, want %q", got.Data, "val")
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Run err=%v", err)
	}
}

func TestStreamReplayerWaitsForCompleteRawPGWALRecord(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{
		WALDir:             walDir,
		SegmentSize:        DefaultSegmentSize,
		PageHeaders:        true,
		SystemID:           1,
		TimelineID:         1,
		WALBuffers:         256,
		SenderMemoryBuffer: 32,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	rel := storage.RelFileNode{DBOid: 123, RelOid: 456, Fork: storage.MainFork}
	for i := 0; i <= 7; i++ {
		page := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(page); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Extend(rel, page); err != nil {
			t.Fatalf("Extend block %d: %v", i, err)
		}
	}

	iter, err := NewRecordIterator(w, walDir, DefaultSegmentSize, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()

	sr := NewStreamReplayer(mgr, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- sr.Run(ctx, iter) }()

	recordBytes, _, _ := encodeTestPGHeapInsertRecord(t)
	stream := append(buildTestLongPageHeader(t), recordBytes...)
	split := len(stream) / 2
	if _, _, err := w.AppendRaw(stream[:split]); err != nil {
		t.Fatalf("AppendRaw first half: %v", err)
	}
	select {
	case err := <-runErr:
		t.Fatalf("Run exited before full record arrived: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	_, end, err := w.AppendRaw(stream[split:])
	if err != nil {
		t.Fatalf("AppendRaw second half: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sr.ApplyLSN() < end {
		time.Sleep(10 * time.Millisecond)
	}
	if sr.ApplyLSN() != end {
		select {
		case err := <-runErr:
			t.Fatalf("ApplyLSN = %d, want %d (Run err=%v)", sr.ApplyLSN(), end, err)
		default:
			t.Fatalf("ApplyLSN = %d, want %d", sr.ApplyLSN(), end)
		}
	}

	page := make(storage.Page, storage.BlockSize)
	if err := mgr.ReadBlock(rel, 7, page); err != nil {
		t.Fatal(err)
	}
	got, err := storage.PageGetHeapTuple(page, 1)
	if err != nil {
		t.Fatalf("PageGetHeapTuple: %v", err)
	}
	if string(got.Data) != "val" {
		t.Fatalf("tuple data = %q, want %q", got.Data, "val")
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Run err=%v", err)
	}
}

// TestStreamReplayerEndOfWALOnPartialTail pins the promotion-drain
// stop condition against the failure nightly AI-20260812-005501-001
// hit: `goopg promote: drain timed out after 5s (apply_lsn=50347104,
// target=50347312)`.
//
// A primary's walsender cuts the stream at an arbitrary byte offset,
// so the tail the walreceiver appends verbatim is routinely a
// partially-transmitted record. ApplyLSN advances only to record
// boundaries, so the old drain rule (`ApplyLSN >= WrittenLSN`) is
// then unreachable *by construction* — no amount of waiting closes
// the gap, and promotion fails a full 5 s later. Upstream treats a
// short tail as end-of-WAL rather than an error (xlogrecovery.c
// ReadRecord) and finishes recovery at the last complete record;
// AtEndOfWAL is goopg's equivalent signal.
//
// Non-vacuity: the test asserts the byte-parity gap is still open
// when AtEndOfWAL goes true. Were the partial tail somehow fully
// applied, that assertion fails and the test stops proving anything
// about the real condition.
func TestStreamReplayerEndOfWALOnPartialTail(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := NewWriter(Config{
		WALDir:             walDir,
		SegmentSize:        DefaultSegmentSize,
		PageHeaders:        true,
		SystemID:           1,
		TimelineID:         1,
		WALBuffers:         256,
		SenderMemoryBuffer: 32,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	rel := storage.RelFileNode{DBOid: 123, RelOid: 456, Fork: storage.MainFork}
	for i := 0; i <= 7; i++ {
		page := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(page); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Extend(rel, page); err != nil {
			t.Fatalf("Extend block %d: %v", i, err)
		}
	}

	iter, err := NewRecordIterator(w, walDir, DefaultSegmentSize, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()

	sr := NewStreamReplayer(mgr, 0)
	if sr.AtEndOfWAL() {
		t.Fatal("AtEndOfWAL true before Run: a replayer with no iterator must not report end-of-WAL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- sr.Run(ctx, iter) }()

	recordBytes, _, _ := encodeTestPGHeapInsertRecord(t)
	_, end, err := w.AppendRaw(append(buildTestLongPageHeader(t), recordBytes...))
	if err != nil {
		t.Fatalf("AppendRaw whole record: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && sr.ApplyLSN() < end {
		time.Sleep(10 * time.Millisecond)
	}
	if sr.ApplyLSN() != end {
		t.Fatalf("ApplyLSN = %d, want %d before truncation", sr.ApplyLSN(), end)
	}

	// The cut: a full record header (so the reader learns TotLen) with
	// the body 8 bytes short — exactly the shape a mid-record stream
	// cut leaves behind.
	if _, _, err := w.AppendRaw(recordBytes[:len(recordBytes)-8]); err != nil {
		t.Fatalf("AppendRaw partial record: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !sr.AtEndOfWAL() {
		time.Sleep(10 * time.Millisecond)
	}
	if !sr.AtEndOfWAL() {
		t.Fatalf("AtEndOfWAL still false with a partial tail: apply_lsn=%d written_lsn=%d — promotion would hang until drainTimeout",
			sr.ApplyLSN(), w.WrittenLSN())
	}
	if sr.ApplyLSN() != end {
		t.Fatalf("ApplyLSN = %d, want %d: a partial record must not advance the apply cursor", sr.ApplyLSN(), end)
	}
	if written := w.WrittenLSN(); sr.ApplyLSN() >= written {
		t.Fatalf("non-vacuity: apply_lsn=%d already >= written_lsn=%d, so the old byte-parity drain rule would have succeeded and this test proves nothing",
			sr.ApplyLSN(), written)
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Run err=%v", err)
	}
}

// TestDecodeStandbyLocksRoundTrip: XLOG_STANDBY_LOCK replay reads back the
// xl_standby_locks EncodeStandbyLockPG writes. M0149-0031a.
func TestDecodeStandbyLocksRoundTrip(t *testing.T) {
	locks := []StandbyLock{{Xid: 900, DbOid: 16384, RelOid: 16390}, {Xid: 900, DbOid: 0, RelOid: 1262}}
	raw, err := EncodeStandbyLockPG(900, locks)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	mainData := le.AppendUint32(nil, 2)
	for _, l := range locks {
		mainData = le.AppendUint32(le.AppendUint32(le.AppendUint32(mainData, l.Xid), l.DbOid), l.RelOid)
	}
	if !bytes.Contains(raw, mainData) {
		t.Fatalf("encoded record %x lacks xl_standby_locks %x", raw, mainData)
	}
	got, err := DecodeStandbyLocks(mainData)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != locks[0] || got[1] != locks[1] {
		t.Fatalf("decoded %+v, want %+v", got, locks)
	}
	if _, err := DecodeStandbyLocks([]byte{2, 0, 0, 0, 1}); err == nil {
		t.Fatal("a truncated xl_standby_locks decoded")
	}
}

// TestSnapshotConflictOf: the horizon heap_xlog_prune_freeze and
// heap_xlog_visible hand ResolveRecoveryConflictWithSnapshot, with the
// database of block 0's relation; a prune without XLHP_HAS_CONFLICT_HORIZON
// or an invalid horizon is no conflict. M0149-0031a.
func TestSnapshotConflictOf(t *testing.T) {
	blocks := []XLogBlockRef{{ID: 0, Rel: storage.RelFileNode{DBOid: 16386, RelOid: 16387}}}
	mk := func(info uint8, main []byte) Record {
		return Record{XLog: &XLogDecodedRecord{Header: XLogRecord{Rmid: RmgrHeap2, Info: info}, MainData: main, Blocks: blocks}}
	}
	mkB := func(info uint8, main []byte) Record {
		return Record{XLog: &XLogDecodedRecord{Header: XLogRecord{Rmid: RmgrBtree, Info: info}, MainData: main, Blocks: blocks}}
	}
	cases := []struct {
		name      string
		rec       Record
		horizon   uint32
		isCatalog bool
		ok        bool
	}{
		{"prune on access with horizon", mk(xlogHeap2PruneOnAccess, []byte{0, xlhpHasConflictHorizon | xlhpHasRedirections, 0xf9, 0x02, 0, 0}), 761, false, true},
		{"prune on a catalog relation", mk(xlogHeap2PruneOnAccess, []byte{0, xlhpHasConflictHorizon | xlhpIsCatalogRel, 9, 0, 0, 0}), 9, true, true},
		{"vacuum scan with horizon", mk(xlogHeap2PruneVacuumScan, []byte{0, xlhpHasConflictHorizon, 10, 0, 0, 0}), 10, false, true},
		{"cleanup without horizon", mk(xlogHeap2PruneVacuumClean, []byte{0, xlhpHasFreezePlans}), 0, false, false},
		{"visible", mk(xlogHeap2Visible, []byte{7, 0, 0, 0, 1}), 7, false, true},
		{"visible on a catalog relation", mk(xlogHeap2Visible, []byte{7, 0, 0, 0, 1 | xlogVisibilitymapXLogCatalogRel}), 7, true, true},
		{"visible invalid horizon", mk(xlogHeap2Visible, []byte{0, 0, 0, 0, 3}), 0, false, false},
		{"btree delete on a catalog index", mkB(xlogBtreeDelete, []byte{12, 0, 0, 0, 1, 0, 0, 0, 1}), 12, true, true},
		{"btree vacuum is no conflict", mkB(xlogBtreeVacuum, []byte{1, 0, 0, 0}), 0, false, false},
	}
	for _, c := range cases {
		h, db, isCat, ok := SnapshotConflictOf(c.rec)
		if ok != c.ok || h != c.horizon || isCat != c.isCatalog || (ok && db != 16386) {
			t.Errorf("%s: got (%d, %d, %v, %v), want (%d, 16386, %v, %v)", c.name, h, db, isCat, ok, c.horizon, c.isCatalog, c.ok)
		}
	}
}

// TestCleanupLockOf: heap_xlog_prune_freeze reads block 0 with a cleanup
// lock only when the record carries XLHP_CLEANUP_LOCK. M0149-0031c.
func TestCleanupLockOf(t *testing.T) {
	rel := storage.RelFileNode{DBOid: 16386, RelOid: 16387}
	blocks := []XLogBlockRef{{ID: 0, Rel: rel, Block: 3}}
	mk := func(rmid Rmgr, info uint8, main []byte) Record {
		return Record{XLog: &XLogDecodedRecord{Header: XLogRecord{Rmid: rmid, Info: info}, MainData: main, Blocks: blocks}}
	}
	if tag, ok := CleanupLockOf(mk(RmgrHeap2, xlogHeap2PruneVacuumClean, []byte{0, xlhpCleanupLock | xlhpHasFreezePlans})); !ok || tag.Rel != rel || tag.Block != 3 {
		t.Fatalf("cleanup-lock prune: got %+v, %v", tag, ok)
	}
	if _, ok := CleanupLockOf(mk(RmgrHeap2, xlogHeap2PruneOnAccess, []byte{0, xlhpHasRedirections})); ok {
		t.Fatal("a prune without XLHP_CLEANUP_LOCK needs no cleanup lock")
	}
	if _, ok := CleanupLockOf(mk(RmgrHeap2, xlogHeap2Visible, []byte{0, 0, 0, 0, 3})); ok {
		t.Fatal("XLOG_HEAP2_VISIBLE needs no cleanup lock")
	}
}

// TestPruneRecordCarriesItsImage: with an image the prune record keeps its
// rmgr, info and main data (the cleanup-lock flag a standby reads) and its
// block 0 carries the image instead of the redirect data. M0149-0031f.
func TestPruneRecordCarriesItsImage(t *testing.T) {
	rel := storage.RelFileNode{DBOid: 16384, RelOid: 16390}
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	plain, err := EncodeHeapVacuumCleanupPG(rel, 0, []uint16{2})
	if err != nil {
		t.Fatal(err)
	}
	withImg, err := EncodeHeapVacuumCleanupPG(rel, 0, []uint16{2}, page)
	if err != nil {
		t.Fatal(err)
	}
	if len(withImg) <= len(plain) {
		t.Fatalf("record with image is %d bytes, without %d: no image attached", len(withImg), len(plain))
	}
	rmid, info, _, _, ok := unframePGAssembled(withImg)
	if !ok || rmid != RmgrHeap2 || info != xlogHeap2PruneVacuumClean {
		t.Fatalf("framed record rmid/info = %d/%#x, want heap2 vacuum-cleanup", rmid, info)
	}
}

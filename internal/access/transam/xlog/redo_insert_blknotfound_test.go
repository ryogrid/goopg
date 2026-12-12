package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestReplayHeapInsertPastEOFWithoutInitIsSkipped pins M0149-0072f: a heap
// insert that does not initialise its page reads it with RBM_NORMAL
// (heap_xlog_insert → XLogReadBufferForRedo), so a block past the end of the
// relation is BLK_NOTFOUND and the redo does nothing (XLogReadBufferExtended,
// xlogutils.c). That is how crash recovery from a restartpoint crosses inserts
// into a table TRUNCATEd later in the WAL: goopg used to extend the relation
// and fail on "slot 11 out of range [1,1]". An insert carrying
// XLOG_HEAP_INIT_PAGE still extends and initialises the page.
func TestReplayHeapInsertPastEOFWithoutInitIsSkipped(t *testing.T) {
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	rel := storage.RelFileNode{DBOid: 1, RelOid: 990, Fork: storage.MainFork}
	tup := storage.NewHeapTuple(42, storage.InvalidTransactionID, []byte("row"))
	tup.Header.CTID = storage.ItemPointer{Block: 0, Offset: 11}
	raw, err := tup.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	notInit, err := EncodeHeapInsertPG(rel, 0, 11, raw, false)
	if err != nil {
		t.Fatal(err)
	}
	applyPGRecord(t, mgr, notInit, 100)
	if n, err := mgr.NBlocks(rel); err != nil || n != 0 {
		t.Fatalf("nblocks = %d (err %v), want 0: a non-INIT insert past EOF must not extend the relation", n, err)
	}

	tup.Header.CTID = storage.ItemPointer{Block: 0, Offset: 1}
	if raw, err = tup.MarshalBinary(); err != nil {
		t.Fatal(err)
	}
	withInit, err := EncodeHeapInsertPG(rel, 0, 1, raw, true)
	if err != nil {
		t.Fatal(err)
	}
	applyPGRecord(t, mgr, withInit, 200)
	if n, err := mgr.NBlocks(rel); err != nil || n != 1 {
		t.Fatalf("nblocks = %d (err %v), want 1 after an INIT insert", n, err)
	}
}

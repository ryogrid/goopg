package nbtree

import (
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// captureLogBtreeVacuum is a `LogBtreeVacuumFunc` that records
// every emission so a test can assert on the post-vacuum page
// (A8: the record carries the mutated page as an FPI, so the
// projection is derived from the page) without spinning up a
// real WAL writer.
type captureLogBtreeVacuum struct {
	mu      sync.Mutex
	emitted []capturedVacuumEmission
	nextLSN uint64
}

type capturedVacuumEmission struct {
	rel       storage.RelFileNode
	blk       storage.BlockNumber
	keptCount int
	flags     uint16
	// deleted is the record's xl_btree_vacuum offset array (M0130-S11.5c);
	// empty when the emission fell back to a full-page image.
	deleted  []uint16
	// updates is the record's xl_btree_update array (M0149-0033f).
	updates  []PostingUpdate
	checkErr error
}

func (c *captureLogBtreeVacuum) emit(rel storage.RelFileNode, blk storage.BlockNumber, prePage storage.Page, page storage.Page, deleted []uint16, updates []storage.BtreePostingUpdate, images ...storage.Page) (storage.LSN, error) {
	// M0130-S11.5c: when VACUUM names deleted offsets, replaying them against
	// the pre-vacuum page must reproduce the page it wrote — the same question
	// wal.EncodeBtreeVacuumPG asks before choosing the incremental form. Doing
	// it here checks the offsets VacuumIndexPages actually computes, which no
	// encoder-level test can see.
	var checkErr error
	if len(deleted)+len(updates) > 0 {
		checkErr = CheckVacuumDelete(prePage, page, deleted, updates...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	count, _ := storage.PageLinePointerCount(page)
	c.emitted = append(c.emitted, capturedVacuumEmission{
		rel:       rel,
		blk:       blk,
		keptCount: int(count),
		flags:     readOpaque(page).Flags,
		deleted:   append([]uint16(nil), deleted...),
		updates:   append([]PostingUpdate(nil), updates...),
		checkErr:  checkErr,
	})
	c.nextLSN += uint64(64)
	return storage.LSN(c.nextLSN), nil
}

// TestVacuumIndexPagesEmitsLogicalRecord pins M0079-0002: when
// the LogBtreeVacuum hook is wired, VacuumIndexPages emits one
// kept-items WAL record per pruned leaf rather than the prior
// FPI-via-LogPageImage path.
//
// Test setup: bulk-load 50 entries, declare half of them dead,
// run VacuumIndexPages with the capture hook wired. The
// captured emissions must:
//
//   1. Cover every pruned leaf at least once.
//   2. Carry kept-item raw bytes that match the post-vacuum
//      page layout.
//   3. Report opaque flags consistent with the per-page state
//      (BTHalfDead | BTDeleted set when the page becomes empty).
func TestVacuumIndexPagesEmitsLogicalRecord(t *testing.T) {
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	t.Cleanup(func() { _ = mgr.Close() })

	cap := &captureLogBtreeVacuum{}
	pool, err := storage.NewPool(mgr, storage.PoolConfig{
		Slots:          128,
		LogBtreeVacuum: cap.emit,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	rel := storage.RelFileNode{DBOid: 1, RelOid: 16405, Fork: storage.MainFork}

	const n = 50
	entries := make([]BulkEntry, n)
	for i := 0; i < n; i++ {
		entries[i] = BulkEntry{
			Key: EncodeInt4(int32(i)),
			Ptr: storage.ItemPointer{Block: 0, Offset: uint16(i + 1)},
		}
	}
	tree, err := BulkCreate(pool, rel, entries)
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}

	// Mark every other entry as dead.
	dead := make([]storage.ItemPointer, 0, n/2)
	for i := 0; i < n; i += 2 {
		dead = append(dead, storage.ItemPointer{Block: 0, Offset: uint16(i + 1)})
	}
	removed, err := tree.VacuumIndexPages(dead)
	if err != nil {
		t.Fatalf("VacuumIndexPages: %v", err)
	}
	if removed != len(dead) {
		t.Errorf("removed=%d want %d", removed, len(dead))
	}

	// At least one logical record must have been emitted.
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.emitted) == 0 {
		t.Fatal("no LogBtreeVacuum emissions; expected at least one per pruned leaf")
	}
	incremental := 0
	for i, e := range cap.emitted {
		if len(e.deleted) > 0 {
			incremental++
			if e.checkErr != nil {
				t.Errorf("emission[%d]: deleted offsets %v do not reproduce the written page: %v", i, e.deleted, e.checkErr)
			}
		}
		if e.rel != rel {
			t.Errorf("emission[%d]: rel=%+v want %+v", i, e.rel, rel)
		}
		// Each emission must list at least one kept item OR
		// have BTHalfDead/BTDeleted flags (page emptied).
		const halfDead = uint16(BTDeleted | BTHalfDead)
		if e.keptCount == 0 && e.flags&halfDead == 0 {
			t.Errorf("emission[%d]: empty post-vacuum page without BTHalfDead/BTDeleted flags (got flags=%#x)", i, e.flags)
		}
	}
	// M0130-S11.5c: a page of distinct int4 keys carries no posting lists, so
	// the deletions ARE expressible as offset numbers — if none of the
	// emissions names any, the encoder silently fell back to page images
	// everywhere and the incremental record would be dead code.
	if incremental == 0 {
		t.Errorf("no emission named deleted offsets; every record fell back to a full-page image")
	}
}

// TestVacuumIndexPagesEmitsUnlinkRecord pins M0079-0003: when
// VacuumIndexPages empties enough leaves that
// `unlinkEmptyLeaf` runs (and the LogBtreeUnlinkPage hook is
// wired), each unlink emits ONE atomic record carrying the 4
// page mutations instead of 4 FPIs. The test captures the
// emissions and asserts they describe the expected shape.
//
// Test setup: bulk-load 200 entries, mark all of them dead,
// run VacuumIndexPages with both LogBtreeVacuum (the M0079-0002
// hook needed to empty leaves logically) AND LogBtreeUnlinkPage
// hooked. The captured unlink emissions must:
//
//   1. Cover at least one leaf-unlink event.
//   2. Each emission must describe one of the empty leaves
//      with consistent left/right sibling info.
func TestVacuumIndexPagesEmitsUnlinkRecord(t *testing.T) {
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	t.Cleanup(func() { _ = mgr.Close() })

	vacCap := &captureLogBtreeVacuum{}
	type unlinkCap struct {
		rel storage.RelFileNode
		req storage.BtreeUnlinkPageRequest
	}
	var unlinkEmissions []unlinkCap
	logUnlink := func(rel storage.RelFileNode, req storage.BtreeUnlinkPageRequest) (storage.LSN, error) {
		// The page is the buffer itself, which changes after the call.
		req.TargetPage = append(storage.Page(nil), req.TargetPage...)
		unlinkEmissions = append(unlinkEmissions, unlinkCap{rel: rel, req: req})
		return storage.LSN(1234), nil
	}
	logNewRoot := func(rel storage.RelFileNode, rootBlk storage.BlockNumber, rootPage storage.Page, leftChildBlk storage.BlockNumber, metaBlk storage.BlockNumber, metaPage storage.Page, images ...storage.Page) (storage.LSN, error) {
		// We don't need to track new-root events for this test.
		return storage.LSN(1234), nil
	}
	logMarkHalfDead := func(rel storage.RelFileNode, req storage.BtreeMarkPageHalfDeadRequest) (storage.LSN, error) {
		return storage.LSN(1234), nil
	}
	pool, err := storage.NewPool(mgr, storage.PoolConfig{
		Slots:                    256,
		LogBtreeVacuum:           vacCap.emit,
		LogBtreeUnlinkPage:       logUnlink,
		LogBtreeNewRoot:          logNewRoot,
		LogBtreeMarkPageHalfDead: logMarkHalfDead,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	rel := storage.RelFileNode{DBOid: 1, RelOid: 16405, Fork: storage.MainFork}

	// Enough entries to force a multi-level tree. M0130-S11.5d-3b-2 refuses to
	// delete a page with no parent downlink — upstream's phase-1 record exists
	// to take that downlink out, and a root is not deletable — so the 200-entry
	// single-leaf-root tree this test used to build now (correctly) unlinks
	// nothing at all and reaches the same end state through resetToEmptyRoot.
	const n = 5000
	entries := make([]BulkEntry, n)
	for i := 0; i < n; i++ {
		entries[i] = BulkEntry{
			Key: EncodeInt4(int32(i)),
			Ptr: storage.ItemPointer{Block: 0, Offset: uint16(i + 1)},
		}
	}
	tree, err := BulkCreate(pool, rel, entries)
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	dead := make([]storage.ItemPointer, 0, n)
	for i := 0; i < n; i++ {
		dead = append(dead, storage.ItemPointer{Block: 0, Offset: uint16(i + 1)})
	}
	if _, err := tree.VacuumIndexPages(dead); err != nil {
		t.Fatalf("VacuumIndexPages: %v", err)
	}

	if len(unlinkEmissions) == 0 {
		t.Fatal("no LogBtreeUnlinkPage emissions despite all entries dead — expected at least one leaf unlink")
	}
	for i, e := range unlinkEmissions {
		if e.rel != rel {
			t.Errorf("emission[%d]: rel=%+v want %+v", i, e.rel, rel)
		}
		if e.req.TargetBlk == 0 {
			t.Errorf("emission[%d]: TargetBlk=0 (metapage); unlink should never target the metapage", i)
		}
		// M0130-S11.5d-3b-2: the record no longer carries a flags word —
		// it carries the target IMAGE, which redo reproduces byte for byte
		// from the main data. That image must be the deleted page upstream
		// writes: BTP_DELETED set, BTP_HALF_DEAD gone.
		op := ReadPGOpaque(e.req.TargetPage)
		if op.Flags&BTPDeleted == 0 {
			t.Errorf("emission[%d]: target image missing BTP_DELETED (flags %#x)", i, op.Flags)
		}
		if op.Flags&BTPHalfDead != 0 {
			t.Errorf("emission[%d]: target image still half-dead (flags %#x)", i, op.Flags)
		}
		if _, ok := PGDeletedPageSafeXid(e.req.TargetPage); !ok {
			t.Errorf("emission[%d]: target image is not a BTP_HAS_FULLXID deleted page", i)
		}
	}
}

// TestVacuumIndexPagesFallsBackToFPIWhenHookNil pins the
// backwards-compat: a Pool without LogBtreeVacuum continues
// to use the FPI fallback. Same VacuumIndexPages contract,
// just heavier WAL volume — but no semantic change.
// (M0079-0002.)
func TestVacuumIndexPagesFallsBackToFPIWhenHookNil(t *testing.T) {
	pool, rel := newVacuumTestPool(t)
	entries := []BulkEntry{
		{Key: EncodeInt4(1), Ptr: storage.ItemPointer{Block: 0, Offset: 1}},
		{Key: EncodeInt4(2), Ptr: storage.ItemPointer{Block: 0, Offset: 2}},
	}
	tree, err := BulkCreate(pool, rel, entries)
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	dead := []storage.ItemPointer{{Block: 0, Offset: 1}}
	removed, err := tree.VacuumIndexPages(dead)
	if err != nil {
		t.Fatalf("VacuumIndexPages: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed=%d want 1", removed)
	}
	// Without the hook the FPI path runs (no error) and the
	// surviving entry remains accessible.
	var count int
	_ = tree.RangeScan(nil, nil, func(_ []byte, _ storage.ItemPointer) (bool, error) {
		count++
		return true, nil
	})
	if count != 1 {
		t.Errorf("post-vacuum count=%d want 1", count)
	}
}

// TestVacuumIndexPagesShrinksPartlyDeadPostingInPlace pins M0149-0033f. A
// deduplicated leaf holds one posting list of 666 equal keys (048's col1 = 0)
// and VACUUM's first dead-item batch covers only 227 of its heap TIDs.
//
// The old rewrite re-marshalled the 439 survivors as separate tuples, which
// do not fit on one page: PageAddItemRaw failed after about 406, the
// half-refilled page stayed in the buffer with no WAL record, and 33 index
// entries were lost. A PG standby then rejected the next xl_btree_vacuum on
// that page ("incorrect index offsets supplied").
//
// Like upstream's btvacuumpage, the posting list must instead shrink in place
// (one xl_btree_update), and the record must replay to the page it wrote.
func TestVacuumIndexPagesShrinksPartlyDeadPostingInPlace(t *testing.T) {
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	t.Cleanup(func() { _ = mgr.Close() })
	cap := &captureLogBtreeVacuum{}
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 128, LogBtreeVacuum: cap.emit})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	rel := storage.RelFileNode{DBOid: 1, RelOid: 16406, Fork: storage.MainFork}

	const n, ndead = 666, 227
	entries := make([]BulkEntry, n)
	for i := range entries {
		entries[i] = BulkEntry{Key: EncodeInt4(0), Ptr: storage.ItemPointer{Block: storage.BlockNumber(i / 7), Offset: uint16(i%7 + 1)}}
	}
	tree, err := BulkCreate(pool, rel, entries)
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	dead := make([]storage.ItemPointer, 0, ndead)
	isDead := map[storage.ItemPointer]bool{}
	for i := 0; i < ndead; i++ {
		dead = append(dead, entries[i].Ptr)
		isDead[entries[i].Ptr] = true
	}
	removed, err := tree.VacuumIndexPages(dead)
	if err != nil {
		t.Fatalf("VacuumIndexPages: %v", err)
	}
	if removed != ndead {
		t.Errorf("removed=%d want %d", removed, ndead)
	}

	survivors := 0
	if err := tree.ScanFromEnd(func(_ []byte, ptr storage.ItemPointer) (bool, error) {
		if isDead[ptr] {
			t.Errorf("dead TID %v still indexed", ptr)
		}
		survivors++
		return true, nil
	}); err != nil {
		t.Fatalf("ScanFromEnd: %v", err)
	}
	if survivors != n-ndead {
		t.Errorf("survivors=%d want %d (index entries lost)", survivors, n-ndead)
	}

	cap.mu.Lock()
	defer cap.mu.Unlock()
	updates := 0
	for i, e := range cap.emitted {
		updates += len(e.updates)
		if e.checkErr != nil {
			t.Errorf("emission[%d]: deleted %v / updates %d do not reproduce the written page: %v", i, e.deleted, len(e.updates), e.checkErr)
		}
	}
	if updates == 0 {
		t.Errorf("no xl_btree_update emitted for the partly-dead posting list (emissions %d)", len(cap.emitted))
	}
}

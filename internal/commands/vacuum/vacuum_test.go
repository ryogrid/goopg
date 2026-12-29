package vacuum

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

func newRel(t *testing.T) (*storage.Pool, *storage.Manager, storage.RelFileNode, func()) {
	t.Helper()
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 8})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	rel := storage.RelFileNode{DBOid: 1, RelOid: 7000, Fork: storage.MainFork}
	cleanup := func() {
		_ = pool.Close()
		_ = mgr.Close()
	}
	return pool, mgr, rel, cleanup
}

// addTuple writes a tuple into the (currently single) page of rel and
// returns its line-pointer slot.
func addTuple(t *testing.T, pool *storage.Pool, rel storage.RelFileNode, blk storage.BlockNumber, tuple storage.HeapTuple) uint16 {
	t.Helper()
	slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	defer pool.Unpin(slot)
	s, err := storage.PageAddHeapTuple(slot.Page(), tuple)
	if err != nil {
		t.Fatalf("PageAddHeapTuple: %v", err)
	}
	pool.MarkDirty(slot)
	return s
}

// TestVacuumReclaimsDeadTuples pins the contract: a tuple with xmax
// committed below the oldest-xmin horizon transitions to LP_UNUSED,
// freeing space; live tuples remain accessible at their original slot.
func TestVacuumReclaimsDeadTuples(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	// Allocate the first block.
	s, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.Unpin(s)

	mvccMgr := transam.NewManager()
	// Drive next-xid forward so we can place tuples with xids
	// that will lie below the eventual horizon. M0093: AssignXID
	// to actually materialise the XIDs we then stamp into tuples.
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)
	tx2, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid2, _ := mvccMgr.AssignXID(tx2)
	tx2.XID = xid2
	mvccMgr.Commit(tx2)

	// Tuple A: live (xmin=tx1, xmax=0).
	live := storage.NewHeapTuple(tx1.XID, storage.InvalidTransactionID, []byte("alive"))
	liveSlot := addTuple(t, pool, rel, 0, live)

	// Tuple B: dead (xmin=tx1, xmax=tx2 — both committed and below horizon).
	dead := storage.NewHeapTuple(tx1.XID, tx2.XID, []byte("dead-tuple-data"))
	deadSlot := addTuple(t, pool, rel, 0, dead)

	stats, err := Vacuum(pool, mvccMgr, rel)
	if err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if stats.Dead != 1 || stats.Live != 1 {
		t.Fatalf("stats=%+v want Dead=1 Live=1", stats)
	}

	// Live slot still resolves and reads back the same data.
	bs, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(bs)
	got, err := storage.PageGetHeapTuple(bs.Page(), liveSlot)
	if err != nil {
		t.Fatalf("PageGetHeapTuple(live=%d): %v", liveSlot, err)
	}
	if string(got.Data) != "alive" {
		t.Errorf("live tuple data=%q want=%q", got.Data, "alive")
	}

	// Dead slot is now LP_UNUSED and surfaces as ErrUnsupportedItem.
	if _, err := storage.PageGetHeapTuple(bs.Page(), deadSlot); err == nil {
		t.Errorf("expected error reading reclaimed slot %d", deadSlot)
	}
}

// TestVacuumKeepsLiveBelowOldestXmin verifies that an in-progress
// transaction's xid keeps a tuple's xmax above the horizon, so the
// tuple is NOT reclaimed even though xmax is committed-from-the-pov
// of newer snapshots.
func TestVacuumKeepsLiveBelowOldestXmin(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	s, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.Unpin(s)

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	mvccMgr.Commit(tx1)

	// Open a long-running transaction that pins the horizon at its xid.
	holder, _ := mvccMgr.Begin(transam.IsolationRepeatableRead)
	defer mvccMgr.Rollback(holder)

	// A later tx commits a delete (xmax=delTx.XID).
	delTx, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	mvccMgr.Commit(delTx)

	tup := storage.NewHeapTuple(tx1.XID, delTx.XID, []byte("still-needed"))
	tupSlot := addTuple(t, pool, rel, 0, tup)

	// holder.XID < delTx.XID, so OldestXmin == holder.XID, and
	// delTx.XID is NOT < horizon. Tuple stays.
	stats, err := Vacuum(pool, mvccMgr, rel)
	if err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if stats.Dead != 0 || stats.Live != 1 {
		t.Fatalf("stats=%+v want Dead=0 Live=1", stats)
	}

	bs, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(bs)
	if _, err := storage.PageGetHeapTuple(bs.Page(), tupSlot); err != nil {
		t.Errorf("expected tuple still readable, got err=%v", err)
	}
}

// TestVacuumReclaimsFreeSpace: after vacuum, pd_upper should rise back
// up so subsequent inserts find room in the previously-occupied bytes.
func TestVacuumReclaimsFreeSpace(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	s, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.Unpin(s)

	mvccMgr := transam.NewManager()
	// M0093: AssignXID so the tuples are stamped with real XIDs.
	creator, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xidC, _ := mvccMgr.AssignXID(creator)
	creator.XID = xidC
	mvccMgr.Commit(creator)
	deleter, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xidD, _ := mvccMgr.AssignXID(deleter)
	deleter.XID = xidD
	mvccMgr.Commit(deleter)

	bigPayload := make([]byte, 1000)
	for i := range bigPayload {
		bigPayload[i] = 'x'
	}
	for i := 0; i < 5; i++ {
		// Make a payload distinct enough to be located later.
		body := append([]byte(nil), bigPayload...)
		body[0] = byte(i)
		tup := storage.NewHeapTuple(creator.XID, deleter.XID, body)
		addTuple(t, pool, rel, 0, tup)
	}

	bs, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	hBefore := storage.MustHeader(bs.Page())
	upperBefore := hBefore.Upper()
	pool.Unpin(bs)

	stats, err := Vacuum(pool, mvccMgr, rel)
	if err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if stats.Dead != 5 {
		t.Fatalf("Dead=%d want=5", stats.Dead)
	}

	bs, err = pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(bs)
	hAfter := storage.MustHeader(bs.Page())
	if hAfter.Upper() <= upperBefore {
		t.Errorf("pd_upper not reclaimed: before=%d after=%d", upperBefore, hAfter.Upper())
	}
	// Free space window must equal the full page minus the line-pointer
	// area (5 LP_UNUSED slots stay around) and the page header.
	want := int(hAfter.Special()) - (storage.SizeOfPageHeaderData + 5*4)
	if hAfter.FreeSpace() != want {
		t.Errorf("FreeSpace=%d want=%d", hAfter.FreeSpace(), want)
	}
}

// TestAnalyzeReturnsRowCountAndAvgWidth: ANALYZE walks every page and
// returns reltuples + average width over visible rows.
func TestAnalyzeReturnsRowCountAndAvgWidth(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	s, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.Unpin(s)

	mvccMgr := transam.NewManager()
	creator, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xidC, _ := mvccMgr.AssignXID(creator)
	creator.XID = xidC
	mvccMgr.Commit(creator)

	addTuple(t, pool, rel, 0, storage.NewHeapTuple(creator.XID, storage.InvalidTransactionID, []byte("ab")))
	addTuple(t, pool, rel, 0, storage.NewHeapTuple(creator.XID, storage.InvalidTransactionID, []byte("hello")))

	stats, err := Analyze(pool, mvccMgr, rel, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if stats.Rows != 2 {
		t.Errorf("Rows=%d want=2", stats.Rows)
	}
	if stats.Pages != 1 {
		t.Errorf("Pages=%d want=1", stats.Pages)
	}
	// Average width: both tuples have Hoff=24, data lengths 2 and 5, so
	// (24+2 + 24+5) / 2 = 27.5
	if stats.AvgWidth != 27.5 {
		t.Errorf("AvgWidth=%v want=27.5", stats.AvgWidth)
	}
}

// TestVacuumWithOptionsEmitsCanonicalPruneRecord guards M0119-0005's fix:
// before this, VacuumWithOptions emitted only goopg's native
// RecordKindHeapPruneOpt for a page with reclaimed tuples, so pg_waldump
// (or a real PG18 standby) saw zero WAL activity for a page whose only
// change was VACUUM pruning. VacuumOptions.LogCanonical must now receive one
// PG-canonical XLOG_HEAP2_PRUNE_VACUUM_SCAN payload per pruned page.
func TestVacuumWithOptionsEmitsCanonicalPruneRecord(t *testing.T) {
	t.Skip("canonical WAL emission removed 2026-07-15 (native\u2192PG (rmid,info) dispatch); intentional, not a regression \u2014 see docs/design/wal-native-pg-format/04 + .ralph/deferral_ledger.md")
}

// TestVacuumWithOptionsNilLogCanonicalIsNoop verifies the default
// (LogCanonical unset) VacuumOptions zero value keeps VacuumWithOptions's
// pre-M0119-0005 behaviour unchanged — no panic, no extra WAL.
// TestVacuumWithOptionsDefaultReclaims verifies the default VacuumOptions
// zero value reclaims dead tuples as expected.
func TestVacuumWithOptionsDefaultReclaims(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	s, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.Unpin(s)

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)
	tx2, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid2, _ := mvccMgr.AssignXID(tx2)
	tx2.XID = xid2
	mvccMgr.Commit(tx2)

	dead := storage.NewHeapTuple(tx1.XID, tx2.XID, []byte("dead-tuple-data"))
	addTuple(t, pool, rel, 0, dead)

	stats, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{})
	if err != nil {
		t.Fatalf("VacuumWithOptions: %v", err)
	}
	if stats.Dead != 1 {
		t.Fatalf("stats.Dead=%d want=1", stats.Dead)
	}
}

// TestVacuumVMSkipAndAllFrozenBits pins the parity-bundle scan semantics
// (docs/design/not_ralph/vacuum-autovacuum-parity 03-design F1): a
// non-aggressive pass skips ALL_VISIBLE pages (counting them separately when
// they are also ALL_FROZEN), never skips the final block, and an aggressive
// pass scans everything.
func TestVacuumVMSkipAndAllFrozenBits(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	vm := storage.NewVisibilityMap()

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)
	tx2, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid2, _ := mvccMgr.AssignXID(tx2)
	tx2.XID = xid2
	mvccMgr.Commit(tx2)

	const nBlocks = 40
	if _, err := pool.ExtendRelationBatch(rel, nBlocks); err != nil {
		t.Fatalf("ExtendRelationBatch: %v", err)
	}
	for b := storage.BlockNumber(0); b < nBlocks; b++ {
		live := storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("v"))
		addTuple(t, pool, rel, b, live)
		vm.SetAllVisible(rel, b) // pretend a prior pass marked these
	}

	// Non-aggressive: blocks 0..2 are skippable; the FINAL block is always
	// scanned (vacuumlazy.c:1726–1729).
	st, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{VM: vm})
	if err != nil {
		t.Fatalf("vacuum: %v", err)
	}
	if st.SkippedAllVisible != nBlocks-1 || st.Pages != 1 {
		t.Fatalf("skip stats = %+v, want SkippedAllVisible=%d Pages=1", st, nBlocks-1)
	}

	// Aggressive: full scan regardless of VM bits.
	st, err = VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{VM: vm, Aggressive: true})
	if err != nil {
		t.Fatalf("aggressive vacuum: %v", err)
	}
	if st.SkippedAllVisible != 0 || st.Pages != nBlocks {
		t.Fatalf("aggressive skip stats = %+v, want 0 skipped / %d pages", st, nBlocks)
	}

	// Freeze pass sets ALL_FROZEN (implies visible); subsequent non-
	// aggressive skips then count as frozen, not merely visible.
	cut, _ := GetCutoffs(mvccMgr, nil, xid2, xid1, 1, FreezeAges{})
	st, err = VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{
		VM: vm, Cutoffs: &cut, Aggressive: true,
	})
	if err != nil {
		t.Fatalf("freeze vacuum: %v", err)
	}
	if !vm.AllFrozen(rel, 0) || !vm.AllFrozen(rel, nBlocks-1) {
		t.Fatalf("expected ALL_FROZEN on all blocks after freeze pass")
	}
	st, err = VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{VM: vm})
	if err != nil {
		t.Fatalf("post-freeze vacuum: %v", err)
	}
	if st.SkippedAllVisible != 0 || st.SkippedAllFrozen != nBlocks-1 || st.Pages != 1 {
		t.Fatalf("post-freeze stats = %+v, want SkippedAllFrozen=%d Pages=1", st, nBlocks-1)
	}
}

// TestVacuumTailTruncation pins parity E2: with Truncate enabled, trailing
// all-empty blocks are dropped from the relation file (and the WAL hook, when
// wired, fires before the physical shrink).
func TestVacuumTailTruncation(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)

	const nBlocks = 6
	if _, err := pool.ExtendRelationBatch(rel, nBlocks); err != nil {
		t.Fatalf("ExtendRelationBatch: %v", err)
	}
	// Populate only blocks 0 and 1; 2..5 stay empty.
	for b := storage.BlockNumber(0); b < 2; b++ {
		live := storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("v"))
		addTuple(t, pool, rel, b, live)
	}

	var walCalls int
	pool.SetLogSmgrTruncateTo(func(rel storage.RelFileNode, keep storage.BlockNumber) error {
		walCalls++
		return nil
	})

	if n, _ := pool.NBlocks(rel); int(n) != nBlocks {
		t.Fatalf("pre-truncate nblocks=%d want %d", n, nBlocks)
	}
	st, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{Truncate: true, LockForTruncate: noOthers})
	if err != nil {
		t.Fatalf("vacuum: %v", err)
	}
	n, _ := pool.NBlocks(rel)
	if n != 2 {
		t.Fatalf("post-truncate nblocks=%d want 2 (stats=%+v)", n, st)
	}
	if walCalls != 1 {
		t.Fatalf("wal truncate calls=%d want 1", walCalls)
	}
}

// A row that another session puts into the empty tail before VACUUM has the
// relation for itself keeps its page; without the lock nothing is cut off.
func TestVacuumTailTruncationLooksAgain(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()
	mvccMgr := transam.NewManager()
	tx, err := mvccMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	xid, err := mvccMgr.AssignXID(tx)
	if err != nil {
		t.Fatal(err)
	}
	tx.XID = xid
	mvccMgr.Commit(tx)
	if _, err := pool.ExtendRelationBatch(rel, 6); err != nil {
		t.Fatal(err)
	}
	row := func(blk storage.BlockNumber) {
		addTuple(t, pool, rel, blk, storage.NewHeapTuple(xid, storage.InvalidTransactionID, []byte("v")))
	}
	row(0)
	vacuum := func(lock func() (TruncateLock, bool)) storage.BlockNumber {
		t.Helper()
		if _, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{Truncate: true, LockForTruncate: lock}); err != nil {
			t.Fatal(err)
		}
		n, err := pool.NBlocks(rel)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := vacuum(nil); n != 6 {
		t.Fatalf("no lock: %d pages, want 6", n)
	}
	if n := vacuum(func() (TruncateLock, bool) { row(3); return noOthers() }); n != 4 {
		t.Fatalf("row in page 3: %d pages, want 4", n)
	}
	s, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(s)
	if tup, err := storage.PageGetHeapTuple(s.Page(), 1); err != nil || string(tup.Data) != "v" {
		t.Fatalf("the row is lost: %v %q", err, tup.Data)
	}
}

// TestVacuumTailTruncationThreshold pins vacuumlazy.c's
// should_attempt_truncation: an empty tail shorter than REL_TRUNCATE_MINIMUM
// pages and 1/REL_TRUNCATE_FRACTION of the relation stays — the unused pages
// of a COPY's last bulk extension (M0146-0009h) are such a tail — and a
// truncation that does happen also drops the removed blocks' FSM entries,
// so no later insert is sent past the end of the file.
func TestVacuumTailTruncationThreshold(t *testing.T) {
	for _, tc := range []struct {
		name            string
		nBlocks, filled int
		wantBlocks      storage.BlockNumber
	}{
		{"short tail kept", 48, 46, 48}, // 2 < 48/16
		{"long tail dropped", 40, 10, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _, rel, cleanup := newRel(t)
			defer cleanup()
			mvccMgr := transam.NewManager()
			tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
			xid1, _ := mvccMgr.AssignXID(tx1)
			tx1.XID = xid1
			mvccMgr.Commit(tx1)
			if _, err := pool.ExtendRelationBatch(rel, tc.nBlocks); err != nil {
				t.Fatalf("ExtendRelationBatch: %v", err)
			}
			fsm := storage.NewFSM()
			for b := storage.BlockNumber(0); b < storage.BlockNumber(tc.nBlocks); b++ {
				if int(b) < tc.filled {
					addTuple(t, pool, rel, b, storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("v")))
				}
				fsm.RecordFreeSpace(rel, b, 8000)
			}
			pool.SetLogSmgrTruncateTo(func(storage.RelFileNode, storage.BlockNumber) error { return nil })
			if _, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{FSM: fsm, Truncate: true, LockForTruncate: noOthers}); err != nil {
				t.Fatalf("vacuum: %v", err)
			}
			n, _ := pool.NBlocks(rel)
			if n != tc.wantBlocks {
				t.Fatalf("nblocks=%d want %d", n, tc.wantBlocks)
			}
			for _, blk := range fsm.GetCandidates(rel, 1, tc.nBlocks) {
				if blk >= n {
					t.Errorf("FSM still offers block %d of a %d-block relation", blk, n)
				}
			}
		})
	}
}

// TestVacuumTailTruncationKeepsVMSkippedBlocks is the review/260831-2 NB-1
// guard: the VM-skip branch used to `continue` without touching lastNonEmpty,
// so a trailing run of ALL_VISIBLE blocks holding LIVE tuples looked empty to
// the truncation step and was dropped from the relation. Upstream advances
// `vacrel->nonempty_pages` on the same skip path (vacuumlazy.c
// heap_vac_scan_next_block) for exactly this reason.
func TestVacuumTailTruncationKeepsVMSkippedBlocks(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	vm := storage.NewVisibilityMap()

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)

	const live, nBlocks = 39, 42 // the tail is at least 1/16 of the table (should_attempt_truncation)
	if _, err := pool.ExtendRelationBatch(rel, nBlocks); err != nil {
		t.Fatalf("ExtendRelationBatch: %v", err)
	}
	// Blocks 0..38 hold live tuples and are ALL_VISIBLE (so a non-aggressive
	// pass skips them); the final blocks are left untouched — freshly
	// extended, never-written pages, which the scan skips as `IsNew`.
	for b := storage.BlockNumber(0); b < live; b++ {
		tup := storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("v"))
		addTuple(t, pool, rel, b, tup)
		vm.SetAllVisible(rel, b)
	}

	pool.SetLogSmgrTruncateTo(func(rel storage.RelFileNode, keep storage.BlockNumber) error { return nil })

	st, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{VM: vm, Truncate: true, LockForTruncate: noOthers})
	if err != nil {
		t.Fatalf("vacuum: %v", err)
	}
	if st.SkippedAllVisible != live {
		t.Fatalf("skip stats = %+v, want SkippedAllVisible=%d", st, live)
	}
	// Only the trailing empty blocks may go.
	if n, _ := pool.NBlocks(rel); n != live {
		t.Fatalf("post-truncate nblocks=%d want %d — live all-visible blocks were truncated away", n, live)
	}
}

// TestVacuumTailTruncationDropsUnusedTail is the M0146-0206 repro: a tail
// emptied by DELETE keeps its line pointers but they are LP_UNUSED after
// reclamation, so the page no longer counts as non-empty
// (count_nondeletable_pages checks ItemIdIsUsed, not the bare pointer
// count). Before the fix the tail survived both passes.
func TestVacuumTailTruncationDropsUnusedTail(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	// The LP_DEAD → LP_UNUSED second pass needs the lifecycle capability.
	storage.SetHeapLinePointerLifecycle(true)
	defer storage.SetHeapLinePointerLifecycle(false)

	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)
	tx2, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid2, _ := mvccMgr.AssignXID(tx2)
	tx2.XID = xid2
	mvccMgr.Commit(tx2)

	const nBlocks, filled = 40, 10
	if _, err := pool.ExtendRelationBatch(rel, nBlocks); err != nil {
		t.Fatalf("ExtendRelationBatch: %v", err)
	}
	for b := storage.BlockNumber(0); b < nBlocks; b++ {
		tup := storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("live"))
		if int(b) >= filled {
			tup = storage.NewHeapTuple(xid1, xid2, []byte("dead")) // xmax committed below horizon
		}
		addTuple(t, pool, rel, b, tup)
	}
	pool.SetLogSmgrTruncateTo(func(storage.RelFileNode, storage.BlockNumber) error { return nil })

	// Pass 1: the index-less scan leaves dead items LP_DEAD for the
	// (simulated) index pass; LP_DEAD still counts as used, so no
	// truncation may happen yet.
	st1, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{Truncate: true, LockForTruncate: noOthers})
	if err != nil {
		t.Fatalf("vacuum pass 1: %v", err)
	}
	if len(st1.DeadTIDs) == 0 {
		t.Fatalf("pass 1 collected no dead TIDs (stats=%+v)", st1)
	}
	if n, _ := pool.NBlocks(rel); n != nBlocks {
		t.Fatalf("pass 1 truncated to %d blocks while LP_DEAD items remained — index entries would dangle", n)
	}
	// The index pass completes: dead items become LP_UNUSED.
	if _, err := VacuumDeadItems(pool, rel, st1.DeadTIDs, Visibility{}, nil); err != nil {
		t.Fatalf("VacuumDeadItems: %v", err)
	}

	// Pass 2: the tail is now UNUSED-only and must go.
	if _, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{Truncate: true, LockForTruncate: noOthers}); err != nil {
		t.Fatalf("vacuum pass 2: %v", err)
	}
	if n, _ := pool.NBlocks(rel); n != filled {
		t.Fatalf("post-truncate nblocks=%d want %d — UNUSED-only tail survived", n, filled)
	}
}

// TestVacuumTailTruncationTruncatesVM covers the other half of M0146-0206:
// a heap tail truncation drops the visibility-map bits for the removed
// blocks (visibilitymap_prepare_truncate), so a stale ALL_VISIBLE can never
// inflate relallvisible past relpages or leak onto a re-extended block.
func TestVacuumTailTruncationTruncatesVM(t *testing.T) {
	pool, _, rel, cleanup := newRel(t)
	defer cleanup()

	vm := storage.NewVisibilityMap()
	mvccMgr := transam.NewManager()
	tx1, _ := mvccMgr.Begin(transam.IsolationReadCommitted)
	xid1, _ := mvccMgr.AssignXID(tx1)
	tx1.XID = xid1
	mvccMgr.Commit(tx1)

	const nBlocks, filled = 40, 10
	if _, err := pool.ExtendRelationBatch(rel, nBlocks); err != nil {
		t.Fatalf("ExtendRelationBatch: %v", err)
	}
	for b := storage.BlockNumber(0); b < nBlocks; b++ {
		if int(b) < filled {
			addTuple(t, pool, rel, b, storage.NewHeapTuple(xid1, storage.InvalidTransactionID, []byte("v")))
		}
		// Stale all-visible on every block — including the soon-truncated tail.
		vm.SetAllVisible(rel, b)
	}
	pool.SetLogSmgrTruncateTo(func(storage.RelFileNode, storage.BlockNumber) error { return nil })

	// Aggressive disables the VM page skip so the stale tail bits cannot
	// make the empty tail look non-empty through the skip path.
	if _, err := VacuumWithOptions(pool, mvccMgr, rel, VacuumOptions{VM: vm, Truncate: true, LockForTruncate: noOthers, Aggressive: true}); err != nil {
		t.Fatalf("vacuum: %v", err)
	}
	if n, _ := pool.NBlocks(rel); n != filled {
		t.Fatalf("post-truncate nblocks=%d want %d", n, filled)
	}
	if got := vm.CountAllVisible(rel); got != filled {
		t.Fatalf("CountAllVisible=%d want %d — stale VM bits past the new end", got, filled)
	}
	for b := storage.BlockNumber(filled); b < nBlocks; b++ {
		if vm.AllVisible(rel, b) {
			t.Fatalf("truncated block %d still ALL_VISIBLE", b)
		}
	}
	// A re-extended block starts with a clean slate.
	if _, err := pool.ExtendRelationBatch(rel, 1); err != nil {
		t.Fatalf("re-extend: %v", err)
	}
	if vm.AllVisible(rel, filled) {
		t.Fatalf("re-extended block %d inherited a stale ALL_VISIBLE bit", filled)
	}
}

// noOthers is VacuumOptions.LockForTruncate where nobody else is.
func noOthers() (TruncateLock, bool) {
	return TruncateLock{Release: func() {}, Wanted: func() bool { return false }}, true
}

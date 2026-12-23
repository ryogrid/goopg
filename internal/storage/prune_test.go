package storage

import (
	"slices"
	"testing"
)

// TestPagePruneOptBasic verifies that PagePruneOpt reclaims a dead tuple
// (xmax < oldestXmin, not lock-only) and clears pd_prune_xid.
func TestPagePruneOptBasic(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}

	xmin := TransactionID(1)
	xmax := TransactionID(5)
	oldestXmin := TransactionID(10) // xmax(5) < oldestXmin(10) → dead

	dead := NewHeapTuple(xmin, xmax, []byte("dead"))
	slot1, err := PageAddHeapTuple(page, dead)
	if err != nil || slot1 != 1 {
		t.Fatalf("add dead tuple: slot=%d err=%v", slot1, err)
	}
	live := NewHeapTuple(xmin, InvalidTransactionID, []byte("live"))
	slot2, err := PageAddHeapTuple(page, live)
	if err != nil || slot2 != 2 {
		t.Fatalf("add live tuple: slot=%d err=%v", slot2, err)
	}

	MustHeader(page).SetPruneXID(uint32(xmax))

	result, err := PagePruneOpt(page, oldestXmin)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	// Dead tuple is a standalone delete (no HOT flags): an index entry may
	// point at it, so it becomes LP_DEAD, not LP_UNUSED (M0145-0008v).
	if len(result.Dead) != 1 || result.Dead[0] != 1 || len(result.Unused) != 0 {
		t.Errorf("expected Dead=[1] Unused=[], got %+v", result)
	}
	if len(result.Redirects) != 0 {
		t.Errorf("expected no redirects, got %v", result.Redirects)
	}

	if got := MustHeader(page).PruneXID(); got != 0 {
		t.Errorf("pd_prune_xid should be 0 after prune, got %d", got)
	}

	item, err := readItemID(page, 0)
	if err != nil {
		t.Fatal(err)
	}
	if item.Flags != ItemIDDead || item.Offset != 0 || item.Length != 0 {
		t.Errorf("slot 1 should be LP_DEAD with no storage after prune, got %+v", item)
	}

	got, err := PageGetHeapTuple(page, 2)
	if err != nil {
		t.Fatalf("live tuple slot 2 after prune: %v", err)
	}
	if string(got.Data) != "live" {
		t.Errorf("live tuple data mismatch: %q", got.Data)
	}
}

// TestPagePruneOptFastPathSkips verifies the fast path: when pd_prune_xid
// is 0, PagePruneOpt returns immediately without touching the page.
func TestPagePruneOptFastPathSkips(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	dead := NewHeapTuple(1, 5, []byte("x"))
	if _, err := PageAddHeapTuple(page, dead); err != nil {
		t.Fatal(err)
	}
	// pd_prune_xid = 0 → skip.
	result, err := PagePruneOpt(page, 10)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	if len(result.Unused)+len(result.Redirects) != 0 {
		t.Errorf("expected no pruning (pd_prune_xid=0), got %+v", result)
	}
}

// TestPagePruneOptSkipsLiveTuples verifies that tuples with xmax >= oldestXmin
// are not pruned.
func TestPagePruneOptSkipsLiveTuples(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}

	xmax := TransactionID(15)
	oldestXmin := TransactionID(10) // 15 >= 10 → still visible

	tup := NewHeapTuple(1, xmax, []byte("maybe"))
	if _, err := PageAddHeapTuple(page, tup); err != nil {
		t.Fatal(err)
	}
	MustHeader(page).SetPruneXID(uint32(xmax))

	result, err := PagePruneOpt(page, oldestXmin)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	if len(result.Unused)+len(result.Redirects) != 0 {
		t.Errorf("tuple with xmax >= oldestXmin should not be pruned, got %+v", result)
	}
}

// TestPageSetHeapTupleXmaxUpdatesPruneXID verifies that PageSetHeapTupleXmax
// advances pd_prune_xid.
func TestPageSetHeapTupleXmaxUpdatesPruneXID(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	tup := NewHeapTuple(1, 0, []byte("r"))
	if _, err := PageAddHeapTuple(page, tup); err != nil {
		t.Fatal(err)
	}

	if err := PageSetHeapTupleXmax(page, 1, 7); err != nil {
		t.Fatal(err)
	}
	if got := TransactionID(MustHeader(page).PruneXID()); got != 7 {
		t.Errorf("pd_prune_xid should be 7, got %d", got)
	}

	tup2 := NewHeapTuple(1, 0, []byte("s"))
	slot2, err := PageAddHeapTuple(page, tup2)
	if err != nil {
		t.Fatal(err)
	}
	if err := PageSetHeapTupleXmax(page, slot2, 3); err != nil {
		t.Fatal(err)
	}
	// PG's PageSetPrunable keeps the OLDEST xid, so a smaller xmax lowers
	// pd_prune_xid (M0145-0008x; the old keep-newest rule kept continuously
	// updated pages from ever passing the prune gate).
	if got := TransactionID(MustHeader(page).PruneXID()); got != 3 {
		t.Errorf("pd_prune_xid should drop to the older 3, got %d", got)
	}
}

// TestPagePruneOptSkipsLockOnly verifies that row-locked tuples are not pruned.
func TestPagePruneOptSkipsLockOnly(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	tup := NewHeapTuple(1, InvalidTransactionID, []byte("locked"))
	slot, err := PageAddHeapTuple(page, tup)
	if err != nil {
		t.Fatal(err)
	}
	if err := PageSetHeapTupleLockOnly(page, slot, 5, HeapXmaxExclLock); err != nil {
		t.Fatal(err)
	}
	MustHeader(page).SetPruneXID(5)

	result, err := PagePruneOpt(page, 10)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	if len(result.Unused)+len(result.Redirects) != 0 {
		t.Errorf("lock-only tuple must not be pruned, got %+v", result)
	}
}

// TestPagePruneOptHOTChainRedirect verifies that when a dead HOT chain root
// is pruned, its line pointer becomes ItemIDRedirect pointing to the live tip.
func TestPagePruneOptHOTChainRedirect(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}

	xid := TransactionID(5) // the HOT updater
	oldestXmin := TransactionID(10)

	// Slot 1: HOT chain root — indexed, dead (xmax=5), HEAP_HOT_UPDATED, CTID→2
	root := NewHeapTuple(1, xid, []byte("root"))
	root.Header.SetHotUpdated()
	root.Header.CTID = ItemPointer{Block: 0, Offset: 2}
	s1, err := PageAddHeapTuple(page, root)
	if err != nil || s1 != 1 {
		t.Fatalf("add root: slot=%d err=%v", s1, err)
	}

	// Slot 2: HOT-only successor, still live (xmin=5, xmax=0)
	succ := NewHeapTuple(xid, InvalidTransactionID, []byte("succ"))
	succ.Header.SetHeapOnly()
	s2, err := PageAddHeapTuple(page, succ)
	if err != nil || s2 != 2 {
		t.Fatalf("add succ: slot=%d err=%v", s2, err)
	}

	MustHeader(page).SetPruneXID(uint32(xid))

	result, err := PagePruneOpt(page, oldestXmin)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}

	// Root should be redirected to slot 2 (live tip).
	if len(result.Redirects) != 1 || result.Redirects[0] != [2]uint16{1, 2} {
		t.Errorf("expected Redirects=[(1,2)], got %v", result.Redirects)
	}
	if len(result.Unused) != 0 {
		t.Errorf("no slots should be unused (successor is live), got %v", result.Unused)
	}

	// Slot 1 must now be ItemIDRedirect → slot 2.
	item, err := readItemID(page, 0)
	if err != nil {
		t.Fatal(err)
	}
	if item.Flags != ItemIDRedirect {
		t.Errorf("slot 1 should be ItemIDRedirect, got flags=%d", item.Flags)
	}
	if item.Offset != 2 {
		t.Errorf("redirect target should be slot 2, got %d", item.Offset)
	}

	// Slot 2 should still be readable.
	got, err := PageGetHeapTuple(page, 2)
	if err != nil {
		t.Fatalf("live slot 2 after redirect: %v", err)
	}
	if string(got.Data) != "succ" {
		t.Errorf("slot 2 data: %q", got.Data)
	}
}

// TestPagePruneOptMultiXactXmax exercises the updater-bearing multixact arm of
// the prune dead-tuple test. A MultiXactId in xmax must NOT be compared to the
// oldestXmin horizon directly (a category error that could prune a live row);
// PagePruneOpt resolves the updater member via storage.ResolveMultiUpdater and
// applies the horizon test to the updater xid instead. (M0118-0003.)
func TestPagePruneOptMultiXactXmax(t *testing.T) {
	const multiID = TransactionID(1000)    // a MultiXactId, NOT an xid
	const oldestXmin = TransactionID(2000) // note: multiID < oldestXmin

	build := func(t *testing.T) Page {
		page := make(Page, BlockSize)
		if err := InitPage(page); err != nil {
			t.Fatal(err)
		}
		tup := NewHeapTuple(1, InvalidTransactionID, []byte("multi"))
		slot, err := PageAddHeapTuple(page, tup)
		if err != nil {
			t.Fatal(err)
		}
		// Updater-bearing multi: IS_MULTI set, LOCK_ONLY clear.
		if err := PageSetHeapTupleXmaxMulti(page, slot, multiID, HeapXmaxIsMulti|HeapXmaxExclLock, HeapKeysUpdated); err != nil {
			t.Fatal(err)
		}
		// pd_prune_xid must be < oldestXmin or PagePruneOpt fast-paths out before
		// it ever inspects a tuple.
		MustHeader(page).SetPruneXID(1)
		return page
	}

	setResolver := func(t *testing.T, fn func(TransactionID) (TransactionID, bool, bool)) {
		prev := ResolveMultiUpdater
		ResolveMultiUpdater = fn
		t.Cleanup(func() { ResolveMultiUpdater = prev })
	}

	pruned := func(r PruneResult) bool { return r.Reclaimed() != 0 }

	t.Run("updater older than horizon -> dead, pruned", func(t *testing.T) {
		page := build(t)
		setResolver(t, func(x TransactionID) (TransactionID, bool, bool) {
			if x != multiID {
				t.Errorf("resolver got xmax=%d, want MultiXactId %d", x, multiID)
			}
			return 100, true, true // updater 100 < oldestXmin 2000
		})
		result, err := PagePruneOpt(page, oldestXmin)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Dead) != 1 || result.Dead[0] != 1 {
			t.Errorf("updater older than horizon must be pruned to LP_DEAD, got %+v", result)
		}
	})

	t.Run("updater newer than horizon -> live, not pruned (no category error)", func(t *testing.T) {
		page := build(t)
		setResolver(t, func(TransactionID) (TransactionID, bool, bool) {
			return 50000, true, true // updater 50000 >= oldestXmin 2000
		})
		result, err := PagePruneOpt(page, oldestXmin)
		if err != nil {
			t.Fatal(err)
		}
		if pruned(result) {
			t.Errorf("MultiXactId(%d) < oldestXmin(%d) must NOT prune when the resolved updater (50000) is newer than the horizon; got %+v (category-error regression)", multiID, oldestXmin, result)
		}
	})

	t.Run("all lockers (no updater) -> live, not pruned", func(t *testing.T) {
		page := build(t)
		setResolver(t, func(TransactionID) (TransactionID, bool, bool) {
			return InvalidTransactionID, false, true
		})
		result, err := PagePruneOpt(page, oldestXmin)
		if err != nil {
			t.Fatal(err)
		}
		if pruned(result) {
			t.Errorf("all-locker multi must not be pruned, got %+v", result)
		}
	})

	t.Run("unresolvable multi -> conservatively not pruned", func(t *testing.T) {
		page := build(t)
		setResolver(t, func(TransactionID) (TransactionID, bool, bool) {
			return InvalidTransactionID, false, false
		})
		result, err := PagePruneOpt(page, oldestXmin)
		if err != nil {
			t.Fatal(err)
		}
		if pruned(result) {
			t.Errorf("unresolvable multi must not be pruned, got %+v", result)
		}
	})

	t.Run("nil resolver -> conservatively not pruned", func(t *testing.T) {
		page := build(t)
		setResolver(t, nil)
		result, err := PagePruneOpt(page, oldestXmin)
		if err != nil {
			t.Fatal(err)
		}
		if pruned(result) {
			t.Errorf("nil resolver must not prune an IS_MULTI xmax, got %+v", result)
		}
	})
}

// TestPagePruneOptRepointsExistingRedirect is the M0131-S31 regression: a chain
// root that an EARLIER prune already converted to ItemIDRedirect must be
// re-pointed when its target dies. Before the fix, pagePruneCore skipped every
// non-NORMAL line pointer, so the SAME pass marked the redirect's (now dead,
// heap-only) target unused while the redirect kept addressing it — the index
// entry on the root resolved to an LP_UNUSED slot and the row disappeared from
// every index scan while a seq scan still returned it. Two HOT updates of one
// row on a page that prunes were enough to lose it (`analysis/idxprobe.sh`:
// 9286 of 20000 ids unreachable).
func TestPagePruneOptRepointsExistingRedirect(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	xid := TransactionID(5)
	oldestXmin := TransactionID(10)

	// Slot 1: the indexed root, already redirected to slot 2 by a prior prune.
	root := NewHeapTuple(1, xid, []byte("root"))
	root.Header.SetHotUpdated()
	root.Header.CTID = ItemPointer{Block: 0, Offset: 2}
	if s, err := PageAddHeapTuple(page, root); err != nil || s != 1 {
		t.Fatalf("add root: slot=%d err=%v", s, err)
	}
	// Slot 2: first HOT successor, now dead and HOT-updated to slot 3.
	mid := NewHeapTuple(xid, xid, []byte("mid."))
	mid.Header.SetHeapOnly()
	mid.Header.SetHotUpdated()
	mid.Header.CTID = ItemPointer{Block: 0, Offset: 3}
	if s, err := PageAddHeapTuple(page, mid); err != nil || s != 2 {
		t.Fatalf("add mid: slot=%d err=%v", s, err)
	}
	// Slot 3: the live chain tip.
	tip := NewHeapTuple(xid, InvalidTransactionID, []byte("tip."))
	tip.Header.SetHeapOnly()
	if s, err := PageAddHeapTuple(page, tip); err != nil || s != 3 {
		t.Fatalf("add tip: slot=%d err=%v", s, err)
	}
	if err := PageSetItemIDRedirect(page, 1, 2); err != nil {
		t.Fatal(err)
	}
	MustHeader(page).SetPruneXID(uint32(xid))

	result, err := PagePruneOpt(page, oldestXmin)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	if len(result.Redirects) != 1 || result.Redirects[0] != [2]uint16{1, 3} {
		t.Errorf("expected Redirects=[(1,3)], got %v", result.Redirects)
	}
	if len(result.Unused) != 1 || result.Unused[0] != 2 {
		t.Errorf("expected Unused=[2], got %v", result.Unused)
	}
	item, err := readItemID(page, 0)
	if err != nil {
		t.Fatal(err)
	}
	if item.Flags != ItemIDRedirect || item.Offset != 3 {
		t.Fatalf("root must redirect to the live tip 3, got flags=%d target=%d", item.Flags, item.Offset)
	}
	got, err := PageGetHeapTuple(page, item.Offset)
	if err != nil || string(got.Data) != "tip." {
		t.Errorf("redirect target unreadable or wrong: data=%q err=%v", got.Data, err)
	}
}

// TestPagePruneOptStopsAtNonHOTChainEnd guards the other half of the M0131-S31
// fix: pruneChainTip must not follow t_ctid past a dead tuple that was NOT
// HOT-updated. Such a tuple's successor lives on a DIFFERENT block, so reading
// its offset as a slot on THIS page lands on an unrelated tuple — and if that
// tuple is live, the redirect would resolve the root's index entry to a foreign
// row (observed as `WHERE id=104` returning two rows).
func TestPagePruneOptStopsAtNonHOTChainEnd(t *testing.T) {
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	xid := TransactionID(5)
	oldestXmin := TransactionID(10)

	// Slot 1: indexed root, dead, HOT-updated to slot 2.
	root := NewHeapTuple(1, xid, []byte("root"))
	root.Header.SetHotUpdated()
	root.Header.CTID = ItemPointer{Block: 0, Offset: 2}
	if s, err := PageAddHeapTuple(page, root); err != nil || s != 1 {
		t.Fatalf("add root: slot=%d err=%v", s, err)
	}
	// Slot 2: dead, and updated NON-HOT — its t_ctid names block 7 slot 3, but
	// the offset alone would point at slot 3 of THIS page.
	mid := NewHeapTuple(xid, xid, []byte("mid."))
	mid.Header.SetHeapOnly()
	mid.Header.CTID = ItemPointer{Block: 7, Offset: 3}
	if s, err := PageAddHeapTuple(page, mid); err != nil || s != 2 {
		t.Fatalf("add mid: slot=%d err=%v", s, err)
	}
	// Slot 3: an unrelated LIVE row that must never become the redirect target.
	other := NewHeapTuple(xid, InvalidTransactionID, []byte("othr"))
	if s, err := PageAddHeapTuple(page, other); err != nil || s != 3 {
		t.Fatalf("add other: slot=%d err=%v", s, err)
	}
	MustHeader(page).SetPruneXID(uint32(xid))

	result, err := PagePruneOpt(page, oldestXmin)
	if err != nil {
		t.Fatalf("PagePruneOpt: %v", err)
	}
	if len(result.Redirects) != 0 {
		t.Errorf("chain ends at a non-HOT successor: expected no redirect, got %v", result.Redirects)
	}
	// The indexed root becomes LP_DEAD (its index entry still points at it);
	// the dead HEAP_ONLY member has no index entry and becomes LP_UNUSED.
	if len(result.Dead) != 1 || result.Dead[0] != 1 || len(result.Unused) != 1 || result.Unused[0] != 2 {
		t.Errorf("expected Dead=[1] Unused=[2], got %+v", result)
	}
	if got, err := PageGetHeapTuple(page, 3); err != nil || string(got.Data) != "othr" {
		t.Errorf("unrelated live row must survive: data=%q err=%v", got.Data, err)
	}
}

// TestPruneLPDeadLifecycleArms pins the M0145-0008v arms of pagePruneCore: a
// redirect root whose whole chain died becomes LP_DEAD (it used to be left as
// a stale redirect), markUnusedNow turns would-be LP_DEAD items into
// LP_UNUSED, and PageDeadItems lists the LP_DEAD items VACUUM must hand to
// index cleanup.
func TestPruneLPDeadLifecycleArms(t *testing.T) {
	saved := XidCommitted
	XidCommitted = func(TransactionID) bool { return true }
	defer func() { XidCommitted = saved }()
	const deadXID, horizon = TransactionID(5), TransactionID(10)

	build := func(t *testing.T) Page {
		t.Helper()
		p := make(Page, BlockSize)
		if err := InitPage(p); err != nil {
			t.Fatal(err)
		}
		// Slot 1: an indexed root, HOT-updated to slot 2, both dead.
		root := NewHeapTuple(1, deadXID, []byte("root"))
		root.Header.SetHotUpdated()
		root.Header.CTID = ItemPointer{Block: 0, Offset: 2}
		if _, err := PageAddHeapTuple(p, root); err != nil {
			t.Fatal(err)
		}
		tip := NewHeapTuple(deadXID, deadXID, []byte("tip."))
		tip.Header.SetHeapOnly()
		if _, err := PageAddHeapTuple(p, tip); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("dead-redirect-root", func(t *testing.T) {
		p := build(t)
		// Turn the root into a redirect to the (now dead) tip, as an earlier
		// prune would have left it.
		if err := PageSetItemIDRedirect(p, 1, 2); err != nil {
			t.Fatal(err)
		}
		r, _, err := PageVacuumPrune(p, horizon, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Dead) != 1 || r.Dead[0] != 1 || len(r.Unused) != 1 || r.Unused[0] != 2 {
			t.Fatalf("want Dead=[1] Unused=[2], got %+v", r)
		}
		if dead, _ := PageDeadItems(p); len(dead) != 1 || dead[0] != 1 {
			t.Fatalf("PageDeadItems = %v, want [1]", dead)
		}
	})
	t.Run("mark-unused-now", func(t *testing.T) {
		p := build(t)
		r, _, err := PageVacuumPrune(p, horizon, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Dead) != 0 || len(r.Unused) != 2 {
			t.Fatalf("markUnusedNow: want Unused=[1 2] Dead=[], got %+v", r)
		}
		if dead, _ := PageDeadItems(p); len(dead) != 0 {
			t.Fatalf("markUnusedNow left LP_DEAD items %v", dead)
		}
	})
}

// A transaction that waited for a row commits after a younger one. A chain's
// middle can then be dead to all while its root, by its own xmax, is not. The
// chain must stay whole: the root leads to what is left of it.
func TestPagePruneChainWithUnorderedXIDs(t *testing.T) {
	committed := XidCommitted
	defer func() { XidCommitted = committed }()
	XidCommitted = func(xid TransactionID) bool { return xid != 130 }

	const horizon = 110
	for _, tc := range []struct {
		name string
		// xmax of the versions; each one's xmin is the xmax before it.
		xmax      []TransactionID
		redirect  bool // the root is a redirect to the first version
		redirects [][2]uint16
		dead      []uint16
		unused    []uint16
	}{
		{"middle dead", []TransactionID{120, 100, 0}, false, [][2]uint16{{1, 3}}, nil, []uint16{2}},
		{"two dead ones apart", []TransactionID{120, 100, 121, 101, 0}, false, [][2]uint16{{1, 5}}, nil, []uint16{2, 3, 4}},
		{"nothing dead", []TransactionID{120, 121, 0}, false, nil, nil, nil},
		{"all dead", []TransactionID{120, 100}, false, nil, []uint16{1}, []uint16{2}},
		{"open update at the end", []TransactionID{120, 100, 130, 0}, false, [][2]uint16{{1, 3}}, nil, []uint16{2}},
		{"from a redirect", []TransactionID{120, 100, 0}, true, [][2]uint16{{1, 4}}, nil, []uint16{2, 3}},
		{"from a redirect, all dead", []TransactionID{120, 100}, true, nil, []uint16{1}, []uint16{2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := make(Page, BlockSize)
			if err := InitPage(page); err != nil {
				t.Fatal(err)
			}
			slot := uint16(1)
			if tc.redirect {
				if _, err := PageAddHeapTuple(page, NewHeapTuple(1, 2, []byte("x"))); err != nil {
					t.Fatal(err)
				}
				slot = 2
			}
			xmin := TransactionID(1)
			for i, xmax := range tc.xmax {
				tup := NewHeapTuple(xmin, xmax, []byte{byte(i)})
				if i > 0 || tc.redirect {
					tup.Header.SetHeapOnly()
				}
				tup.Header.CTID = ItemPointer{Offset: slot}
				if i+1 < len(tc.xmax) {
					tup.Header.SetHotUpdated()
					tup.Header.CTID.Offset++
				}
				if got, err := PageAddHeapTuple(page, tup); err != nil || got != slot {
					t.Fatalf("slot %d, want %d (%v)", got, slot, err)
				}
				slot++
				xmin = xmax
			}
			if tc.redirect {
				if err := PageSetItemIDRedirect(page, 1, 2); err != nil {
					t.Fatal(err)
				}
			}
			res, _, err := PageVacuumPrune(page, horizon, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.Redirects, tc.redirects) || !slices.Equal(res.Dead, tc.dead) || !slices.Equal(res.Unused, tc.unused) {
				t.Errorf("redirects %v dead %v unused %v, want %v %v %v", res.Redirects, res.Dead, res.Unused, tc.redirects, tc.dead, tc.unused)
			}
		})
	}
}

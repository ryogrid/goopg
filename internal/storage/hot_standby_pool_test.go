package storage

import "testing"

// TestHotStandbyPoolFollowsReplay: replay writes a block's file while a query
// has the page pinned and has set a hint bit on it. The old copy must not be
// flushed over the replayed page, and the pinned slot must get the new
// content. M0146-0161.
func TestHotStandbyPoolFollowsReplay(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	pool, err := NewPool(mgr, PoolConfig{Slots: 8})
	if err != nil {
		t.Fatal(err)
	}
	mgr.OnBlockWritten = func(rel RelFileNode, blk BlockNumber) { pool.InvalidateBlock(BufferTag{Rel: rel, Block: blk}) }
	rel := RelFileNode{DBOid: 1, RelOid: 20000, Fork: MainFork}
	if err := mgr.CreateFile(rel); err != nil {
		t.Fatal(err)
	}
	old, replayed := make(Page, BlockSize), make(Page, BlockSize)
	for _, p := range []Page{old, replayed} {
		if err := InitPage(p); err != nil {
			t.Fatal(err)
		}
	}
	replayed[BlockSize-1] = 7
	if _, err := mgr.Extend(rel, old); err != nil {
		t.Fatal(err)
	}
	pool.SetHotStandby(true)

	s, err := pool.Pin(BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	pool.MarkDirtyHint(s)
	if err := mgr.WriteBlock(rel, 0, replayed); err != nil {
		t.Fatal(err)
	}
	pool.RefreshStaleBlocks()
	if got := s.Page()[BlockSize-1]; got != 7 {
		t.Errorf("pinned page has %d, want the replayed 7", got)
	}
	pool.Unpin(s)
	pool.WriteDirtyPages(8)
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	onDisk := make(Page, BlockSize)
	if err := mgr.ReadBlock(rel, 0, onDisk); err != nil || onDisk[BlockSize-1] != 7 {
		t.Errorf("file has %d (err %v), want the replayed 7", onDisk[BlockSize-1], err)
	}

	pool.SetHotStandby(false)
	s, err = pool.Pin(BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatal(err)
	}
	pool.MarkDirtyHint(s)
	if !stateDirty(s.state.Load()) {
		t.Error("after promotion a hint bit must dirty the page again")
	}
	pool.Unpin(s)
}

// TestHotStandbyPoolDropsTruncatedPages: a page that was read before replay cut
// its block off must not be served once the block exists again.
func TestHotStandbyPoolDropsTruncatedPages(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	pool, err := NewPool(mgr, PoolConfig{Slots: 8})
	if err != nil {
		t.Fatal(err)
	}
	mgr.OnForkTruncated = pool.ReplayTruncated
	pool.SetHotStandby(true)
	rel := RelFileNode{DBOid: 1, RelOid: 20000, Fork: MainFork}
	if err := mgr.CreateFile(rel); err != nil {
		t.Fatal(err)
	}
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	read := func(blk BlockNumber) byte {
		t.Helper()
		s, err := pool.Pin(BufferTag{Rel: rel, Block: blk})
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Unpin(s)
		return s.Page()[BlockSize-1]
	}
	page[BlockSize-1] = 1
	if _, err := mgr.ExtendBatch(rel, page, 2); err != nil {
		t.Fatal(err)
	}
	read(0)
	read(1)
	if err := mgr.TruncateRelationTo(rel, 1); err != nil {
		t.Fatal(err)
	}
	page[BlockSize-1] = 2
	if _, err := mgr.Extend(rel, page); err != nil {
		t.Fatal(err)
	}
	if a, b := read(0), read(1); a != 1 || b != 2 {
		t.Errorf("the pages are %d and %d, want 1 and 2", a, b)
	}
}

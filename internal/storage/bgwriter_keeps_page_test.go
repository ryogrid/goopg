package storage

import "testing"

// TestBackgroundWriteKeepsPage: a page the pool writes out of its own slot
// (the background writer, a flush) stays in the pool. Manager.OnBlockWritten,
// which throws out a cached copy a write behind the pool's back made stale,
// used to fire for the pool's own writes too and evicted every page the
// background writer cleaned. M0150-0143.
func TestBackgroundWriteKeepsPage(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	pool, err := NewPool(mgr, PoolConfig{Slots: 8})
	if err != nil {
		t.Fatal(err)
	}
	notified := 0
	mgr.OnBlockWritten = func(rel RelFileNode, blk BlockNumber) {
		notified++
		pool.InvalidateBlock(BufferTag{Rel: rel, Block: blk})
	}
	rel := RelFileNode{DBOid: 1, RelOid: 20001, Fork: MainFork}
	if err := mgr.CreateFile(rel); err != nil {
		t.Fatal(err)
	}
	page := make(Page, BlockSize)
	if err := InitPage(page); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Extend(rel, page); err != nil {
		t.Fatal(err)
	}
	tag := BufferTag{Rel: rel, Block: 0}
	s, err := pool.Pin(tag)
	if err != nil {
		t.Fatal(err)
	}
	s.Lock()
	s.Page()[BlockSize-1] = 9
	pool.MarkDirty(s)
	s.Unlock()
	pool.Unpin(s)

	pool.WriteDirtyPages(8)
	if notified != 0 {
		t.Errorf("OnBlockWritten fired %d times for the pool's own write", notified)
	}
	if idx, _ := pool.bm.Lookup(tag); idx < 0 {
		t.Error("the page written by the background writer left the pool")
	}
	onDisk := make(Page, BlockSize)
	if err := mgr.ReadBlock(rel, 0, onDisk); err != nil || onDisk[BlockSize-1] != 9 {
		t.Errorf("file has %d (err %v), want the written 9", onDisk[BlockSize-1], err)
	}
	// A write behind the pool's back still notifies.
	if err := mgr.WriteBlock(rel, 0, onDisk); err != nil || notified != 1 {
		t.Errorf("WriteBlock notified %d times (err %v), want 1", notified, err)
	}
}

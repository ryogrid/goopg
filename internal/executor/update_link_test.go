package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// The link to the new version is on disk also if the old version's page was
// written before.
func TestUpdateLinkSurvivesEviction(t *testing.T) {
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	rel := storage.RelFileNode{DBOid: 1, RelOid: 20000, Fork: storage.MainFork}
	s, blk, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	s.Lock()
	if err := storage.InitPage(s.Page()); err != nil {
		t.Fatal(err)
	}
	slot, err := storage.PageAddHeapTuple(s.Page(), storage.HeapTuple{Header: storage.HeapTupleHeader{Xmin: 10}, Data: []byte("row")})
	if err != nil {
		t.Fatal(err)
	}
	pool.MarkDirty(s)
	s.Unlock()
	pool.Unpin(s)
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}

	next := storage.ItemPointer{Block: 7, Offset: 3}
	if err := stampOldCtid(&Context{Pool: pool}, rel, blk, slot, next); err != nil {
		t.Fatal(err)
	}
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	pool.InvalidateBlock(storage.BufferTag{Rel: rel, Block: blk})
	if s, err = pool.Pin(storage.BufferTag{Rel: rel, Block: blk}); err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(s)
	tup, err := storage.PageGetHeapTuple(s.Page(), slot)
	if err != nil {
		t.Fatal(err)
	}
	if tup.Header.CTID != next {
		t.Fatalf("ctid %v, want %v", tup.Header.CTID, next)
	}
}

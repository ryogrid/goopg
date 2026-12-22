package storage

import (
	"testing"
	"time"
)

// A page of a dropped relation that is still pinned must not be written: its
// block is gone and every checkpoint would fail.
func TestDropRelBuffersPinnedPage(t *testing.T) {
	defer func(d time.Duration) { invalidateWaitLimit = d }(invalidateWaitLimit)
	invalidateWaitLimit = 10 * time.Millisecond

	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	pool, err := NewPool(mgr, PoolConfig{Slots: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	rel := RelFileNode{DBOid: 5, RelOid: 20000}
	slot, _, err := pool.PinNew(rel)
	if err != nil {
		t.Fatal(err)
	}
	pool.MarkDirty(slot)
	pool.DropRelBuffers(rel)
	if err := mgr.DropRelation(rel); err != nil {
		t.Fatal(err)
	}
	if err := pool.FlushAll(); err != nil {
		t.Errorf("flush after the drop: %v", err)
	}
	pool.Unpin(slot)
}

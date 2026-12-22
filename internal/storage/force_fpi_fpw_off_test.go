package storage

import "testing"

// TestMarkDirtyForceFPIIgnoresFullPageWrites pins M0149-0029e: a forced page
// image is the WAL record of the change (the catalog btree / catalog heap
// writers log their edits this way), so it is written even with
// full_page_writes = off — PG's REGBUF_FORCE_IMAGE takes the image whatever
// doPageWrites is (XLogRecordAssemble). Gated on the GUC, a goopg primary
// with full_page_writes = off logged nothing for its pg_proc index inserts
// and a PG standby never found the CREATE EXTENSION's function.
func TestMarkDirtyForceFPIIgnoresFullPageWrites(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()

	var images int
	var nextLSN LSN = 100
	pool, err := NewPool(mgr, PoolConfig{
		Slots: 4,
		LogPageImage: func(_ RelFileNode, _ BlockNumber, _ Page) (LSN, error) {
			images++
			nextLSN++
			return nextLSN, nil
		},
		FullPageWrites: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	s, _, err := pool.PinNew(RelFileNode{DBOid: 16384, RelOid: 2691, Fork: MainFork})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(s)
	if err := InitPage(s.Page()); err != nil {
		t.Fatal(err)
	}
	pool.MarkDirtyForceFPI(s)
	if images != 1 {
		t.Fatalf("full_page_writes=off: forced images logged = %d, want 1", images)
	}
	if got := MustHeader(s.Page()).LSN(); got != nextLSN {
		t.Fatalf("pd_lsn = %v, want the image's LSN %v", got, nextLSN)
	}
	// A second change to the same page is logged too (no first-touch
	// suppression for a forced image).
	pool.MarkDirtyForceFPI(s)
	if images != 2 {
		t.Fatalf("second forced image: logged = %d, want 2", images)
	}
}

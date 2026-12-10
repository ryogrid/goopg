package storage

import "testing"

// TestMarkDirtyWillInitRecordNeverSubstitutesAnImage: after a checkpoint the
// first change to a page normally takes a full-page image, and
// MarkDirtyChangeRecord writes that image INSTEAD of the change record. A
// will-init record (REGBUF_WILL_INIT ⇒ REGBUF_NO_IMAGE, e.g. XLOG_SEQ_LOG)
// rebuilds the page by itself, so PG never images it: the record must be
// written, or a standby never replays it (the 001 nightly lost a streamed
// sequence's nextval this way). M-NIGHTLY AI-20261211-003156-001.
func TestMarkDirtyWillInitRecordNeverSubstitutesAnImage(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	var nextLSN LSN = 100
	images, records := 0, 0
	pool, err := NewPool(mgr, PoolConfig{
		Slots: 2,
		LogPageImage: func(_ RelFileNode, _ BlockNumber, _ Page) (LSN, error) {
			images++
			nextLSN++
			return nextLSN, nil
		},
		FullPageWrites: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, _, err := pool.PinNew(RelFileNode{DBOid: 16384, RelOid: 602, Fork: MainFork})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Unpin(s)
	emit := func() (LSN, error) {
		records++
		nextLSN++
		return nextLSN, nil
	}

	// A new checkpoint's redo pointer: the next change needs an image.
	pool.PublishRedoRecPtr(uint64(nextLSN) + 1)
	nextLSN += 10
	s.Lock()
	if err := pool.MarkDirtyWillInitRecord(s, emit); err != nil {
		t.Fatal(err)
	}
	s.Unlock()
	if images != 0 || records != 1 {
		t.Fatalf("will-init record after a checkpoint: %d images, %d records; want 0 images, 1 record", images, records)
	}
	if got := MustHeader(s.Page()).LSN(); got != nextLSN {
		t.Fatalf("page LSN %d, want the record's %d", got, nextLSN)
	}

	// The record is the page's image watermark: an ordinary change record
	// right after it needs no image.
	s.Lock()
	if err := pool.MarkDirtyChangeRecord(s, emit); err != nil {
		t.Fatal(err)
	}
	s.Unlock()
	if images != 0 || records != 2 {
		t.Fatalf("change record after the will-init record: %d images, %d records; want 0, 2", images, records)
	}

	// Contrast: after the next checkpoint MarkDirtyChangeRecord takes the
	// image and skips the record.
	pool.PublishRedoRecPtr(uint64(nextLSN) + 1)
	nextLSN += 10
	s.Lock()
	if err := pool.MarkDirtyChangeRecord(s, emit); err != nil {
		t.Fatal(err)
	}
	s.Unlock()
	if images != 1 || records != 2 {
		t.Fatalf("change record after a checkpoint: %d images, %d records; want 1, 2", images, records)
	}
}

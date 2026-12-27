package transam

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/storage"
)

// TestPinSnapshotAtCommitFence: while writers commit concurrently, a snapshot
// pinned at the commit fence sees exactly the transactions whose commit
// record ends at or before the returned position (M0149-0069a1). The hook
// stands in for the WAL: it appends a record, then sleeps before the slot is
// cleared, which is the window in which a plain snapshot and a plain WAL
// position disagree.
func TestPinSnapshotAtCommitFence(t *testing.T) {
	m := NewManager()
	var wal atomic.Uint64
	var ends sync.Map // xid -> end of its commit record
	m.SetXactMarkerLogger(func(xid storage.TransactionID, kind XactMarker, _ bool) error {
		if kind == XactCommit {
			ends.Store(xid, wal.Add(1))
			time.Sleep(50 * time.Microsecond)
		}
		return nil
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx, err := m.Begin(IsolationReadCommitted)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := m.AssignXID(tx); err != nil {
					t.Error(err)
					return
				}
				if err := m.Commit(tx); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}

	for i := 0; i < 200; i++ {
		tx, err := m.Begin(IsolationRepeatableRead)
		if err != nil {
			t.Fatal(err)
		}
		p, err := m.PinSnapshotAtCommitFence(context.Background(), tx, wal.Load)
		if err != nil {
			t.Fatal(err)
		}
		if !m.HasSnapshot(tx) {
			t.Fatal("HasSnapshot = false after the fence pinned one")
		}
		if _, err := m.PinSnapshotAtCommitFence(context.Background(), tx, wal.Load); err == nil {
			t.Fatal("a second pin succeeded; want the already-has-a-snapshot error")
		}
		snap, err := m.SnapshotFor(tx)
		if err != nil {
			t.Fatal(err)
		}
		ends.Range(func(k, v any) bool {
			xid, end := k.(storage.TransactionID), v.(uint64)
			if got, want := snap.SeesCommittedXID(xid), end <= p; got != want {
				t.Errorf("iteration %d: xid %d (commit end %d, fence %d): visible=%v, want %v", i, xid, end, p, got, want)
				return false
			}
			return true
		})
		if err := m.Commit(tx); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			break
		}
	}
	close(stop)
	wg.Wait()
}

// TestPinSnapshotAtCommitFenceRequiresRepeatableRead: only a REPEATABLE READ
// transaction can import the slot snapshot.
func TestPinSnapshotAtCommitFenceRequiresRepeatableRead(t *testing.T) {
	m := NewManager()
	tx, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.PinSnapshotAtCommitFence(context.Background(), tx, func() uint64 { return 0 }); err == nil {
		t.Fatal("READ COMMITTED transaction got a fence snapshot")
	}
	_ = m.Commit(tx)
}

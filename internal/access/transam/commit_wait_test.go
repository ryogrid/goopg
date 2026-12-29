package transam

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/storage"
)

// newWaitManager's commits have a record to wait for.
func newWaitManager() *Manager {
	m := NewManager()
	m.SetXactMarkerLogger(func(xid storage.TransactionID, _ XactMarker, _ bool) error {
		if w := m.CommitWaitOf(xid); w != nil {
			w.EndLSN = 1
		}
		return nil
	})
	return m
}

// TestSerializableCommitDuringSyncRepWait: a transaction that has passed its
// check and waits for the standbys can no longer be the victim of a cycle, so
// the other one must fail. P17-150.
func TestSerializableCommitDuringSyncRepWait(t *testing.T) {
	m := newWaitManager()
	t1 := beginAndAssign(t, m)
	t2 := beginAndAssign(t, m)
	xTag := TupleLockTag(7, 100, 0, 1)
	yTag := TupleLockTag(7, 101, 0, 1)
	m.AcquirePredicateLock(t1.Handle, xTag)
	m.AcquirePredicateLock(t2.Handle, yTag)
	m.CheckForSerializableConflictIn(t1.Handle, yTag)

	var err2 error
	wait := &CommitWait{Wait: func(uint64) {
		m.CheckForSerializableConflictIn(t2.Handle, xTag)
		if err2 = m.Commit(t2); err2 != nil {
			_ = m.Rollback(t2)
		}
	}}
	if err := m.FinishWith(t1, XactCommit, true, wait); err != nil {
		t.Fatalf("T1: %v", err)
	}
	if !IsSerializationFailure(err2) {
		t.Fatalf("T2 committed a write skew during T1's wait: %v", err2)
	}
}

// TestPinSnapshotAtCommitFenceCancel: a commit that waits for an absent
// standby has no end, so the fence must be cancelable.
func TestPinSnapshotAtCommitFenceCancel(t *testing.T) {
	m := newWaitManager()
	rr, err := m.Begin(IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if w.XID, err = m.AssignXID(w); err != nil {
		t.Fatal(err)
	}
	waiting, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- m.FinishWith(w, XactCommit, true, &CommitWait{Wait: func(uint64) { close(waiting); <-release }})
	}()
	<-waiting
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.PinSnapshotAtCommitFence(ctx, rr, func() uint64 { return 1 }); err != context.DeadlineExceeded {
		t.Fatalf("fence: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := m.PinSnapshotAtCommitFence(context.Background(), rr, func() uint64 { return 1 }); err != nil {
		t.Fatal(err)
	}
}

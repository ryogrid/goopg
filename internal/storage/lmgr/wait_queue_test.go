package lmgr

import (
	"context"
	"testing"
	"time"
)

func awaitQueueLen(t *testing.T, lm *LockManager, tag LockTag, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); len(lm.Waiters(tag)) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d waiters, want %d", len(lm.Waiters(tag)), n)
		}
	}
}

// A request that conflicts with neither the holders nor the waiters is granted
// (LockAcquireExtended looks at waitMask).
func TestNewcomerPassesCompatibleWaiter(t *testing.T) {
	lm, tag := New(), LockTag{DB: 5, Rel: 16384}
	if err := lm.TryAcquire(1, tag, ShareLock); err != nil {
		t.Fatal(err)
	}
	go func() { _ = lm.Acquire(context.Background(), 2, tag, RowExclusiveLock) }()
	awaitQueueLen(t, lm, tag, 1)
	if err := lm.TryAcquire(3, tag, AccessShareLock); err != nil {
		t.Errorf("AccessShareLock behind a waiter for RowExclusiveLock: %v", err)
	}
	if err := lm.TryAcquire(4, tag, ShareLock); err == nil {
		t.Error("ShareLock was granted before the waiter it conflicts with")
	}
	lm.ReleaseAll(1)
}

// Who waits behind a request gets the lock when that is given up
// (RemoveFromWaitQueue), and when a waiter before it must go on waiting but does
// not conflict (ProcLockWakeup).
func TestWaitersBehindAbandonedRequest(t *testing.T) {
	lm, tag := New(), LockTag{DB: 5, Rel: 16384}
	if err := lm.TryAcquire(1, tag, AccessShareLock); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = lm.Acquire(ctx, 2, tag, AccessExclusiveLock) }()
	awaitQueueLen(t, lm, tag, 1)
	got := make(chan error, 1)
	go func() { got <- lm.Acquire(context.Background(), 3, tag, AccessShareLock) }()
	awaitQueueLen(t, lm, tag, 2)
	cancel()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reader still waits after the request before it was cancelled")
	}
}

func TestWakeupPassesWaitingRequest(t *testing.T) {
	lm, tag := New(), LockTag{DB: 5, Rel: 16384}
	for b, m := range map[BackendID]Mode{1: ShareLock, 2: AccessExclusiveLock} {
		lm.GrantRecovered(b, tag, m)
	}
	go func() { _ = lm.Acquire(context.Background(), 3, tag, RowExclusiveLock) }()
	awaitQueueLen(t, lm, tag, 1)
	got := make(chan error, 1)
	go func() { got <- lm.Acquire(context.Background(), 4, tag, AccessShareLock) }()
	awaitQueueLen(t, lm, tag, 2)
	lm.ReleaseAll(2) // the ShareLock stays, and keeps the first waiter
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader waits for a waiter that it does not conflict with")
	}
	lm.ReleaseAll(1)
}

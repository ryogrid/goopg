package lmgr

import (
	"context"
	"testing"
	"time"
)

// A strong request waits for a weak lock held in fast-path slots, newcomers
// queue behind it, and both deadlock detection and Holders see the holding.
func TestFastPathHoldingBlocksStrongLock(t *testing.T) {
	lm := New()
	fp := lm.NewFastPathLocks()
	defer fp.Close()
	other := lm.NewFastPathLocks()
	defer other.Close()
	tag := LockTag{DB: 5, Rel: 16384}

	if !fp.Acquire(1, tag, RowExclusiveLock) {
		t.Fatal("the fast path refused a weak lock without a strong one")
	}
	if got := lm.Holders(tag)[1]; got != bit(RowExclusiveLock) {
		t.Fatalf("Holders = %v", got)
	}
	if err := lm.TryAcquire(2, tag, AccessExclusiveLock); err != ErrLockNotAvailable {
		t.Fatalf("TryAcquire over a fast-path holding: %v", err)
	}
	epoch := lm.ExclusiveEpoch()
	done := make(chan error, 1)
	go func() { done <- lm.AcquireWithTimeout(context.Background(), 2, tag, AccessExclusiveLock, 0) }()
	for len(lm.Waiters(tag)) == 0 {
		time.Sleep(time.Millisecond)
	}
	if other.Acquire(3, tag, AccessShareLock) {
		t.Fatal("a weak lock took the fast path past a waiting strong request")
	}
	fp.Release()
	lm.ReleaseAll(1)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if other.Acquire(3, tag, AccessShareLock) {
		t.Fatal("a weak lock took the fast path past a strong holder")
	}
	if lm.ExclusiveEpoch() == epoch {
		t.Fatal("granting AccessExclusiveLock did not move the epoch")
	}
	epoch = lm.ExclusiveEpoch()
	lm.ReleaseAll(2)
	if lm.ExclusiveEpoch() == epoch {
		t.Fatal("releasing AccessExclusiveLock did not move the epoch")
	}
	if !other.Acquire(3, tag, AccessShareLock) {
		t.Fatal("the fast path stayed closed after the strong lock went")
	}
}

// Two backends that hold weak locks in their slots and want strong ones on
// each other's relation are a deadlock.
func TestFastPathHoldingDeadlock(t *testing.T) {
	lm := New()
	a, b := LockTag{DB: 5, Rel: 1}, LockTag{DB: 5, Rel: 2}
	f1, f2 := lm.NewFastPathLocks(), lm.NewFastPathLocks()
	f1.Acquire(1, a, AccessShareLock)
	f2.Acquire(2, b, AccessShareLock)
	errs := make(chan error, 2)
	want := func(be BackendID, tag LockTag) {
		err := lm.AcquireWithTimeout(context.Background(), be, tag, AccessExclusiveLock, 20*time.Millisecond)
		if err != nil {
			lm.ReleaseAll(be)
		}
		errs <- err
	}
	go want(1, b)
	go want(2, a)
	e1, e2 := <-errs, <-errs
	if (e1 == ErrDeadlockDetected) == (e2 == ErrDeadlockDetected) {
		t.Fatalf("want one deadlock victim, got %v and %v", e1, e2)
	}
}

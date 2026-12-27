package executor

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestAdvisoryDeadlockDetected pins DeadLockCheck for advisory locks: two
// sessions each holding one key and waiting for the other's. The waiter whose
// deadlock_timeout fires reports 40P01 with DeadLockReport's DETAIL; the other
// keeps waiting and gets the lock once the victim releases. pgbench 001's
// "deadlock with retrying" case builds exactly this cycle. M0095-0004i11.
func TestAdvisoryDeadlockDetected(t *testing.T) {
	m := newAdvisoryManager()
	a, b := new(int), new(int)
	RegisterAdvisorySessionPID(a, 5101)
	defer UnregisterAdvisorySessionPID(a)
	RegisterAdvisorySessionPID(b, 5102)
	defer UnregisterAdvisorySessionPID(b)
	as, bs := advisoryPointerID(a), advisoryPointerID(b)
	k1, k2 := bigintToKey(5, 1), bigintToKey(5, 2)
	bg := context.Background()
	if err := m.acquire(bg, k1, as, false, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.acquire(bg, k2, bs, false, false, 0); err != nil {
		t.Fatal(err)
	}

	// A waits for k2 with no deadlock check of its own.
	aDone := make(chan error, 1)
	go func() { aDone <- m.acquire(bg, k2, as, false, false, 0) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if len(m.locks.Waiters(k2.tag())) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("A never started waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// B waits for k1, closing the cycle; its deadlock_timeout fires.
	err := m.acquire(bg, k1, bs, false, false, 20*time.Millisecond)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "40P01" || ee.Message != "deadlock detected" {
		t.Fatalf("B: err = %v, want 40P01 deadlock detected", err)
	}
	wantDetail := "Process 5102 waits for ExclusiveLock on advisory lock [5,0,1,1]; blocked by process 5101.\n" +
		"Process 5101 waits for ExclusiveLock on advisory lock [5,0,2,1]; blocked by process 5102."
	if ee.Detail != wantDetail {
		t.Errorf("DETAIL =\n%s\nwant\n%s", ee.Detail, wantDetail)
	}
	if !strings.Contains(ee.Hint, "server log") {
		t.Errorf("HINT = %q", ee.Hint)
	}
	if n := len(m.locks.Waiters(k1.tag())); n != 0 {
		t.Errorf("victim still registered: waiters(k1)=%d", n)
	}
	// Its own lock is the session's, and stays (LockErrorCleanup).
	if got := m.locks.Holders(k2.tag())[m.ownerID(bs)]; got == 0 {
		t.Error("the victim lost its session-level lock")
	}

	// The victim's release lets A through.
	m.releaseAll(bs)
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("A: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("A still blocked after the victim released k2")
	}

	// No cycle: a plain wait passes its deadlock check and keeps waiting.
	cDone := make(chan error, 1)
	go func() { cDone <- m.acquire(bg, k1, bs, false, false, 10*time.Millisecond) }()
	time.Sleep(60 * time.Millisecond)
	select {
	case err := <-cDone:
		t.Fatalf("waiter without a cycle returned early: %v", err)
	default:
	}
	m.releaseAll(as)
	if err := <-cDone; err != nil {
		t.Fatalf("waiter without a cycle: %v", err)
	}
}

// Sessions share a ShareLock; one that waits for ExclusiveLock comes before those
// that ask for ShareLock later.
func TestAdvisorySharedLock(t *testing.T) {
	m := newAdvisoryManager()
	key, bg := bigintToKey(5, 1), context.Background()
	const a, b, c = uintptr(1), uintptr(2), uintptr(3)
	if !m.tryAcquire(key, a, false, true) || !m.tryAcquire(key, b, true, true) {
		t.Fatal("two sessions do not share the lock")
	}
	if m.tryAcquire(key, c, false, false) {
		t.Fatal("ExclusiveLock beside ShareLock")
	}
	done := make(chan error, 1)
	go func() { done <- m.acquire(bg, key, c, false, false, 0) }()
	for len(m.locks.Waiters(key.tag())) == 0 {
		time.Sleep(time.Millisecond)
	}
	if m.tryAcquire(key, 4, false, true) {
		t.Fatal("ShareLock past a waiter for ExclusiveLock")
	}
	m.releaseAll(a)
	select {
	case <-done:
		t.Fatal("got ExclusiveLock while b has ShareLock")
	case <-time.After(20 * time.Millisecond):
	}
	m.releaseAllXact(b)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	m.releaseAll(c)
	if len(m.sessions) != 0 || len(m.pids) != 0 || len(m.locks.AllLocks()) != 0 {
		t.Errorf("left: %v %v %v", m.sessions, m.pids, m.locks.AllLocks())
	}
}

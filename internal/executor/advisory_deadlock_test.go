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
	m := &advisoryManager{
		held:      make(map[advisoryKey]advisoryHold),
		waiters:   make(map[advisoryKey][]*advisoryWaiter),
		bySession: make(map[uintptr]*advisorySessionHolds),
		waitingOn: make(map[uintptr]advisoryWait),
	}
	a, b := new(int), new(int)
	RegisterAdvisorySessionPID(a, 5101)
	defer UnregisterAdvisorySessionPID(a)
	RegisterAdvisorySessionPID(b, 5102)
	defer UnregisterAdvisorySessionPID(b)
	as, bs := advisoryPointerID(a), advisoryPointerID(b)
	k1, k2 := bigintToKey(1), bigintToKey(2)
	bg := context.Background()
	if err := m.acquire(bg, k1, as, false, false, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.acquire(bg, k2, bs, false, false, false, 0); err != nil {
		t.Fatal(err)
	}

	// A waits for k2 with no deadlock check of its own.
	aDone := make(chan error, 1)
	go func() { aDone <- m.acquire(bg, k2, as, false, false, false, 0) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		_, waiting := m.waitingOn[as]
		m.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("A never started waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// B waits for k1, closing the cycle; its deadlock_timeout fires.
	err := m.acquire(bg, k1, bs, false, false, false, 20*time.Millisecond)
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
	m.mu.Lock()
	_, bWaiting := m.waitingOn[bs]
	nWaiters := len(m.waiters[k1])
	m.mu.Unlock()
	if bWaiting || nWaiters != 0 {
		t.Errorf("victim still registered: waitingOn=%v waiters(k1)=%d", bWaiting, nWaiters)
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
	go func() { cDone <- m.acquire(bg, k1, bs, false, false, false, 10*time.Millisecond) }()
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

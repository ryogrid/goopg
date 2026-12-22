package executor

import (
	"context"
	"testing"
	"time"
)

// TestAdvisoryPgLockRowsListWaiters pins pg_lock_status for advisory locks:
// the holder is listed granted and every waiter is listed with granted = f,
// each with its session's backend pid. pgbench 001's retry scripts poll
// pg_locks for the waiter. M0095-0004i9.
func TestAdvisoryPgLockRowsListWaiters(t *testing.T) {
	m := &advisoryManager{
		held:      make(map[advisoryKey]advisoryHold),
		waiters:   make(map[advisoryKey][]*advisoryWaiter),
		bySession: make(map[uintptr]*advisorySessionHolds),
	}
	holder, waiter := new(int), new(int)
	RegisterAdvisorySessionPID(holder, 4101)
	defer UnregisterAdvisorySessionPID(holder)
	RegisterAdvisorySessionPID(waiter, 4102)
	defer UnregisterAdvisorySessionPID(waiter)
	hs, ws := advisoryPointerID(holder), advisoryPointerID(waiter)

	key := bigintToKey(1)
	if err := m.acquire(context.Background(), key, hs, false, false, false, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.acquire(ctx, key, ws, false, true, false, 0) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		n := len(m.waiters[key])
		m.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter never registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	rows := m.PgLockRows()
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(rows), rows)
	}
	byGranted := map[string][]string{}
	for _, r := range rows {
		byGranted[r[13]] = r
	}
	if r := byGranted["t"]; r == nil || r[7] != "0" || r[8] != "1" || r[9] != "1" || r[11] != "4101" || r[12] != "ExclusiveLock" {
		t.Errorf("holder row = %v", r)
	}
	if r := byGranted["f"]; r == nil || r[8] != "1" || r[9] != "1" || r[11] != "4102" || r[12] != "ShareLock" {
		t.Errorf("waiter row = %v", r)
	}

	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled waiter acquired the lock")
	}
	if rows := m.PgLockRows(); len(rows) != 1 || rows[0][13] != "t" {
		t.Errorf("after cancel: rows = %v, want only the holder", rows)
	}
}

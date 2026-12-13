package executor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/storage/lmgr"
)

// TestStandbyLockConflictCancelsHolder: replaying a primary transaction's
// AccessExclusiveLock waits for a standby session holding a lock on the
// relation until the standby limit time, then cancels that session
// (ResolveRecoveryConflictWithLock); the lock is the replayed xid's until
// its commit releases the tree (StandbyReleaseLockTree). M0149-0031a.
func TestStandbyLockConflictCancelsHolder(t *testing.T) {
	const db, rel, xid, sub = 4242001, 4242002, 4242003, 4242004
	session := lmgr.BackendID(4242005)
	tag := lmgr.LockTag{DB: db, Rel: rel}
	if err := tableLockMgr.Acquire(context.Background(), session, tag, lmgr.AccessShareLock); err != nil {
		t.Fatal(err)
	}
	RegisterLockBackendPID(session, 777001)
	defer UnregisterLockBackendPID(session)
	defer tableLockMgr.ReleaseAll(session)

	var cancelled atomic.Uint32
	start := time.Now()
	StandbyAcquireAccessExclusiveLock(context.Background(), xid, db, rel, start.Add(30*time.Millisecond), func(pid uint32) {
		// The cancelled backend's teardown releases its locks.
		if cancelled.CompareAndSwap(0, pid) {
			go tableLockMgr.ReleaseAll(session)
		}
	})
	if got := cancelled.Load(); got != 777001 {
		t.Fatalf("cancelled pid = %d, want 777001", got)
	}
	if waited := time.Since(start); waited < 30*time.Millisecond {
		t.Fatalf("replay cancelled the holder after %v, before max_standby_streaming_delay", waited)
	}
	holders := tableLockMgr.Holders(tag)
	if holders[standbyLockBackend(xid)]&(1<<lmgr.AccessExclusiveLock) == 0 {
		t.Fatalf("replayed xid does not hold AccessExclusiveLock: holders %v", holders)
	}
	// A replayed lock of a subtransaction goes with its top-level commit.
	StandbyAcquireAccessExclusiveLock(context.Background(), sub, db, rel+1, time.Time{}, nil)
	StandbyReleaseLockTree(xid, []uint32{sub})
	if h := tableLockMgr.Holders(tag); len(h) != 0 {
		t.Fatalf("lock still held after the replayed commit: %v", h)
	}
	if h := tableLockMgr.Holders(lmgr.LockTag{DB: db, Rel: rel + 1}); len(h) != 0 {
		t.Fatalf("subtransaction lock still held after the replayed commit: %v", h)
	}
}

// TestStandbyReleaseAllLocks: the end of recovery drops every replayed lock.
func TestStandbyReleaseAllLocks(t *testing.T) {
	const db, rel, xid = 4242101, 4242102, 4242103
	StandbyAcquireAccessExclusiveLock(context.Background(), xid, db, rel, time.Time{}, nil)
	if h := tableLockMgr.Holders(lmgr.LockTag{DB: db, Rel: rel}); len(h) != 1 {
		t.Fatalf("holders %v, want the replayed xid", h)
	}
	StandbyReleaseAllLocks()
	if h := tableLockMgr.Holders(lmgr.LockTag{DB: db, Rel: rel}); len(h) != 0 {
		t.Fatalf("lock still held after StandbyReleaseAllLocks: %v", h)
	}
}

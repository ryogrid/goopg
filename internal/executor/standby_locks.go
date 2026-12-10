package executor

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Hot-standby relation locks (standby.c), M0149-0031a.
//
// A standby replays a primary transaction's AccessExclusiveLocks
// (XLOG_STANDBY_LOCK) into its own lock table, so a standby session holding
// a conflicting lock on the relation blocks replay — the recovery conflict
// ResolveRecoveryConflictWithLock resolves by cancelling the session once
// max_standby_streaming_delay has passed. PG takes every recovery lock in
// the startup process and remembers them per xid (RecoveryLockHash); goopg
// gives each replayed xid its own lock identity in tableLockMgr, the table
// standby sessions lock relations in, so releasing a transaction's locks is
// ReleaseAll of that identity.

// standbyLockBackendBase marks the lock identities replayed transactions
// hold; a session's identities are allocated upward from 1.
const standbyLockBackendBase lmgr.BackendID = 1 << 31

func standbyLockBackend(xid uint32) lmgr.BackendID {
	return standbyLockBackendBase | lmgr.BackendID(xid&^uint32(standbyLockBackendBase))
}

var (
	standbyLocksMu sync.Mutex
	// standbyLockXids is RecoveryLockXidHash: the replayed transactions
	// holding recovery locks.
	standbyLockXids = map[uint32]struct{}{}
)

// standbyResolveRetry is how long the startup process waits for cancelled
// lock holders to go before signalling them again.
const standbyResolveRetry = 10 * time.Millisecond

// StandbyAcquireAccessExclusiveLock is standby.c's
// StandbyAcquireAccessExclusiveLock: replay takes an AccessExclusiveLock on
// relation (dbOid, relOid) for xid. While a standby session holds a
// conflicting lock, replay waits until limit (GetStandbyLimitTime; the zero
// time waits forever) and then cancels every conflicting holder through
// cancel (ResolveRecoveryConflictWithLock → ResolveRecoveryConflictWithVirtualXIDs
// with PROCSIG_RECOVERY_CONFLICT_LOCK), re-signalling until the lock is
// granted. It returns early only when ctx ends (replay shutting down).
func StandbyAcquireAccessExclusiveLock(ctx context.Context, xid, dbOid, relOid uint32, limit time.Time, cancel func(pid uint32)) {
	if xid == 0 || relOid == 0 {
		return
	}
	b := standbyLockBackend(xid)
	tag := lmgr.LockTag{DB: lockTagDBOid(dbOid, relOid), Rel: relOid}
	standbyLocksMu.Lock()
	standbyLockXids[xid] = struct{}{}
	standbyLocksMu.Unlock()
	for {
		waitCtx, done := ctx, context.CancelFunc(func() {})
		if !limit.IsZero() {
			deadline := limit
			if now := time.Now(); !now.Before(limit) {
				// We're already behind, so clear a path as quickly as
				// possible.
				cancelLockConflicts(tag, b, cancel)
				deadline = now.Add(standbyResolveRetry)
			}
			waitCtx, done = context.WithDeadline(ctx, deadline)
		}
		err := tableLockMgr.AcquireWithTimeout(waitCtx, b, tag, lmgr.AccessExclusiveLock, 0)
		done()
		if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return
		}
	}
}

// cancelLockConflicts is GetLockConflicts + the signal half of
// ResolveRecoveryConflictWithVirtualXIDs: every standby session holding a
// lock on tag (all modes conflict with AccessExclusiveLock) is cancelled.
func cancelLockConflicts(tag lmgr.LockTag, self lmgr.BackendID, cancel func(pid uint32)) {
	if cancel == nil {
		return
	}
	for holder := range tableLockMgr.Holders(tag) {
		if holder == self || holder&standbyLockBackendBase != 0 {
			continue
		}
		pid, err := strconv.ParseUint(lookupLockBackendPID(holder), 10, 32)
		if err != nil {
			continue
		}
		cancel(uint32(pid))
	}
}

// StandbyReleaseLockTree is standby.c's StandbyReleaseLockTree: a replayed
// commit or abort releases the recovery locks of the transaction and its
// subtransactions.
func StandbyReleaseLockTree(xid uint32, subxids []uint32) {
	standbyReleaseXid(xid)
	for _, s := range subxids {
		standbyReleaseXid(s)
	}
}

func standbyReleaseXid(xid uint32) {
	standbyLocksMu.Lock()
	_, ok := standbyLockXids[xid]
	delete(standbyLockXids, xid)
	standbyLocksMu.Unlock()
	if ok {
		tableLockMgr.ReleaseAll(standbyLockBackend(xid))
	}
}

// StandbyReleaseAllLocks is standby.c's StandbyReleaseAllLocks: at the end
// of recovery every recovery lock goes.
func StandbyReleaseAllLocks() {
	standbyLocksMu.Lock()
	xids := make([]uint32, 0, len(standbyLockXids))
	for x := range standbyLockXids {
		xids = append(xids, x)
	}
	standbyLocksMu.Unlock()
	for _, x := range xids {
		standbyReleaseXid(x)
	}
}

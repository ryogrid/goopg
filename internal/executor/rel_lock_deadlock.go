package executor

import (
	"context"

	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Deadlocks between relation locks and transactions. The lock manager finds the
// cycles that consist of its locks only, and the wait-for graph of
// operators_storage.go those of transactions. In PostgreSQL both are locks of
// one manager. Here a wait for a relation lock is an edge of the graph too, so a
// cycle with both kinds of waits is found; one of relation locks only is left to
// the lock manager, which can also resolve it by another order of its queue.

// relLockWaits has, for each node that waits for a relation lock, who blocks
// it. lockWaiterNode is the node of a lock identity while it waits for anything.
// wfgMu guards both.
var (
	relLockWaits   = map[storage.TransactionID]func() []storage.TransactionID{}
	lockWaiterNode = map[lmgr.BackendID]storage.TransactionID{}
)

// noteLockWaiter makes node known as that of c's lock identities until the
// returned function is called. It comes before the wait is registered.
func (c *Context) noteLockWaiter(node storage.TransactionID) func() {
	return noteLockWaiter(node, c.TxnLockBackendID, c.BackendID)
}

func noteLockWaiter(node storage.TransactionID, ids ...lmgr.BackendID) func() {
	wfgMu.Lock()
	for _, b := range ids {
		if b != 0 {
			lockWaiterNode[b] = node
		}
	}
	wfgMu.Unlock()
	return func() {
		wfgMu.Lock()
		for _, b := range ids {
			delete(lockWaiterNode, b)
		}
		wfgMu.Unlock()
	}
}

// waitRelLock takes a relation lock under the identity b, and waits for it.
func (c *Context) waitRelLock(ctx context.Context, b lmgr.BackendID, tag lmgr.LockTag, mode lmgr.Mode) error {
	if err := tableLockMgr.TryAcquire(b, tag, mode); err != lmgr.ErrLockNotAvailable {
		return err
	}
	node := c.Tx.XID
	if node == storage.InvalidTransactionID {
		// Without an xid nobody waits for this transaction, but for its locks.
		node = registerWFGPseudo(func() storage.TransactionID { return storage.InvalidTransactionID })
		defer deregisterWFGPseudo(node)
	}
	defer c.noteLockWaiter(node)()
	blockers := func() (out []storage.TransactionID) {
		for _, h := range tableLockMgr.Blockers(b, tag, mode) {
			if n, ok := lockWaiterNode[h]; ok {
				out = append(out, n)
			}
		}
		return out
	}
	wfgMu.Lock()
	if relLockCycleWithXact(node, blockers) {
		wfgMu.Unlock()
		return lmgr.ErrDeadlockDetected
	}
	relLockWaits[node] = blockers
	wfgMu.Unlock()
	defer func() {
		wfgMu.Lock()
		delete(relLockWaits, node)
		wfgMu.Unlock()
	}()
	return tableLockMgr.AcquireWithTimeout(ctx, b, tag, mode, c.deadlockTimeout())
}

// relLockCycleWithXact reports whether a node of blockers waits for me, over at
// least one wait that is not for a relation lock. Called with wfgMu held.
func relLockCycleWithXact(me storage.TransactionID, blockers func() []storage.TransactionID) bool {
	type state struct {
		node storage.TransactionID
		xact bool
	}
	seen := map[state]bool{}
	var todo []state
	push := func(nodes []storage.TransactionID, xact bool) {
		for _, n := range nodes {
			todo = append(todo, state{n, xact})
		}
	}
	push(blockers(), false)
	for len(todo) > 0 {
		cur := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if cur.node == me {
			if cur.xact {
				return true
			}
			continue
		}
		if cur.node == storage.InvalidTransactionID || seen[cur] {
			continue
		}
		seen[cur] = true
		if next, ok := waitForGraph[cur.node]; ok {
			push([]storage.TransactionID{next}, true)
		} else if resolve, ok := relLockWaits[cur.node]; ok {
			push(resolve(), cur.xact)
		} else if resolve, ok := tupleLockWaits[cur.node]; ok {
			push(resolve(), true)
		} else if resolve, ok := wfgPseudo[cur.node]; ok {
			push([]storage.TransactionID{resolve()}, true)
		}
	}
	return false
}

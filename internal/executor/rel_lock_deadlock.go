package executor

import (
	"context"
	"time"

	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Deadlocks between relation locks, advisory locks and transactions. The lock manager finds the
// cycles that consist of its locks only, one manager each, and the wait-for graph of
// operators_storage.go those of transactions. In PostgreSQL both are locks of
// one manager. Here a wait for a relation lock is an edge of the graph too, so a
// cycle with both kinds of waits is found; one of relation locks only is left to
// the lock manager, which can also resolve it by another order of its queue.

// waitKinds has the kinds of waits of a path in the graph.
type waitKinds uint8

const (
	waitRelation waitKinds = 1 << iota
	waitAdvisory
	waitXact
)

type graphWait struct {
	kind     waitKinds
	blockers func() []storage.TransactionID
}

// relLockWaits has, for each node that waits for a relation or advisory lock, who
// blocks it. lockWaiterNode is the node of a lock identity while it waits for
// anything, and advisoryWaiterNode that of an identity of the advisory locks.
// wfgMu guards them.
var (
	relLockWaits       = map[storage.TransactionID]graphWait{}
	lockWaiterNode     = map[lmgr.BackendID]storage.TransactionID{}
	advisoryWaiterNode = map[lmgr.BackendID]storage.TransactionID{}
)

// noteLockWaiter makes node known as that of c's lock identities until the
// returned function is called. It comes before the wait is registered.
func (c *Context) noteLockWaiter(node storage.TransactionID) func() {
	forget := noteLockWaiter(node, c.TxnLockBackendID, c.BackendID)
	id := globalAdvisoryMgr.ownerID(advisorySessionIDFromContext(c))
	if id == 0 {
		return forget
	}
	wfgMu.Lock()
	advisoryWaiterNode[id] = node
	wfgMu.Unlock()
	return func() {
		forget()
		wfgMu.Lock()
		delete(advisoryWaiterNode, id)
		wfgMu.Unlock()
	}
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
	end, err := c.registerLockWait(waitRelation, func() (out []storage.TransactionID) {
		for _, h := range tableLockMgr.Blockers(b, tag, mode) {
			if n, ok := lockWaiterNode[h]; ok {
				out = append(out, n)
			}
		}
		return out
	})
	if err != nil {
		return err
	}
	defer end()
	timeout := c.deadlockTimeout()
	defer time.AfterFunc(timeout, func() { cancelBlockingAutovacuum(b, tag, mode) }).Stop()
	return tableLockMgr.AcquireWithTimeout(ctx, b, tag, mode, timeout)
}

// registerLockWait enters a wait of c for a lock into the graph until end is
// called, or finds the deadlock.
func (c *Context) registerLockWait(kind waitKinds, blockers func() []storage.TransactionID) (end func(), err error) {
	node := c.Tx.XID
	unpseudo := func() {}
	if node == storage.InvalidTransactionID {
		// Without an xid nobody waits for this transaction, but for its locks.
		node = registerWFGPseudo(func() storage.TransactionID { return storage.InvalidTransactionID })
		unpseudo = func() { deregisterWFGPseudo(node) }
	}
	forget := c.noteLockWaiter(node)
	wfgMu.Lock()
	deadlock := mixedLockCycle(node, graphWait{kind, blockers})
	if !deadlock {
		relLockWaits[node] = graphWait{kind, blockers}
	}
	wfgMu.Unlock()
	end = func() {
		wfgMu.Lock()
		delete(relLockWaits, node)
		wfgMu.Unlock()
		forget()
		unpseudo()
	}
	if deadlock {
		end()
		return nil, lmgr.ErrDeadlockDetected
	}
	return end, nil
}

// mixedLockCycle reports whether one that w waits for waits for me, unless all
// waits are for locks of one lock manager. Called with wfgMu held.
func mixedLockCycle(me storage.TransactionID, w graphWait) bool {
	type state struct {
		node  storage.TransactionID
		kinds waitKinds
	}
	seen := map[state]bool{}
	var todo []state
	push := func(nodes []storage.TransactionID, kinds waitKinds) {
		for _, n := range nodes {
			todo = append(todo, state{n, kinds})
		}
	}
	push(w.blockers(), w.kind)
	for len(todo) > 0 {
		cur := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if cur.node == me {
			if cur.kinds != waitRelation && cur.kinds != waitAdvisory {
				return true
			}
			continue
		}
		if cur.node == storage.InvalidTransactionID || seen[cur] {
			continue
		}
		seen[cur] = true
		if next, ok := waitForGraph[cur.node]; ok {
			push([]storage.TransactionID{next}, cur.kinds|waitXact)
		} else if w, ok := relLockWaits[cur.node]; ok {
			push(w.blockers(), cur.kinds|w.kind)
		} else if resolve, ok := tupleLockWaits[cur.node]; ok {
			push(resolve(), cur.kinds|waitXact)
		} else if resolve, ok := wfgPseudo[cur.node]; ok {
			push([]storage.TransactionID{resolve()}, cur.kinds|waitXact)
		}
	}
	return false
}

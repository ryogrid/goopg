package transam

import (
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// CommitWait is what a transaction does between its end record and its
// removal from the proc array (RecordTransactionCommit's SyncRepWaitForLSN).
type CommitWait struct {
	// ApplyFeedback asks the standbys to report the replay of the commit
	// record (synchronous_commit >= remote_apply).
	ApplyFeedback bool
	// EndLSN is the end of the record; the xact-marker hook sets it.
	EndLSN uint64
	// Wait waits for the standbys; it cannot fail, the transaction has
	// committed. May be nil.
	Wait func(endLSN uint64)
}

// FinishWith is Commit (kind XactCommit) or Rollback (XactAbort, for
// ROLLBACK PREPARED) with a wait for the standbys. waitLocalFlush false is
// CommitAsync. A transaction without an xid does not wait.
func (m *Manager) FinishWith(tx Transaction, kind XactMarker, waitLocalFlush bool, wait *CommitWait) error {
	return m.finish(tx, kind, waitLocalFlush, wait)
}

// CommitWaitOf is the CommitWait xid is finishing with, or nil.
func (m *Manager) CommitWaitOf(xid storage.TransactionID) *CommitWait { return m.commitWaits.get(xid) }

type commitWaits struct {
	n     atomic.Int32 // the usual commit has none and takes no lock
	mu    sync.Mutex
	byXID map[storage.TransactionID]*CommitWait
}

func (c *commitWaits) put(xid storage.TransactionID, w *CommitWait) {
	c.mu.Lock()
	if c.byXID == nil {
		c.byXID = map[storage.TransactionID]*CommitWait{}
	}
	c.byXID[xid] = w
	c.mu.Unlock()
	c.n.Add(1)
}

func (c *commitWaits) remove(xid storage.TransactionID) {
	c.mu.Lock()
	delete(c.byXID, xid)
	c.mu.Unlock()
	c.n.Add(-1)
}

func (c *commitWaits) get(xid storage.TransactionID) *CommitWait {
	if c.n.Load() == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byXID[xid]
}

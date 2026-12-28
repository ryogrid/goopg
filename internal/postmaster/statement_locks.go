package postmaster

import (
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// wireStatementLocks gives a statement that runs in its own transaction, x, a
// lock identity whose locks go when the transaction ends, and any statement
// the connection's fast-path slots. epoch is executor.ExclusiveLockEpoch from
// before the statement was planned and its snapshot taken. The simple-query
// path does the same for a whole message.
func (x *ownXact) wireStatementLocks(ectx *executor.Context, epoch uint64) {
	ectx.LockEpoch = epoch
	if x.connTx != nil {
		ectx.FastLocks, ectx.TxnFastLocks = x.connTx.StmtFastLocks, x.connTx.TxnFastLocks
	}
	if !x.open {
		return // the block's locks are held by the connection
	}
	if x.backendID != 0 {
		ectx.BackendID = x.backendID // a later statement of a pipeline
		return
	}
	backendID := lmgr.BackendID(x.s.nextBackendID.Add(1))
	x.backendID, ectx.BackendID = backendID, backendID
	x.releaseLocks = func() {
		if x.connTx != nil {
			x.connTx.StmtFastLocks.Release()
		}
		executor.ReleaseTupleLocks(backendID)
	}
}

// snapshotRefresher returns LockPlan's refresh: a new snapshot for the
// statement, or the transaction's own above READ COMMITTED.
func (s *Server) snapshotRefresher(ectx *executor.Context) func() error {
	return func() error {
		if s.cfg.TxnMgr == nil {
			return nil
		}
		snap, err := s.cfg.TxnMgr.SnapshotFor(ectx.Tx)
		if err != nil {
			return err
		}
		ectx.Snap = snap
		return nil
	}
}

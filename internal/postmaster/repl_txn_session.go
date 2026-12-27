package postmaster

import (
	"context"
	"github.com/goopg/goopg/internal/access/transam"
)

// replTxnSession is a database-bound walsender connection's SQL transaction
// as replication.TxnSession: what CREATE_REPLICATION_SLOT ... (SNAPSHOT
// 'use') checks and imports its snapshot into. M0149-0069a1.
type replTxnSession struct {
	connTx *connTxState
	mgr    *transam.Manager
}

func (t replTxnSession) InTransactionBlock() bool {
	return t.connTx != nil && t.connTx.InExplicit()
}

func (t replTxnSession) RepeatableRead() bool {
	return t.connTx.Tx().Isolation == transam.IsolationRepeatableRead
}

func (t replTxnSession) ReadOnly() bool {
	sess := t.connTx.Session()
	return sess != nil && sess.IsReadOnlyTxn()
}

func (t replTxnSession) SnapshotSet() bool {
	return t.mgr != nil && t.mgr.HasSnapshot(t.connTx.Tx())
}

func (t replTxnSession) InSubtransaction() bool {
	sess := t.connTx.Session()
	return sess != nil && sess.SavepointDepth() > 0
}

func (t replTxnSession) PinSnapshotAt(ctx context.Context, insertLSN func() uint64) (uint64, error) {
	return t.mgr.PinSnapshotAtCommitFence(ctx, t.connTx.Tx(), insertLSN)
}

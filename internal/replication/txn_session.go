package replication

import "context"

// TxnSession is the connection's SQL transaction state, as a database-bound
// walsender sees it. CREATE_REPLICATION_SLOT ... (SNAPSHOT 'use' | 'export')
// checks it, and 'use' imports the slot's initial snapshot into it
// (walsender.c CreateReplicationSlot). M0149-0069a1.
type TxnSession interface {
	// InTransactionBlock is IsTransactionBlock().
	InTransactionBlock() bool
	// RepeatableRead reports XactIsoLevel == XACT_REPEATABLE_READ.
	RepeatableRead() bool
	// ReadOnly is XactReadOnly.
	ReadOnly() bool
	// SnapshotSet is FirstSnapshotSet: a query already took the
	// transaction's snapshot.
	SnapshotSet() bool
	// InSubtransaction is IsSubTransaction().
	InSubtransaction() bool
	// PinSnapshotAt gives the transaction a snapshot in which exactly the
	// transactions committed before the returned WAL position are visible;
	// insertLSN reports the end of everything appended to WAL.
	PinSnapshotAt(ctx context.Context, insertLSN func() uint64) (uint64, error)
}

type txnSessionKey struct{}

// WithTxnSession attaches the connection's transaction state to a
// replication command's context.
func WithTxnSession(ctx context.Context, t TxnSession) context.Context {
	return context.WithValue(ctx, txnSessionKey{}, t)
}

func txnSessionFrom(ctx context.Context) TxnSession {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(txnSessionKey{}).(TxnSession)
	return t
}

// snapshotActionError is the precondition CreateReplicationSlot checks for a
// logical slot's SNAPSHOT action, or "" when it holds. A nil session is a
// connection with no transaction block.
func snapshotActionError(t TxnSession, action string) string {
	inBlock := t != nil && t.InTransactionBlock()
	switch action {
	case "export":
		if inBlock {
			return "CREATE_REPLICATION_SLOT ... (SNAPSHOT 'export') must not be called inside a transaction"
		}
	case "use":
		const cmd = "CREATE_REPLICATION_SLOT ... (SNAPSHOT 'use')"
		switch {
		case !inBlock:
			return cmd + " must be called inside a transaction"
		case !t.RepeatableRead():
			return cmd + " must be called in REPEATABLE READ isolation mode transaction"
		case !t.ReadOnly():
			return cmd + " must be called in a read-only transaction"
		case t.SnapshotSet():
			return cmd + " must be called before any query"
		case t.InSubtransaction():
			return cmd + " must not be called in a subtransaction"
		}
	}
	return ""
}

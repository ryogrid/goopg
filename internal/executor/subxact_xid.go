package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// subxactResolver is the resolver of subtransaction ids, or nil while the
// transaction has assigned none: then only its own id is its own, and the
// lookup can be left out.
func (c *Context) subxactResolver() transam.SubxactResolver {
	if c.TxnMgr == nil {
		return nil
	}
	if sess, ok := c.Session.(*BasicSession); ok && !sess.usedSubxids {
		return nil
	}
	return c.TxnMgr
}

// isOwnXID reports whether xid is the transaction's or that of one of its
// subtransactions not rolled back (TransactionIdIsCurrentTransactionId).
func (c *Context) isOwnXID(xid storage.TransactionID) bool {
	if xid == storage.InvalidTransactionID {
		return false
	}
	if xid == c.Tx.XID {
		return true
	}
	r := c.subxactResolver()
	return r != nil && transam.IsSelfXID(xid, c.Tx.XID, r)
}

// tupleVisible is HeapTupleSatisfiesVisibility for the statement's snapshot.
func (c *Context) tupleVisible(h *storage.HeapTupleHeader) bool {
	return heapTupleVisible(h, &c.Snap, c.Tx.XID, c.subxactResolver(), c.CmdID, c.comboStore(), c.MultiXact)
}

func heapTupleVisible(h *storage.HeapTupleHeader, snap *transam.Snapshot, xid storage.TransactionID, subx transam.SubxactResolver, curcid storage.CommandId, combo *transam.ComboCIDStore, mxs *multixact.Store) bool {
	if subx == nil {
		return transam.TupleVisible(*h, *snap, xid, curcid, combo, mxs)
	}
	return transam.TupleVisibleSubxactPtr(h, snap, xid, subx, curcid, combo, mxs)
}

// concurrentlyUpdated is isConcurrentlyUpdated for the statement's transaction.
// A version updated by one of its subtransactions is its own, as one updated by
// itself is.
func (c *Context) concurrentlyUpdated(h storage.HeapTupleHeader) bool {
	if !isConcurrentlyUpdated(h, c.Tx.XID, &c.Snap, c.MultiXact) {
		return false
	}
	if c.TxnMgr == nil {
		return true
	}
	xid := concurrentModifierXID(h, c.MultiXact)
	// The snapshot does not know a subtransaction that was rolled back, of this
	// transaction or of one that has committed.
	return !c.isOwnXID(xid) && !c.TxnMgr.IsAborted(xid)
}

// isSelfModifiedWrite is the function of that name for the statement's
// transaction with its subtransactions.
func (c *Context) isSelfModifiedWrite(h storage.HeapTupleHeader) bool {
	return isSelfModifiedWrite(h, c.Tx.XID) || c.isOwnXID(h.Xmax) && isSelfModifiedWrite(h, h.Xmax)
}

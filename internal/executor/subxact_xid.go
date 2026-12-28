package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// subxactResolver is the resolver of subtransaction ids. Visibility needs it also
// if this transaction has none: others have.
func (c *Context) subxactResolver() transam.SubxactResolver {
	if c.TxnMgr == nil {
		return transam.NoSubxacts{}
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
	if sess, ok := c.Session.(*BasicSession); ok && !sess.usedSubxids {
		return false
	}
	return transam.IsSelfXID(xid, c.Tx.XID, c.subxactResolver())
}

// tupleVisible is HeapTupleSatisfiesVisibility for the statement's snapshot.
func (c *Context) tupleVisible(h *storage.HeapTupleHeader) bool {
	return transam.TupleVisibleSubxactPtr(h, &c.Snap, c.Tx.XID, c.subxactResolver(), c.CmdID, c.comboStore(), c.MultiXact)
}

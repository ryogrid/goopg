package transam

import (
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// updatingXID gives the xmax of h, which is not only locked, and for a
// MultiXactId its updater (HeapTupleGetUpdateXid). known is false if the
// members cannot be read.
func updatingXID(h *storage.HeapTupleHeader, mxs *multixact.Store) (xid storage.TransactionID, known bool) {
	if !storage.IsHeapTupleXmaxMulti(h.Infomask) {
		return h.Xmax, true
	}
	if mxs == nil {
		return storage.InvalidTransactionID, false
	}
	members, ok := mxs.Members(multixact.MultiXactId(h.Xmax))
	if !ok {
		return storage.InvalidTransactionID, false
	}
	xid, _ = multixact.GetUpdateXid(members)
	return xid, true
}

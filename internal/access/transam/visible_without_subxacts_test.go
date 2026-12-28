package transam

import (
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// TupleVisible is for tests in which nothing has a subtransaction.
func TupleVisible(h storage.HeapTupleHeader, snap Snapshot, currentXID storage.TransactionID, curcid storage.CommandId, combo *ComboCIDStore, mxs *multixact.Store) bool {
	return TupleVisibleSubxact(h, snap, currentXID, NoSubxacts{}, curcid, combo, mxs)
}

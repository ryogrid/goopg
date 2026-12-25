package vacuum

import (
	"math"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// tupleCounter counts the tuples of pages as lazy_scan_prune does.
type tupleCounter struct {
	mxs                *multixact.Store
	running, committed func(storage.TransactionID) bool
}

// page counts what a VACUUM leaves on a page: live rows, and rows that some
// transaction may still see but new ones do not. The row of a running INSERT is
// neither, that of a running DELETE is live.
func (c tupleCounter) page(p storage.Page) (live, dead int, err error) {
	inserter := storage.InvalidTransactionID // the last one found to have committed
	err = storage.EachNormalTuple(p, func(_ uint16, _ int, tup []byte) error {
		h := readHeader(tup)
		if h.xmin != inserter && !h.xminFrozen() && h.infomask&storage.HeapXminCommitted == 0 {
			if c.running(h.xmin) {
				return nil
			}
			if !c.didCommit(h.xmin) {
				dead++
				return nil
			}
			inserter = h.xmin
		}
		if x := c.deleter(h); x == storage.InvalidTransactionID || c.running(x) || !c.didCommit(x) {
			live++
		} else {
			dead++
		}
		return nil
	})
	return live, dead, err
}

func (c tupleCounter) didCommit(xid storage.TransactionID) bool {
	return c.committed == nil || c.committed(xid)
}

// deleter is HeapTupleGetUpdateXid, or 0 if the tuple is only locked.
func (c tupleCounter) deleter(h header) storage.TransactionID {
	if h.xmax == storage.InvalidTransactionID || h.infomask&storage.HeapXmaxInvalid != 0 || h.lockOnly() {
		return storage.InvalidTransactionID
	}
	if !h.multi() {
		return h.xmax
	}
	if c.mxs != nil {
		members, _ := c.mxs.Members(multixact.MultiXactId(h.xmax))
		for _, m := range members {
			if m.Status.IsUpdate() {
				return m.Xid
			}
		}
	}
	return storage.InvalidTransactionID
}

// EstimateRelTuples is vac_estimate_reltuples: the number of tuples of a relation
// with totalPages of which scannedPages, with scannedTuples, were looked at.
// oldTuples is negative if it is not known.
func EstimateRelTuples(oldPages int, oldTuples float64, totalPages, scannedPages int, scannedTuples float64) float64 {
	total, scanned := float64(totalPages), float64(scannedPages)
	switch {
	case scannedPages >= totalPages:
		return scannedTuples
	case oldPages == totalPages && scanned < total*0.02, scannedPages <= 1:
		return oldTuples
	case oldTuples < 0 || oldPages == 0:
		return math.Floor(scannedTuples/scanned*total + 0.5)
	}
	return math.Floor(oldTuples/float64(oldPages)*(total-scanned) + scannedTuples + 0.5)
}

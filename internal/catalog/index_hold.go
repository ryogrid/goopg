package catalog

import (
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// indexHold keeps the indexes with a CheckXmin from old transactions.
type indexHold struct {
	until  atomic.Uint32 // the newest CheckXmin that some transaction may not have seen, or 0
	oldest atomic.Pointer[func() storage.TransactionID]
}

// SetOldestXmin tells the catalog how to find the oldest xid that a running
// transaction may not see as finished.
func (c *InMemory) SetOldestXmin(oldest func() storage.TransactionID) { c.indexHold.oldest.Store(&oldest) }

// HoldIndexUntil announces an index with this CheckXmin.
func (c *InMemory) HoldIndexUntil(xid storage.TransactionID) {
	for {
		old := c.indexHold.until.Load()
		if old != 0 && !storage.XIDPrecedes(storage.TransactionID(old), xid) || c.indexHold.until.CompareAndSwap(old, uint32(xid)) {
			return
		}
	}
}

// IndexesHeldBack reports whether some transactions must not use an index that
// others may.
func (c *InMemory) IndexesHeldBack() bool {
	until := c.indexHold.until.Load()
	if until == 0 {
		return false
	}
	oldest := c.indexHold.oldest.Load()
	if oldest == nil || !storage.XIDPrecedes(storage.TransactionID(until), (*oldest)()) {
		return true
	}
	c.indexHold.until.CompareAndSwap(until, 0)
	return false
}

// IndexHeldBack is the check of indcheckxmin in get_relation_info. xmin is
// TransactionXmin, or 0 if it is not known.
func (c *InMemory) IndexHeldBack(idx *Index, xmin storage.TransactionID) bool {
	if idx.CheckXmin == 0 || !c.IndexesHeldBack() {
		return false
	}
	return xmin == 0 || !storage.XIDPrecedes(idx.CheckXmin, xmin)
}

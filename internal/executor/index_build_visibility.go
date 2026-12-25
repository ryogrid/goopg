package executor

import (
	"bytes"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// indexBuild is what the build of an index does with a tuple of the heap
// (heapam_index_build_range_scan).
type indexBuild struct {
	index       bool // it gets an entry
	unique      bool // ... that counts for uniqueness
	live        bool // it counts for reltuples
	brokenChain bool // an old snapshot sees it, but the chain's entry is of a later version
}

// indexBuildHorizon is GetOldestNonRemovableTransactionId for tbl.
func indexBuildHorizon(ctx *Context, tbl *catalog.Table) storage.TransactionID {
	switch {
	case ctx.TxnMgr == nil:
		return storage.InvalidTransactionID
	case tbl.Temp:
		return ctx.TxnMgr.OldestXminForProc(int32(ctx.Tx.Handle) - 1)
	}
	return ctx.TxnMgr.OldestXmin()
}

// indexBuildVisibility decides by HeapTupleSatisfiesVacuum: rows that only
// transactions with an older snapshot see are indexed too.
func indexBuildVisibility(ctx *Context, h storage.HeapTupleHeader, horizon storage.TransactionID) indexBuild {
	xmax := h.Xmax
	switch {
	case storage.IsHeapTupleLockOnly(h.Infomask):
		xmax = storage.InvalidTransactionID
	case storage.IsHeapTupleXmaxMulti(h.Infomask):
		xmax = multixactUpdaterXID(ctx.MultiXact, xmax)
	}
	if isLiveForUniqueCheck(ctx, h.Xmin, xmax) {
		// A row that is being deleted must not fail the new version of itself.
		// Only a concurrent build sees one.
		deleting := xmax != storage.InvalidTransactionID && ctx.TxnMgr != nil && ctx.TxnMgr.IsXIDActive(xmax)
		return indexBuild{index: true, unique: !deleting, live: true}
	}
	if !isLiveForUniqueCheck(ctx, h.Xmin, storage.InvalidTransactionID) {
		return indexBuild{} // the insert was rolled back
	}
	if ctx.TxnMgr == nil || storage.XIDPrecedes(xmax, horizon) {
		return indexBuild{}
	}
	if h.IsHotUpdated() {
		return indexBuild{brokenChain: true}
	}
	// Inserted and deleted by one transaction: no other sees it.
	return indexBuild{index: h.Xmin != xmax}
}

// committedInserter remembers a transaction that has committed, for a scan of a
// table that one transaction or a few have loaded.
type committedInserter struct {
	committed, other storage.TransactionID
}

// wrote reports that the tuple of h was inserted by a transaction that has
// committed and was never deleted or locked. False says nothing.
func (c *committedInserter) wrote(ctx *Context, h *storage.HeapTupleHeader) bool {
	switch {
	case h.Xmax != storage.InvalidTransactionID || h.Xmin == storage.InvalidTransactionID || h.Xmin == c.other:
		return false
	case h.Xmin == c.committed:
		return true
	case ctx.TxnMgr == nil || ctx.TxnMgr.IsXIDActive(h.Xmin) || !isLiveForUniqueCheck(ctx, h.Xmin, storage.InvalidTransactionID) ||
		ctx.TxnMgr.ClassifyXID(h.Xmin) != transam.XidVisCommitted:
		c.other = h.Xmin
		return false
	}
	c.committed = h.Xmin
	return true
}

// hotChainRoots knows the roots of the HOT chains of a page, and the entries that
// they have got.
type hotChainRoots struct {
	roots []uint16
	keys  map[uint16][][]byte
}

// root is the line pointer that index entries for the heap-only tuple in slot
// name (heap_get_root_tuples).
func (r *hotChainRoots) root(page storage.Page, slot uint16) (uint16, bool) {
	if r.roots == nil {
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			return 0, false
		}
		r.roots = make([]uint16, count+1)
		for off := uint16(1); off <= uint16(count); off++ {
			item, err := storage.PageGetItemID(page, off)
			if err != nil {
				continue
			}
			switch item.Flags {
			case storage.ItemIDRedirect:
			case storage.ItemIDNormal:
				t, err := storage.PageGetHeapTupleNoCopy(page, off)
				if err != nil || t.Header.IsHeapOnly() || !t.Header.IsHotUpdated() {
					continue
				}
			default:
				continue
			}
			eachHeapChainMember(page, off, func(_ storage.HeapTuple, member uint16) bool {
				if member != off {
					r.roots[member] = off
				}
				return true
			})
		}
	}
	if int(slot) >= len(r.roots) || r.roots[slot] == 0 {
		return 0, false
	}
	return r.roots[slot], true
}

// first reports whether the entry of root for the tuple with header h is not one
// that the chain has already: while a version is being replaced both are indexed.
func (r *hotChainRoots) first(h *storage.HeapTupleHeader, root uint16, key []byte) bool {
	if !h.IsHeapOnly() && !h.IsHotUpdated() {
		return true
	}
	for _, k := range r.keys[root] {
		if bytes.Equal(k, key) {
			return false
		}
	}
	if r.keys == nil {
		r.keys = map[uint16][][]byte{}
	}
	r.keys[root] = append(r.keys[root], bytes.Clone(key))
	return true
}

// setIndexCheckXmin is pg_index.indcheckxmin for an index made by xid.
func setIndexCheckXmin(ctx *Context, idx *catalog.Index, xid storage.TransactionID) {
	idx.CheckXmin = xid
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		im.HoldIndexUntil(xid)
	}
}

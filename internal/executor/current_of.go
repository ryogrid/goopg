package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// WHERE CURRENT OF: execCurrent.c, and the part of nodeTidscan.c for it.

// CursorRow is a row of a table that the current row of a cursor was made of.
type CursorRow struct {
	Table uint32
	TID   storage.ItemPointer
}

// CursorPosition is what a cursor knows about its current row.
type CursorPosition struct {
	Tables *CursorTables
	Rows   []CursorRow
	OnRow  bool // neither before the first row nor behind the last one
}

// CursorTables are the tables of a cursor whose rows CURRENT OF can name.
type CursorTables struct {
	locks *lockRowsOp // the query has FOR UPDATE or FOR SHARE
	scans Operator    // else the scan, or an Append of scans
	refs  map[uint32]int
	byRel map[storage.RelFileNode]uint32
}

// FindCursorTables is search_plan_tree, or for a query that locks its rows the
// search for its row marks. It has to run before op is opened.
func FindCursorTables(ctx *Context, op Operator) *CursorTables {
	t := &CursorTables{refs: map[uint32]int{}, byRel: map[storage.RelFileNode]uint32{}}
	scan := func(tbl *catalog.Table) {
		if tbl != nil && !tbl.Virtual {
			t.refs[tbl.OID]++
			t.byRel[ctx.Catalog.RelFileNode(tbl)] = tbl.OID
		}
	}
	var search func(op Operator, depth int)
	search = func(op Operator, depth int) {
		top := op
		for {
			switch x := op.(type) {
			case *OpIterator:
				op = operatorIn(x.tree, x.rootIdx)
				top = op
				continue
			case *opNodeOperator:
				op = operatorIn(x.tree, x.idx)
				continue
			case *projectOp:
				op = x.child
				continue
			case *resultOp:
				op = x.child
				continue
			case *filterOp:
				op = x.child
				continue
			case *limitOp:
				op = x.child
				continue
			case *instrumentedOp:
				op = x.inner
				continue
			case *lockRowsOp:
				if depth == 0 {
					t.locks, x.keepRows = x, true
					for i := range x.plan.Locks {
						l := &x.plan.Locks[i]
						tables := l.Leaves
						if len(tables) == 0 {
							tables = []*catalog.Table{l.Table}
						}
						for _, tbl := range tables {
							scan(tbl)
						}
					}
				}
				return
			case *setOp:
				if !x.streaming {
					return
				}
				search(x.left, depth+1)
				search(x.right, depth+1)
			case *asyncAppendOp:
				for _, m := range x.members {
					search(m.op, depth+1)
				}
			case *seqScanOp:
				scan(x.tbl)
			case *indexScanOp:
				scan(x.plan.Table)
			case *indexOnlyScanOp:
				x.keepTIDs = true
				scan(x.plan.Table)
			case *bitmapHeapScanOp:
				scan(x.plan.Table)
			case *tidScanOp:
				scan(x.plan.Table)
			default:
				return
			}
			if depth == 0 && t.locks == nil {
				t.scans = op
				disableFilterReadAhead(top)
			}
			return
		}
	}
	search(op, 0)
	return t
}

// operatorIn is the first operator at or below a node of a fast tree that has no
// fast form, or is a scan; nil if the way to it is not one from row to row.
func operatorIn(tree *opTreeSlab, idx int32) Operator {
	for idx != noChild {
		n := &tree.ops[idx]
		switch n.Kind {
		case OpProject, OpFilter, OpLimit:
			idx = n.childA
			continue
		case OpAdapter:
			return n.state.(*opAdapterState).op
		}
		op, _ := n.state.(Operator)
		return op
	}
	return nil
}

// Rows are the rows that the row which the cursor's plan has just returned was
// made of.
func (t *CursorTables) Rows() []CursorRow {
	if t.locks != nil {
		return t.locks.currentRows()
	}
	leaf := t.scans
	if leaf == nil {
		return nil
	}
	src, _ := leaf.(currentTIDProvider)
	if src == nil {
		return nil
	}
	rel, tid, ok := src.currentTID()
	if !ok {
		return nil
	}
	return []CursorRow{{t.byRel[rel], tid}}
}

// currentOf is execCurrentOf: the row of tbl that the cursor is on. ok is false
// if the current row comes from another member of an inheritance tree.
func (c *Context) currentOf(cursor string, tbl *catalog.Table) (tid storage.ItemPointer, ok bool, err error) {
	refuse := func(format string, args ...any) (storage.ItemPointer, bool, error) {
		return storage.ItemPointer{}, false, &ExecError{Code: "24000", Message: fmt.Sprintf("cursor \"%s\" ", cursor) + fmt.Sprintf(format, args...)}
	}
	var at *CursorPosition
	if c.Cursor != nil {
		if at, err = c.Cursor(cursor); err != nil {
			return tid, false, err
		}
	}
	if at == nil {
		return tid, false, &ExecError{Code: "34000", Message: fmt.Sprintf("cursor \"%s\" does not exist", cursor)}
	}
	refs := at.Tables.refs[tbl.OID]
	switch {
	case at.Tables.locks == nil && refs != 1:
		return refuse("is not a simply updatable scan of table \"%s\"", tbl.Name)
	case refs == 0:
		return refuse("does not have a FOR UPDATE/SHARE reference to table \"%s\"", tbl.Name)
	case refs > 1:
		return refuse("has multiple FOR UPDATE/SHARE references to table \"%s\"", tbl.Name)
	case !at.OnRow:
		return refuse("is not positioned on a row")
	}
	for _, r := range at.Rows {
		if r.Table == tbl.OID {
			return r.TID, true, nil
		}
	}
	return tid, false, nil
}

// changeCurrentOf calls change for the row of m that the cursor is on, if it is
// still there. A version that this transaction has replaced stands for the new
// one.
func changeCurrentOf(ctx *Context, cursor string, m *dmlMember, sets [][]Row, change func(ptr storage.ItemPointer, row, from Row) (bool, error)) error {
	if m.tbl.PartitionMethod != "" {
		return nil // PostgreSQL's plan has only the partitions
	}
	tid, ok, err := ctx.currentOf(cursor, m.tbl)
	if err != nil || !ok {
		return err
	}
	if m.at, err = latestTID(ctx, m.rel, tid); err != nil {
		return err
	}
	return scanMembers(ctx, m, sets, change)
}

// latestTID is heap_get_latest_tid.
func latestTID(ctx *Context, rel storage.RelFileNode, tid storage.ItemPointer) (*storage.ItemPointer, error) {
	latest, next := tid, tid
	prior := storage.InvalidTransactionID
	for {
		s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: next.Block})
		if err != nil {
			return nil, err
		}
		s.RLock()
		tup, gerr := storage.PageGetHeapTuple(s.Page(), next.Offset)
		var h storage.HeapTupleHeader
		if gerr == nil {
			h = tup.Header
		}
		s.RUnlock()
		ctx.Pool.Unpin(s)
		if gerr != nil || prior != storage.InvalidTransactionID && h.Xmin != prior {
			return &latest, nil
		}
		if transam.TupleVisibleSubxact(h, ctx.Snap, ctx.Tx.XID, ctx.TxnMgr, ctx.CmdID, ctx.comboStore(), ctx.MultiXact) {
			latest = next
		}
		if h.Infomask&storage.HeapXmaxInvalid != 0 || h.Xmax == storage.InvalidTransactionID || storage.IsHeapTupleLockOnly(h.Infomask) ||
			storage.IsMovedToAnotherPartition(h.CTID) || isChainTailCTID(h.CTID, next.Block, next.Offset) {
			return &latest, nil
		}
		prior = h.Xmax
		if storage.IsHeapTupleXmaxMulti(h.Infomask) {
			if prior = multixactUpdaterXID(ctx.MultiXact, h.Xmax); prior == storage.InvalidTransactionID {
				return &latest, nil
			}
		}
		next = h.CTID
	}
}

// memberTID is currentTID of the scan in a member of an Append.
func memberTID(member Operator) (storage.RelFileNode, storage.ItemPointer, bool) {
	if src, err := findScanLeaf(member); err == nil && src != nil {
		return src.currentTID()
	}
	for {
		switch x := member.(type) {
		case *projectOp:
			member = x.child
		case *resultOp:
			member = x.child
		case *filterOp:
			member = x.child
		case *instrumentedOp:
			member = x.inner
		case *opNodeOperator:
			member = operatorIn(x.tree, x.idx)
		case *indexOnlyScanOp:
			return x.currentTID()
		default:
			return storage.RelFileNode{}, storage.ItemPointer{}, false
		}
	}
}

// currentRows are the locked rows of the row that Next returned last.
func (o *lockRowsOp) currentRows() []CursorRow {
	if o.pos == 0 || o.pos > len(o.pending) {
		return nil
	}
	return o.pending[o.pos-1].rows
}

// noteRow remembers for a cursor that tid of tbl is locked for the entry.
func (o *lockRowsOp) noteRow(entry *pendingLockedRow, tbl *catalog.Table, tid storage.ItemPointer) {
	if o.keepRows && tbl != nil {
		entry.rows = append(entry.rows, CursorRow{tbl.OID, tid})
	}
}

// noteRows is noteRow for an entry that was locked without lockAndRecheck. Only
// the row in entry.rel has followed a newer version.
func (o *lockRowsOp) noteRows(entry *pendingLockedRow) {
	if !o.keepRows || !entry.haveTID {
		return
	}
	tid := entry.ptr
	if entry.newPtrValid {
		tid = entry.newPtr
	}
	for i := range o.plan.Locks {
		l := &o.plan.Locks[i]
		for _, tbl := range append(slices.Clone(l.Leaves), l.Table) {
			if tbl != nil && o.ctx.Catalog.RelFileNode(tbl) == entry.rel {
				o.noteRow(entry, tbl, tid)
				return
			}
		}
	}
}

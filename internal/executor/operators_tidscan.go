package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// tidScanOp is nodeTidscan.c: it reads the versions of rows at given places, as
// far as the snapshot sees them. It does not follow HOT chains.
type tidScanOp struct {
	plan *optimizer.TidScan
	ctx  *Context
	rel  storage.RelFileNode
	cols []catalog.Column
	info []colTypeInfo
	// enumTypes and style are as in bitmapHeapScanOp.
	enumTypes []*catalog.EnumType
	style     array.OutputStyle

	tids   []storage.ItemPointer
	listed bool // tids are computed
	next   int  // the first of tids that is not read yet
	slot   MaterializedSlot
}

func (o *tidScanOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *tidScanOp) Open(ctx *Context) error {
	tbl := o.plan.Table
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "TidScan requires storage handles in Context"}
	}
	if !ctx.permsChecked && !dmlPrivilegePermittedAs(ctx, tbl, "SELECT", selectPrivilegeCheckRole(ctx, o.plan.PrivilegeCheckRoleSet, o.plan.PrivilegeCheckRole)) {
		return &ExecError{Code: "42501", Pos: o.plan.Pos(), Message: fmt.Sprintf("permission denied for table %s", tbl.Name)}
	}
	if err := refuseForeignHeap(ctx, tbl); err != nil {
		return err
	}
	o.ctx, o.rel = ctx, ctx.Catalog.RelFileNode(tbl)
	o.cols = make([]catalog.Column, len(tbl.Columns))
	for i, c := range tbl.Columns {
		o.cols[i] = c
		if col, found := ctx.Catalog.LookupColumn(tbl, c.Name); found {
			o.cols[i] = *col
		}
	}
	o.info = resolveColTypeInfo(o.cols)
	o.enumTypes, _ = resolveEnumColumns(ctx.Catalog, o.cols)
	o.style = array.DefaultOutputStyle()
	if colsHaveArray(o.cols) {
		o.style = arrayOutputStyle(ctx)
	}
	o.tids, o.listed, o.next = nil, false, 0
	return nil
}

// listTIDs is TidListEval.
func (o *tidScanOp) listTIDs() error {
	blocks, err := o.ctx.Pool.NBlocks(o.rel)
	if err != nil {
		return err
	}
	if o.plan.CurrentOf != "" {
		tid, ok, err := o.ctx.currentOf(o.plan.CurrentOf, o.plan.Table)
		if err != nil || !ok {
			return err
		}
		latest, err := latestTID(o.ctx, o.rel, tid)
		if err == nil {
			o.tids = []storage.ItemPointer{*latest}
		}
		return err
	}
	add := func(text string) error {
		tid, err := ParseTID(text)
		if err != nil {
			return err
		}
		if tid.Offset != 0 && tid.Block < blocks {
			o.tids = append(o.tids, tid)
		}
		return nil
	}
	for _, q := range o.plan.TidQuals {
		values, isArray := optimizer.TidQualValues(q)
		for _, e := range values {
			d, err := evalExpr(e, nil, o.ctx)
			if err != nil {
				return err
			}
			if d.IsNull() {
				continue
			}
			if !isArray {
				if err := add(d.StringValue()); err != nil {
					return err
				}
				continue
			}
			arr, ok := parseMDArrayText(d.StringValue(), ',')
			if !ok {
				return &ExecError{Code: "22P02", Pos: e.Pos(), Message: fmt.Sprintf("malformed array literal: \"%s\"", d.StringValue())}
			}
			for _, el := range arr.elems {
				if !el.Quoted && strings.EqualFold(el.Text, "NULL") {
					continue
				}
				if err := add(el.Text); err != nil {
					return err
				}
			}
		}
	}
	slices.SortFunc(o.tids, func(a, b storage.ItemPointer) int {
		return cmp.Or(cmp.Compare(a.Block, b.Block), cmp.Compare(a.Offset, b.Offset))
	})
	o.tids = slices.Compact(o.tids)
	return nil
}

func (o *tidScanOp) Next() (TupleSlot, error) {
	if !o.listed {
		if err := o.listTIDs(); err != nil {
			return nil, err
		}
		o.listed = true
	}
	for o.next < len(o.tids) {
		if o.ctx.Ctx != nil {
			if err := o.ctx.Ctx.Err(); err != nil {
				return nil, statementCanceled(err)
			}
		}
		tid := o.tids[o.next]
		o.next++
		row, err := o.fetch(tid)
		if err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		for i := len(o.cols); i < len(o.plan.Output()); i++ {
			row = append(row, scanCtidDatum(&o.plan.Output()[i], tid))
		}
		o.slot = MaterializedSlot{schema: o.plan.Output(), row: row, hasCTID: true, ctidBlock: uint32(tid.Block), ctidOff: tid.Offset}
		return &o.slot, nil
	}
	return nil, EOF
}

// fetch is heap_fetch: the version at tid, nil if the snapshot does not see it.
func (o *tidScanOp) fetch(tid storage.ItemPointer) (Row, error) {
	page, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: o.rel, Block: tid.Block})
	if err != nil {
		return nil, err
	}
	defer o.ctx.Pool.Unpin(page)
	row, head, err := o.read(page, tid)
	if err != nil || head == nil {
		return nil, err
	}
	// The page lock is released, as in bitmapHeapScanOp.
	if row == nil {
		return nil, ssiRecordInvisibleTupleRead(o.ctx, o.rel, head.Xmin)
	}
	if err := ssiRecordTupleRead(o.ctx, o.rel, tid.Block, tid.Offset, head.Xmin, head.Xmax); err != nil {
		return nil, err
	}
	if needsDetoastPrefix(row, len(row)) {
		return DetoastRowBound(o.ctx, o.rel, o.cols, row, len(row))
	}
	return row, nil
}

// read decodes the version at tid under the lock of its page. head is nil if
// there is none, and row is nil if it is not visible.
func (o *tidScanOp) read(page *storage.Slot, tid storage.ItemPointer) (row Row, head *storage.HeapTupleHeader, err error) {
	page.RLock()
	defer page.RUnlock()
	id, err := storage.PageGetItemID(page.Page(), tid.Offset)
	if err != nil || id.Flags != storage.ItemIDNormal {
		return nil, nil, nil
	}
	tuple, err := storage.PageGetHeapTuple(page.Page(), tid.Offset)
	if err != nil {
		return nil, nil, unreadableTuple(o.rel, tid, err)
	}
	header := tuple.Header
	if !o.ctx.tupleVisible(&header) {
		return nil, &header, nil
	}
	row = acquireRow(len(o.cols))
	if err := decodeRowIntoInfo(row, o.cols, o.info, tuple.Data, tuple.Bitmap, int(header.Infomask2&storage.HeapNattsMask), nil, o.style); err != nil {
		return nil, nil, unreadableTuple(o.rel, tid, err)
	}
	applyEnumColumns(row, o.enumTypes)
	// The values are on the page still.
	return cloneRowOwned(row), &header, nil
}

// currentTID is the place of the row that Next returned last.
func (o *tidScanOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	if o.next == 0 || o.next > len(o.tids) {
		return storage.RelFileNode{}, storage.ItemPointer{}, false
	}
	return o.rel, o.tids[o.next-1], true
}

func (o *tidScanOp) Close() error {
	o.tids = nil
	return nil
}

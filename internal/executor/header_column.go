package executor

import (
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// headerColumn is heap_getsysattr for xmin, cmin, xmax and cmax: the raw fields,
// so cmin and cmax are the same, and may be a combo command id. A row of a
// foreign table has zeros (make_tuple_from_result_row).
func headerColumn(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	oid, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || oid.IsNull() {
		return NullDatum, err
	}
	im, ok := UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return NullDatum, &ExecError{Code: "XX000", Pos: x.Pos(), Message: "no catalog for a system column"}
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	tbl, ok := tableOrToast(im, uint32(oid.Int), dbOid)
	if !ok {
		return NullDatum, &ExecError{Code: "XX000", Pos: x.Pos(), Message: "could not open relation with OID " + strconv.FormatInt(oid.Int, 10)}
	}
	value := func(v uint32) Datum { return Datum{Kind: KindInt, Int: int64(v)} }
	if tbl.ForeignServerName != "" {
		return value(0), nil
	}
	if len(x.Args) < 2 {
		return NullDatum, &ExecError{Code: "XX000", Pos: x.Pos(), Message: "no ctid for a system column"}
	}
	d, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil || d.IsNull() {
		return NullDatum, err
	}
	tid, ok := parseRowCTID(d)
	if !ok {
		return NullDatum, &ExecError{Code: "XX000", Pos: x.Pos(), Message: "invalid ctid for a system column"}
	}
	h, err := readTupleHeader(ctx, ctx.Catalog.RelFileNode(tbl), tid)
	if err != nil {
		return NullDatum, err
	}
	switch x.SQLName {
	case "xmin":
		return value(uint32(h.Xmin)), nil
	case "xmax":
		return value(uint32(h.Xmax)), nil
	}
	return value(uint32(h.GetRawCommandId())), nil
}

// tableOrToast is LookupTableByOID that finds TOAST relations too.
func tableOrToast(im *catalog.InMemory, oid, dbOid uint32) (*catalog.Table, bool) {
	if t, ok := im.ToastParentTable(oid, dbOid); ok && oid == t.ToastOID() && t.HasToast {
		return im.ToastTable(t), true
	}
	return im.LookupTableByOID(oid, dbOid)
}

func readTupleHeader(ctx *Context, rel storage.RelFileNode, tid storage.ItemPointer) (h storage.HeapTupleHeader, err error) {
	buf, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: tid.Block})
	if err != nil {
		return h, err
	}
	defer ctx.Pool.Unpin(buf)
	buf.RLock()
	defer buf.RUnlock()
	t, err := storage.PageGetHeapTupleNoCopy(buf.Page(), tid.Offset)
	return t.Header, err
}

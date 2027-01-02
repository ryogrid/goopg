package executor

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// The indexes of the tables a statement inserts into stay open until its end, as
// ExecOpenIndices opens them once for a ResultRelInfo. What was read from the
// catalog is read again when the catalog has changed.

type openIndexes struct {
	catalog catalog.Catalog
	tables  map[*catalog.Table]*tableIndexes
	trees   map[*catalog.Index]*openIndex
}

type tableIndexes struct {
	version uint64
	list    []*catalog.Index
}

type openIndex struct {
	version uint64
	rel     storage.RelFileNode
	tree    *nbtree.BTree // nil: the index has no btree
	form    *indexTupleForm
	check   uniqueKeyCheck
	exprs   []Datum // the values of the expression keys of the row being inserted
}

// indexCache returns the open indexes of the statement and the version of the
// catalog; ok is false if its versions are not known.
func (ctx *Context) indexCache() (c *openIndexes, version uint64, ok bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, 0, false
	}
	if c = ctx.openIndexes; c == nil || c.catalog != ctx.Catalog {
		c = &openIndexes{ctx.Catalog, map[*catalog.Table]*tableIndexes{}, map[*catalog.Index]*openIndex{}}
		ctx.openIndexes = c
	}
	return c, im.Version(), true
}

// indexesOf is RelationGetIndexList. The caller does not change the list.
func (ctx *Context) indexesOf(tbl *catalog.Table) []*catalog.Index {
	c, version, ok := ctx.indexCache()
	if !ok {
		return ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	t := c.tables[tbl]
	if t == nil || t.version != version {
		t = &tableIndexes{version, ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))}
		c.tables[tbl] = t
	}
	return t.list
}

// openIndexForInsert opens idx for the entry of the row at ptr. Its tree is nil if
// the index has another access method, or no storage (a partitioned index, a GiST
// exclusion constraint).
func openIndexForInsert(ctx *Context, idx *catalog.Index, ptr storage.ItemPointer) (*openIndex, error) {
	c, version, ok := ctx.indexCache()
	// REINDEX changes the file without a new version of the catalog.
	rel := ctx.Catalog.IndexRelFileNode(idx)
	if ok {
		if o := c.trees[idx]; o != nil && o.version == version && o.rel == rel {
			return o, nil
		}
	}
	tree, err := openIndexBTree(ctx, idx, rel)
	if err != nil {
		if n, nerr := ctx.Pool.NBlocks(rel); !errors.Is(err, nbtree.ErrNotABTree) && (nerr != nil || n != 0) {
			return nil, indexRowError(err, idx, ptr, 0)
		}
		tree = nil
	}
	o := &openIndex{version: version, rel: rel, tree: tree}
	if ok && tree != nil {
		c.trees[idx] = o
	}
	return o, nil
}

// insertIndexEntry files the entry of the heap row at ptr in idx and returns
// the key, which the next row can overwrite, or nil if the index gets no entry: a row with a NULL key in an index
// that does not store them.
func insertIndexEntry(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, row Row, ptr storage.ItemPointer) ([]byte, error) {
	if idx.IsExclusion && idx.ExclusionOp == "&&" || idx.WithoutOverlaps {
		// There is no entry; the others find the row in the heap.
		if p := takeUniqueProbe(ctx, row, idx); p != nil {
			*p.own = ptr
			return nil, insertUnique(p.stripe, p, func() error { return nil })
		}
		return nil, nil
	}
	o, err := openIndexForInsert(ctx, idx, ptr)
	if err != nil || o.tree == nil {
		return nil, err
	}
	if o.form == nil || len(cols) > 0 && o.form.cols != &cols[0] {
		o.form = newIndexTupleForm(ctx, idx, cols)
	}
	key, ok := o.form.key(cols, row, ptr)
	var exprs []Datum
	if !ok {
		var known *[]Datum
		if indexHasExprKey(idx) && ctx.pgIndexKeyDesc(idx) != nil {
			if k, ok := takeExpr(ctx, row, idx); ok {
				exprs = k.vals
			}
			known = &exprs
		}
		if key, err = ctx.indexRowKey(idx, cols, row, ptr, catalog.NullKeyedIndexEntries(), known); err != nil {
			return nil, indexRowError(err, idx, ptr, 0)
		}
	}
	if key == nil && ctx.pgIndexKeyDesc(idx) == nil {
		// The blob projection answers nil for an expression key too
		// (idx.Columns[i] == ""); evaluate the stored ColExprs. Only the blob
		// format needs this: a tuple-format index evaluates its expressions in
		// indexEntryKey. M0100-0005, M0130-S11.4 slice 3b-2c-ii-B2-c-vii.
		var known bool
		if key, known = takeExprKey(ctx, row, idx); !known {
			if key, err = encodeExprIndexKey(ctx, idx, tbl, row); err != nil {
				return nil, indexRowError(err, idx, ptr, 0)
			}
		}
	}
	p := takeUniqueProbe(ctx, row, idx)
	if key == nil {
		if p == nil || p.stripe == nil {
			return nil, nil
		}
		// NULLS NOT DISTINCT in an index without entries for NULLs: the others find it in the
		// heap, where it already is.
		return nil, insertUnique(p.stripe, p, func() error { return nil })
	}
	o.exprs = exprs
	return key, insertCheckedEntry(ctx, idx, tbl, cols, row, p, o, key, ptr)
}

// insertCheckedEntry files key in the index o, with the check of
// the row p, if any. A unique index is checked unless p says that the key is not new.
func insertCheckedEntry(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, row Row, p *uniqueProbe, o *openIndex, key []byte, ptr storage.ItemPointer) error {
	switch {
	case idx.IsExclusion:
		return indexInsertError(insertUniqueEntry(ctx, idx, cols, p, o.tree, key, ptr), idx, ptr)
	case (idx.Unique || idx.Primary) && (p == nil || !p.unchanged):
		if uniqueCheckDeferred(ctx, idx) {
			return insertPossibleDuplicate(ctx, idx, tbl, cols, row, o, key, ptr)
		}
		return insertUniqueKey(ctx, idx, tbl, cols, row, o, key, ptr)
	}
	return indexInsertError(o.tree.Insert(key, ptr), idx, ptr)
}

// insertUniqueKey is btinsert with UNIQUE_CHECK_YES: it waits for a transaction that
// decides whether another row has the key, and tries again.
func insertUniqueKey(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, row Row, o *openIndex, key []byte, ptr storage.ItemPointer) error {
	check := &o.check
	for {
		*check = uniqueKeyCheck{ctx: ctx, rel: ctx.Catalog.RelFileNode(tbl)}
		conflict, err := o.tree.InsertUnique(key, ptr, check, nbtree.UniqueYes)
		if err != nil {
			return indexInsertError(err, idx, ptr)
		}
		if !conflict {
			return nil
		}
		if check.holder == storage.InvalidTransactionID {
			if o.exprs != nil {
				keepExprValues(ctx, row, idx, o.exprs) // the DETAIL shows them
			}
			return uniqueViolation(ctx, tbl, check.rel, idx.Name, buildUniqueConstraintDetail(ctx, idx, cols, row), check.row)
		}
		if err := waitForXact(ctx, check.holder, &lockWait{waitInsertIndex, ptr, check.rel}); err != nil {
			return err
		}
	}
}

// insertPossibleDuplicate is btinsert with UNIQUE_CHECK_PARTIAL, for a deferrable
// constraint: only a key that is there already is checked again later.
func insertPossibleDuplicate(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, row Row, o *openIndex, key []byte, ptr storage.ItemPointer) error {
	o.check = uniqueKeyCheck{ctx: ctx, rel: ctx.Catalog.RelFileNode(tbl)}
	conflict, err := o.tree.InsertUnique(key, ptr, &o.check, nbtree.UniquePartial)
	if err != nil {
		return indexInsertError(err, idx, ptr)
	}
	if !conflict {
		return nil
	}
	if o.exprs != nil {
		keepExprValues(ctx, row, idx, o.exprs) // the DETAIL shows them
	}
	probe := append([]byte(nil), key...)
	if ctx.pgIndexKeyDesc(idx) != nil {
		nbtree.PutPGItemPointer(probe, storage.ItemPointer{})
	}
	queueDeferredUniqueCheck(ctx, tbl, idx, cols, row, probe)
	return nil
}

// uniqueKeyCheck looks at the heap rows that have a key (_bt_check_unique). After a
// conflict holder is the other open transaction that inserted or is deleting one, or
// row is a live one.
type uniqueKeyCheck struct {
	ctx    *Context
	rel    storage.RelFileNode
	holder storage.TransactionID
	row    storage.ItemPointer
}

// Conflicts implements nbtree.DuplicateChecker.
func (c *uniqueKeyCheck) Conflicts(ptr storage.ItemPointer) (conflict bool, err error) {
	slot, err := c.ctx.Pool.Pin(storage.BufferTag{Rel: c.rel, Block: ptr.Block})
	if err != nil {
		return false, err
	}
	slot.RLock()
	defer c.ctx.Pool.Unpin(slot)
	defer slot.RUnlock()
	// The index entry references the update-chain ROOT: after a
	// committed HOT update that member is dead while the live row
	// sits deeper in the same-page chain. Reading only the root let
	// a duplicate INSERT bypass UNIQUE entirely (M0143-0010), so
	// each member is checked in chain order.
	eachHeapChainMember(slot.Page(), ptr.Offset, func(tuple storage.HeapTuple, at uint16) bool {
		// In-flight other-xact insert: must wait. A sub-XID of our own
		// transaction tree must never enter this branch (the row is live and
		// the caller raises 23505 instead), or the wait blocks forever on
		// goopg's own subtransaction. M0134-0077.
		if openForeignXID(c.ctx, tuple.Header.Xmin) {
			c.holder, conflict = tuple.Header.Xmin, true
			return false
		}
		if !tupleHoldsUniqueKey(c.ctx, tuple.Header) {
			return true // dead member — try the HOT successor
		}
		// Whether the key stays is decided by the open deleter.
		conflict = true
		if c.holder = openForeignDeleter(c.ctx, tuple.Header); c.holder == storage.InvalidTransactionID {
			c.row = storage.ItemPointer{Block: ptr.Block, Offset: at}
		}
		return false
	})
	return conflict, nil
}

// uniqueViolation is the error for a duplicate of the live row at conflict.
func uniqueViolation(ctx *Context, tbl *catalog.Table, rel storage.RelFileNode, idxName, detail string, conflict storage.ItemPointer) error {
	if ctx.Tx.Isolation == transam.IsolationSerializable {
		// _bt_check_unique looks for a serialization failure first: 40001 if this
		// transaction is the pivot of a dangerous structure (read-write-unique
		// specs, M0118-0001).
		if err := ssiRecordTupleWrite(ctx, rel, conflict.Block, conflict.Offset); err != nil {
			return err
		}
	}
	return (&ExecError{
		Code:    "23505",
		Message: fmt.Sprintf("duplicate key value violates unique constraint %q", idxName),
		Detail:  detail,
	}).aboutConstraint(tbl, idxName)
}

// indexTupleForm makes the index tuples of an index whose key columns have the usual
// types, as pgIndexTupleKey does with FormPGIndexTuple, in one buffer.
type indexTupleForm struct {
	cols *catalog.Column // the first of the columns it is for
	at   []int           // the places of the key columns; nil: use the general code
	buf  []byte
}

func newIndexTupleForm(ctx *Context, idx *catalog.Index, cols []catalog.Column) *indexTupleForm {
	desc := ctx.pgIndexKeyDesc(idx)
	if len(cols) == 0 {
		return &indexTupleForm{}
	}
	f := &indexTupleForm{cols: &cols[0]}
	if desc == nil || indexHasExprKey(idx) || desc.NKeyAtts() != len(idx.Columns) {
		return f
	}
	var places []int
	for i, name := range idx.Columns {
		at := columnPosition(cols, name)
		if at < 0 || desc.Attrs[i].Storage == 'p' && desc.Attrs[i].Len < 0 {
			return f
		}
		places = append(places, at)
	}
	f.at = places
	return f
}

// key returns the tuple for row, in f's buffer. ok is false for a row with a NULL or a
// value that needs the general code.
func (f *indexTupleForm) key(cols []catalog.Column, row Row, ptr storage.ItemPointer) (key []byte, ok bool) {
	if f.at == nil {
		return nil, false
	}
	var header [nbtree.SizeOfIndexTupleData]byte
	out := append(f.buf[:0], header[:]...)
	info := 0
	for _, at := range f.at {
		if at >= len(row) || row[at].IsNull() {
			return nil, false
		}
		if out, ok = appendUsualValue(out, &cols[at], &row[at]); !ok {
			return nil, false
		}
		if !fixedWidthIndexType(cols[at].Type.Name) {
			info = nbtree.IndexVarMask
		}
	}
	out = appendPadding(out, 8)
	f.buf = out
	nbtree.PutPGItemPointer(out, ptr)
	binary.LittleEndian.PutUint16(out[6:], uint16(info|len(out)))
	return out, true
}

// fixedWidthIndexType reports a type of appendUsualValue that is no varlena.
func fixedWidthIndexType(name string) bool {
	switch name {
	case "int4", "integer", "int", "int8", "bigint", "date", "timestamp", "timestamptz":
		return true
	}
	return false
}

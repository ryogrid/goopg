package executor

// applyworker_lookup.go — how the apply worker finds the local row an
// UPDATE or DELETE names (M0149-0054a, subscription/t/032_subscribe_use_index.pl).
//
// PG (logical/relation.c FindLogicalRepLocalIndex, execReplication.c
// RelationFindReplTupleByIndex / RelationFindReplTupleSeq):
//
//   - the local index is the replica identity index or the primary key
//     (GetRelationIdentityOrPK); failing that, when the publisher sends the
//     whole old row (REPLICA IDENTITY FULL), the first index in OID order
//     that IsIndexUsableForReplicaIdentityFull accepts — a btree or hash
//     index, not partial, whose leftmost key is a plain column present in
//     the remote relation;
//   - the lookup scans that index with equality keys on its plain columns,
//     rechecks the whole tuple when the index is not the identity, and stops
//     at the FIRST match; with no index it scans the heap for the first
//     match. Each index lookup is one index scan (pgstat_count_index_scan:
//     pg_stat_all_indexes.idx_scan).
//
// Exactly one tuple is updated or deleted: goopg's earlier heap scan
// deleted every matching row, so a REPLICA IDENTITY FULL UPDATE of one of
// several identical rows removed all of them and inserted one back.

import (
	"slices"
	"sort"

	"golang.org/x/text/collate"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// applyLocalIndex is FindLogicalRepLocalIndex for local table tbl. claimed
// marks the local columns a remote attribute maps onto (applyRel.claimed);
// nil treats every column as present.
func applyLocalIndex(ctx *Context, tbl *catalog.Table, remote *xlog.DecodedRelation, claimed []bool) *catalog.Index {
	if ctx == nil || ctx.Catalog == nil || tbl == nil {
		return nil
	}
	idxs := append([]*catalog.Index(nil), ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))...)
	// RelationGetIndexList returns the indexes in OID order.
	sort.Slice(idxs, func(i, j int) bool { return idxs[i].OID < idxs[j].OID })
	// GetRelationIdentityOrPK: RelationGetReplicaIndex (the USING INDEX
	// index, or the primary key under DEFAULT), else the primary key.
	if catalog.ReplIdentOrDefault(tbl.ReplicaIdentity)[0] == 'i' {
		for _, idx := range idxs {
			if idx.IsReplicaIdentity && idx.IsImmediate() {
				return idx
			}
		}
	}
	for _, idx := range idxs {
		if idx.Primary && idx.IsImmediate() {
			return idx
		}
	}
	if remote == nil || remote.Replident != 'f' {
		return nil
	}
	for _, idx := range idxs {
		if applyIndexUsableForReplicaIdentityFull(tbl, idx, claimed) {
			return idx
		}
	}
	return nil
}

// applyIndexUsableForReplicaIdentityFull is IsIndexUsableForReplicaIdentityFull:
// an access method with amgettuple and an equality strategy (btree, hash),
// not partial, and a leftmost key that is a plain column the remote
// relation has.
func applyIndexUsableForReplicaIdentityFull(tbl *catalog.Table, idx *catalog.Index, claimed []bool) bool {
	switch idx.Method {
	case "", "btree", "hash":
	default:
		return false
	}
	if idx.HasPredicate || idx.Predicate != nil || len(idx.Columns) == 0 || idx.Columns[0] == "" {
		return false
	}
	if len(idx.ColExprs) > 0 && idx.ColExprs[0] != nil {
		return false
	}
	pos := columnPosition(tbl.Columns, idx.Columns[0])
	if pos < 0 {
		return false
	}
	return claimed == nil || (pos < len(claimed) && claimed[pos])
}

func columnPosition(cols []catalog.Column, name string) int {
	for i, c := range cols {
		if c.Name == name && !c.Dropped {
			return i
		}
	}
	return -1
}

// applyFoundTuple is the located row: its heap TID (the visible chain
// member) and a copy of its decoded columns.
type applyFoundTuple struct {
	ptr  storage.ItemPointer
	row  Row
	xmin uint32
}

// applyFindTuple finds the first visible row of rel matching keyRow
// (rowMatchesKeyCollated), through idx when one is given and a probe can be
// built, by heap scan otherwise. A nil result means no row matched.
func applyFindTuple(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, keyRow Row, idx *catalog.Index) (*applyFoundTuple, error) {
	return applyFindTupleOpts(ctx, rel, tbl, cols, keyRow, idx, nil, true, ctx.tupleVisible)
}

// applyLockTuple finds the row that a change is for and locks it
// (RelationFindReplTupleByIndex, RelationFindReplTupleSeq). A row that another
// transaction is changing or inserting is waited for; after each wait the search
// starts again, as the row may have another key then, or be gone.
func applyLockTuple(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, keyRow Row, idx *catalog.Index) (*applyFoundTuple, error) {
	for {
		if err := checkInterrupts(ctx); err != nil {
			return nil, err
		}
		xwait := storage.InvalidTransactionID
		found, err := applyFindTupleOpts(ctx, rel, tbl, cols, keyRow, idx, nil, true, func(h *storage.HeapTupleHeader) (visible bool) {
			visible, xwait = ctx.tupleVisibleDirty(h)
			return visible
		})
		if err != nil || found == nil {
			return nil, err
		}
		if xwait != storage.InvalidTransactionID {
			if err := waitForXact(ctx, xwait, nil); err != nil {
				return nil, err
			}
			applyFreshSnapshot(ctx)
			continue
		}
		t := &rowTarget{ctx: ctx, rel: rel, cols: cols, ptr: found.ptr, req: multixact.StatusUpdate}
		s, tup, err := t.pin()
		if err != nil {
			return nil, err
		}
		if s == nil {
			// Locked by others, or changed since the search.
			err := waitForConflictingRowLock(ctx, rel, t.ptr.Block, t.ptr.Offset, t.req)
			ctx.releaseTupleLock(rel, t.ptr)
			if err != nil {
				return nil, err
			}
			applyFreshSnapshot(ctx)
			continue
		}
		o := &lockRowsOp{ctx: ctx, lockStrength: storage.HeapXmaxExclLock, lockKeysUpdated: true}
		err = o.stampOwnLock(s, rel, t.ptr, tup.Header)
		s.Unlock()
		ctx.Pool.Unpin(s)
		return found, err
	}
}

// tupleVisibleDirty is HeapTupleSatisfiesDirty: changes of open transactions
// count. xwait is the one that inserted the version or is deleting it.
func (c *Context) tupleVisibleDirty(h *storage.HeapTupleHeader) (visible bool, xwait storage.TransactionID) {
	if h.Xmin != storage.FrozenTransactionID && !storage.HeapXminIsFrozen(h.Infomask) {
		if storage.HeapXminIsInvalid(h.Infomask) || c.TxnMgr.HasAbortedXID(h.Xmin) {
			return false, 0
		}
		if !c.isOwnXID(h.Xmin) {
			switch c.xidStatus(h.Xmin) {
			case transam.XidVisInProgress:
				return true, h.Xmin
			case transam.XidVisAborted:
				return false, 0
			}
		}
	}
	switch st, f := c.heapTupleUpdateStatus(h, storage.ItemPointer{}); st {
	case tmOK:
		return true, 0
	case tmBeingModified:
		return true, f.xmax
	}
	return false, 0
}

// applyFindTupleOpts is applyFindTuple for the versions that see accepts, ignoring
// the tuple at skip (the row
// an UPDATE is replacing, when looking for another row with its new key).
// countScan says whether an index
// lookup counts as an index scan (pg_stat_all_indexes.idx_scan). The
// row-locating lookup does (RelationFindReplTupleByIndex); the unique-
// conflict search does not — PG detects a conflict while inserting the
// index entry (_bt_check_unique), which counts no scan.
func applyFindTupleOpts(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, keyRow Row, idx *catalog.Index, skip *storage.ItemPointer, countScan bool, see func(*storage.HeapTupleHeader) bool) (*applyFoundTuple, error) {
	colls := nondeterministicCollators(ctx, cols)
	keyRow, err := applyStoredForm(ctx, cols, keyRow)
	if err != nil {
		return nil, err
	}
	if idx != nil && tbl != nil {
		if found, used, err := applyFindTupleByIndex(ctx, rel, tbl, cols, keyRow, idx, colls, skip, countScan, see); used || err != nil {
			return found, err
		}
	}
	return applyFindTupleSeq(ctx, rel, cols, keyRow, colls, skip, see)
}

// applyStoredForm returns keyRow with its values as a scan gives them: what
// arrives is the text of most types.
func applyStoredForm(ctx *Context, cols []catalog.Column, keyRow Row) (Row, error) {
	out := slices.Clone(keyRow)
	for i, d := range out {
		if i >= len(cols) || d.Kind != KindString {
			continue
		}
		enc, err := encodeValuePGCtx(cols[i].Type, d, ctx, 0)
		if err == nil {
			out[i], err = ctx.decodeValue(cols[i].Type, enc, array.DefaultOutputStyle())
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// applyRowMatches is rowMatchesKeyCollated for a stored row, whose out-of-line
// values are read only if the rest matches. The row that matches has them.
func applyRowMatches(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row, keyRow Row, colls []*collate.Collator) (Row, bool, error) {
	if !needsDetoast(row) {
		return row, rowMatchesKeyCollated(row, keyRow, colls), nil
	}
	inline := slices.Clone(keyRow)
	for i := range inline {
		if i < len(row) && row[i].Kind == KindToastPointer {
			if inline[i].Kind == KindNull && inline[i].Int != 0 {
				return row, false, nil
			}
			inline[i] = NullDatum
		}
	}
	if !rowMatchesKeyCollated(row, inline, colls) {
		return row, false, nil
	}
	full, err := DetoastRow(ctx, rel, cols, row)
	return full, err == nil && rowMatchesKeyCollated(full, keyRow, colls), err
}

// applyFindTupleByIndex is RelationFindReplTupleByIndex. used is false when
// the index cannot serve this key (no plain leading column with a value, or
// an index whose entries may omit NULL-keyed rows), and the caller scans the
// heap instead.
func applyFindTupleByIndex(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, keyRow Row, idx *catalog.Index, colls []*collate.Collator, skip *storage.ItemPointer, countScan bool, see func(*storage.HeapTupleHeader) bool) (*applyFoundTuple, bool, error) {
	// An index that does not store NULL-keyed entries (the blob format, or a
	// cluster without the capability — goopg's interim guard) omits a row
	// with a NULL key, so it can serve the lookup only when the row being
	// looked for has an entry: a value in every plain key column, and a key
	// the maintenance path would file for it (indexEntryKey, or
	// encodeExprIndexKey for an expression index — NULL expressions file
	// nothing). A matching row has the same key-column values, hence the
	// same entry.
	if !catalog.IndexHasNullKeyedEntries(idx) && !applyIndexHasEntryFor(ctx, idx, tbl, cols, keyRow) {
		return nil, false, nil
	}
	// goopg's index keys compare bytewise: a key column with a
	// nondeterministic collation (equal values with different bytes, 'FOO'
	// = 'foo') cannot be probed, so the collation-aware heap scan decides
	// (012_collation; PG's index compares under the collation).
	for _, name := range idx.Columns {
		if p := columnPosition(tbl.Columns, name); p >= 0 && p < len(colls) && colls[p] != nil {
			return nil, false, nil
		}
	}
	// Equality on the leading plain key columns the key row has a value
	// for (build_replindex_scan_key keys every plain column; the rest are
	// rechecked below, as tuples_equal does for a non-identity index).
	var parts []indexProbeKeyPart
	for i, name := range idx.Columns {
		if name == "" || (i < len(idx.ColExprs) && idx.ColExprs[i] != nil) {
			break
		}
		p := columnPosition(tbl.Columns, name)
		if p < 0 || p >= len(keyRow) || keyRow[p].IsNull() {
			break
		}
		parts = append(parts, indexProbeKeyPart{col: &tbl.Columns[p], val: keyRow[p]})
	}
	if len(parts) == 0 {
		return nil, false, nil
	}
	lo, encErr := ctx.indexProbeKey(idx, parts)
	if encErr != nil {
		return nil, false, nil
	}
	hi := ctx.compositeUpperBound(idx, lo)
	tree, err := openIndexBTree(ctx, idx, ctx.Catalog.IndexRelFileNode(idx))
	if err != nil {
		return nil, false, nil
	}
	if countScan {
		recordApplyIndexScan(ctx, idx.OID)
	}
	var found *applyFoundTuple
	scanRow := make(Row, len(cols))
	err = tree.RangeScan(lo, hi, func(_ []byte, ptr storage.ItemPointer) (bool, error) {
		s, perr := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
		if perr != nil {
			return false, perr
		}
		var bad error
		s.RLock()
		eachHeapChainMember(s.Page(), ptr.Offset, func(t storage.HeapTuple, mslot uint16) bool {
			if !see(&t.Header) {
				return true
			}
			here := storage.ItemPointer{Block: ptr.Block, Offset: mslot}
			if skip != nil && here == *skip {
				return false
			}
			if err := ctx.decodeHeapTupleInto(scanRow, cols, t, nil); err != nil {
				bad = unreadableTuple(rel, here, err)
			} else if row, ok, err := applyRowMatches(ctx, rel, cols, scanRow, keyRow, colls); err != nil {
				bad = err
			} else if ok {
				found = &applyFoundTuple{ptr: here, row: slices.Clone(row), xmin: uint32(t.Header.Xmin)}
			}
			return false
		})
		s.RUnlock()
		ctx.Pool.Unpin(s)
		return found == nil, bad
	})
	if err != nil {
		return nil, true, err
	}
	return found, true, nil
}

// applyIndexHasEntryFor reports whether idx files an entry for keyRow, by
// the same key builders maintainUniqueIndexesForInsert uses.
func applyIndexHasEntryFor(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, keyRow Row) bool {
	for _, name := range idx.Columns {
		if name == "" {
			continue
		}
		p := columnPosition(tbl.Columns, name)
		if p < 0 || p >= len(keyRow) || keyRow[p].IsNull() {
			return false
		}
	}
	key, err := ctx.indexEntryKey(idx, cols, keyRow, storage.ItemPointer{})
	if err != nil {
		return false
	}
	if key == nil && ctx.pgIndexKeyDesc(idx) == nil {
		key, err = encodeExprIndexKey(ctx, idx, tbl, keyRow)
		if err != nil {
			return false
		}
	}
	return key != nil
}

// applyFindTupleSeq is RelationFindReplTupleSeq: the first visible heap
// row matching keyRow.
func applyFindTupleSeq(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, keyRow Row, colls []*collate.Collator, skip *storage.ItemPointer, see func(*storage.HeapTupleHeader) bool) (*applyFoundTuple, error) {
	var found *applyFoundTuple
	err := scanHeap(ctx, rel, cols, see, func(ptr storage.ItemPointer, tuple storage.HeapTuple, row Row) (bool, error) {
		if skip != nil && ptr == *skip {
			return false, nil
		}
		row, ok, err := applyRowMatches(ctx, rel, cols, row, keyRow, colls)
		if ok {
			found = &applyFoundTuple{ptr: ptr, row: row, xmin: uint32(tuple.Header.Xmin)}
		}
		return ok, err
	})
	return found, err
}

// applyDeleteTuple is simple_table_tuple_delete for the row that applyLockTuple
// found.
func applyDeleteTuple(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, ptr storage.ItemPointer) error {
	return applyStampTuple(&rowTarget{ctx: ctx, rel: rel, cols: cols, ptr: ptr, req: multixact.StatusUpdate, deletes: true}, "delete")
}

// applyStampTuple marks the version as deleted. It is locked, so that only a
// trigger can have changed it since.
func applyStampTuple(t *rowTarget, what string) error {
	ok, err := t.stamp(false)
	if err == nil && !ok {
		err = t.invisible(what)
	}
	return err
}

// applyColumnsUnchanged says whether an update leaves the columns of all indexes
// as they are (hot), and those that a foreign key can refer to (keys), as
// HeapDetermineColumnsInfo does: by the bytes of the values.
func applyColumnsUnchanged(ctx *Context, tbl *catalog.Table, oldRow, newRow Row) (hot, keys bool) {
	same := func(name string) bool {
		if name == "" {
			return true // an expression: indexExpressionColumns
		}
		i := columnPosition(tbl.Columns, name)
		if i < 0 || i >= len(oldRow) || i >= len(newRow) {
			return false
		}
		a, b := oldRow[i], newRow[i]
		if a.IsNull() || b.IsNull() {
			return a.IsNull() && b.IsNull()
		}
		if a.Kind != b.Kind {
			stored, err := applyStoredForm(ctx, tbl.Columns[i:i+1], Row{b})
			if err != nil {
				return false // the change itself reports it
			}
			b = stored[0]
		}
		return a.Kind == b.Kind && a.Kind != KindToastPointer && a.Flags == b.Flags && a.Format() == b.Format()
	}
	hot, keys = true, true
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		for _, name := range idx.Columns {
			if !same(name) {
				hot, keys = false, keys && !isKeyIndex(idx)
			}
		}
		for _, names := range [][]string{idx.IncludeColumns, indexPredicateColumns(ctx.inMemory(), idx, tbl), indexExpressionColumns(ctx.inMemory(), idx, tbl)} {
			hot = hot && !slices.ContainsFunc(names, func(name string) bool { return !same(name) })
		}
	}
	return hot, keys
}

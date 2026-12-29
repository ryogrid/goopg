package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// clusterRel is cluster_rel: it writes tbl into a new file, in the order of idx
// or, for VACUUM FULL, without idx in the order of the old file. The caller holds
// the lock of lockForRewrite.
func clusterRel(ctx *Context, tbl *catalog.Table, idx *catalog.Index, verbose bool) error {
	if tbl.IsMatView && !tbl.IsPopulated {
		return nil
	}
	restore, err := restrictSearchPath(ctx)
	if err != nil {
		return err
	}
	defer restore()
	oldRel := ctx.Catalog.RelFileNode(tbl)
	horizon := indexBuildHorizon(ctx, tbl)
	// It freezes all that it can: the ages of the settings are for a VACUUM that
	// has a choice (copy_table_data).
	ages := vacuum.DefaultFreezeAges()
	ages.MinAge, ages.MultiMinAge = 0, 0
	opts := vacuum.VacuumOptions{MultiXact: ctx.MultiXact, Horizon: horizon}
	freezing, err := StartFreezing(&opts, ctx.Pool, ctx.TxnMgr, ctx.Catalog, tableCatalogHeapDBOid(ctx), tbl, ages)
	if err != nil {
		return err
	}
	copyHeap := &vacuum.Rewrite{Pool: ctx.Pool, Mgr: ctx.TxnMgr, MultiXact: ctx.MultiXact, Old: oldRel, Cutoffs: *opts.Cutoffs,
		Reserve: storage.BlockSize * (100 - ctx.heapFillfactor(oldRel)) / 100,
		Delay:   &vacuum.Delay{Interrupt: func() error { return checkInterrupts(ctx) }},
	}
	name := schemaQualify(tbl.QualifiedName())
	switch {
	case idx == nil:
		analyzeInfo(ctx, verbose, "vacuuming \"%s\"", name)
	default:
		if idx.Method == "btree" {
			if copyHeap.Order, err = clusterOrder(ctx, copyHeap, tbl, idx); err != nil {
				return err
			}
		}
		analyzeInfo(ctx, verbose, "clustering \"%s\" using sequential scan and sort", name)
	}
	copyHeap.Reform = withoutDroppedColumns(ctx, tbl)

	w, err := beginTableRewrite(ctx, tbl)
	if err != nil {
		return err
	}
	into := func(rel storage.RelFileNode) func(storage.BlockNumber, storage.Page) error {
		return func(blk storage.BlockNumber, page storage.Page) error { return appendPageCopy(ctx, rel, blk, page) }
	}
	copyHeap.Append = into(w.newRel)
	st, err := copyHeap.Run()
	var toastStats vacuum.RewriteStats
	if err == nil && w.hasOld {
		// The chunks of a value have the xmin and xmax of its row, so the same
		// ones stay. They keep their identifiers.
		toast := *copyHeap
		toast.Old, toast.Order, toast.Reform, toast.Reserve, toast.Append = w.oldToast, nil, nil, 0, into(w.newToast)
		toastStats, err = toast.Run()
		if err == nil {
			err = w.indexToast()
		}
	}
	if err != nil {
		w.abandon()
		return rewriteError(err)
	}
	if verbose && ctx.SendNotice != nil {
		ctx.SendNotice("INFO", "00000", fmt.Sprintf("\"%s\": found %d removable, %d nonremovable row versions in %d pages", name, st.Removed, st.Live+st.RecentlyDead, st.OldPages),
			fmt.Sprintf("%d dead row versions cannot be removed yet.", st.RecentlyDead), "", "")
	}
	o := &ddlOp{ctx: ctx}
	if err := w.swap(); err != nil {
		return err
	}
	if err := o.rebuildAfterRewrite(tbl, int64(st.Live), false); err != nil {
		return err
	}
	// Unlike a table that has new contents, this one is counted without an index.
	if err := setRewriteStats(ctx, tbl, true, int64(st.Live)); err != nil {
		return err
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok && w.hasOld {
		ofToast := *freezing
		ofToast.tbl = im.ToastTable(tbl)
		if err := ofToast.Finish(vacuum.Stats{NewRelFrozenXID: toastStats.FrozenXID, NewRelMinMXID: toastStats.MinMulti}); err != nil {
			return err
		}
	}
	return freezing.Finish(vacuum.Stats{NewRelFrozenXID: st.FrozenXID, NewRelMinMXID: st.MinMulti})
}

func rewriteError(err error) error {
	var ee *ExecError
	if errors.As(err, &ee) {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// clusterOrder has the places of the table's tuples, dead ones left out, in the
// order of idx.
func clusterOrder(ctx *Context, heap *vacuum.Rewrite, tbl *catalog.Table, idx *catalog.Index) ([]storage.ItemPointer, error) {
	cols := make([]*catalog.Column, len(idx.Columns))
	for i, name := range idx.Columns {
		if name == "" {
			continue
		}
		col, ok := ctx.Catalog.LookupColumn(tbl, name)
		if !ok {
			return nil, &ExecError{Code: "42703", Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name)}
		}
		cols[i] = col
	}
	exprs, _, err := indexBuildExprs(ctx.inMemory(), idx, tbl)
	if err != nil {
		return nil, err
	}
	var entries []nbtree.BulkEntry
	order := []storage.ItemPointer{}
	var last []storage.ItemPointer // those without a key
	err = heap.Scan(func(tid storage.ItemPointer, raw []byte) error {
		if heap.Dead(raw) {
			// The chains need them: a dead version ends the wait for it.
			last = append(last, tid)
			return nil
		}
		tup, err := storage.ParseHeapTuple(raw)
		if err != nil {
			return unreadableTuple(heap.Old, tid, err)
		}
		row, err := ctx.decodeHeapTuple(tbl.Columns, tup)
		if err != nil {
			return unreadableTuple(heap.Old, tid, err)
		}
		key, _, kerr := ctx.indexBuildEntryKey(idx, cols, exprs, row, tid, 0)
		if kerr != nil {
			return kerr
		}
		if key == nil {
			last = append(last, tid)
			return nil
		}
		entries = append(entries, nbtree.BulkEntry{Key: append([]byte(nil), key...), Ptr: tid})
		return nil
	})
	if err != nil {
		return nil, rewriteError(err)
	}
	sortBuildEntriesFindDuplicate(ctx.pgIndexKeyDesc(idx), entries)
	for _, e := range entries {
		order = append(order, e.Ptr)
	}
	return append(order, last...), nil
}

// withoutDroppedColumns returns what removes the values of dropped columns from a
// tuple (reform_and_rewrite_tuple), or nil if there are none.
func withoutDroppedColumns(ctx *Context, tbl *catalog.Table) func([]byte) ([]byte, error) {
	dropped := false
	for i := range tbl.Columns {
		dropped = dropped || tbl.Columns[i].Dropped
	}
	if !dropped {
		return nil
	}
	return func(raw []byte) ([]byte, error) {
		tup, err := storage.ParseHeapTuple(raw)
		if err != nil {
			return nil, err
		}
		row, err := ctx.decodeHeapTuple(tbl.Columns, tup)
		if err != nil {
			return nil, err
		}
		for i := range tbl.Columns {
			if tbl.Columns[i].Dropped {
				row[i] = NullDatum
			}
		}
		body, err := EncodeRowPGCtx(tbl.Columns, row, ctx, 0)
		if err != nil {
			return nil, err
		}
		out := storage.NewHeapTupleWithNulls(tup.Header.Xmin, tup.Header.Xmax, NullBitmapPG(row), body)
		hoff := out.Header.Hoff
		out.Header = tup.Header
		out.Header.Hoff = hoff
		out.Header.SetNatts(len(tbl.Columns))
		out.Header.Infomask = out.Header.Infomask&^(storage.HeapHasVarWidth|storage.HeapHasExternal) | storage.HeapHasNull
		if pgRowHasVarWidth(tbl.Columns, row) {
			out.Header.Infomask |= storage.HeapHasVarWidth
		}
		if pgRowHasExternal(tbl.Columns, row) {
			out.Header.Infomask |= storage.HeapHasExternal
		}
		return out.MarshalBinary()
	}
}

// clusterableIndex finds the index for CLUSTER and CLUSTER ON. It is in the
// schema of the table (check_index_is_clusterable).
func clusterableIndex(ctx *Context, tbl *catalog.Table, name string) (*catalog.Index, error) {
	var idx *catalog.Index
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, i := range ctx.Catalog.IndexesOnTable(tbl, db) {
		if i.Name == name {
			idx = i
		}
	}
	if idx == nil {
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			if other, ok := im.LookupIndex(parser.ObjectName{Schema: tbl.Schema, Name: name}, db); ok && other != nil {
				return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not an index for table \"%s\"", name, tbl.Name)}
			}
		}
		return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("index \"%s\" for table \"%s\" does not exist", name, tbl.Name)}
	}
	return idx, checkClusterable(idx)
}

func checkClusterable(idx *catalog.Index) error {
	refuse := func(format string) error {
		return &ExecError{Code: "0A000", Message: fmt.Sprintf(format, idx.Name)}
	}
	switch {
	case idx.DeclaredHash || !strings.EqualFold(idx.Method, "btree") && !strings.EqualFold(idx.Method, "gist"):
		return refuse("cannot cluster on index \"%s\" because access method does not support clustering")
	case idx.HasPredicate:
		return refuse("cannot cluster on partial index \"%s\"")
	case idx.Invalid:
		return refuse("cannot cluster on invalid index \"%s\"")
	}
	return nil
}

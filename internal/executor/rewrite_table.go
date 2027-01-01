package executor

import (
	"crypto/sha256"
	"fmt"
	"math"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Statements that give a table new contents (TRUNCATE, ALTER COLUMN TYPE,
// DROP COLUMN, REFRESH MATERIALIZED VIEW) write them into a new file and switch
// the table to it, as RelationSetNewRelfilenumber (relcache.c) and
// make_new_heap / finish_heap_swap (cluster.c) do. The old file is removed at
// commit and the new one at abort, so neither a ROLLBACK nor a crash needs a
// copy of the old pages.

// tableRewrite is the switch of one table to new files.
type tableRewrite struct {
	ctx              *Context
	tbl              *catalog.Table
	oldRel, newRel   storage.RelFileNode
	oldToast         storage.RelFileNode
	newToast         storage.RelFileNode
	oldIndex         storage.RelFileNode // of the TOAST relation
	newIndex         storage.RelFileNode
	hasOld, hasToast bool // the TOAST files exist
	scheduled        bool // the new files go at abort without our help
}

// lockForRewrite locks tbl against readers and writers to the end of the
// transaction and waits for a VACUUM of it that has no lock identity to end.
func (c *Context) lockForRewrite(tbl *catalog.Table) error {
	if tbl.ForeignServerName != "" || c.Pool == nil {
		return c.lockRelationExclusive(c.Catalog.RelFileNode(tbl))
	}
	if err := c.lockRelationExclusive(c.Catalog.RelFileNode(tbl)); err != nil {
		return err
	}
	vacuum.LockRelationForVacuum(c.Catalog.RelFileNode(tbl))()
	return nil
}

// RelationLockedExclusively reports whether a transaction holds
// AccessExclusiveLock on the relation with this OID, so that its file may be
// about to change. A VACUUM asks after it has taken the relation's gate: a
// rewrite takes its lock first and then waits for the gate.
func RelationLockedExclusively(dbOid, relid uint32) bool {
	return relationLockedByOther(dbOid, relid, 0)
}

// vacuumIdentity is a lock identity that no session gets: they count from 1. The
// VACUUM gate keeps two of its users apart.
const vacuumIdentity = lmgr.BackendID(math.MaxUint32)

// TruncateLocker is VacuumOptions.LockForTruncate for the relation, with the lock
// identity self, or, if that is 0, as autovacuum has none, with vacuumIdentity.
// Nothing locks a system catalog that it reads, so their pages stay.
func TruncateLocker(dbOid, relid uint32, self lmgr.BackendID) func() (vacuum.TruncateLock, bool) {
	if relid < firstNormalObjectOID {
		return nil
	}
	if self == 0 {
		self = vacuumIdentity
	}
	tag := lmgr.LockTag{DB: dbOid, Rel: relid}
	return func() (vacuum.TruncateLock, bool) {
		if tableLockMgr.TryAcquire(self, tag, lmgr.AccessExclusiveLock) != nil {
			return vacuum.TruncateLock{}, false
		}
		return vacuum.TruncateLock{
			Release: func() { tableLockMgr.Release(self, tag, lmgr.AccessExclusiveLock) },
			Wanted:  func() bool { return len(tableLockMgr.Waiters(tag)) > 0 },
		}, true
	}
}

func relationLockedByOther(dbOid, relid uint32, self lmgr.BackendID) bool {
	for b, modes := range tableLockMgr.Holders(lmgr.LockTag{DB: dbOid, Rel: relid}) {
		if b != self && modes&(1<<lmgr.AccessExclusiveLock) != 0 {
			return true
		}
	}
	return false
}

// gateRelation takes tbl's VACUUM gate for a VACUUM or ANALYZE that has waited
// for its relation lock, and returns the file to work on. A rewrite can have
// come between the two: then it waits for that transaction and starts again.
// ok is false when skipLocked is set and it would have to wait.
func (c *Context) gateRelation(tbl *catalog.Table, mode lmgr.Mode, skipLocked bool) (rel storage.RelFileNode, release func(), ok bool, err error) {
	self := c.BackendID
	if c.TxnLockBackendID != 0 {
		self = c.TxnLockBackendID
	}
	for {
		rel = c.Catalog.RelFileNode(tbl)
		if skipLocked {
			if release, ok = vacuum.TryLockRelationForVacuum(rel); !ok {
				return rel, nil, false, nil
			}
		} else {
			release = vacuum.LockRelationForVacuum(rel)
		}
		tag := c.relLockTag(rel)
		if !relationLockedByOther(tag.DB, tag.Rel, self) && c.Catalog.RelFileNode(tbl) == rel {
			return rel, release, true, nil
		}
		release()
		if skipLocked {
			return rel, nil, false, nil
		}
		if err := c.lockForMaintenance(rel, mode); err != nil {
			return rel, nil, false, err
		}
	}
}

// newRelFileNumber draws a file number for a new version of rel from the OID
// counter (GetNewRelFileNumber): one that has no file yet, nor one under the
// numbers its TOAST relation and that one's index would get. A crash can leave a
// file without owner.
func newRelFileNumber(ctx *Context, rel storage.RelFileNode) storage.RelFileNode {
	rel.Fork = storage.MainFork
	for {
		rel.RelOid = ctx.Catalog.AllocOID()
		if !RelFileTaken(ctx.Pool.Manager(), rel) {
			return rel
		}
	}
}

// RelFileTaken says whether the number of rel, or one that its TOAST relation and
// that one's index would get, has a file.
func RelFileTaken(mgr *storage.Manager, rel storage.RelFileNode) bool {
	return mgr.Exists(rel) || mgr.Exists(ToastRelFor(rel)) || mgr.Exists(ToastIndexFor(rel))
}

// beginTableRewrite creates empty files for tbl and, if it has one, for its
// TOAST relation. The caller fills them and calls swap.
func beginTableRewrite(ctx *Context, tbl *catalog.Table) (*tableRewrite, error) {
	return beginTableRewriteIn(ctx, tbl, nil)
}

// beginTableRewriteIn is beginTableRewrite with the new file in a tablespace
// of its own.
func beginTableRewriteIn(ctx *Context, tbl *catalog.Table, tablespace *uint32) (*tableRewrite, error) {
	w := &tableRewrite{ctx: ctx, tbl: tbl, oldRel: ctx.Catalog.RelFileNode(tbl)}
	mgr := ctx.Pool.Manager()
	w.oldToast = ToastRelFor(w.oldRel)
	w.hasOld = mgr.Exists(w.oldToast)
	target := w.oldRel
	if tablespace != nil {
		target.TblOid = *tablespace
	}
	w.newRel = newRelFileNumber(ctx, target)
	w.newToast = ToastRelFor(w.newRel)
	w.oldIndex, w.newIndex = ToastIndexFor(w.oldRel), ToastIndexFor(w.newRel)
	w.hasToast = w.hasOld || catalog.TableHasToastRelation(tbl)
	// A TOAST relation with an OID of its own keeps it, and it and its index
	// get new files with numbers from the OID counter, as CLUSTER / VACUUM FULL
	// swap the TOAST relation by content (swap_relation_files). M0150-0088.
	if tbl.PGToastRelOID != 0 && w.hasToast {
		w.newToast = newRelFileNumber(ctx, w.newToast)
		w.newIndex = newRelFileNumber(ctx, w.newIndex)
		RegisterToastRelOverride(w.newRel, w.newToast.RelOid)
		RegisterToastIndexOverride(w.newRel, w.newIndex.RelOid)
	}
	// The values that are written to them get the OID and the settings of the table.
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		im.NoteRelfilenumber(w.newRel.DBOid, w.newRel.RelOid, tbl.OID)
		im.NoteRelfilenumber(w.newToast.DBOid, w.newToast.RelOid, tbl.ToastOID())
		im.NoteRelfilenumber(w.newIndex.DBOid, w.newIndex.RelOid, tbl.ToastIndexOID())
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return nil, err
	}
	if err := w.create(w.newRel, tbl.Unlogged); err != nil {
		return nil, err
	}
	if w.hasToast {
		created := func(ctx *Context, rel storage.RelFileNode, heap bool) bool {
			w.scheduled = createdRelationStorage(ctx, rel, heap)
			return w.scheduled
		}
		if err := createToastFiles(ctx, tbl, w.newToast, w.newIndex, created); err != nil {
			w.abandon()
			return nil, err
		}
	}
	return w, nil
}

// create makes one empty file with the persistence of the table.
func (w *tableRewrite) create(rel storage.RelFileNode, unlogged bool) error {
	ctx := w.ctx
	if w.tbl.Temp {
		if backend, ok := tempBackendNumber(w.tbl.TempOwner); ok {
			ctx.Pool.SetRelTemp(rel, backend)
		}
	}
	if unlogged {
		ctx.Pool.SetRelUnlogged(rel, true)
	}
	if err := ctx.Pool.CreateFile(rel); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	w.scheduled = createdRelationStorage(ctx, rel, true)
	if !unlogged {
		return nil
	}
	init := rel
	init.Fork = storage.InitFork
	if err := ctx.Pool.CreateFile(init); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if err := ctx.Pool.LogSmgrCreate(init, ctx.Tx.XID); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	return nil
}

// abandon removes the new files after an error, unless the abort does it.
func (w *tableRewrite) abandon() {
	if w.scheduled {
		return
	}
	_ = removeRelationStorage(w.ctx.Pool, w.ctx.FSM, w.ctx.VM, w.newRel, true)
	if w.hasToast {
		_ = removeRelationStorage(w.ctx.Pool, w.ctx.FSM, w.ctx.VM, w.newToast, true)
		_ = removeRelationStorage(w.ctx.Pool, w.ctx.FSM, w.ctx.VM, w.newIndex, false)
	}
}

// swap makes the new files the table's. A ROLLBACK, or ROLLBACK TO an earlier
// savepoint, switches back. The caller writes the pg_class row.
func (w *tableRewrite) swap() error {
	ctx, tbl := w.ctx, w.tbl
	prevFile, prevStats, prevToast := tbl.RelFileNodeOID, tbl.Stats, tbl.Toast
	prevToastFile, prevIndexFile, had := tbl.PGToastRelFileNode, tbl.ToastIndexFileNode, tbl.HasToast
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(func() {
			tbl.RelFileNodeOID, tbl.Stats, tbl.Toast = prevFile, prevStats, prevToast
			tbl.PGToastRelFileNode, tbl.ToastIndexFileNode, tbl.HasToast = prevToastFile, prevIndexFile, had
			w.abandon()
		})
	}
	tbl.RelFileNodeOID = w.newRel.RelOid
	// The TOAST relation of a PostgreSQL server keeps its OID, which is in the
	// pointers.
	if tbl.PGToastRelOID != 0 {
		tbl.PGToastRelFileNode = w.newToast.RelOid
	}
	tbl.ToastIndexFileNode, tbl.HasToast = 0, w.hasToast
	if tbl.PGToastRelOID != 0 && w.hasToast {
		tbl.ToastIndexFileNode = w.newIndex.RelOid
	}
	ctx.invalidateHeapFillfactor()
	if err := dropRelationStorage(ctx, w.oldRel, true); err != nil {
		return err
	}
	if w.hasOld {
		if err := dropRelationStorage(ctx, w.oldToast, true); err != nil {
			return err
		}
		if t, ok := toastTarget(ctx, tbl); ok && t.tbl.Stats != nil {
			tbl.Toast.Stats = nil
			if err := persistRelSize(ctx, t.tbl, -1, 0); err != nil {
				return err
			}
		}
	}
	if ctx.Pool.Exists(w.oldIndex) {
		return dropRelationStorage(ctx, w.oldIndex, false)
	}
	return nil
}

// setRewriteStats records the size of a table that has just been rewritten:
// "never vacuumed" (swap_relation_files takes over the new heap's values), or
// what the build of its indexes counted (index_update_stats). The column
// statistics stay.
func setRewriteStats(ctx *Context, tbl *catalog.Table, indexed bool, rows int64) error {
	var st catalog.TableStats
	if tbl.Stats != nil {
		st = *tbl.Stats
	}
	st.RowCount, st.Pages, st.Analyzed = 0, 0, false
	st.AllVisible, st.AllVisibleSet = 0, true
	stored := int64(-1)
	if indexed {
		n, err := ctx.Pool.NBlocks(ctx.Catalog.RelFileNode(tbl))
		if err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
		st.RowCount, st.Pages, st.Analyzed = rows, int(n), true
		stored = rows
	}
	if tbl.Stats == nil && !indexed {
		return nil
	}
	// Replaced, not changed: a concurrent planner may be reading the old one.
	tbl.Stats = &st
	return persistRelSize(ctx, tbl, stored, st.Pages)
}

// readPageCopy returns a private copy of a block, so that the caller can work
// on it without a lock on the buffer.
func readPageCopy(ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber, buf storage.Page) error {
	s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	s.RLock()
	copy(buf, s.Page())
	s.RUnlock()
	ctx.Pool.Unpin(s)
	return nil
}

// appendPageCopy adds a page to the end of rel, logged as a full-page image
// (log_newpage).
func appendPageCopy(ctx *Context, rel storage.RelFileNode, want storage.BlockNumber, page storage.Page) error {
	s, blk, err := ctx.Pool.PinNewWithXID(rel, ctx.Tx.XID)
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	defer ctx.Pool.Unpin(s)
	if blk != want {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("unexpected block %d instead of %d in a new relation file", blk, want)}
	}
	s.Lock()
	defer s.Unlock()
	copy(s.Page(), page)
	ctx.Pool.MarkDirtyForceFPI(s)
	return nil
}

// copyToast copies the old TOAST relation to the new one page by page. The values keep their identifiers, so the pointers in the rows stay
// valid.
func (w *tableRewrite) copyToast() error {
	if !w.hasOld {
		return nil
	}
	n, err := w.ctx.Pool.NBlocks(w.oldToast)
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	buf := make(storage.Page, storage.BlockSize)
	for blk := storage.BlockNumber(0); blk < n; blk++ {
		if err := checkInterrupts(w.ctx); err != nil {
			return err
		}
		if err := readPageCopy(w.ctx, w.oldToast, blk, buf); err != nil {
			return err
		}
		if err := appendPageCopy(w.ctx, w.newToast, blk, buf); err != nil {
			return err
		}
	}
	return w.indexToast()
}

// forgetToasted deletes the value that d, a column of an old row, points to from the
// new TOAST relation: the new row has another one.
func (w *tableRewrite) forgetToasted(d Datum) error {
	if d.Kind != KindToastPointer {
		return nil
	}
	ptr, err := varatt.ParsePointer(d.Buf)
	if err != nil {
		return &ExecError{Code: "XX001", Message: err.Error()}
	}
	return toastDelete(w.ctx, w.newRel, ptr)
}

// indexToast builds the index of the new TOAST relation after the chunks have
// been copied to it.
func (w *tableRewrite) indexToast() error {
	entries, err := toastIndexEntries(w.ctx, w.newToast)
	if err != nil || len(entries) == 0 {
		return err
	}
	opts := toastIndexOptions(w.ctx)
	opts.CreateXID = w.ctx.Tx.XID
	if _, err := nbtree.BulkCreateWithOptions(w.ctx.Pool, w.newIndex, entries, opts); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	return nil
}

// scanForRewrite calls fn for each row of rel that is live now, decoded with
// cols. The lock keeps writers out, so the latest snapshot is the right one
// also in a REPEATABLE READ transaction (GetLatestSnapshot in ATRewriteTable).
// A page or row that cannot be read is an error: the row would be lost.
func scanForRewrite(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, fn func(Row) error) error {
	return scanForRewriteTID(ctx, rel, cols, func(_ storage.ItemPointer, row Row) error { return fn(row) })
}

func scanForRewriteTID(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, fn func(storage.ItemPointer, Row) error) error {
	snap := ctx.Snap
	if ctx.TxnMgr != nil {
		snap = ctx.TxnMgr.FreshSnapshot()
	}
	live := func(h *storage.HeapTupleHeader) bool {
		return transam.TupleVisibleSubxact(*h, snap, ctx.Tx.XID, ctx.TxnMgr, ctx.CmdID, ctx.comboStore(), ctx.MultiXact)
	}
	return scanHeap(ctx, rel, cols, live, func(ptr storage.ItemPointer, _ storage.HeapTuple, row Row) (bool, error) {
		return false, fn(ptr, row)
	})
}

// noLogical opens the window in which inserts into the new files are not
// decoded as changes: HEAP_INSERT_NO_LOGICAL, as for PG's rewrite into a
// relrewrite heap. Call the returned function when they are done.
func (w *tableRewrite) noLogical() func() {
	xid := effectiveWriterXID(w.ctx)
	end, endToast := xlog.BeginNoLogicalInserts(w.newRel, xid), xlog.BeginNoLogicalInserts(w.newToast, xid)
	return func() { end(); endToast() }
}

// finish switches tbl to the filled file, builds its indexes again and writes
// the catalog rows (finish_heap_swap).
func (o *ddlOp) finishRewrite(w *tableRewrite, rows int64) error {
	if err := w.swap(); err != nil {
		return err
	}
	return o.rebuildAfterRewrite(w.tbl, rows, true)
}

// rebuildAfterRewrite makes the indexes again. checkUnique is false when the
// rows are the ones the table had (finish_heap_swap's check_constraints).
func (o *ddlOp) rebuildAfterRewrite(tbl *catalog.Table, rows int64, checkUnique bool) error {
	// What follows reads the rows just written.
	o.ctx.CommandCounterIncrement()
	o.ctx.CmdID = o.ctx.GetCurrentCommandId(true)
	idxs := o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	for _, idx := range idxs {
		delete(o.ctx.pgKeyDescCache, idx.OID)
	}
	if err := (&reindexOp{ctx: o.ctx, skipChecks: !checkUnique, keepToast: true}).rebuildTableIndexes(tbl, 0); err != nil {
		return err
	}
	if err := setRewriteStats(o.ctx, tbl, len(idxs) > 0 && rows > 0, rows); err != nil {
		return err
	}
	return resyncTableClassHeapRowForIndexSet(o.ctx, tbl)
}

// truncateToNewFile is ExecuteTruncateGuts for one table: new empty files for
// it and its indexes.
func (o *ddlOp) truncateToNewFile(tbl *catalog.Table) error {
	w, err := beginTableRewrite(o.ctx, tbl)
	if err != nil {
		return err
	}
	if err := w.swap(); err != nil {
		return err
	}
	return o.rebuildAfterRewrite(tbl, 0, false)
}

// moveTable is ATExecSetTableSpace: the pages go to a new file in another
// tablespace (index_copy_data / heapam_relation_copy_data).
func (o *ddlOp) moveTable(tbl *catalog.Table, tablespace uint32) error {
	w, err := beginTableRewriteIn(o.ctx, tbl, &tablespace)
	if err != nil {
		return err
	}
	if err := copyRelationPages(o.ctx, w.oldRel, w.newRel); err != nil {
		w.abandon()
		return err
	}
	if err := w.copyToast(); err != nil {
		w.abandon()
		return err
	}
	if err := w.swap(); err != nil {
		return err
	}
	prev := tbl.Tablespace
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(func() { tbl.Tablespace = prev })
	}
	tbl.Tablespace = tablespace
	return nil
}

// moveIndex is ALTER INDEX ... SET TABLESPACE. An access method without a file
// moves in the catalog only.
func (o *ddlOp) moveIndex(idx *catalog.Index, tablespace uint32) error {
	prev := idx.Tablespace
	oldRel := o.ctx.Catalog.IndexRelFileNode(idx)
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(func() { idx.Tablespace = prev })
	}
	if o.ctx.Pool == nil || !o.ctx.Pool.Exists(oldRel) {
		idx.Tablespace = tablespace
		return resyncIndexClassHeapRow(o.ctx, idx)
	}
	target := oldRel
	target.TblOid = tablespace
	newRel := newRelFileNumber(o.ctx, target)
	markIndexUnlogged(o.ctx, idx, newRel)
	if err := o.ctx.Pool.CreateFile(newRel); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	scheduled := createdRelationStorage(o.ctx, newRel, false)
	err := copyRelationPages(o.ctx, oldRel, newRel)
	if err == nil {
		err = buildEmptyIndexInitFork(o.ctx, idx, newRel, indexBTreeOptions(o.ctx, idx))
	}
	if err != nil {
		if !scheduled {
			_ = removeRelationStorage(o.ctx.Pool, o.ctx.FSM, o.ctx.VM, newRel, false)
		}
		return err
	}
	idx.Tablespace = tablespace
	return (&reindexOp{ctx: o.ctx}).setIndexRelfilenode(idx, oldRel, newRel, scheduled)
}

// columnTypeChange is one ALTER COLUMN TYPE, resolved, or with generated one
// SET EXPRESSION, which leaves the type alone.
type columnTypeChange struct {
	column    string
	generated string
	oldType   catalog.Type
	newType   catalog.Type
	declared  string
	collation string
	using     parser.Expr
	pos       int
	checks    []catalog.Column // the changed column, for the constraints of a domain
}

// convert returns the new value of the changed column for one old row.
func (c *columnTypeChange) convert(ctx *Context, col int, using optimizer.Expr, row Row) (Datum, error) {
	src, from := row[col], c.oldType
	if using != nil {
		val, err := evalExpr(using, row, ctx)
		if err != nil {
			return Datum{}, err
		}
		src, from = val, optimizer.ExprType(using)
	}
	// The coercion has no position in the statement by now: PG evaluates it in
	// ATRewriteTable.
	target := valueTypeName(c.newType)
	if !c.newType.IsArray && using == nil && isTextTypeName(target) && src.Kind == KindString {
		src = NewStringDatum(castText(ctx, c.oldType, src))
	}
	val, done, err := assignTyped(ctx, src, from, c.newType)
	if err == nil && !done {
		val, err = evalCast(src, target, 0, ctx)
	}
	if err != nil {
		return Datum{}, err
	}
	if prec, scale, ok := numericColumnTypmod(c.newType); ok && !c.newType.IsArray && isTypmodNumericColumn(catalog.Column{Type: c.newType}) {
		if val, err = applyNumericTypmod(val, prec, scale); err != nil {
			return Datum{}, err
		}
	}
	if c.checks == nil {
		c.checks = []catalog.Column{{Name: c.column, Type: c.newType, DeclaredTypeName: c.declared}}
	}
	return val, checkDomainConstraintsForRow(ctx, c.checks, Row{val})
}

// alterColumnType changes the column of one table: ATExecAlterColumnType and
// ATRewriteTable.
func (o *ddlOp) alterColumnType(tbl *catalog.Table, c *columnTypeChange) error {
	ctx := o.ctx
	col := tableColumnIndex(tbl, c.column)
	var using optimizer.Expr
	if c.using != nil {
		var err error
		// Against the old row type, as ATPrepAlterColumnType does.
		if using, err = optimizer.ResolveExprOver(c.using, o.planCatalog(), "", []*catalog.Table{tbl}, []string{""}); err != nil {
			return err
		}
		if set := optimizer.SetCall(using, o.planCatalog()); set != nil {
			return &ExecError{Code: "0A000", Pos: set.Pos(), Message: "set-returning functions are not allowed in transform expressions"}
		}
		if err = checkColumnCoercion(o.planCatalog(), c.column, optimizer.ExprType(using), c.newType, true); err != nil {
			return err
		}
	}
	if err := refuseUsedRowType(ctx, tbl); err != nil {
		return err
	}
	oldCols := tbl.Columns
	newCols := append([]catalog.Column(nil), oldCols...)
	c.oldType = oldCols[col].Type
	var generate func(Row) (Datum, error)
	add := &addedColumn{}
	if c.generated != "" {
		newCols[col].GeneratedExpr, newCols[col].StoredExpr, newCols[col].MissingValue = c.generated, "", nil
		add.col = newCols[col]
		var err error
		if generate, err = o.addedColumnValue(tbl, add); err != nil {
			return err
		}
	} else {
		newCols[col].Type, newCols[col].DeclaredTypeName, newCols[col].Collation = c.newType, c.declared, c.collation
		newCols[col].NoDims = false
		newCols[col].Storage, newCols[col].Compression = "", "" // those of the new type
	}
	if err := o.checkIndexExprsOver(tbl, newCols); err != nil {
		return err
	}

	setColumns := func() {
		if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
			sess.RecordSavepointUndo(func() { tbl.Columns = oldCols })
		}
		tbl.Columns = newCols
	}
	if ctx.Pool == nil || tbl.ForeignServerName != "" || len(tbl.PartitionKey) > 0 {
		setColumns()
		if ctx.Pool == nil {
			return nil
		}
		if err := o.rewriteTableIndexRows(tbl); err != nil {
			return err
		}
		return rewriteTableCatalogRows(ctx, tbl)
	}

	w, err := beginTableRewrite(ctx, tbl)
	if err != nil {
		return err
	}
	rows := int64(0)
	err = func() error {
		defer w.noLogical()()
		if err := w.copyToast(); err != nil {
			return err
		}
		return scanForRewrite(ctx, w.oldRel, oldCols, func(row Row) error {
			in := row
			if using == nil && generate == nil {
				if row[col].Kind == KindToastPointer {
					d, err := DetoastAttr(ctx, w.oldRel, oldCols[col], row[col])
					if err != nil {
						return err
					}
					in = append(Row(nil), row...)
					in[col] = d
				}
			} else if needsDetoast(row) {
				if in, err = DetoastRow(ctx, w.oldRel, oldCols, append(Row(nil), row...)); err != nil {
					return err
				}
			}
			var val Datum
			if generate != nil {
				if val, err = generate(in); err == nil {
					err = add.check(ctx, tbl, val)
				}
			} else {
				val, err = c.convert(ctx, col, using, in)
			}
			if err != nil {
				return err
			}
			if val.IsNull() && newCols[col].NotNull {
				return (&ExecError{Code: "23502",
					Message: fmt.Sprintf("column %q of relation %q contains null values", newCols[col].Name, tbl.Name)}).aboutColumn(tbl, newCols[col].Name)
			}
			old := row[col]
			row[col] = val
			rows++
			if err := writeHeapRow(ctx, w.newRel, newCols, row); err != nil {
				return err
			}
			return w.forgetToasted(old)
		})
	}()
	if err != nil {
		w.abandon()
		return err
	}
	if err := w.swap(); err != nil {
		return err
	}
	setColumns()
	if st := tbl.Stats; st != nil && col < len(st.Columns) {
		// RemoveStatistics: they are about the old type.
		n := *st
		n.Columns = append([]catalog.ColumnStats(nil), st.Columns...)
		n.Columns[col] = catalog.ColumnStats{}
		tbl.Stats = &n
	}
	if err := removeColumnStatistics(ctx, tbl.OID, int16(col+1)); err != nil {
		return err
	}
	if err := forgetIndexStatistics(ctx, tbl, col); err != nil {
		return err
	}
	if err := o.rebuildAfterRewrite(tbl, rows, true); err != nil {
		return err
	}
	if err := rewriteTableCatalogRows(ctx, tbl); err != nil {
		return err
	}
	if err := o.rewriteTableIndexRows(tbl); err != nil {
		return err
	}
	// The constraints on the column hold for the new values, too
	// (ATPostAlterTypeCleanup adds them again).
	for _, ck := range tbl.NamedChecks {
		if ck.NotEnforced || ck.NotValid || !sqlExprUsesColumn(ck.Expr, c.column) {
			continue
		}
		if err := o.validateCheckConstraintRows(tbl, ck.Name, ck.Expr, true); err != nil {
			return err
		}
	}
	return nil
}

// checkIndexExprsOver parses the expressions of tbl's indexes for the new columns, as
// ATPostAlterTypeParse does: a function may not take the new type.
func (o *ddlOp) checkIndexExprsOver(tbl *catalog.Table, cols []catalog.Column) error {
	altered := *tbl
	altered.Columns = cols
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		for _, e := range idx.ColExprs {
			if e == nil {
				continue
			}
			if _, err := optimizer.ResolveIndexPredicate(storedPlanCatalog(o.ctx), *e, &altered); err != nil {
				return withoutPosition(err)
			}
		}
	}
	return nil
}

func tableColumnIndex(tbl *catalog.Table, name string) int {
	for i, c := range tbl.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// sqlExprUsesColumn reports whether a stored expression may use the column.
func sqlExprUsesColumn(expr, column string) bool {
	e, err := parser.ParseExpr(expr)
	if err != nil {
		return true
	}
	return exprUsesColumn(e, column)
}

// removeColumnStatistics deletes the column's pg_statistic rows
// (RemoveStatistics, heap.c).
func removeColumnStatistics(ctx *Context, relid uint32, attnum int16) error {
	return removeStatisticsRows(ctx, relid, func(n int16, _ bool) bool { return n == attnum })
}

// removeStatisticsFrom deletes the pg_statistic rows of the columns numbered
// from and up.
func removeStatisticsFrom(ctx *Context, relid uint32, from int16) error {
	return removeStatisticsRows(ctx, relid, func(n int16, _ bool) bool { return n >= from })
}

// copyRelationPages appends all pages of from to the empty relation to
// (RelationCopyStorage), and what the visibility map says about them.
func copyRelationPages(ctx *Context, from, to storage.RelFileNode) error {
	return mapRelationPages(ctx, from, to, func(storage.BlockNumber, storage.Page) error { return nil })
}

// mapRelationPages is copyRelationPages with a change to each page on the way.
func mapRelationPages(ctx *Context, from, to storage.RelFileNode, change func(storage.BlockNumber, storage.Page) error) error {
	n, err := ctx.Pool.NBlocks(from)
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	buf := make(storage.Page, storage.BlockSize)
	for blk := storage.BlockNumber(0); blk < n; blk++ {
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if err := readPageCopy(ctx, from, blk, buf); err != nil {
			return err
		}
		if err := change(blk, buf); err != nil {
			return err
		}
		if err := appendPageCopy(ctx, to, blk, buf); err != nil {
			return err
		}
		if ctx.VM != nil && ctx.VM.AllVisible(from, blk) {
			ctx.VM.SetAllVisible(to, blk)
			if ctx.VM.AllFrozen(from, blk) {
				ctx.VM.SetAllFrozen(to, blk)
			}
		}
	}
	return nil
}

// refreshMatView is refresh_matview_datafill into a new file and
// refresh_by_heap_swap. A nil plan leaves the view empty (WITH NO DATA).
func (o *ddlOp) refreshMatView(tbl *catalog.Table, plan optimizer.Node) error {
	w, err := beginTableRewrite(o.ctx, tbl)
	if err != nil {
		return err
	}
	rows := int64(0)
	if plan != nil {
		err = func() error {
			defer w.noLogical()()
			return o.fillMatView(plan, func(row Row) error {
				rows++
				return writeHeapRow(o.ctx, w.newRel, tbl.Columns, row)
			})
		}()
		if err != nil {
			w.abandon()
			return err
		}
	}
	return o.finishRewrite(w, rows)
}

// fillMatView runs the view's query and calls fn for each row.
func (o *ddlOp) fillMatView(plan optimizer.Node, fn func(Row) error) error {
	op, err := Build(plan)
	if err != nil {
		return err
	}
	defer UseIndexReadSets(o.ctx, plan)()
	o.ctx.StartJit(plan)
	defer o.ctx.endPlanJit()
	defer op.Close()
	if err := op.Open(o.ctx); err != nil {
		return err
	}
	for {
		slot, err := op.Next()
		if err == EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := fn(slotRow(slot)); err != nil {
			return err
		}
	}
}

// mergeMatView is refresh_by_match_merge: REFRESH ... CONCURRENTLY deletes the
// rows that are not in the new result and inserts those that are missing, so
// that readers may go on. The result waits in a work file; only a hash per row
// is kept in memory.
func (o *ddlOp) mergeMatView(tbl *catalog.Table, plan optimizer.Node, uniqueCols []int) error {
	ctx := o.ctx
	rel := ctx.Catalog.RelFileNode(tbl)
	work := newRelFileNumber(ctx, rel)
	for _, r := range []storage.RelFileNode{work, ToastRelFor(work), ToastIndexFor(work)} {
		ctx.Pool.SetRelUnlogged(r, true)
		if err := ctx.Pool.CreateFile(r); err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
		createdRelationStorage(ctx, r, true)
		defer func() { _ = removeRelationStorage(ctx.Pool, ctx.FSM, ctx.VM, r, true) }()
	}

	type key = [sha256.Size]byte
	hash := func(from storage.RelFileNode, row Row) (key, Row, error) {
		if needsDetoast(row) {
			var err error
			if row, err = DetoastRow(ctx, from, tbl.Columns, append(Row(nil), row...)); err != nil {
				return key{}, nil, err
			}
		}
		body, err := EncodeRowPGCtx(tbl.Columns, row, ctx, 0)
		if err != nil {
			return key{}, nil, err
		}
		h := sha256.New()
		h.Write(NullBitmapPG(row))
		h.Write([]byte{0})
		h.Write(body)
		return key(h.Sum(nil)), row, nil
	}

	wanted := map[key]int{}
	err := o.fillMatView(plan, func(row Row) error {
		k, _, err := hash(work, row)
		if err != nil {
			return err
		}
		if wanted[k] > 0 && !rowHasNull(row) {
			return &ExecError{Code: "21000",
				Message: fmt.Sprintf("new data for materialized view %q contains duplicate rows without any null columns", tbl.Name),
				Detail:  "Row: " + OutputText(ctx, catalog.Type{Name: tbl.Name}, NewStringDatum(rowToCompositeText(ctx, tbl.Columns, row)))}
		}
		wanted[k]++
		return writeHeapRow(ctx, work, tbl.Columns, row)
	})
	if err != nil {
		return err
	}
	ctx.CommandCounterIncrement()
	ctx.CmdID = ctx.GetCurrentCommandId(true)

	err = scanForRewriteTID(ctx, rel, tbl.Columns, func(tid storage.ItemPointer, row Row) error {
		k, _, err := hash(rel, row)
		if err != nil {
			return err
		}
		// The rows are joined on the unique indexes' columns, where NULL
		// equals nothing.
		matches := wanted[k] > 0
		for _, c := range uniqueCols {
			matches = matches && !row[c].IsNull()
		}
		if matches {
			wanted[k]--
			o.processed++
			return nil
		}
		return deleteHeapTuple(ctx, rel, tbl.Columns, tid)
	})
	if err != nil {
		return err
	}
	return scanForRewrite(ctx, work, tbl.Columns, func(row Row) error {
		k, full, err := hash(work, row)
		if err != nil {
			return err
		}
		if wanted[k] == 0 {
			return nil
		}
		wanted[k]--
		o.processed++
		tid, err := writeHeapRowReturning(ctx, rel, tbl.Columns, full)
		if err != nil {
			return err
		}
		return maintainUniqueIndexesForInsert(ctx, tbl, tbl.Columns, full, tid)
	})
}

func rowHasNull(row Row) bool {
	for _, d := range row {
		if d.IsNull() {
			return true
		}
	}
	return false
}

// deleteHeapTuple deletes one live tuple of a table no one else writes to, with its
// values out of line.
func deleteHeapTuple(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, tid storage.ItemPointer) error {
	s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: tid.Block})
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	s.Lock()
	old, err := storage.PageGetHeapTuple(s.Page(), tid.Offset)
	var external []varatt.Pointer
	if err == nil {
		external, err = externalValues(ctx, cols, &old)
	}
	if err == nil {
		err = setTupleDeleted(ctx, s.Page(), tid.Offset, old.Header, effectiveWriterXID(ctx))
	}
	if err == nil {
		err = markHeapDeleteDirtyAndClearVM(ctx, s, rel, tid.Block, tid.Offset, effectiveWriterXID(ctx), nil)
	}
	s.Unlock()
	ctx.Pool.Unpin(s)
	if err != nil {
		if _, ok := err.(*ExecError); ok {
			return err
		}
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	return toastDeleteReplaced(ctx, rel, cols, external, nil)
}

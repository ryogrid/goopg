package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// ri_event.go has the foreign key part of the AFTER trigger queue. In PostgreSQL
// the checks and actions of a foreign key are AFTER ROW triggers (ri_triggers.c):
// they run at the end of the query, when they see all that it has done.

// riTriggerName is the start of the names of those triggers. Triggers fire in
// the order of their names, so some of the user's come before them.
const riTriggerName = "RI_ConstraintTrigger_"

// fkEvent is a row that was stored in a table with foreign keys, or a row of a
// table that foreign keys refer to that was updated or deleted, or both.
type fkEvent struct {
	// owner has the foreign keys, and stored is the table that has the row: a
	// partition of owner, or owner.
	owner, stored *catalog.Table
	ptr           storage.ItemPointer
	checks        []fkCheck

	parent   *catalog.Table
	old, new Row  // of parent; no new for DELETE
	direct   bool // without the foreign keys that refer to a parent of parent

	err error // reading the row failed; queueAfterRowEvent returns it
}

type fkCheck struct {
	table *catalog.Table // that has fk: owner, or stored or a partition between them
	fk    catalog.ForeignKey
	vals  []Datum
}

// fkCheckOf returns the event for a row that was stored: RI_FKey_check_ins, or
// RI_FKey_check_upd if there is an oldRow. The rows are in the column order of
// owner. It is nil if there is nothing to check.
func fkCheckOf(ctx *Context, owner, stored *catalog.Table, ptr storage.ItemPointer, oldRow, newRow Row, fks []catalog.ForeignKey) *fkEvent {
	var ev *fkEvent
	if more := parentForeignKeys(ctx, owner); len(more) > 0 {
		fks = append(slices.Clip(fks), more...)
	}
	rel := ctx.Catalog.RelFileNode(stored)
	checks := make([]fkCheck, 0, len(fks))
	for _, fk := range fks {
		checks = append(checks, fkCheck{table: owner, fk: fk})
	}
	if stored != owner {
		checks = append(checks, partitionForeignKeys(ctx, owner, stored, fks)...)
	}
	for _, check := range checks {
		fk := check.fk
		// A constraint that is not enforced has no triggers.
		if fk.NotEnforced || !triggerModeFires(ctx, fk.CheckTrigEnabled) {
			continue
		}
		vals, allNull, err := fkColValues(ctx, rel, owner.Columns, fk.Columns, newRow)
		if err != nil {
			return &fkEvent{err: err}
		}
		if allNull {
			continue
		}
		if oldRow != nil {
			// RI_FKey_fk_upd_check_required.
			old, _, err := fkColValues(ctx, rel, owner.Columns, fk.Columns, oldRow)
			if err != nil {
				return &fkEvent{err: err}
			}
			if slices.EqualFunc(old, vals, func(a, b Datum) bool { return a.IsNull() && b.IsNull() || datumEquals(a, b) }) {
				continue
			}
		}
		for i := range vals {
			vals[i] = vals[i].MaterializeArena()
		}
		if ev == nil {
			ev = &fkEvent{owner: owner, stored: stored, ptr: ptr}
		}
		ev.checks = append(ev.checks, fkCheck{table: check.table, fk: fk, vals: vals})
	}
	return ev
}

// partitionForeignKeys gives the foreign keys that stored, a partition of owner,
// and the partitions between the two have of their own. An attached partition
// also has a copy of each of the owner's, which are fks.
func partitionForeignKeys(ctx *Context, owner, stored *catalog.Table, fks []catalog.ForeignKey) []fkCheck {
	var out []fkCheck
	im, _ := ctx.Catalog.(*catalog.InMemory)
	for t := stored; t != nil && t.OID != owner.OID; t = partitionParentTable(im, t) {
		var own []fkCheck
		for _, fk := range t.ForeignKeys {
			if !slices.ContainsFunc(fks, func(o catalog.ForeignKey) bool {
				return o.RefOID == fk.RefOID && o.RefTable == fk.RefTable && slices.Equal(o.Columns, fk.Columns) &&
					o.NotEnforced == fk.NotEnforced && o.Deferrable == fk.Deferrable && o.InitiallyDeferred == fk.InitiallyDeferred
			}) {
				own = append(own, fkCheck{table: t, fk: fk})
			}
		}
		out = append(own, out...)
	}
	return out
}

// parentForeignKeys are the foreign keys that a partition has from the tables
// above it and that are not in its own list. In PostgreSQL each partition has a
// copy of them; here only one that was attached.
func parentForeignKeys(ctx *Context, tbl *catalog.Table) []catalog.ForeignKey {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	q := ctx.afterTrigQuery
	if q != nil {
		if fks, ok := q.parentFKs[tbl]; ok {
			return fks
		}
	}
	var out []catalog.ForeignKey
	for up := partitionParentTable(im, tbl); up != nil; up = partitionParentTable(im, up) {
		for _, fk := range up.ForeignKeys {
			if !hasForeignKeyLike(tbl.ForeignKeys, fk) && !hasForeignKeyLike(out, fk) {
				fk.Name = fkConstraintName(up, fk)
				out = append(out, fk)
			}
		}
	}
	if q != nil {
		if q.parentFKs == nil {
			q.parentFKs = map[*catalog.Table][]catalog.ForeignKey{}
		}
		q.parentFKs[tbl] = out
	}
	return out
}

func hasForeignKeyLike(fks []catalog.ForeignKey, like catalog.ForeignKey) bool {
	return slices.ContainsFunc(fks, func(fk catalog.ForeignKey) bool {
		return fk.RefOID == like.RefOID && fk.RefTable == like.RefTable && slices.Equal(fk.Columns, like.Columns)
	})
}

// withAction adds to ev, which may be nil, the actions for a row of tbl.
//
// It is also for the cross-partition UPDATE, whose old and new versions are in
// different tables (ExecCrossPartitionUpdateForeignKey).
func (ev *fkEvent) withAction(tbl *catalog.Table, old, new Row) *fkEvent {
	if ev == nil {
		ev = &fkEvent{}
	}
	ev.parent, ev.old = tbl, cloneRowOwned(old)
	if new != nil {
		ev.new = cloneRowOwned(new)
	}
	return ev
}

// run does the checks, or the action. It sees what the query did, and in READ
// COMMITTED what others have committed.
func (ev *fkEvent) run(ctx *Context) error {
	if ev.parent != nil {
		if err := ev.act(ctx); err != nil {
			return err
		}
	}
	if len(ev.checks) == 0 {
		return nil
	}
	alive, now, err := ev.storedRow(ctx)
	if err != nil || !alive {
		return err
	}
	for i := range ev.checks {
		c := &ev.checks[i]
		if now != nil {
			// The row has been changed since. If its key too, that change has an
			// event of its own.
			vals, _, err := fkColValues(ctx, ctx.Catalog.RelFileNode(ev.stored), ev.stored.Columns, c.fk.Columns, now)
			if err != nil {
				return err
			}
			if !slices.EqualFunc(vals, c.vals, datumEquals) {
				continue
			}
		}
		// SET CONSTRAINTS decides when the event fires, not when it is queued.
		if fkCheckDeferred(ctx, c.table, c.fk) {
			if sess, ok := ctx.Session.(*BasicSession); ok {
				sess.AddDeferredFKCheck(DeferredFKCheck{ChildOID: c.table.OID, FK: c.fk, row: ev, rel: ctx.Catalog.RelFileNode(ev.stored), vals: c.vals})
				continue
			}
		}
		if err := lockReferencedRow(ctx, c.table, ev.stored, c.fk, c.vals); err != nil {
			return err
		}
	}
	return nil
}

// storedRow says whether the row is still there. row is its newest version, if
// this transaction has made one since.
func (ev *fkEvent) storedRow(ctx *Context) (alive bool, row Row, err error) {
	rel := ctx.Catalog.RelFileNode(ev.stored)
	for ptr, moved := ev.ptr, false; ; moved = true {
		s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
		if err != nil {
			return false, nil, err
		}
		s.RLock()
		tup, gerr := storage.PageGetHeapTuple(s.Page(), ptr.Offset)
		s.RUnlock()
		ctx.Pool.Unpin(s)
		if gerr != nil {
			return false, nil, nil
		}
		h := &tup.Header
		xmax := h.Xmax
		if h.Infomask&storage.HeapXmaxInvalid != 0 || storage.IsHeapTupleLockOnly(h.Infomask) {
			xmax = storage.InvalidTransactionID
		} else if storage.IsHeapTupleXmaxMulti(h.Infomask) {
			xmax = multixactUpdaterXID(ctx.MultiXact, xmax)
		}
		if !ctx.isOwnXID(xmax) || ctx.TxnMgr != nil && ctx.TxnMgr.HasAbortedXID(xmax) {
			if !moved {
				return true, nil, nil
			}
			row, err := ctx.decodeHeapTuple(ev.stored.Columns, tup)
			return true, row, err
		}
		if storage.IsMovedToAnotherPartition(h.CTID) || isChainTailCTID(h.CTID, ptr.Block, ptr.Offset) {
			return false, nil, nil
		}
		ptr = h.CTID
	}
}

// beginRIQuery makes ctx see what the transaction has done so far, and in READ
// COMMITTED what others have committed. The returned function takes it back.
//
// In REPEATABLE READ a query sees what the transaction's snapshot does, unless it
// has to detect new rows: then it sees all, and it is an error if it changes a
// row that the snapshot does not see (ri_PerformCheck).
func (c *Context) beginRIQuery(detectNewRows bool) func() {
	snap, cid, cross := c.Snap, c.CmdID, c.riCrosscheck
	if cid != storage.InvalidCommandId {
		c.CommandCounterIncrement()
		c.CmdID = c.GetCurrentCommandId(false)
	}
	readCommitted := c.Tx.Isolation == transam.IsolationReadCommitted
	if c.TxnMgr != nil && readCommitted {
		if q := c.afterTrigQuery; q != nil && q.riSnap != nil {
			c.Snap = *q.riSnap
		} else {
			c.riSnapshot()
		}
	} else if c.TxnMgr != nil && detectNewRows {
		if cross == nil {
			c.riCrosscheck = &snap
		}
		c.riSnapshot()
	}
	return func() {
		if q := c.afterTrigQuery; q != nil && readCommitted {
			// What was waited for has changed what there is to see.
			if q.riSnap = nil; q.firing && !q.waited {
				latest := c.Snap
				q.riSnap = &latest
			}
			q.waited = false
		}
		c.Snap, c.CmdID, c.riCrosscheck = snap, cid, cross
	}
}

// riSnapshot gives the query that beginRIQuery has begun a new snapshot.
func (c *Context) riSnapshot() {
	if c.riCrosscheck != nil {
		c.Snap = c.TxnMgr.FreshSnapshot()
	} else if s, err := c.TxnMgr.SnapshotFor(c.Tx); err == nil {
		c.Snap = s.Clone()
	}
}

// fkReference is a foreign key that refers to a row.
type fkReference struct {
	child *catalog.Table
	fk    catalog.ForeignKey
	vals  []Datum // the key of the row
	now   []Datum // its key after an UPDATE

	// parent is the table that the constraint names, and row the one that has the
	// row: a partition of parent, or parent. ordinal is the number of the
	// partition in parent, which is in the name of its copy of the constraint.
	parent, row *catalog.Table
	refCols     []string
	ordinal     int
}

// query is the query of the trigger for the rows that refer to r's.
func (r *fkReference) query(command string) *riQuery {
	return &riQuery{command: command, tbl: r.child, cols: r.fk.Columns, other: r.parent, given: r.refCols}
}

// fkReferences returns the enforced foreign keys that refer to a row of tbl, by
// tbl itself or, unless direct, by a table that it is a partition of. now is the
// row after an UPDATE; those whose key stays as it is are left out then
// (RI_FKey_pk_upd_check_required).
func fkReferences(ctx *Context, tbl *catalog.Table, row, now Row, direct bool) ([]fkReference, error) {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil, nil
	}
	rel := ctx.Catalog.RelFileNode(tbl)
	var out []fkReference
	ordinal := 0
	for parent := tbl; parent != nil; {
		for _, ref := range im.FindFKsReferencingTable(parent) {
			if ref.FK.NotEnforced || !triggerModeFires(ctx, ref.FK.ActionTrigEnabled) || isPartitionFKClone(im, ref) {
				continue
			}
			refCols := ref.FK.RefColumns
			if len(refCols) == 0 {
				refCols = pkColumns(ctx, parent)
			}
			vals, allNull, err := fkColValues(ctx, rel, tbl.Columns, refCols, row)
			if err != nil {
				return nil, err
			}
			if allNull {
				continue
			}
			var newVals []Datum
			if now != nil {
				if newVals, _, err = fkColValues(ctx, rel, tbl.Columns, refCols, now); err != nil {
					return nil, err
				}
				if slices.EqualFunc(vals, newVals, func(a, b Datum) bool { return !b.IsNull() && datumEquals(a, b) }) {
					continue
				}
			}
			out = append(out, fkReference{child: ref.Child, fk: ref.FK, vals: vals, now: newVals, parent: parent, row: tbl, refCols: refCols, ordinal: ordinal})
		}
		up := partitionParentTable(im, parent)
		if up == nil || direct {
			break
		}
		ordinal, _ = partitionOrdinal(im, up, tbl, 0)
		parent = up
	}
	return out, nil
}

// partitionOrdinal is the number of part among all partitions below tbl, in the
// order in which addFkRecurseReferenced makes copies of a constraint for them. n
// is the number of the last one before.
func partitionOrdinal(im *catalog.InMemory, tbl, part *catalog.Table, n int) (int, bool) {
	for _, c := range im.PartitionChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)) {
		if c == nil {
			continue
		}
		n++
		if c.OID == part.OID {
			return n, true
		}
		var found bool
		if n, found = partitionOrdinal(im, c, part, n); found {
			return n, true
		}
	}
	return n, false
}

// isPartitionFKClone says that a partition has the foreign key from its parent,
// whose scan for referencing rows includes the partition's.
func isPartitionFKClone(im *catalog.InMemory, ref catalog.FKRef) bool {
	up := partitionParentTable(im, ref.Child)
	return up != nil && hasForeignKeyLike(up.ForeignKeys, ref.FK)
}

// fkReferenced says whether a foreign key refers to tbl, or to a table that it
// is a partition of.
func fkReferenced(ctx *Context, tbl *catalog.Table) bool {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	for ; ok && tbl != nil; tbl = partitionParentTable(im, tbl) {
		if len(im.FindFKsReferencingTable(tbl)) > 0 {
			return true
		}
	}
	return false
}

// act does the referential actions for the row.
func (ev *fkEvent) act(ctx *Context) error {
again:
	refs, err := fkReferences(ctx, ev.parent, ev.old, ev.new, ev.direct)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := ref.act(ctx); err == errAttachEnded {
			goto again
		} else if err != nil {
			return err
		}
	}
	return nil
}

// errAttachEnded says that the foreign keys have to be read again.
var errAttachEnded = errors.New("a partition was attached")

func (r *fkReference) action() parser.FKAction {
	if r.now != nil {
		return r.fk.OnUpdate
	}
	return r.fk.OnDelete
}

func (r *fkReference) act(ctx *Context) error {
	defer ctx.beginRIQuery(true)()
	if err := r.waitForAttach(ctx); err != nil {
		return err
	}
	switch r.action() {
	case parser.FKActionCascade:
		if r.now != nil {
			return r.setChildren(ctx)
		}
		capture, err := captureTransitions(ctx, r.child, "delete")
		if err != nil {
			return err
		}
		op := &deleteOp{ctx: ctx, plan: &optimizer.Delete{Table: r.child}, capture: capture}
		err = ctx.inErrContext(r.query("DELETE"), func() error {
			return r.changeChildren(ctx, "delete", nil, func(m *dmlMember, ptr storage.ItemPointer, row Row) (bool, error) {
				return op.deleteRow(m, ptr, row, nil)
			})
		})
		recordRelDelete(ctx, tableOIDFromCatalog(r.child), op.rowsAffected)
		return err
	case parser.FKActionSetNull, parser.FKActionSetDefault:
		return r.setChildren(ctx)
	case parser.FKActionRestrict:
		return r.assertUnreferenced(ctx, false)
	}
	if fkCheckDeferred(ctx, r.child, r.fk) {
		if sess, ok := ctx.Session.(*BasicSession); ok {
			sess.AddDeferredFKCheck(DeferredFKCheck{ChildOID: r.child.OID, FK: r.fk, ref: r})
			return nil
		}
	}
	return r.assertUnreferenced(ctx, true)
}

// waitForAttach waits for a transaction that is attaching a partition to the
// referencing table if the partition refers to the row: PostgreSQL's holds the
// row FOR KEY SHARE. The answer is errAttachEnded then. fk-partitioned-1.
func (r *fkReference) waitForAttach(ctx *Context) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || ctx.TxnMgr == nil {
		return nil
	}
	for _, a := range im.Attaches() {
		xid := storage.TransactionID(a.XID)
		if ctx.isOwnXID(xid) || !ctx.TxnMgr.IsXIDActive(xid) {
			continue
		}
		to, _ := im.LookupTableByOID(a.ParentOID, ctxSeqDBOid(ctx))
		for to != nil && to.OID != r.child.OID {
			to = partitionParentTable(im, to)
		}
		if to == nil {
			continue
		}
		part, ok := im.LookupTableByOID(a.ChildOID, ctxSeqDBOid(ctx))
		if !ok {
			continue
		}
		for _, t := range append([]*catalog.Table{part}, foreignKeyPartitions(im, part, snapDetachEpoch(ctx))...) {
			if t.PartitionMethod != "" {
				continue
			}
			found, err := lockMatchingRowOf(ctx, t, r.fk.Columns, r.vals)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			if err := waitForXact(ctx, xid, nil); err != nil {
				return err
			}
			ctx.riSnapshot()
			return errAttachEnded
		}
	}
	return nil
}

// setChildren is ri_set for SET NULL and SET DEFAULT, and RI_FKey_cascade_upd.
func (r *fkReference) setChildren(ctx *Context) error {
	set := make([]optimizer.Expr, len(r.child.Columns))
	given := map[int]Datum{}
	var uncertain []int
	cols := r.fk.Columns
	if len(r.fk.OnDeleteSetCols) > 0 && r.now == nil {
		cols = r.fk.OnDeleteSetCols
	}
	for k, i := range fkColumnIndexes(r.child.Columns, cols) {
		if i < 0 {
			continue
		}
		set[i] = &optimizer.NullConst{}
		uncertain = append(uncertain, i)
		if r.action() == parser.FKActionCascade {
			given[i] = r.now[k]
		}
		if def := optimizer.ColumnDefault(ctx.Catalog, r.child, i); r.action() == parser.FKActionSetDefault && def != nil {
			e, err := optimizer.ResolveColumnDefault(def, ctx.Catalog)
			if err != nil {
				return planErrorAsExec(err)
			}
			set[i] = e
		}
	}
	capture, err := captureTransitions(ctx, r.child, "update")
	if err != nil {
		return err
	}
	op := &updateOp{ctx: ctx, plan: &optimizer.Update{Table: r.child, Set: set, Uncertain: uncertain}, given: given, capture: capture}
	op.prepare()
	query := r.query("UPDATE")
	query.set = cols
	switch r.action() {
	case parser.FKActionSetNull:
		query.value = "NULL"
	case parser.FKActionSetDefault:
		query.value = "DEFAULT"
	}
	err = ctx.inErrContext(query, func() error {
		return r.changeChildren(ctx, "update", op.updateColumns(), func(m *dmlMember, ptr storage.ItemPointer, row Row) (bool, error) {
			return op.updateRow(m, ptr, row, nil)
		})
	})
	recordRelUpdate(ctx, tableOIDFromCatalog(r.child), op.rowsAffected)
	if err != nil || r.action() != parser.FKActionSetDefault {
		return err
	}
	// The default may be the key that is gone.
	defer ctx.beginRIQuery(true)()
	return r.assertUnreferenced(ctx, true)
}

// changeChildren calls change for the rows that refer to the old key.
func (r *fkReference) changeChildren(ctx *Context, event string, updCols map[string]bool, change func(m *dmlMember, ptr storage.ItemPointer, row Row) (bool, error)) error {
	if len(r.child.Rules) > 0 {
		if err := optimizer.RefuseActionRules(r.child, ctxPlanCatalog(ctx), event); err != nil {
			return planErrorAsExec(err)
		}
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	if err := fireBeforeStatementTriggers(ctx, r.child, event, updCols); err != nil {
		return err
	}
	// As the queries of ri_triggers.c, which say ONLY unless the table is
	// partitioned.
	members, err := dmlMembers(ctx, r.child, r.child.PartitionMethod == "", nil, "")
	if err != nil {
		return err
	}
	for _, m := range members {
		idx := fkColumnIndexes(m.cols, r.fk.Columns)
		m.match = func(row Row) (bool, error) { return fkRowMatchesAt(ctx, m.rel, m.cols, idx, row, r.vals) }
		err := scanMembers(ctx, m, nil, func(ptr storage.ItemPointer, row, _ Row) (bool, error) {
			if seen, err := ctx.crosscheckSees(m.rel, ptr); err != nil || !seen {
				if err == nil {
					err = errConcurrentUpdate()
				}
				return false, err
			}
			return change(m, ptr, row)
		})
		if err != nil {
			return err
		}
	}
	return queueAfterStatementTriggers(ctx, r.child, event, updCols)
}

// assertUnreferenced is the error of RESTRICT and NO ACTION if a row refers to
// the old key. again allows it if there is a row with that key
// again (ri_Check_Pk_Match).
func (r *fkReference) assertUnreferenced(ctx *Context, again bool) error {
	im := ctx.Catalog.(*catalog.InMemory)
	if again {
		if back, err := lockRowWithKey(ctx, r.parent, r.refCols, r.vals); err != nil || back {
			return err
		}
	}
	partitions := foreignKeyPartitions(im, r.child, snapDetachEpoch(ctx))
	if err := lockForRICheck(ctx, r.child, partitions); err != nil {
		return err
	}
	if isPartitionFKClone(im, catalog.FKRef{Child: r.child, FK: r.fk}) {
		return errAttachEnded // while this waited for the lock
	}
	found := false
	err := ctx.inErrContext(r.query("SELECT 1"), func() (err error) {
		found, err = lockMatchingRow(ctx, r.child, partitions, r.fk.Columns, r.vals)
		return err
	})
	if err != nil || !found {
		return err
	}
	name := fkConstraintName(r.child, r.fk)
	if r.ordinal > 0 {
		name = fmt.Sprintf("%s_%d", name, r.ordinal)
	}
	if !again {
		return (&ExecError{
			Code: "23001",
			Message: fmt.Sprintf("update or delete on table %q violates RESTRICT setting of foreign key constraint %q on table %q",
				r.row.Name, name, r.child.Name),
			Detail: fmt.Sprintf("Key (%s)=(%s) is referenced from table %q.",
				strings.Join(r.refCols, ", "), fkValsForDetail(ctx, r.row, r.refCols, r.vals), r.child.Name),
		}).aboutConstraint(r.child, name)
	}
	return (&ExecError{
		Code: "23503",
		Message: fmt.Sprintf("update or delete on table %q violates foreign key constraint %q on table %q",
			r.row.Name, name, r.child.Name),
		Detail: fmt.Sprintf("Key (%s)=(%s) is still referenced from table %q.",
			strings.Join(r.refCols, ", "), fkValsForDetail(ctx, r.row, r.refCols, r.vals), r.child.Name),
	}).aboutConstraint(r.child, name)
}

package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// mergeOp executes a MERGE INTO … USING … ON … WHEN … statement.
//
// The plan joins the target and the source, and each row of the join goes to the
// first WHEN clause that holds for it (ExecMerge). For a view with triggers, whose rows no scan
// identifies, the operator joins them itself with nested loops.
//
// M0096-0010.
type mergeOp struct {
	capture *transitionCapture

	leaves       routedLeaves
	plan         *optimizer.Merge
	updCols      map[string]bool // updateColumns' cache
	ctx          *Context
	rowsAffected int64
	returned
	foreignParts // tree is nil for a view with triggers

	updates []*updateOp // for the clauses with UPDATE
	deletes *deleteOp

	when  []optimizer.Expr // the conditions of the clauses
	conds memberExprs
}

func newMergeOp(p *optimizer.Merge) *mergeOp { return &mergeOp{plan: p} }

// mergeRow is a row that MERGE is about to change. The actions are those of
// UPDATE and DELETE, but a row that turns out to be another version, or gone,
// goes through the WHEN clauses again (ExecMergeMatched).
type mergeRow struct {
	op *mergeOp

	latest Row // the version found in its place, if any
	ptr    storage.ItemPointer
	gone   bool
}

// settleRow is rowTarget.settle for UPDATE and DELETE, or for a MERGE if mr is
// not nil.
func (mr *mergeRow) settleRow(t *rowTarget, verb string) (row Row, gone bool, err error) {
	// ExecMergeMatched has a check of the isolation level for a deleted row only.
	t.follow = mr != nil
	st, f, row, err := t.settle()
	t.follow = false
	if mr != nil {
		verb = "updated or deleted"
	}
	return mr.outcome(t, st, f, row, err, verb)
}

// lockRow is the same for rowTarget.lock. PostgreSQL's message is that of UPDATE
// also for DELETE.
func (mr *mergeRow) lockRow(t *rowTarget) (row Row, gone bool, err error) {
	st, f, row, err := t.lock()
	return mr.outcome(t, st, f, row, err, "updated")
}

func (mr *mergeRow) outcome(t *rowTarget, st tmResult, f tmFailure, row Row, err error, verb string) (Row, bool, error) {
	if err != nil {
		return nil, false, err
	}
	if mr == nil {
		gone, err := t.found(st, f, verb)
		return row, gone, err
	}
	switch st {
	case tmDeleted:
		mr.gone = true
		return nil, true, nil
	case tmSelfModified:
		if f.cmax != t.ctx.outputCommandID() {
			return nil, true, errTupleAlreadyModified(verb)
		}
		return nil, true, &ExecError{Code: "21000",
			Message: "MERGE command cannot affect row a second time",
			Hint:    "Ensure that not more than one source row matches any one target row."}
	case tmInvisible:
		return nil, true, t.invisible("update or delete")
	}
	return row, false, nil
}

func (mr *mergeRow) returning() bool { return mr != nil && len(mr.op.plan.Returning) > 0 }

// moved returns the operator for RETURNING of a row that was in partition from
// before; nil is for a row that stays.
func (mr *mergeRow) moved(from *catalog.Table) *mergeOp {
	mr.op.retOldFrom = from
	return mr.op
}

func (o *mergeOp) Schema() optimizer.Schema { return o.plan.ReturningSchema }
func (o *mergeOp) RowsAffected() int64      { return o.rowsAffected }

func (o *mergeOp) Open(ctx *Context) error {
	if err := checkXactReadOnlyTarget(ctx, "MERGE", o.plan.Target); err != nil {
		return err
	}
	o.ctx = ctx
	return nil
}

func (o *mergeOp) Close() error { return o.tree.close() }

// collectReturningRow evaluates RETURNING for one action. The rows of the target
// are in its column order; there is no oldRow for an INSERT and no newRow for a
// DELETE. src is the row of the source; oldTID and newTID are the places of the
// rows, and tbl has the last one. hasTID is false if the server of a foreign table
// has not told newTID.
func (o *mergeOp) collectReturningRow(action optimizer.MergeActionKind, tbl *catalog.Table, oldRow, newRow, src Row, oldTID, newTID storage.ItemPointer, hasTID bool) error {
	if len(o.plan.Returning) == 0 {
		return nil
	}
	row, tid := newRow, newTID
	if action == optimizer.MergeActionDelete {
		row, tid = oldRow, oldTID
	}
	if len(src) > 0 {
		src = o.tree.in(tbl, src)
	}
	n, at := len(row), o.plan.OldNewAt
	row = withOldNew(o.ctx, mergedRow(row, src), at, oldRow, newRow, tidDatum(tid, hasTID))
	if at > 0 && oldRow != nil {
		row[at+n] = tidDatum(oldTID, true)
	}
	o.ctx.MergeAction, o.retFrom = action, tbl
	if action != optimizer.MergeActionUpdate {
		o.retOldFrom = nil
	}
	o.returns(o.ctx, o.plan.Target)
	retRow, err := evalReturning(o.ctx, o.plan.Returning, returningSlot(row, tid, hasTID))
	if err != nil {
		return err
	}
	return o.add(retRow)
}

// Next fires the statement-level triggers around the single processing
// pass, for each command the WHEN clauses can perform (fireBSTriggers /
// fireASTriggers for CMD_MERGE, nodeModifyTable.c; M0146-0076): BEFORE
// STATEMENT in INSERT, UPDATE, DELETE order, AFTER STATEMENT in DELETE,
// UPDATE, INSERT order.
func (o *mergeOp) Next() (TupleSlot, error) {
	return o.nextReturned(o.plan.ReturningSchema, o.mergeWithTriggers)
}

func (o *mergeOp) mergeWithTriggers() error {
	tbl := o.plan.Target
	if tbl == nil || len(tbl.Triggers) == 0 {
		return o.mergeRows()
	}
	var has [3]bool // insert, update, delete
	for _, c := range o.plan.Clauses {
		switch c.Action {
		case optimizer.MergeActionInsert:
			has[0] = true
		case optimizer.MergeActionUpdate:
			has[1] = true
		case optimizer.MergeActionDelete:
			has[2] = true
		}
	}
	events := [3]string{"insert", "update", "delete"}
	var err error
	if o.capture, err = captureTransitions(o.ctx, tbl, events[:]...); err != nil {
		return err
	}
	cols := [3]map[string]bool{1: o.updateColumns()}
	for i, ev := range events {
		if has[i] {
			if err := fireBeforeStatementTriggers(o.ctx, tbl, ev, cols[i]); err != nil {
				return err
			}
		}
	}
	if err := o.mergeRows(); err != nil {
		return err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if has[i] {
			if qerr := queueAfterStatementTriggers(o.ctx, tbl, events[i], cols[i]); qerr != nil {
				return qerr
			}
		}
	}
	return nil
}

// updateColumns is the union of the UPDATE actions' target columns (the
// RTE's updatedCols), which decides whether a column-specific `UPDATE OF`
// trigger fires (M0146-0076).
func (o *mergeOp) updateColumns() map[string]bool {
	if o.updCols == nil {
		var sets [][]optimizer.Expr
		for _, c := range o.plan.Clauses {
			if c.Action == optimizer.MergeActionUpdate {
				sets = append(sets, c.UpdateSet)
			}
		}
		o.updCols = updateTargetColumns(o.plan.Target.Columns, sets...)
	}
	return o.updCols
}

func (o *mergeOp) mergeRows() error {
	if err := o.ctx.MaterializeWriterXID(); err != nil {
		return err
	}

	tbl := o.plan.Target
	rel := o.ctx.Catalog.RelFileNode(tbl)
	if err := o.ctx.acquireRelLock(rel, lmgr.RowExclusiveLock); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}

	if err := o.ctx.acquireWriteLockTxn(rel); err != nil {
		return err
	}
	defer o.ctx.ownCommand()()
	return o.merge()
}

// merge is ExecMerge for all rows of the join.
func (o *mergeOp) merge() error {
	ctx, tbl := o.ctx, o.plan.Target
	if tbl.PartitionMethod != "" {
		// Transition tables of INSERT get the rows that UPDATE moves, too.
		if o.route = newForeignRouter(ctx, tbl, "insert", o.plan.Returning, o.plan.OldNewAt, o.plan.ViewCheckQual); o.route != nil {
			o.route.opts.PrivilegeCheckRole, o.route.opts.PrivilegeCheckRoleSet = o.plan.CheckRole, o.plan.CheckRoleSet
		}
	}
	mr := &mergeRow{op: o}
	o.updates = make([]*updateOp, len(o.plan.Clauses))
	for i, c := range o.plan.Clauses {
		o.when = append(o.when, c.Condition)
		if c.Action == optimizer.MergeActionUpdate {
			o.updates[i] = &updateOp{ctx: ctx, plan: o.plan.UpdateAction(c), updCols: o.updateColumns(), merge: mr, capture: o.capture, foreignParts: foreignParts{route: o.route}}
			if tbl.View == nil {
				o.updates[i].prepare()
			}
		}
	}
	o.deletes = &deleteOp{ctx: ctx, plan: o.plan.DeleteAction(), merge: mr, capture: o.capture, foreignParts: foreignParts{route: o.route}}
	if o.tree != nil {
		return o.mergeJoined()
	}
	source, err := collectNodeRows(o.plan.Source, ctx)
	if err != nil {
		return err
	}
	if tbl.View != nil {
		return o.mergeView(source)
	}
	members, err := dmlMembers(ctx, tbl, o.plan.Only, o.plan.TargetCondition(), "")
	if err != nil {
		return err
	}
	alone, equal, rest := optimizer.JoinQuals(o.plan.On, len(tbl.Columns), len(o.plan.Source.Output()))
	quals := slices.Concat(alone[0], equal, alone[1], rest)
	o.setQuals(members, quals)

	type unmatched struct {
		m   *dmlMember
		ptr storage.ItemPointer
		row Row
	}
	var bySource []unmatched
	hasBySource := false
	for _, c := range o.plan.Clauses {
		hasBySource = hasBySource || !c.Matched && c.BySource
	}
	matched := make([]bool, len(source))
	pair := MaterializedSlot{hasCTID: true} // reused for the ON condition of each pair
	for _, m := range members {
		err := scanMatching(ctx, m.rel, m.tbl.OID, m.cols, nil, func(blk storage.BlockNumber, slot uint16, row Row) error {
			target, err := m.detoasted(ctx, row)
			if err != nil {
				return err
			}
			if target, err = m.toTarget(ctx, target); err != nil {
				return err
			}
			ptr := storage.ItemPointer{Block: blk, Offset: slot}
			if ok, err := o.holds(m.inView, returningSlot(target, ptr, true)); err != nil || !ok {
				return err
			}
			found := false
			pair.ctidBlock, pair.ctidOff = uint32(blk), slot
			for i, src := range source {
				pair.row = appendMergedRow(pair.row, target, src)
				if ok, err := o.holds(m.quals, &pair); err != nil {
					return err
				} else if !ok {
					continue
				}
				found, matched[i] = true, true
				if err := o.mergeMatched(m, mr, ptr, row, src); err != nil {
					return err
				}
			}
			if !found && hasBySource {
				bySource = append(bySource, unmatched{m, ptr, row})
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, u := range bySource {
		if err := o.mergeMatched(u.m, mr, u.ptr, u.row, nil); err != nil {
			return err
		}
	}
	return o.finish(source, matched)
}

// setQuals gives the members the conditions for a version that another transaction
// wrote.
func (o *mergeOp) setQuals(members []*dmlMember, on []optimizer.Expr) {
	tbl := o.plan.Target
	for _, m := range members {
		m.quals = on
		if o.plan.TargetQual != nil {
			m.inView = []optimizer.Expr{o.plan.TargetQual}
		}
		if m.tbl != tbl {
			m.quals = optimizer.RetargetTableOid(on, tbl.OID, m.tbl.OID)
			m.inView = optimizer.RetargetTableOid(m.inView, tbl.OID, m.tbl.OID)
		}
	}
}

// mergeJoined is ExecModifyTable for the rows of the join.
func (o *mergeOp) mergeJoined() error {
	ctx, t := o.ctx, o.tree
	members, err := t.locals(ctx, o.plan.Target)
	if err != nil {
		return err
	}
	o.setQuals(members, []optimizer.Expr{o.plan.On})
	byOID := map[uint32]*dmlMember{}
	for _, m := range members {
		byOID[m.tbl.OID] = m
	}
	mr := o.deletes.merge
	t.opened = true
	if err := t.child.Open(ctx); err != nil {
		return err
	}
	for {
		row, err := t.next(ctx)
		if err != nil {
			return err
		}
		if row == nil {
			return o.count()
		}
		t.row = row
		at := t.junk(t.plan.CtidAt)
		if at.IsNull() {
			if err := o.mergeNotMatched(t.joined(0)); err != nil {
				return err
			}
			continue
		}
		oid, err := t.member()
		if err != nil {
			return err
		}
		m := byOID[oid]
		if m == nil {
			continue // the table was dropped before it could be locked
		}
		ptr, ok := parseRowCTID(at)
		if !ok {
			return &ExecError{Code: "XX000", Message: "ctid is NULL"}
		}
		stored, err := fetchHeapRow(ctx, m.tbl, ptr)
		if err != nil {
			return err
		}
		if stored == nil {
			return &ExecError{Code: "XX000", Message: "failed to fetch the target tuple"}
		}
		var src Row
		if o.hasSource(row) {
			src = t.joined(oid)
		}
		if err := o.mergeMatched(m, mr, ptr, stored, src); err != nil {
			return err
		}
	}
}

// hasSource says whether a row of the join has one of the source.
func (o *mergeOp) hasSource(row Row) bool {
	marks := o.plan.SourceMarks
	return marks == nil || slices.ContainsFunc(marks, func(at int) bool { return !row[at].IsNull() })
}

// nullSource is the source's part of a row of tbl without a partner, as of an outer
// join.
func (o *mergeOp) nullSource(tbl *catalog.Table) Row {
	if o.tree == nil {
		return nullRow(len(o.plan.Source.Output()))
	}
	return o.tree.in(tbl, nullRow(o.tree.plan.Width-len(o.plan.Target.Columns)))
}

// finish does WHEN NOT MATCHED [BY TARGET] and counts the rows.
func (o *mergeOp) finish(source []Row, matched []bool) error {
	for i, src := range source {
		if !matched[i] {
			if err := o.mergeNotMatched(src); err != nil {
				return err
			}
		}
	}
	return o.count()
}

func (o *mergeOp) count() error {
	for _, u := range o.updates {
		if u != nil {
			o.rowsAffected += u.rowsAffected
		}
	}
	routed, err := o.route.finish()
	o.rowsAffected += o.deletes.rowsAffected + routed
	return err
}

// mergeView is merge for a view with INSTEAD OF triggers.
func (o *mergeOp) mergeView(source []Row) error {
	rows, err := collectNodeRows(o.plan.TargetRows, o.ctx)
	if err != nil {
		return err
	}
	matched := make([]bool, len(source))
	var bySource []Row
	for _, row := range rows {
		if o.plan.TargetQual != nil {
			if ok, err := o.holds([]optimizer.Expr{o.plan.TargetQual}, rowSlotView(row)); err != nil {
				return err
			} else if !ok {
				continue
			}
		}
		found := false
		for i, src := range source {
			if ok, err := o.holds([]optimizer.Expr{o.plan.On}, rowSlotView(mergedRow(row, src))); err != nil {
				return err
			} else if !ok {
				continue
			}
			found, matched[i] = true, true
			if err := o.mergeViewMatched(row, src); err != nil {
				return err
			}
		}
		if !found {
			bySource = append(bySource, row)
		}
	}
	for _, row := range bySource {
		if err := o.mergeViewMatched(row, nil); err != nil {
			return err
		}
	}
	return o.finish(source, matched)
}

func (o *mergeOp) mergeViewMatched(row, src Row) error {
	from := src
	if src == nil {
		from = o.nullSource(o.plan.Target)
	}
	joined := mergedRow(row, from)
	for i, c := range o.plan.Clauses {
		if c.Matched != (src != nil) || !c.Matched && !c.BySource {
			continue
		}
		if ok, err := o.holds(o.when[i:i+1], rowSlotView(joined)); err != nil {
			return err
		} else if !ok {
			continue
		}
		switch c.Action {
		case optimizer.MergeActionUpdate:
			return o.updates[i].updateViewRow(row, from)
		case optimizer.MergeActionDelete:
			return o.deletes.deleteViewRow(row, from)
		}
		return nil
	}
	return nil
}

// mergeMatched is ExecMergeMatched: it does the action of the first WHEN clause
// that holds for a row of the target and the row src of the source, which is nil
// for WHEN NOT MATCHED BY SOURCE.
func (o *mergeOp) mergeMatched(m *dmlMember, mr *mergeRow, ptr storage.ItemPointer, row, src Row) error {
	ctx := o.ctx
	from := src
	if src == nil {
		from = o.nullSource(m.tbl)
	}
	for {
		target, err := m.detoasted(ctx, row)
		if err != nil {
			return err
		}
		if target, err = m.toTarget(ctx, target); err != nil {
			return err
		}
		joined := mergedRow(target, from)
		conds := o.conds.of(o.when, o.plan.Target, m.tbl)
		mr.latest, mr.gone = nil, false
		for i, c := range o.plan.Clauses {
			if c.Matched != (src != nil) || !c.Matched && !c.BySource {
				continue
			}
			if ok, err := o.holds(conds[i:i+1], returningSlot(joined, ptr, true)); err != nil {
				return err
			} else if !ok {
				continue
			}
			switch c.Action {
			case optimizer.MergeActionUpdate:
				_, err = o.updates[i].updateRow(m, ptr, row, from)
			case optimizer.MergeActionDelete:
				_, err = o.deletes.deleteRow(m, ptr, row, from)
			}
			if err != nil {
				return err
			}
			break // the first clause wins
		}
		if mr.gone {
			// Another transaction has deleted the row.
			if src == nil {
				return nil
			}
			return o.mergeNotMatched(src)
		}
		if mr.latest == nil {
			return nil
		}
		// Another transaction has updated the row: EvalPlanQual.
		row, ptr = mr.latest, mr.ptr
		if src == nil {
			continue
		}
		if target, err = m.detoasted(ctx, row); err != nil {
			return err
		}
		if target, err = m.toTarget(ctx, target); err != nil {
			return err
		}
		if ok, err := o.holds(m.inView, returningSlot(target, ptr, true)); err != nil {
			return err
		} else if !ok {
			return o.mergeNotMatched(src)
		}
		if ok, err := o.holds(m.quals, returningSlot(mergedRow(target, src), ptr, true)); err != nil {
			return err
		} else if !ok {
			// They are two rows without a match now.
			if err := o.mergeMatched(m, mr, ptr, row, nil); err != nil {
				return err
			}
			return o.mergeNotMatched(src)
		}
	}
}

// holds evaluates conditions; nil holds always.
func (o *mergeOp) holds(conds []optimizer.Expr, slot SlotView) (bool, error) {
	if len(conds) == 0 || conds[0] == nil {
		return true, nil
	}
	return allHold(o.ctx, conds, slot)
}

// mergeNotMatched is ExecMergeNotMatched, for a row of the source.
func (o *mergeOp) mergeNotMatched(src Row) error {
	joined := mergedRow(nullRow(len(o.plan.Target.Columns)), src)
	for _, c := range o.plan.Clauses {
		if c.Matched || c.BySource {
			continue
		}
		if ok, err := o.holds([]optimizer.Expr{c.Condition}, rowSlotView(joined)); err != nil {
			return err
		} else if !ok {
			continue
		}
		if c.Action == optimizer.MergeActionInsert {
			return o.mergeInsert(c, src, joined)
		}
		return nil
	}
	return nil
}

// mergeInsert is ExecInsert for the row src of the source; the values read joined.
func (o *mergeOp) mergeInsert(clause *optimizer.MergeWhenClause, src, joined Row) error {
	tbl := o.plan.Target
	n := len(tbl.Columns)
	row := make(Row, n)
	insertMissing := make([]bool, n)
	for i := range insertMissing {
		insertMissing[i] = true
	}
	// A value's evaluation error aborts the MERGE, as in PG; it
	// used to be swallowed, leaving the column NULL (M0146-0075).
	for i, expr := range clause.InsertExprs {
		if i >= len(clause.InsertColIdx) {
			break
		}
		val, err := evalExpr(expr, joined, o.ctx)
		if err != nil {
			return err
		}
		row[clause.InsertColIdx[i]] = val
		insertMissing[clause.InsertColIdx[i]] = false
	}
	// Parity with the plain-insert and upsert paths
	// (operators_storage.go, operators_upsert.go:198-214): fill DEFAULT
	// expressions and auto-generate SERIAL/IDENTITY values for target
	// columns the MERGE INSERT column list did not provide, BEFORE
	// generated-column computation and partition routing — PG's MERGE
	// NOT MATCHED insert funnels through the same ExecInsert
	// default-substitution machinery as plain INSERT (no separate
	// default-skipping code path; see
	// postgres/src/backend/executor/nodeModifyTable.c ExecMergeMatched).
	if err := fillMissingDefaults(o.ctx, tbl, row, insertMissing); err != nil {
		return err
	}
	if err := autoGenerateSerialValues(o.ctx, tbl, tbl.Columns, row, insertMissing); err != nil {
		return err
	}
	// The INSERT path's coercion of the provided values to the
	// column types (assignment coercion, range checks), before
	// triggers and constraints see the row.
	if err := coerceRowForConstraintChecks(tbl.Columns, row, func(i int) bool { return !insertMissing[i] }, o.ctx, o.plan.Pos()); err != nil {
		return err
	}
	if err := applyDefaultNumericTypmods(tbl.Columns, row, insertMissing, o.ctx, o.plan.Pos()); err != nil {
		return err
	}

	if tbl.View != nil {
		newRow, ok, err := insteadOfTriggers(o.ctx, tbl, "insert", nil, row, o.plan.ViewCheckQual, o.plan.ViewCheckNames)
		if err != nil || !ok {
			return err
		}
		o.rowsAffected++
		return o.collectReturningRow(optimizer.MergeActionInsert, tbl, nil, newRow, src, storage.ItemPointer{}, storage.ItemPointer{}, true)
	}

	if o.route != nil {
		leaf, err := o.route.foreignLeafFor(row)
		if err != nil {
			return err
		}
		if leaf != nil {
			return o.route.insert(leaf, row, o.stored(leaf, o.plan.ViewCheckQual, o.plan.ViewCheckNames, len(o.plan.Returning) > 0,
				func(row Row, tid storage.ItemPointer, has bool) error {
					return o.collectReturningRow(optimizer.MergeActionInsert, leaf, nil, row, src, tid, tid, has)
				}))
		}
	}

	// Partition routing: route the row to the correct leaf partition.
	insertTbl := tbl
	insertRel := o.ctx.Catalog.RelFileNode(tbl)
	if tbl.PartitionMethod != "" {
		if im, ok := o.ctx.Catalog.(*catalog.InMemory); ok {
			part, partErr := routeToPartition(tbl, row, im, o.ctx)
			if partErr != nil {
				return partErr
			}
			if err := o.leaves.lock(o.ctx, tbl, part); err != nil {
				return err
			}
			insertTbl = part
			insertRel = o.ctx.Catalog.RelFileNode(part)
			row = remapRowForPartition(tbl.Columns, part.Columns, row)
		}
	}

	// BEFORE INSERT triggers (mirrors insertOp path). M0100-0005.
	if len(insertTbl.Triggers) > 0 {
		// The trigger may look for the rows before this one.
		if err := o.route.flush(); err != nil {
			return err
		}
		newRow, ok, err := fireTriggers(o.ctx, insertTbl, "before", "insert", nil, row)
		if err != nil {
			return err
		}
		if !ok {
			return nil // trigger returned NULL — suppress insert
		}
		row = newRow
	}

	// ExecConstraints (ExecInsert → ExecMergeNotMatched): NOT NULL,
	// CHECK and domain constraints, checked against the routed leaf
	// so a partition's error names the partition, as insertOp does.
	// The INSERT action skipped all three (M0146-0075).
	if err := computeStoredGenerated(o.ctx, insertTbl, insertTbl.Columns, row); err != nil {
		return err
	}
	if err := checkRowConstraintsForWrite(o.ctx, tbl, insertTbl, insertTbl.Columns, row, uncheckedColumns(tbl.Columns, clause.Uncertain, insertMissing)); err != nil {
		return err
	}

	if err := checkRoutedRow(o.ctx, tbl, insertTbl, row); err != nil {
		return err
	}

	// Unique constraint check with wait semantics — mirrors insertOp so
	// concurrent INSERT / MERGE NOT MATCHED on the same key causes the
	// correct wait → 23505 (committed) or retry (aborted) behaviour.
	if uerr := checkUniqueIndexesForInsert(o.ctx, insertTbl, insertTbl.Columns, row, o.plan.Pos()); uerr != nil {
		return uerr
	}
	ptr, werr := writeHeapRowReturning(o.ctx, insertRel, insertTbl.Columns, row)
	if werr != nil {
		return werr
	}
	if err := ssiRecordTupleInsert(o.ctx, insertRel, ptr.Block); err != nil {
		return err
	}
	if err := maintainUniqueIndexesForInsert(o.ctx, insertTbl, insertTbl.Columns, row, ptr); err != nil {
		return err
	}
	if o.plan.ViewCheckQual != nil {
		parentRow := remapRowForPartition(insertTbl.Columns, tbl.Columns, row)
		if err := checkViewCheckOption(o.ctx, o.plan.ViewCheckQual, o.plan.ViewCheckNames, parentRow); err != nil {
			return withFailingRow(o.ctx, err, tbl.Columns, parentRow)
		}
	}
	// AFTER INSERT triggers, queued to the end of the query (M0146-0076).
	parentRow, err := rowOfParent(o.ctx, tbl, insertTbl.Columns, row)
	if err != nil {
		return err
	}
	if err := o.capture.add(o.ctx, "insert", insertTbl, nil, row); err != nil {
		return err
	}
	if err := queueAfterRowEvent(o.ctx, insertTbl, "insert", nil, row, nil, fkCheckOf(o.ctx, tbl, insertTbl, ptr, nil, parentRow, tbl.ForeignKeys)); err != nil {
		return err
	}
	o.rowsAffected++
	return o.collectReturningRow(optimizer.MergeActionInsert, insertTbl, nil, parentRow, src, ptr, ptr, true)
}

// mergedRow returns a new row that is the concatenation of target and source rows.
// Target columns occupy indices 0..len(tgt)-1, source at len(tgt)..
func mergedRow(tgt, src Row) Row {
	out := make(Row, len(tgt)+len(src))
	copy(out, tgt)
	copy(out[len(tgt):], src)
	return out
}

// appendMergedRow is mergedRow into a caller-owned buffer: it rewrites dst
// (from index 0) with tgt||src and returns it, so a loop that only needs the
// concatenation to evaluate an expression does not allocate per iteration.
// review/260831 EO2-12.
func appendMergedRow(dst, tgt, src Row) Row {
	dst = append(dst[:0], tgt...)
	return append(dst, src...)
}

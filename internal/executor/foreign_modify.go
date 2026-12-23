package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// This is nodeModifyTable.c for foreign tables. Constraints of the table are not
// checked here: the remote server does that.

// FdwModifyRoutine holds the execution callbacks for modifying foreign tables.
// It is implemented by the object that implements
// optimizer.FdwModifyPlanRoutine.
type FdwModifyRoutine interface {
	// BeginForeignModify prepares changes row by row. It also is
	// BeginForeignInsert for a target from optimizer.NewForeignInsertTarget.
	BeginForeignModify(ctx *Context, t *optimizer.ForeignTarget) (ForeignModifyState, error)
	// BeginDirectModify prepares a scan whose Operation is not ForeignSelect.
	BeginDirectModify(ctx *Context, scan *optimizer.ForeignScan, t *optimizer.ForeignTarget) (ForeignDirectState, error)
	// ExplainForeignModify adds the wrapper's own lines to EXPLAIN.
	// ExplainForeignScan is asked for those of a direct modification.
	ExplainForeignModify(t *optimizer.ForeignTarget, es *ForeignExplain) error
	// ExecForeignTruncate empties tables of one server, those of a TRUNCATE.
	ExecForeignTruncate(ctx *Context, srv *catalog.ForeignServer, tbls []*catalog.Table, cascade, restartSeqs bool) error
}

// ForeignModifyState changes rows of a foreign table one by one. Rows have a
// value for each column of the table, in the form a scan returns. A row given
// back is the one the server stored or deleted, followed by its ctid (or NULL):
// the columns of ForeignTarget.Returned are the server's, and if there are none,
// the row is the one passed in. The result is nil for a row the server did
// not change.
type ForeignModifyState interface {
	// BatchSize is how many rows Insert may be given at once, at least 1.
	BatchSize() int
	// Insert returns the rows that were inserted.
	Insert(rows []Row) ([]Row, error)
	Update(row Row, tid Datum) (Row, error)
	Delete(tid Datum) (Row, error)
	// End is EndForeignModify. It is not called after an error of the change.
	End() error
}

// ForeignDirectState is a running direct modification. The first Next runs the
// command; it returns the rows for RETURNING, if there is one.
type ForeignDirectState interface {
	ForeignScanState
	// Processed is the number of rows changed, known at EOF.
	Processed() int64
}

func foreignModifyRoutine(t *optimizer.ForeignTarget) (FdwModifyRoutine, error) {
	r, ok := t.Routine.(FdwModifyRoutine)
	if !ok {
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("foreign-data wrapper of \"%s\" cannot modify tables", t.Table.Name)}
	}
	return r, nil
}

// checkForeignTarget holds the checks of ExecCheckPermissions for the target,
// and locks it.
func checkForeignTarget(ctx *Context, t *optimizer.ForeignTarget, cmd string) error {
	if err := checkXactReadOnlyTarget(ctx, cmd, t.Table); err != nil {
		return err
	}
	if t.Root != nil || ctx.permsChecked {
		return lockForeignTarget(ctx, t.Table)
	}
	role := ctx.NonSuperuserRole
	if t.View != nil {
		if !dmlPrivilegePermitted(ctx, t.View, cmd) || t.ReadsView && !dmlPrivilegePermitted(ctx, t.View, "SELECT") {
			return &ExecError{Code: "42501", Message: "permission denied for view " + t.View.Name}
		}
		role = selectPrivilegeCheckRole(ctx, t.PrivilegeCheckRoleSet, t.PrivilegeCheckRole)
	}
	if !dmlPrivilegePermittedAs(ctx, t.Table, cmd, role) ||
		t.Op == optimizer.ForeignInsert && t.ReadsView && !dmlPrivilegePermittedAs(ctx, t.Table, "SELECT", role) {
		return &ExecError{Code: "42501", Message: "permission denied for foreign table " + t.Table.Name}
	}
	return lockForeignTarget(ctx, t.Table)
}

func lockForeignTarget(ctx *Context, tbl *catalog.Table) error {
	rel := ctx.Catalog.RelFileNode(tbl)
	if err := ctx.acquireRelLock(rel, lmgr.RowExclusiveLock); err != nil {
		return err
	}
	return ctx.acquireWriteLockTxn(rel)
}

// foreignModify is what the operators for the three commands share.
type foreignModify struct {
	target    *optimizer.ForeignTarget
	event     string
	returning []optimizer.Expr
	schema    optimizer.Schema
	checkQual optimizer.Expr
	checkNames []string
	child     Operator
	direct    *foreignScanOp // is child, if the scan does the work

	ctx     *Context
	state   ForeignModifyState
	input   *ForeignInput
	updCols map[string]bool

	processed int64
	done      bool
	failed    bool
	retRows   []Row
	retIdx    int
}

func newForeignInsertOp(p *optimizer.Insert, child Operator) *foreignInsertOp {
	return &foreignInsertOp{plan: p, foreignModify: foreignModify{target: p.Foreign, event: "insert", returning: p.Returning, schema: p.ReturningSchema,
		checkQual: p.ViewCheckQual, checkNames: p.ViewCheckNames, child: child}}
}

// newForeignChangeOp builds the operator of an UPDATE or DELETE. build makes that
// of its subplan.
func newForeignChangeOp(n optimizer.Node, scope *instrumenter, build func(optimizer.Node) (Operator, error)) (*foreignChangeOp, error) {
	o := &foreignChangeOp{}
	var plan optimizer.Node
	switch p := n.(type) {
	case *optimizer.Update:
		plan = p.Child
		o.foreignModify = foreignModify{target: p.Foreign, event: "update", returning: p.Returning, schema: p.ReturningSchema,
			checkQual: p.ViewCheckQual, checkNames: p.ViewCheckNames}
	case *optimizer.Delete:
		plan = p.Child
		o.foreignModify = foreignModify{target: p.Foreign, event: "delete", returning: p.Returning, schema: p.ReturningSchema}
	}
	if scan, ok := plan.(*optimizer.ForeignScan); ok && o.target.Direct {
		o.direct = newForeignScanOp(scan)
		o.direct.target = o.target
		o.child = maybeInstrument(scan, o.direct, scope)
		return o, nil
	}
	var err error
	o.child, err = build(plan)
	return o, err
}

func buildForeignChange(n optimizer.Node, scope *instrumenter) (Operator, error) {
	op, err := newForeignChangeOp(n, scope, nestedBuild(scope))
	if err != nil {
		return nil, err
	}
	return maybeInstrument(n, op, scope), nil
}

func nestedBuild(scope *instrumenter) func(optimizer.Node) (Operator, error) {
	return func(child optimizer.Node) (Operator, error) { return buildNode(child, deformBoundFull, scope) }
}

func buildForeignTree(t *optimizer.ModifyTree, scope *instrumenter) (*foreignTree, error) {
	return newForeignTree(t, func(n optimizer.Node) (*foreignChangeOp, error) {
		return newForeignChangeOp(n, scope, nestedBuild(scope))
	})
}

// buildNested builds a subplan that an operator outside the tree reads.
func (tree *opTreeSlab) buildNested(child optimizer.Node) (Operator, error) {
	idx, err := tree.buildRec(child, deformBoundFull)
	return &opNodeOperator{tree: tree, idx: idx, schema: child.Output()}, err
}

func (tree *opTreeSlab) foreignTree(t *optimizer.ModifyTree) (*foreignTree, error) {
	return newForeignTree(t, func(n optimizer.Node) (*foreignChangeOp, error) { return newForeignChangeOp(n, nil, tree.buildNested) })
}

func (tree *opTreeSlab) addForeignChange(n optimizer.Node) (int32, error) {
	op, err := newForeignChangeOp(n, nil, tree.buildNested)
	if err != nil {
		return noChild, err
	}
	return tree.add(OpNode{Kind: OpAdapter, childA: noChild, childB: noChild, state: &opAdapterState{op: op}}), nil
}

func (o *foreignModify) Schema() optimizer.Schema { return o.schema }
func (o *foreignModify) RowsAffected() int64      { return o.processed }

func (o *foreignModify) open(ctx *Context, cmd string) error {
	if ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Message: cmd + " requires a catalog"}
	}
	o.ctx = ctx
	if err := checkForeignTarget(ctx, o.target, cmd); err != nil {
		return err
	}
	routine, err := foreignModifyRoutine(o.target)
	if err != nil {
		return err
	}
	if err := o.child.Open(ctx); err != nil {
		return err
	}
	if o.target.Direct {
		return nil
	}
	o.input = newForeignRowInput(ctx, o.target.Table.Columns)
	o.state, err = routine.BeginForeignModify(ctx, o.target)
	return err
}

func (o *foreignModify) Close() error {
	// The changes come first to an end, as in ExecEndModifyTable.
	var err error
	if o.state != nil && !o.failed {
		err = o.state.End()
		o.state = nil
	}
	if cerr := o.child.Close(); err == nil {
		err = cerr
	}
	return err
}

// run does all the work at the first call, between the statement's triggers.
func (o *foreignModify) run(rows func() error) (TupleSlot, error) {
	if !o.done {
		o.done = true
		if err := o.runStatement(rows); err != nil {
			o.failed = true
			return nil, err
		}
	}
	if o.retIdx >= len(o.retRows) {
		return nil, EOF
	}
	o.retIdx++
	return SlotFromRow(o.schema, o.retRows[o.retIdx-1]), nil
}

func (o *foreignModify) runStatement(rows func() error) error {
	tbl := o.target.Table
	if len(tbl.Triggers) > 0 {
		if s, ok := o.ctx.Session.(*BasicSession); ok {
			s.MarkTableActive(tbl.OID)
			defer s.UnmarkTableActive(tbl.OID)
		}
		if err := fireBeforeStatementTriggers(o.ctx, tbl, o.event, o.updCols); err != nil {
			return err
		}
	}
	if err := rows(); err != nil {
		return err
	}
	return queueAfterStatementTriggers(o.ctx, tbl, o.event, o.updCols)
}

// assign converts new values to the types of their columns.
func (o *foreignModify) assign(row Row, columns []int) error {
	for _, i := range columns {
		d, err := o.input.Datum(i, row[i])
		if err != nil {
			return err
		}
		row[i] = d
	}
	return nil
}

// beforeRow fires the BEFORE ROW triggers, and says if the row is to be changed.
func (o *foreignModify) beforeRow(oldRow, newRow Row) (Row, bool, error) {
	tbl := o.target.Table
	if !tableHasTrigger(tbl, "before", o.event, true) {
		return newRow, true, nil
	}
	out, ok, err := fireTriggersCols(o.ctx, tbl, "before", o.event, oldRow, newRow, o.updCols)
	if err != nil || !ok {
		return nil, false, err
	}
	if newRow != nil {
		err = o.assign(out, o.target.UpdatedColumns)
	}
	return out, true, err
}

// finished counts a row the server has changed, and does what comes after that.
// stored is the row it returned, and extras follow it for RETURNING.
func (o *foreignModify) finished(oldRow, stored, extras Row) error {
	o.processed++
	if o.target.Captured {
		return errCapturedForeign()
	}
	tbl := o.target.Table
	n := len(tbl.Columns)
	var newRow Row
	if o.target.Op != optimizer.ForeignDelete {
		newRow = stored[:n:n]
	}
	if err := queueAfterRowTriggers(o.ctx, tbl, o.event, oldRow, newRow, o.updCols); err != nil {
		return err
	}
	if err := computeVirtual(o.ctx, o.target.Virtual, stored); err != nil {
		return err
	}
	if o.checkQual != nil {
		if err := checkViewCheckOption(o.ctx, o.checkQual, o.checkNames, stored); err != nil {
			cols, row := tbl.Columns, newRow
			if root := o.target.Root; root != nil {
				cols, row = root.Columns, make(Row, len(root.Columns))
				for i, at := range optimizer.MemberColumns(root, tbl) {
					row[i] = NullDatum
					if at >= 0 {
						row[i] = newRow[at]
					}
				}
			}
			return withFailingRow(o.ctx, err, cols, row)
		}
	}
	return o.project(oldRow, stored, extras)
}

// withFailingRow adds the row to the error of a view's condition.
func withFailingRow(ctx *Context, err error, cols []catalog.Column, row Row) error {
	var ee *ExecError
	if errors.As(err, &ee) && ee.Code == "44000" {
		ee.Detail = formatRowForDetail(ctx, cols, row)
	}
	return err
}

// project evaluates RETURNING.
func (o *foreignModify) project(oldRow, stored, extras Row) error {
	if len(o.returning) == 0 {
		return nil
	}
	row := stored
	if width := o.target.Width; width > len(stored) {
		row = make(Row, width)
		copy(row, stored)
		for i, at := range o.target.Extras {
			row[at] = extras[i]
		}
	}
	if at := o.target.OldNewAt; at > 0 {
		n := len(o.target.Table.Columns)
		newRow := stored[:n:n]
		if o.target.Op == optimizer.ForeignDelete {
			oldRow, newRow = newRow, nil
		}
		row = withOldNew(o.ctx, row, at, oldRow, newRow, stored[n])
	}
	clear(o.ctx.MultiAssignSubqCache)
	out := make(Row, len(o.returning))
	for i, e := range o.returning {
		var err error
		if out[i], err = evalExprSlot(e, rowSlotView(row), o.ctx); err != nil {
			return err
		}
	}
	// The values can point into memory of the scan that made extras.
	o.retRows = append(o.retRows, cloneRowOwned(out))
	return nil
}

// foreignInsertOp is INSERT on a foreign table.
type foreignInsertOp struct {
	foreignModify
	plan    *optimizer.Insert
	pending []Row
}

func (o *foreignInsertOp) Open(ctx *Context) error { return o.open(ctx, "INSERT") }

func (o *foreignInsertOp) Next() (TupleSlot, error) { return o.run(o.insertRows) }

func (o *foreignInsertOp) insertRows() error {
	cols := o.target.Table.Columns
	missing := make([]bool, len(cols))
	for i := range missing {
		missing[i] = true
	}
	for _, i := range o.plan.ColumnIndex {
		missing[i] = false
	}
	batch := o.state.BatchSize()
	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		src := slotRow(slot)
		row := make(Row, len(cols))
		for i := range row {
			row[i] = NullDatum
		}
		for from, to := range o.plan.ColumnIndex {
			row[to] = src[from]
		}
		if err := fillMissingDefaults(o.ctx, o.target.Table, row, missing); err != nil {
			return err
		}
		if err := autoGenerateSerialValues(o.ctx, o.target.Table, cols, row, missing); err != nil {
			return err
		}
		if err := o.assign(row, o.target.UpdatedColumns); err != nil {
			return err
		}
		row, ok, err := o.beforeRow(nil, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := computeStoredGenerated(o.ctx, o.target.Table, cols, row); err != nil {
			return err
		}
		// The row waits in the queue, or for the triggers, longer than the slot.
		o.pending = append(o.pending, cloneRowOwned(row))
		if len(o.pending) >= batch {
			if err := o.flush(); err != nil {
				return err
			}
		}
	}
	return o.flush()
}

// flush is ExecBatchInsert.
func (o *foreignInsertOp) flush() error {
	if len(o.pending) == 0 {
		return nil
	}
	rows, err := o.state.Insert(o.pending)
	if err != nil {
		return err
	}
	o.pending = o.pending[:0]
	for _, stored := range rows {
		if err := o.finished(nil, stored, nil); err != nil {
			return err
		}
	}
	return nil
}

// foreignChangeOp is UPDATE and DELETE on a foreign table.
type foreignChangeOp struct {
	foreignModify
	drained bool
	rows    []Row // of the subplan, if drained
}

// drain reads the whole subplan ahead of the changes.
func (o *foreignChangeOp) drain() error {
	for {
		row, err := o.nextRow()
		if err != nil {
			return err
		}
		if row == nil {
			o.drained = true
			return nil
		}
		o.rows = append(o.rows, row)
	}
}

// nextRow is the next row of the subplan, nil at the end.
func (o *foreignChangeOp) nextRow() (Row, error) {
	if o.drained {
		if len(o.rows) == 0 {
			return nil, nil
		}
		row := o.rows[0]
		o.rows[0], o.rows = nil, o.rows[1:]
		return row, nil
	}
	// The subplan evaluates SET (a, b) = (SELECT ...) for each row.
	clear(o.ctx.MultiAssignSubqCache)
	slot, err := o.child.Next()
	if err == EOF {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cloneRowOwned(slotRow(slot)), nil
}

// change does the work of a member of a tree, whose operator has the triggers of
// the statement.
func (o *foreignChangeOp) change() error {
	rows := o.changeRows
	if o.direct != nil {
		rows = o.runDirect
	}
	o.done = true
	err := rows()
	o.failed = err != nil
	return err
}

func (o *foreignChangeOp) Open(ctx *Context) error {
	if o.target.Op == optimizer.ForeignDelete {
		return o.open(ctx, "DELETE")
	}
	o.updCols = map[string]bool{}
	for _, i := range o.target.UpdatedColumns {
		o.updCols[strings.ToLower(o.target.Table.Columns[i].Name)] = true
	}
	return o.open(ctx, "UPDATE")
}

func (o *foreignChangeOp) Next() (TupleSlot, error) {
	if o.direct != nil {
		return o.run(o.runDirect)
	}
	return o.run(o.changeRows)
}

func (o *foreignChangeOp) changeRows() error {
	t := o.target
	cols := t.Table.Columns
	update := t.Op == optimizer.ForeignUpdate
	for {
		src, err := o.nextRow()
		if err != nil || src == nil {
			return err
		}
		tid := src[t.CtidColumn()]
		if tid.IsNull() {
			return &ExecError{Code: "XX000", Message: "ctid is NULL"}
		}
		var oldRow, newRow, stored Row
		if t.OldRow >= 0 {
			oldRow = src[t.OldRow : t.OldRow+len(cols)]
		}
		if update {
			newRow = append(Row(nil), oldRow...)
			for from, to := range t.SetColumns {
				newRow[to] = src[from]
			}
			if err := o.assign(newRow, t.SetColumns); err != nil {
				return err
			}
		}
		newRow, ok, err := o.beforeRow(oldRow, newRow)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if update {
			if err := computeStoredGenerated(o.ctx, o.target.Table, cols, newRow); err != nil {
				return err
			}
			stored, err = o.state.Update(newRow, tid)
		} else {
			stored, err = o.state.Delete(tid)
		}
		if err != nil {
			return err
		}
		if stored == nil {
			continue
		}
		if err := o.finished(oldRow, stored, src[len(src)-len(t.Extras):]); err != nil {
			return err
		}
	}
}

// runDirect is for a command that the scan does on the server.
func (o *foreignChangeOp) runDirect() error {
	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		// A join has the other tables' columns after the row and its ctid.
		row := slotRow(slot)
		n := len(o.target.Table.Columns) + 1
		if err := computeVirtual(o.ctx, o.target.Virtual, row); err != nil {
			return err
		}
		if err := o.project(nil, row[:n:n], row[n:]); err != nil {
			return err
		}
	}
	if d, ok := o.direct.state.(ForeignDirectState); ok {
		o.processed = d.Processed()
	}
	if ins, ok := o.child.(*instrumentedOp); ok && !o.target.HasReturning {
		ins.stats.rowsOut += o.processed
	}
	return nil
}

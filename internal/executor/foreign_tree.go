package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// changeTree is ExecModifyTable: it reads the one plan of the statement, and gives
// each row to the operator of the statement if it is of a local table, or changes it
// through the wrapper. It is nil for a target whose rows no scan identifies
// (modifyTreeOf).
type changeTree struct {
	plan  *optimizer.ModifyTree
	from  optimizer.Node // the child of the statement's node, and its operator
	child Operator
	ops   map[uint32]*foreignChangeOp
	all   []*foreignChangeOp
	// direct are the scans that change their table on the server.
	direct map[*optimizer.ForeignScan]*foreignChangeOp

	// row is the one that is being worked on: scanned, which the child returned, or
	// what recheck made of it, which has no junk columns.
	row, scanned Row
	opened       bool
	// byPlace says that only the ctid of a local row matters, not what is in it: a
	// DELETE without RETURNING reads it only for triggers and foreign keys.
	byPlace bool
}

func newChangeTree(t *optimizer.ModifyTree, plan optimizer.Node, build func(optimizer.Node) (Operator, error)) (*changeTree, error) {
	if t == nil {
		return nil, nil
	}
	tree := &changeTree{plan: t, from: plan, ops: map[uint32]*foreignChangeOp{}, direct: map[*optimizer.ForeignScan]*foreignChangeOp{}}
	for _, m := range t.List {
		if m.Foreign == nil {
			continue
		}
		op := &foreignChangeOp{foreignModify: foreignModify{target: m.Foreign, event: "update"}}
		if m.Foreign.Op == optimizer.ForeignDelete {
			op.event = "delete"
		}
		if m.Foreign.Direct {
			tree.direct[m.Scan.(*optimizer.ForeignScan)] = op
		}
		tree.ops[m.Table.OID] = op
		tree.all = append(tree.all, op)
	}
	var err error
	tree.child, err = build(plan)
	return tree, err
}

func (t *changeTree) open(ctx *Context) error {
	if t == nil {
		return nil
	}
	for _, op := range t.all {
		cmd := "UPDATE"
		if op.target.Op == optimizer.ForeignDelete {
			cmd = "DELETE"
		} else {
			op.setUpdatedColumns()
		}
		op.ctx = ctx
		if err := checkForeignTarget(ctx, op.target, cmd); err != nil {
			return err
		}
	}
	return nil
}

// locals are the local members. What the scans read is locked with the plan.
func (t *changeTree) locals(ctx *Context, target *catalog.Table) ([]*dmlMember, error) {
	var pruned map[uint32]bool
	if len(t.plan.List) > 1 {
		pruned = prunedPartitions(ctx, t.from)
	}
	return dmlMembersOf(ctx, target, localMembers(t.plan, pruned), nil)
}

func localMembers(t *optimizer.ModifyTree, pruned map[uint32]bool) []*catalog.Table {
	var out []*catalog.Table
	for _, m := range t.List {
		if m.Foreign == nil && !pruned[m.Table.OID] {
			out = append(out, m.Table)
		}
	}
	return out
}

// change makes the changes. give is called with a row that a server has changed:
// as it was, if that is known, and as it is stored, in the columns of the target.
func (t *changeTree) change(ctx *Context, target *catalog.Table, local func(m *dmlMember, ptr storage.ItemPointer, row, from Row) (bool, error),
	give func(tbl *catalog.Table, old, stored storage.ItemPointer, oldRow, row, from Row) error) error {
	members, err := t.locals(ctx, target)
	if err != nil {
		return err
	}
	byOID := map[uint32]*dmlMember{}
	for _, m := range members {
		byOID[m.tbl.OID] = m
	}
	for _, op := range t.all {
		columns := optimizer.MemberColumns(target, op.target.Table)
		op.give = func(oldRow, stored Row) error {
			// Neither is known if the server does the whole change and RETURNING does
			// not read it.
			before, _ := parseRowCTID(t.junk(t.plan.CtidAt))
			after, _ := parseRowCTID(stored[len(op.target.Table.Columns)])
			var old Row
			if oldRow != nil {
				old = rowInColumns(oldRow, columns)
			}
			return give(op.target.Table, before, after, old, rowInColumns(stored, columns), t.joined(op.target.Table.OID))
		}
	}
	saved := ctx.directTargets
	ctx.directTargets = t.direct
	defer func() { ctx.directTargets = saved }()
	t.opened = true
	if err := t.child.Open(ctx); err != nil {
		return err
	}
	for _, op := range t.all {
		if err := op.begin(); err != nil {
			return err
		}
	}
	for {
		t.row, t.scanned = nil, nil
		row, err := t.next(ctx)
		if err != nil || row == nil {
			return err
		}
		t.row, t.scanned = row, row
		oid, err := t.member()
		if err != nil {
			return err
		}
		if op := t.ops[oid]; op != nil {
			if err := t.changeForeign(op); err != nil {
				return err
			}
			continue
		}
		m := byOID[oid]
		if m == nil {
			continue // the table was dropped before it could be locked
		}
		ptr, ok := parseRowCTID(t.junk(t.plan.CtidAt))
		if !ok {
			return &ExecError{Code: "XX000", Message: "ctid is NULL"}
		}
		var stored Row
		if !t.byPlace || m.rowRead(ctx, "delete") {
			if stored, err = fetchHeapRow(ctx, m.tbl, ptr); err != nil {
				return err
			}
			if stored == nil {
				return &ExecError{Code: "XX000", Message: "failed to fetch tuple being updated"}
			}
		}
		if _, err := local(m, ptr, stored, t.joined(oid)); err != nil {
			return err
		}
	}
}

func (t *changeTree) next(ctx *Context) (Row, error) {
	// The plan evaluates SET (a, b) = (SELECT ...) for each row.
	clear(ctx.MultiAssignSubqCache)
	slot, err := t.child.Next()
	if err == EOF {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.byPlace {
		return slotRow(slot), nil // nothing keeps it beyond the next call
	}
	return cloneRowOwned(slotRow(slot)), nil
}

func (t *changeTree) junk(at int) Datum {
	if at < 0 || t.row == nil {
		return NullDatum
	}
	return t.row[at]
}

// member is the OID of the table that the row is from.
func (t *changeTree) member() (uint32, error) {
	if len(t.plan.List) == 1 {
		return t.plan.List[0].Table.OID, nil
	}
	d := t.junk(t.plan.TableoidAt)
	if d.IsNull() {
		return 0, &ExecError{Code: "XX000", Message: "tableoid is NULL"}
	}
	return uint32(d.Int), nil
}

// given are the new values of the row, by the columns of the target.
func (t *changeTree) given() map[int]Datum {
	out := make(map[int]Datum, len(t.plan.SetColumns))
	for i, at := range t.plan.SetColumns {
		out[at] = t.row[i]
	}
	return out
}

// joined is the part of a row of the FROM list behind the columns of the target,
// as far as RETURNING reads it.
func (t *changeTree) joined(member uint32) Row {
	n := len(t.plan.Root().Columns)
	if t.plan.Width <= n {
		return nil
	}
	out := nullRow(t.plan.Width - n)
	if at := t.plan.TableoidColumn; at >= 0 {
		out[at-n] = Datum{Kind: KindInt, Int: int64(member)}
	}
	if t.row != nil {
		for i, at := range t.plan.Extras {
			out[at-n] = t.row[len(t.plan.SetColumns)+i]
		}
	}
	return out
}

// in is joined for a row that is in tbl now, where joined came from joined.
func (t *changeTree) in(tbl *catalog.Table, joined Row) Row {
	if t == nil || t.plan.TableoidColumn < 0 {
		return joined
	}
	out := slices.Clone(joined)
	out[t.plan.TableoidColumn-len(t.plan.Root().Columns)] = Datum{Kind: KindInt, Int: int64(tbl.OID)}
	return out
}

// recheck is EvalPlanQual: it computes the row again for the version of the local
// table's row at ptr. ok is false if there is none any more. The rows of the other
// tables are those of the scanned row, also if this is not the first new version.
func (t *changeTree) recheck(ctx *Context, ptr storage.ItemPointer) (ok bool, err error) {
	if !t.plan.Recheck {
		return false, &ExecError{Code: "XX000", Message: "the plan cannot be computed again for a row that was changed concurrently"}
	}
	r, err := newRowRecheck(ctx, t.from, t.scanned, map[string]storage.ItemPointer{t.plan.Ctid: ptr})
	if err != nil {
		return false, err
	}
	clear(ctx.MultiAssignSubqCache)
	row, ok, err := r.row(t.from)
	if ok && err == nil {
		t.row = cloneRowOwned(row)
	}
	return ok, err
}

// begin prepares changes row by row.
func (o *foreignChangeOp) begin() error {
	if o.target.Direct {
		return nil
	}
	routine, err := foreignModifyRoutine(o.target)
	if err != nil {
		return err
	}
	o.input = newForeignRowInput(o.ctx, o.target.Table.Columns)
	o.state, err = routine.BeginForeignModify(o.ctx, o.target)
	return err
}

func (t *changeTree) changeForeign(op *foreignChangeOp) error {
	var old Row
	if d := t.junk(t.plan.RowAt); !d.IsNull() {
		var err error
		if old, err = foreignRowOf(op.ctx, op.target.Table.Columns, d.StringValue()); err != nil {
			return err
		}
	}
	tid, ok := parseRowCTID(t.junk(t.plan.CtidAt))
	return op.changeRow(t.row[:len(t.plan.SetColumns)], tidDatum(tid, ok), old, nil)
}

// finish ends the changes, and returns the number of rows that give was not called
// for.
func (t *changeTree) finish() (int64, error) {
	if t == nil {
		return 0, nil
	}
	var changed int64
	for _, op := range t.all {
		if op.state != nil {
			if err := op.state.End(); err != nil {
				return 0, err
			}
			op.state = nil
		}
		if op.target.Direct && !op.target.HasReturning {
			changed += op.processed
		}
	}
	return changed, nil
}

// checkRoute refuses to move a row into a foreign table that the statement
// changes too (postgresBeginForeignInsert).
func (t *changeTree) checkRoute(tbl *catalog.Table) error {
	if t != nil && t.ops[tbl.OID] != nil {
		return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot route tuples into foreign table to be updated \"%s\"", tbl.Name)}
	}
	return nil
}

func (t *changeTree) close() error {
	if t == nil || !t.opened {
		return nil
	}
	return t.child.Close()
}

// rowInColumns has row[columns[i]] at i, or NULL if that is -1.
func rowInColumns(row Row, columns []int) Row {
	out := make(Row, len(columns))
	for i, at := range columns {
		out[i] = NullDatum
		if at >= 0 {
			out[i] = row[at]
		}
	}
	return out
}

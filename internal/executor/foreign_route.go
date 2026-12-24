package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// foreignRouter inserts the rows that a statement on a partitioned table routes
// to foreign partitions: the foreign side of ExecPrepareTupleRouting and
// ExecInsert. A nil router is that of a table without foreign partitions.
type foreignRouter struct {
	locks  routedLeaves
	ctx    *Context
	parent *catalog.Table
	opts   optimizer.ForeignInsertOptions // Returned is in parent's coordinates
	// captures says that a trigger of parent wants the new rows as a table.
	captures bool
	// context, if set, completes an error of a leaf.
	context func(error) error

	// single forbids batches, and hold keeps rows after a batch is complete,
	// as COPY does.
	single, hold bool

	leaves    map[uint32]*foreignLeaf
	all       []*foreignLeaf
	queue     []*foreignLeaf // with rows not yet sent
	at        *catalog.Table // the partition of the last row
	processed int64
}

// foreignLeaf is one foreign partition.
type foreignLeaf struct {
	foreignModify
	columns []int // the parent's, as indexes into the leaf's
	batch   int
	rows    []Row
	clone   string // a BEFORE ROW trigger that is the parent's
}

// newForeignRouter returns nil if parent has no foreign partition. event is the
// statement, returning and check what it does with the stored row.
func newForeignRouter(ctx *Context, parent *catalog.Table, event string, returning []optimizer.Expr, oldNewAt int, check optimizer.Expr) *foreignRouter {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || !optimizer.HasForeignLeaf(im, parent, ctx.Snap.PartitionDetachEpoch) {
		return nil
	}
	r := &foreignRouter{ctx: ctx, parent: parent, leaves: map[uint32]*foreignLeaf{}, captures: optimizer.CapturesNewRows(parent, event)}
	r.opts.HasReturning, r.opts.CheckOptions = len(returning) > 0, check != nil
	r.opts.Returned = optimizer.ReturnedColumns(returning, len(parent.Columns), len(parent.Columns), oldNewAt, false)
	exprs := returning
	if check != nil {
		exprs = append(exprs[:len(exprs):len(exprs)], check)
	}
	optimizer.AddColumns(exprs, r.opts.Returned[:len(parent.Columns)])
	for _, e := range exprs {
		optimizer.WalkExprHostScope(e, func(x optimizer.Expr) {
			if _, ok := x.(*optimizer.CTIDExpr); ok {
				r.opts.Returned[len(parent.Columns)] = true
			}
		})
	}
	return r
}

// leaf prepares tbl at the first row for it (ExecInitPartitionInfo).
func (r *foreignRouter) leaf(tbl *catalog.Table) (*foreignLeaf, error) {
	if l, ok := r.leaves[tbl.OID]; ok {
		return l, nil
	}
	l := &foreignLeaf{columns: optimizer.MemberColumns(r.parent, tbl)}
	opts := r.opts
	opts.Returned = make([]bool, len(tbl.Columns)+1)
	opts.Returned[len(tbl.Columns)] = r.opts.Returned[len(r.parent.Columns)]
	for i, at := range l.columns {
		if at >= 0 && r.opts.Returned[i] {
			opts.Returned[at] = true
		}
	}
	t, err := optimizer.NewForeignInsertTarget(ctxPlanCatalog(r.ctx), tbl, opts)
	if err != nil {
		return nil, planErrorAsExec(err)
	}
	for _, trig := range t.Table.Triggers[len(tbl.Triggers):] {
		if l.clone == "" && triggerMatchesEvent(&trig, "before", "insert") {
			l.clone = trig.Name
		}
	}
	if err := lockForeignTarget(r.ctx, tbl); err != nil {
		return nil, err
	}
	routine, err := foreignModifyRoutine(t)
	if err != nil {
		return nil, err
	}
	l.foreignModify = foreignModify{target: t, event: "insert", ctx: r.ctx, input: newForeignRowInput(r.ctx, tbl.Columns)}
	if l.state, err = routine.BeginForeignModify(r.ctx, t); err != nil {
		return nil, err
	}
	if l.batch = l.state.BatchSize(); r.single {
		l.batch = 1
	}
	r.leaves[tbl.OID] = l
	r.all = append(r.all, l)
	return l, nil
}

// insert stores row, which has the parent's columns, in tbl. stored gets what
// the server stored, also with the parent's columns, and the ctid; it is called
// before insert returns if the statement reads the row, and not at all if it
// does not.
func (r *foreignRouter) insert(tbl *catalog.Table, row Row, stored func(Row, Datum) error) error {
	l, err := r.leaf(tbl)
	if err != nil {
		return err
	}
	cols := l.target.Table.Columns
	out := make(Row, len(cols))
	for i := range out {
		out[i] = NullDatum
	}
	for i, at := range l.columns {
		if at >= 0 && i < len(row) {
			out[at] = row[i]
		}
	}
	if err := l.assign(out, l.target.UpdatedColumns); err != nil {
		return err
	}
	if tableHasTrigger(l.target.Table, "before", "insert", true) {
		// The trigger may look for the rows before this one.
		if err := r.flush(); err != nil {
			return err
		}
		var ok bool
		if out, ok, err = l.beforeRow(nil, out); err != nil || !ok {
			return err
		}
		if l.clone != "" {
			if err := r.stillFits(l, tbl, out); err != nil {
				return err
			}
		}
	}
	if err := computeStoredGenerated(r.ctx, l.target.Table, cols, out); err != nil {
		return err
	}
	out = cloneRowOwned(out)
	if l.batch <= 1 {
		if r.hold {
			if err := r.flush(); err != nil {
				return err
			}
		}
		return r.send(l, []Row{out}, stored)
	}
	if len(l.rows) == l.batch && !r.hold {
		if err := r.sendAll(l); err != nil {
			return err
		}
	}
	if !slices.Contains(r.queue, l) {
		r.queue = append(r.queue, l)
	}
	l.rows = append(l.rows, out)
	return nil
}

func (r *foreignRouter) sendAll(l *foreignLeaf) error {
	rows := l.rows
	l.rows = nil
	for batch := range slices.Chunk(rows, l.batch) {
		if err := r.send(l, batch, nil); err != nil {
			return err
		}
	}
	return nil
}

// stillFits is the check of ExecBRInsertTriggers after a trigger of the
// partitioned table.
func (r *foreignRouter) stillFits(l *foreignLeaf, tbl *catalog.Table, row Row) error {
	im := r.ctx.Catalog.(*catalog.InMemory)
	at, err := routeToAnyPartition(r.parent, l.toParent(row, len(r.parent.Columns)), im, r.ctx)
	if err != nil || at != nil && at.OID == tbl.OID {
		return err
	}
	return movedByTrigger(l.clone, tbl)
}

func movedByTrigger(trigger string, tbl *catalog.Table) error {
	schema := tbl.Schema
	if schema == "" {
		schema = "public"
	}
	return &ExecError{Code: "0A000", Message: "moving row to another partition during a BEFORE FOR EACH ROW trigger is not supported",
		Detail: fmt.Sprintf("Before executing trigger \"%s\", the row was to be in partition \"%s.%s\".", trigger, schema, tbl.Name)}
}

// localStays is stillFits for the row last given to foreignLeafFor, which is not
// for a foreign partition.
func (r *foreignRouter) localStays(row Row) error {
	if r == nil || r.at == nil {
		return nil
	}
	at, err := routeToAnyPartition(r.parent, row, r.ctx.Catalog.(*catalog.InMemory), r.ctx)
	if err != nil || at != nil && at.OID == r.at.OID {
		return err
	}
	for i := range r.parent.Triggers {
		if t := &r.parent.Triggers[i]; triggerMatchesEvent(t, "before", "insert") && t.ForEachRow {
			return movedByTrigger(t.Name, r.at)
		}
	}
	return nil
}

func (l *foreignLeaf) toParent(row Row, n int) Row {
	out := make(Row, n)
	for i := range out {
		out[i] = NullDatum
		if at := l.columns[i]; at >= 0 {
			out[i] = row[at]
		}
	}
	return out
}

// send is ExecBatchInsert.
func (r *foreignRouter) send(l *foreignLeaf, batch []Row, stored func(Row, Datum) error) error {
	rows, err := l.state.Insert(batch)
	if err != nil {
		if l.batch > 1 {
			err = r.failed(err)
		}
		return err
	}
	for _, row := range rows {
		if r.captures {
			return errCapturedForeign()
		}
		if err := l.finished(nil, row, nil); err != nil {
			return err
		}
		r.processed++
		if stored != nil {
			n := len(l.target.Table.Columns)
			if err := stored(l.toParent(row, len(r.parent.Columns)), row[n]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *foreignRouter) failed(err error) error {
	if r.context != nil {
		return r.context(err)
	}
	return err
}

func errCapturedForeign() error {
	return &ExecError{Code: "0A000", Message: "cannot collect transition tuples from child foreign tables"}
}

// flush is ExecPendingInserts.
func (r *foreignRouter) flush() error {
	if r == nil {
		return nil
	}
	queue := r.queue
	r.queue = nil
	for _, l := range queue {
		if err := r.sendAll(l); err != nil {
			return err
		}
	}
	return nil
}

// finish sends what is left, and ends the changes. It is not called after an
// error.
func (r *foreignRouter) finish() (int64, error) {
	if r == nil {
		return 0, nil
	}
	if err := r.flush(); err != nil {
		return 0, err
	}
	for _, l := range r.all {
		if err := l.state.End(); err != nil {
			return 0, err
		}
	}
	return r.processed, nil
}

// foreignLeafFor returns the partition for row if it is a foreign table.
func (r *foreignRouter) foreignLeafFor(row Row) (*catalog.Table, error) {
	leaf, err := routeToAnyPartition(r.parent, row, r.ctx.Catalog.(*catalog.InMemory), r.ctx)
	r.at = leaf
	if err != nil || leaf == nil || leaf.ForeignServerName == "" {
		return nil, err
	}
	return leaf, r.locks.lock(r.ctx, r.parent, leaf)
}

// foreignParts is what the operators for local tables keep for the foreign
// members of their target. It is empty if there are none.
type foreignParts struct {
	tree  *foreignTree
	route *foreignRouter

	// retFrom is the member that the next row for RETURNING is from, for
	// tableoid.
	retFrom *catalog.Table
	// retOldFrom is the partition that this row was moved from, if it was.
	retOldFrom *catalog.Table
	retOf      map[[2]uint32][]optimizer.Expr
}

// begin prepares for moving rows to foreign partitions.
func (p *foreignParts) begin(ctx *Context, plan *optimizer.Update) {
	if plan.Table.PartitionMethod == "" {
		return
	}
	if p.route = newForeignRouter(ctx, plan.Table, "update", plan.Returning, plan.OldNewAt, plan.ViewCheckQual); p.route != nil {
		p.route.opts.PrivilegeCheckRole, p.route.opts.PrivilegeCheckRoleSet = plan.Tree.CheckRole, plan.Tree.CheckRoleSet
	}
}

// reach is called before a row of the local member tbl is changed.
func (p *foreignParts) reach(tbl *catalog.Table) error {
	if p.tree == nil {
		return nil
	}
	p.retFrom = tbl
	if len(tbl.Triggers) > 0 {
		return p.route.flush()
	}
	return nil
}

// end returns how many rows were changed on servers besides those that the
// statement knows of.
func (p *foreignParts) end() (int64, error) {
	if p.tree == nil {
		return 0, nil
	}
	n, err := p.tree.finish()
	if err != nil {
		return 0, err
	}
	moved, err := p.route.finish()
	return n + moved, err
}

// destination returns the foreign partition that a changed row, in the
// parent's coordinates, has to move to.
func (p *foreignParts) destination(row Row) (*catalog.Table, error) {
	if p.route == nil {
		return nil, nil
	}
	leaf, err := p.route.foreignLeafFor(row)
	if err != nil || leaf == nil {
		return nil, err
	}
	return leaf, p.tree.checkRoute(leaf)
}

// returningOf is the RETURNING list for a row of retFrom: the plan has the
// parent for tableoid.
func (p *foreignParts) returningOf(parent *catalog.Table, exprs []optimizer.Expr) []optimizer.Expr {
	if p.retFrom == nil {
		return exprs
	}
	of := [2]uint32{p.retFrom.OID, p.retFrom.OID}
	if p.retOldFrom != nil {
		of[1] = p.retOldFrom.OID
	}
	if of[0] == parent.OID && of[1] == parent.OID {
		return exprs
	}
	out, ok := p.retOf[of]
	if !ok {
		out = optimizer.RetargetTableOid(exprs, parent.OID, of[0], of[1])
		if p.retOf == nil {
			p.retOf = map[[2]uint32][]optimizer.Expr{}
		}
		p.retOf[of] = out
	}
	return out
}

// stored returns what a router calls with a row that a server stored: it checks
// the condition of a view, and calls ret for RETURNING. It is nil if neither is
// needed.
func (p *foreignParts) stored(leaf *catalog.Table, check optimizer.Expr, checkNames []string, returning bool, ret func(row Row, tid storage.ItemPointer, hasTID bool) error) func(Row, Datum) error {
	if check == nil && !returning {
		return nil
	}
	return func(row Row, tid Datum) error {
		if check != nil {
			if err := checkViewCheckOption(p.route.ctx, check, checkNames, row); err != nil {
				return withFailingRow(p.route.ctx, err, p.route.parent.Columns, row)
			}
		}
		if !returning {
			return nil
		}
		var at storage.ItemPointer
		if !tid.IsNull() {
			var err error
			if at, err = ParseTID(tid.Format()); err != nil {
				return err
			}
		}
		p.retFrom = leaf
		return ret(row, at, !tid.IsNull())
	}
}

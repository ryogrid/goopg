package executor

import (
	"math"

	"github.com/goopg/goopg/internal/optimizer"
)

// evalLimitBounds is recompute_limits (nodeLimit.c): the row count, -1 for
// none, and the offset. eval evaluates one of the two expressions; the zero
// value of the expression type E stands for an absent one if eval says NULL.
// ExecLimit calls it for the first row, so the caller keeps err for that.
func evalLimitBounds[E any](limit, offset E, eval func(E) (Datum, error)) (count, skip int64, err error) {
	v, err := eval(offset)
	if err != nil {
		return 0, 0, err
	}
	if !v.IsNull() {
		if v.Kind != KindInt {
			return 0, 0, &ExecError{Code: "42804", Message: "OFFSET must be integer"}
		}
		if v.Int < 0 {
			return 0, 0, &ExecError{Code: "2201X", Message: "OFFSET must not be negative"}
		}
		skip = v.Int
	}
	if v, err = eval(limit); err != nil {
		return 0, 0, err
	}
	if v.IsNull() {
		return -1, skip, nil
	}
	if v.Kind != KindInt {
		return 0, 0, &ExecError{Code: "42804", Message: "LIMIT must be integer"}
	}
	if v.Int < 0 {
		return 0, 0, &ExecError{Code: "2201W", Message: "LIMIT must not be negative"}
	}
	return v.Int, skip, nil
}

// evalLimitExpr evaluates LIMIT or OFFSET, NULL if there is none.
func evalLimitExpr(e optimizer.Expr, ctx *Context) (Datum, error) {
	if e == nil {
		return NullDatum, nil
	}
	return evalExpr(e, nil, ctx)
}

// tuplesNeeded is compute_tuples_needed (nodeLimit.c), -1 if not known.
func tuplesNeeded(count, skip int64, withTies bool) int64 {
	if count < 0 || withTies || count > math.MaxInt64-skip {
		return -1
	}
	return count + skip
}

// setTupleBound is ExecSetTupleBound (execProcnode.c): the reader of op takes
// at most n rows, -1 for no bound. It is called before each Open, since the
// bound can change with a rescan.
func setTupleBound(op Operator, n int64) {
	switch o := op.(type) {
	case *instrumentedOp:
		setTupleBound(o.inner, n)
	case *projectOp:
		setTupleBound(o.child, n)
	case *resultOp:
		if o.child != nil {
			setTupleBound(o.child, n)
		}
	case *sortOp:
		o.bound, o.hasBound = n, n >= 0
	case *incrementalSortOp:
		o.bound, o.hasBound = n, n >= 0
	case *gatherOp:
		o.bound, o.hasBound = n, n >= 0
	case *gatherMergeOp:
		o.bound, o.hasBound = n, n >= 0
	case *setOp:
		if !o.streaming { // Append and MergeAppend are chains of UNION ALL
			n = -1
		}
		setTupleBound(o.left, n)
		setTupleBound(o.right, n)
	case *opNodeOperator:
		setSlabTupleBound(o.tree, o.idx, n)
	}
}

// setSlabTupleBound is setTupleBound for a node of the op tree.
func setSlabTupleBound(tree *opTreeSlab, idx int32, n int64) {
	if idx == noChild {
		return
	}
	switch node := &tree.ops[idx]; node.Kind {
	case OpProject:
		setSlabTupleBound(tree, node.childA, n)
	case OpSort:
		setTupleBound(node.state.(*sortOpState).op, n)
	case OpAdapter:
		setTupleBound(node.state.(*opAdapterState).op, n)
	}
}

// boundReached says that the sort holds enough rows to drop those behind the
// bound: more than twice as many, as in puttuple_common (tuplesort.c), or as
// many as fit into memory. PostgreSQL then keeps a heap of bound rows. Here the
// rows are sorted and cut again whenever as many new ones came in before the
// last of them, which leaves equal rows in the order of the input.
func (o *sortOp) boundReached(full bool) bool {
	if !o.hasBound || int64(len(o.rows)) <= o.bound {
		return false
	}
	extra := o.bound
	if o.topN {
		extra = max(extra, 32)
	}
	return full || int64(len(o.rows))-o.bound > extra
}

// dropBeyondBound sorts the rows and drops those behind the bound. It returns
// the key values of the last row kept and the size of the rows left.
func (o *sortOp) dropBeyondBound() (last []Datum, bytes int64, err error) {
	o.sortChunk(o.rows)
	if o.sortErr != nil {
		return nil, 0, o.sortErr
	}
	o.topN = true
	n := int(o.bound)
	clear(o.rows[n:])
	clear(o.keyvals[n:])
	o.rows, o.keyvals = o.rows[:n], o.keyvals[:n]
	if o.trackCTIDs {
		o.ctids = o.ctids[:n]
	}
	for _, r := range o.rows {
		bytes += estimatedRowBytes(r)
	}
	return o.keyvals[n-1], bytes, nil
}

// openSkippedScans does for a subplan that LIMIT 0 leaves out what every
// execution owes: the privilege checks and locks of its scans, which here are
// part of opening them. An index scan is opened as a sequential one, which
// checks the same and probes nothing.
func openSkippedScans(ctx *Context, n optimizer.Node) error {
	var scan *optimizer.SeqScan
	switch x := n.(type) {
	case nil:
		return nil
	case *optimizer.SeqScan:
		scan = x
	case *optimizer.IndexScan:
		scan = &optimizer.SeqScan{Table: x.Table, PrivilegeCheckRole: x.PrivilegeCheckRole, PrivilegeCheckRoleSet: x.PrivilegeCheckRoleSet}
	case *optimizer.IndexOnlyScan:
		scan = &optimizer.SeqScan{Table: x.Table, PrivilegeCheckRole: x.PrivilegeCheckRole, PrivilegeCheckRoleSet: x.PrivilegeCheckRoleSet}
	case *optimizer.BitmapHeapScan:
		scan = &optimizer.SeqScan{Table: x.Table, PrivilegeCheckRole: x.PrivilegeCheckRole, PrivilegeCheckRoleSet: x.PrivilegeCheckRoleSet}
	case *optimizer.TidScan:
		scan = &optimizer.SeqScan{Table: x.Table, PrivilegeCheckRole: x.PrivilegeCheckRole, PrivilegeCheckRoleSet: x.PrivilegeCheckRoleSet}
	case *optimizer.ForeignScan:
		return openForeignRels(ctx, x)
	}
	if scan != nil {
		if scan.Table == nil {
			return nil
		}
		op, err := Build(scan)
		if err != nil {
			return err
		}
		err = op.Open(ctx)
		if cerr := op.Close(); err == nil {
			err = cerr
		}
		return err
	}
	for _, c := range optimizer.PlanChildren(n) {
		if err := openSkippedScans(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

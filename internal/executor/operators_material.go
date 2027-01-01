package executor

// Materialize — PG's nodeMaterial.c analogue (M0127-P4.3; design
// leftdeep-joins/07 §4).
//
// The operator that makes a subtree *rescannable* without re-executing it. Its
// first pass reads the child once and caches every row it hands upward; a
// Rescan replays that cache from the start. A nested loop can therefore stream
// its outer side one tuple at a time and still walk the whole inner side per
// outer tuple, which is what removes the "drain both sides into two []Row
// before joining anything" shape the executor has had since M0036.
//
// Two properties are copied deliberately from PG:
//
//   - The cache fills LAZILY, exactly as far as the consumer pulled. PG's
//     ExecMaterial keeps `eof_underlying` false until the subplan really ends
//     and, on a rescan that runs past the stored rows, resumes reading the
//     subplan and storing the extra rows. goopg needs the same because a
//     keyless semi/anti join breaks out of its inner scan on the first
//     qualifying row: the next outer row must be able to continue past that
//     point rather than see a truncated inner side.
//   - The resident set answers to `work_mem`. The prefix that fits stays in
//     memory; the remainder goes to one spill file that replays sequentially
//     (`materialBuffer`, below). PG uses a tuplestore for the same reason.
//
// What is NOT here yet: a `planner.Materialize` plan node, its path, and the
// EXPLAIN line. In PG a Material node is visible in EXPLAIN output and is
// placed by cost_rescan when the inner side has no cheap rescan of its own.
// goopg cannot make that placement decision faithfully before doc 04's cost
// currency exists, and emitting the node unconditionally would move EXPLAIN
// text away from PG on every plan where PG declines it. The operator is
// therefore constructed by the executor at the NL inner side for now and the
// plan node is P5.4's (deferral ledger, 2026-08-04 M0127-P4.3).

import (
	"github.com/goopg/goopg/internal/optimizer"
)

// rescannable is implemented by operators that can replay their output from
// the beginning without re-executing their subtree — PG's ExecReScan family.
// A consumer that owns the operator (the NL join owns its Materialize) calls
// Rescan between passes; everything else keeps using the plain Operator
// contract.
type rescannable interface {
	Operator
	// Rescan repositions the operator at the start of its output. It must be
	// valid to call it before the previous pass reached EOF.
	Rescan() error
}

// materialBuffer is a tupleStore with one reader.
type materialBuffer struct {
	tupleStore
	r tupleReader
}

func (b *materialBuffer) reset(ctx *Context) { b.tupleStore.reset(ctx, nil) }

// refill is reset for a buffer that is filled again and again.
func (b *materialBuffer) refill(ctx *Context) {
	if b.ctx == ctx && ctx != nil {
		b.clear()
	} else {
		b.reset(ctx)
	}
}

// rowAt returns the i-th appended row. i must be < count.
func (b *materialBuffer) rowAt(i int) (Row, error) { return b.at(&b.r, i) }

// materializeOp caches its child's output so the subtree can be replayed.
type materializeOp struct {
	child  Operator
	node   optimizer.Node // nil for one that is not in the plan
	ctx    *Context
	schema optimizer.Schema

	buf materialBuffer
	pos int
	// out is the one slot this operator ever returns. A Materialize under a
	// nested loop is stepped N×M times, so allocating a MaterializedSlot per
	// call would put an allocation on the join's innermost loop — the exact
	// cost `concatRows`-per-pair was removed to avoid. It is a PRODUCER slot
	// in the sense operator.go documents: a consumer that retains it across
	// Next must Materialize.
	out MaterializedSlot
	// eofUnderlying mirrors PG's MaterialState field of the same name: once
	// the child has returned EOF the cache is complete and no further pass
	// touches the child again.
	eofUnderlying bool
}

var _ rescannable = (*materializeOp)(nil)

func newMaterializeOp(child Operator) *materializeOp {
	return &materializeOp{child: child}
}

func (o *materializeOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.resetCache(ctx)
	o.pos = 0
	o.eofUnderlying = false
	o.schema = o.child.Schema()
	if err := o.child.Open(ctx); err != nil {
		return err
	}
	// A child whose Schema() only becomes known after Open (subplans built
	// without one) gets a second chance here.
	if len(o.schema) == 0 {
		o.schema = o.child.Schema()
	}
	return nil
}

// openCached prepares the cache over an ALREADY-OPEN child, for a consumer
// that owns its children's lifecycle itself (the NL join opens and closes both
// of joinOp's children). Pair it with releaseCache, never with Close.
func (o *materializeOp) openCached(ctx *Context) {
	o.ctx = ctx
	o.resetCache(ctx)
	o.pos = 0
	o.eofUnderlying = false
	o.schema = o.child.Schema()
}

func (o *materializeOp) resetCache(ctx *Context) {
	if o.node == nil {
		o.buf.reset(ctx)
		return
	}
	o.buf.tupleStore.reset(ctx, ctx.storageStat(o.node, 0))
}

// releaseCache frees the cache and its spill file without closing the child.
func (o *materializeOp) releaseCache() { o.buf.close() }

// cached is the number of rows that a rescan can take from the cache.
func (o *materializeOp) cached() int {
	if o == nil {
		return 0
	}
	return o.buf.count
}

func (o *materializeOp) Schema() optimizer.Schema { return o.schema }

func (o *materializeOp) Next() (TupleSlot, error) {
	if o.pos < o.buf.count {
		row, err := o.buf.rowAt(o.pos)
		if err != nil {
			return nil, err
		}
		o.pos++
		return o.slot(row), nil
	}
	if o.eofUnderlying {
		return nil, EOF
	}
	slot, err := o.child.Next()
	if err == EOF {
		o.eofUnderlying = true
		o.buf.stat.add(0, false)
		return nil, EOF
	}
	if err != nil {
		return nil, err
	}
	// The buffer retains the row across the child's next step, so it has to
	// own its bytes — the same retention boundary drainRowsBounded documents.
	row := slotRow(slot)
	var dup Row
	if rowHasArena(row) {
		dup = cloneRowOwned(row)
	} else {
		dup = make(Row, len(row))
		copy(dup, row)
	}
	if err := o.buf.append(dup); err != nil {
		return nil, err
	}
	o.pos++
	return o.slot(dup), nil
}

// slot re-points the reusable output slot at row.
func (o *materializeOp) slot(row Row) TupleSlot { //nolint:ireturn
	o.out.schema = o.schema
	o.out.row = row
	return &o.out
}

// Rescan repositions at the first cached row. The child is untouched: that is
// the entire point of the operator.
func (o *materializeOp) Rescan() error {
	o.pos = 0
	return nil
}

func (o *materializeOp) Close() error {
	o.buf.close()
	return o.child.Close()
}

// rescanByReexec is the bare-inner rescan strategy (M0146-0010): the nested
// loop's inner when the plan carries NO `*optimizer.Materialize` node —
// `cost_rescan`'s default arm, where re-running the path re-pays startup and
// total, is what the planner costed, so re-execution is what the executor
// does. PG's ExecReScan on a plain scan rewinds it and re-reads; goopg's
// Operator contract has no finer-grained reset than Close+Open, which is the
// same thing for an unparameterised (and therefore deterministic) subtree.
//
// The wrapper owns NOTHING — joinOp owns o.right's lifecycle and closes it;
// the wrapper only borrows. Rescan leaves the op open (Close then Open), so
// the join's single Close at the end still sees a live child.
type rescanByReexec struct {
	op  Operator
	ctx *Context
	// reopen: op rescans itself when it is opened again (rescansItself).
	reopen bool
	// started is set by the first Next since the last Open/Rescan. A Rescan
	// on a never-started inner is a no-op: PG's ExecReScan there only rewinds
	// state, but goopg's Close+Open can rebuild an expensive subtree (a hash
	// join build, an aggregate) wholesale, and skipping the redundant cycle
	// is the same answer at re-exec price zero.
	started bool
}

var _ rescannable = (*rescanByReexec)(nil)

func (r *rescanByReexec) Open(ctx *Context) error { r.ctx = ctx; return nil }
func (r *rescanByReexec) Next() (TupleSlot, error) {
	r.started = true
	return r.op.Next()
}
func (r *rescanByReexec) Schema() optimizer.Schema { return r.op.Schema() }
func (r *rescanByReexec) Close() error             { return nil }
func (r *rescanByReexec) Rescan() error {
	if !r.started {
		return nil
	}
	r.started = false
	if !r.reopen {
		if err := r.op.Close(); err != nil {
			return err
		}
	}
	return r.op.Open(r.ctx)
}

// rescansItself reports whether Open on the open op is its ExecReScan, with
// all that a new scan can keep, such as a remote cursor. A nested loop runs such
// an inner side again; any other keeps its rows in the join (nlBareReexec).
func rescansItself(op Operator) bool {
	switch o := belowFilters(op).(type) {
	case *foreignScanOp:
		return o.plan.Operation == optimizer.ForeignSelect
	case *asyncAppendOp:
		return true
	}
	return false
}

// borrowForeignRows lets the foreign scans of an inner side that rescansItself
// return the same row slice again and again. The nested loop copies the cells of
// the pairs it returns, and the values of a foreign scan are its own.
func borrowForeignRows(op Operator) {
	switch o := belowFilters(op).(type) {
	case *foreignScanOp:
		o.borrowRows = !scanBorrowDisabled
	case *asyncAppendOp:
		for _, m := range o.members {
			borrowForeignRows(m.op)
		}
	}
}

// belowFilters is the operator that op reads its rows from, below filters and
// projections.
func belowFilters(op Operator) Operator {
	for {
		switch o := op.(type) {
		case *instrumentedOp:
			op = o.inner
		case *projectOp:
			op = o.child
		case *filterOp:
			op = o.child
		case *opNodeOperator:
			i := o.idx
			for i != noChild && (o.tree.ops[i].Kind == OpFilter || o.tree.ops[i].Kind == OpProject) {
				i = o.tree.ops[i].childA
			}
			if i == noChild || o.tree.ops[i].Kind != OpAdapter {
				return op
			}
			op = o.tree.ops[i].state.(*opAdapterState).op
		default:
			return op
		}
	}
}

// planMaterializeOp digs the materializeOp a `*optimizer.Materialize` plan
// node produced out of whichever build path ran: buildNode returns it
// directly (possibly under an instrumentedOp for EXPLAIN ANALYZE); the
// op-tree slab path fronts it as an opNodeOperator over an OpAdapter.
func planMaterializeOp(op Operator) *materializeOp {
	switch t := op.(type) {
	case *materializeOp:
		return t
	case *instrumentedOp:
		return planMaterializeOp(t.underlying())
	case *opNodeOperator:
		if t.tree == nil || t.idx < 0 || int(t.idx) >= len(t.tree.ops) {
			return nil
		}
		n := t.tree.ops[t.idx]
		if n.Kind != OpAdapter {
			return nil
		}
		st, ok := n.state.(*opAdapterState)
		if !ok {
			return nil
		}
		return planMaterializeOp(st.op)
	}
	return nil
}

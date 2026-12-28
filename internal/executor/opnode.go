// Package executor opnode.go — Phase C.2 concrete-type Volcano executor.
//
// This file implements the OpNode sum-type infrastructure described in
// docs/design/perf-optimize/03-executor-concrete.md §3–7. The design
// uses concrete state structs behind an `any` field (GC-safe) instead of
// the raw-byte approach sketched in the design doc, so that Phase C.2
// can land before Phase D3 (pointer-free Pin) and Phase C.3 (plan-tree
// mctx). When those phases land, the `any` field can be replaced with
// the raw-bytes layout at the same API boundary.
//
// Migration status (Phase C.2):
//
//	migrated (full concrete dispatch, no interface per row):
//	  OpSeqScan, OpFilter, OpProject, OpLimit
//	adapter (legacy Operator interface, one type-assert per Next call):
//	  all other operator kinds
//
// Phase C.2 changes from C.1:
//   - OpNode children are now int32 slab indices (noChild = -1) instead of
//     *OpNode pointers, eliminating GC-scanned pointers in the hot tree.
//   - opTreeSlab holds the backing []OpNode slice; all nodes are appended
//     during BuildFast and the slab is immutable after BuildFast returns.
//   - opNodeOperator and OpIterator hold *opTreeSlab + int32 index instead
//     of *OpNode.
//   - CopyInto renamed to CopyTo (Phase C.3 will add mctx parameter).
//
// The split means: for query paths that only touch the four migrated
// operators (e.g. SELECT with a predicate and column list), every call
// in the opNext dispatch chain is a switch-arm call with no itab
// lookup. Unmigrated paths incur one type assertion per opNext call (the
// adapter) plus the legacy op.Next() interface cost — identical to the
// pre-Phase-C performance.
package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/optimizer"
)

// ---------------------------------------------------------------------------
// Slot — concrete row-bearing struct (replaces TupleSlot interface in
// the hot path).
//
// Slot implements both TupleSlot and SlotView so it can be passed to
// any existing function that accepts those interfaces, enabling gradual
// migration without changing every call site at once.
// ---------------------------------------------------------------------------

// Slot is a concrete, stack-allocatable row vessel. Phase C callers
// preallocate one Slot per goroutine and reuse it across opNext calls.
// Cells is overwritten each call; consumers that need to retain rows
// past the next opNext call must copy via CopyTo.
//
// HasRow distinguishes two zero-Cells cases:
//   - HasRow=false, Cells=[] → DML nil-row (INSERT/UPDATE/DELETE produced
//     no result row; pass through to sink without evaluating projections).
//   - HasRow=true, Cells=[] → valid row with no columns (e.g. the
//     input row for SELECT 1, which comes from a zero-column Values node).
//
// Operators that receive a DML nil-row must propagate it as-is.
// Operators like projectOp must evaluate targets even when Cells is empty
// (the target expressions may be constants that don't reference input).
type Slot struct {
	schema optimizer.Schema
	Cells  []Datum
	HasRow bool // false == DML nil-row; true == real row (may have 0 cols)
	// M0097-0062: ctid system column forwarded from MaterializedSlot.
	// Set by fillFromTupleSlot when the incoming TupleSlot is a
	// *MaterializedSlot that carries ctid info (seqScanOp path).
	hasCTID   bool
	ctidBlock uint32
	ctidOff   uint16
}

// Reset truncates Cells to zero length, re-using the backing array.
// HasRow is set to false (no row present after reset).
func (s *Slot) Reset() {
	s.Cells = s.Cells[:0]
	s.HasRow = false
}

// CopyTo deep-copies s into dst, making dst independent of s.
// Used by sort, hash-join build, aggregate, and the Run boundary.
func (s *Slot) CopyTo(dst *Slot) {
	dst.schema = s.schema
	if cap(dst.Cells) < len(s.Cells) {
		dst.Cells = make([]Datum, len(s.Cells))
	}
	dst.Cells = dst.Cells[:len(s.Cells)]
	copy(dst.Cells, s.Cells)
	// M0097-0062: propagate ctid so tidscan / tidrangescan predicates work.
	dst.hasCTID = s.hasCTID
	dst.ctidBlock = s.ctidBlock
	dst.ctidOff = s.ctidOff
}

// ----- TupleSlot / SlotView interface implementations ------------------

// Get implements SlotView.
func (s *Slot) Get(col int) Datum { return s.Cells[col] }

// IsNull implements SlotView.
func (s *Slot) IsNull(col int) bool { return s.Cells[col].Kind == KindNull }

// Schema implements TupleSlot.
func (s *Slot) Schema() optimizer.Schema { return s.schema }

// Width implements TupleSlot.
func (s *Slot) Width() int { return len(s.Cells) }

// Row implements TupleSlot — returns a view over Cells (not a copy).
func (s *Slot) Row() Row { return Row(s.Cells) }

// Materialize implements TupleSlot — returns an independent
// MaterializedSlot with a deep copy of Cells.
func (s *Slot) Materialize() *MaterializedSlot {
	ms := &MaterializedSlot{
		schema: s.schema,
		row:    cloneRowOwned(Row(s.Cells)),
	}
	ms.hasCTID = s.hasCTID
	ms.ctidBlock = s.ctidBlock
	ms.ctidOff = s.ctidOff
	return ms
}

// Release implements TupleSlot — no-op for concrete slots.
func (s *Slot) Release() {}

// TID implements TupleSlot. Returns the ctid forwarded from the source
// MaterializedSlot by fillFromTupleSlot (M0097-0062); slots without a
// carried ctid report ok=false.
func (s *Slot) TID() (block uint32, off uint16, ok bool) {
	return s.ctidBlock, s.ctidOff, s.hasCTID
}

// fillFromTupleSlot copies a TupleSlot into s. Used by the
// opAdapterState adapter for non-migrated operators.
// ts==nil sets HasRow=false (DML nil-row signal).
// ts!=nil sets HasRow=true (real row, even when Row() is empty).
func (s *Slot) fillFromTupleSlot(ts TupleSlot) {
	if ts == nil {
		s.Cells = s.Cells[:0]
		s.schema = nil
		s.HasRow = false
		s.hasCTID = false
		return
	}
	// M0126-0003 Stage 0a-live: *VirtualSlot fast path. The generic path
	// calls ts.Row() (which for VirtualSlot is acquireRow + per-column
	// 48-byte Datum copy, pooled row then dropped without releaseRow)
	// followed by a second copy(s.Cells, row). Read columns directly
	// instead — one copy, no pool churn.
	if vs, ok := ts.(*VirtualSlot); ok {
		n := vs.Width()
		if cap(s.Cells) < n {
			s.Cells = make([]Datum, n)
		}
		s.Cells = s.Cells[:n]
		for i := 0; i < n; i++ {
			s.Cells[i] = vs.Get(i)
		}
		s.schema = vs.Schema()
		s.HasRow = true
		s.hasCTID = false
		return
	}
	// R-0 site 6 (04 §9.1, "performance only"), D-03. A *PackedSlot
	// deliberately takes the generic path below, and the decision is written
	// out rather than left implicit because the obvious "optimisation" is
	// wrong twice over. VirtualSlot needs the fast path because its Row() is
	// acquireRow plus a 48-byte Datum copy per column and then drops the
	// pooled row; PackedSlot.Row() deforms into its OWN reused scratch and
	// returns it, so the generic path is already allocation-free and one
	// `copy` beats a per-column Get with a watermark branch. And a
	// VirtualSlot-shaped arm would early-return past the ctid switch below,
	// which is where a PackedSlot's carried tid is read — silently setting
	// hasCTID = false and breaking CTIDExpr / WHERE CURRENT OF.
	row := ts.Row()
	if cap(s.Cells) < len(row) {
		s.Cells = make([]Datum, len(row))
	}
	s.Cells = s.Cells[:len(row)]
	copy(s.Cells, row)
	s.schema = ts.Schema()
	s.HasRow = true
	// propagate ctid so CTIDExpr evaluates correctly through the pipeline.
	switch v := ts.(type) {
	case *MaterializedSlot:
		s.hasCTID = v.hasCTID
		s.ctidBlock = v.ctidBlock
		s.ctidOff = v.ctidOff
	case *Slot:
		s.hasCTID = v.hasCTID
		s.ctidBlock = v.ctidBlock
		s.ctidOff = v.ctidOff
	case *PackedSlot:
		// R-0 site 4 (04 §9.1), D-03. Without this arm a PackedSlot's carried
		// tid falls to `default: hasCTID = false` — silently, and only
		// CTIDExpr and WHERE CURRENT OF would notice (04 §7).
		s.hasCTID = v.hasCTID
		s.ctidBlock = v.ctidBlock
		s.ctidOff = v.ctidOff
	default:
		s.hasCTID = false
	}
}

// ---------------------------------------------------------------------------
// OpKind — discriminant for the OpNode sum-type.
// ---------------------------------------------------------------------------

// OpKind is the discriminant for OpNode.
type OpKind uint8

const (
	OpInvalid OpKind = iota

	// Migrated operators (concrete dispatch, no interface per Next call).
	OpSeqScan
	OpFilter
	OpProject
	OpLimit

	// Phase C.1 follow-up: DML operators (no Operator child — they drive
	// storage directly via extractScan).
	OpUpdate
	OpDelete

	// Phase C.1 follow-up: Sort (uses opNodeOperator bridge for child so
	// the child subtree runs on concrete dispatch while sortOp itself is
	// unchanged).
	OpSort

	// Phase C.1 follow-up: Insert (opNodeOperator bridge for the VALUES
	// child; ON CONFLICT path still uses OpAdapter).
	OpInsert

	// Phase C.1 follow-up: Join (opNodeOperator bridges for left/right
	// children; the joinOp itself is unchanged).
	OpJoin

	// M0128-P2.3: Bitmap scan operators.
	// BitmapIndexScan produces a TIDBitmap; BitmapHeapScan consumes it.
	// BitmapAnd/BitmapOr combine multiple bitmap subtrees.
	OpBitmapIndexScan
	OpBitmapHeapScan
	OpBitmapAnd
	OpBitmapOr

	// Adapter — wraps a legacy Operator interface.
	// All unmigrated operators use this until they are individually
	// promoted to a concrete kind.
	OpAdapter
)

// ---------------------------------------------------------------------------
// opTreeSlab — backing store for an OpNode tree.
// ---------------------------------------------------------------------------

// noChild is the sentinel index meaning "no child in this slot".
const noChild int32 = -1

// opTreeSlab is the backing store for an OpNode tree. All nodes are
// appended during BuildFast; the slab is immutable after BuildFast returns.
// opNodeOperator and OpIterator hold a *opTreeSlab pointer so they always
// see the final slice, even if append relocated the backing array during build.
type opTreeSlab struct {
	ops     []OpNode
	exprs   exprTreeSlab     // expression-tree slab (Phase C.3); immutable after BuildFast
	plans   planTreeSlab     // plan-tree slab (Phase C.3); immutable after BuildFast
	schemas []optimizer.Schema // output-schema pool for OpProject nodes; indexed by schemaIdx
}

// add appends n to the slab and returns its index.
func (tree *opTreeSlab) add(n OpNode) int32 {
	idx := int32(len(tree.ops))
	tree.ops = append(tree.ops, n)
	return idx
}

// ---------------------------------------------------------------------------
// OpNode — the tagged-union operator node.
// ---------------------------------------------------------------------------

// OpNode is the central node type for the Phase C execution engine.
// Each query plan corresponds to a tree of OpNodes stored in an opTreeSlab.
// The tree is built by BuildFast (which populates the slab) and driven by
// RunFast. Children are encoded as int32 indices into the slab; noChild (-1)
// means "no child". This eliminates GC-scanned pointers in the hot tree.
type OpNode struct {
	Kind   OpKind
	childA int32 // index into ops slab; noChild (-1) if none
	childB int32 // index into ops slab; noChild (-1) if none
	state  any   // concrete per-Kind state struct (GC-safe)
}

// ---------------------------------------------------------------------------
// Per-kind state structs for migrated operators.
// ---------------------------------------------------------------------------

// seqScanOp state is the existing *seqScanOp — Phase C.1 reuses the
// struct in-place rather than duplicating its complex heap-scan logic.
// OpSeqScan's seqScanOpNext calls seqScanOp.Next() directly (concrete
// method call, not interface dispatch, because the type-assert produces
// *seqScanOp not Operator).

// filterState is the per-node state for OpFilter.
type filterState struct {
	predIdx int32        // root index into exprs slab (noExpr for nil predicate)
	exprs   exprTreeSlab // set at Open time from the shared opTreeSlab.exprs
	ctx     *Context
	// needsCTID is set at build time when the predicate contains a
	// *optimizer.CTIDExpr: evaluating it against the child's slots reads
	// the sort TID side-channel, so opOpen enables it on the spine below
	// (markSlabSorts) before the child opens. EX3-05 Cut A.
	needsCTID bool
	early     *indexEarlyQual // as filterOp.early
}

// projectState is the per-node state for OpProject.
type projectState struct {
	schemaIdx int32 // index into opTreeSlab.schemas; no GC-traced schema pointer here
	ctx       *Context
	srcSlot   Slot         // temp slot for the child's output
	outCells  []Datum      // persistent output buffer, reused across Next calls
	targExprs []int32      // root indices into exprs slab (one per target), or deadTarget
	exprs     exprTreeSlab // set at Open time from the shared opTreeSlab.exprs
	// needsCTID is set at build time when any target contains a
	// *optimizer.CTIDExpr (`SELECT ctid ... ORDER BY ...`). Same contract
	// as filterState.needsCTID. EX3-05 Cut A.
	needsCTID bool
	// copyComputed is projectOp.copyComputed.
	copyComputed bool
	// ownCells is projectOp.ownCells.
	ownCells bool
	// ownNulls is optimizer.Project.OwnNulls.
	ownNulls bool
}

// deadTarget stands for a target that no reader of the projection needs.
const deadTarget int32 = -2

// limitState is the per-node state for OpLimit.
// WITH TIES support added M0097-0042: when withTies is true, continue emitting
// rows after limitCount is reached as long as their ORDER BY key values equal
// tieKeyVals (saved from the last emitted row).
type limitState struct {
	limitExprIdx   int32   // exprTreeSlab index for LIMIT expr (noExpr = unlimited)
	offsetExprIdx  int32   // exprTreeSlab index for OFFSET expr (noExpr = no offset)
	tieKeyExprIdxs []int32 // exprTreeSlab indices for ORDER BY key exprs (WITH TIES)
	tieKeyVals     Row     // key values of last emitted row (set at limit boundary)
	limitCount     int64   // -1 means unlimited (resolved at Open time)
	offsetCount    int64
	emitted        int64
	skipped        int64
	withTies       bool
	inTiesPhase    bool
	childPlan      optimizer.Node
	childOpen      bool // the child was opened: not with LIMIT 0
	boundErr       error
	ctx            *Context
}

// opAdapterState wraps a legacy Operator for non-migrated operators.
type opAdapterState struct {
	op Operator
}

// updateOpState wraps a concrete *updateOp (no Operator child).
type updateOpState struct {
	op *updateOp
}

// deleteOpState wraps a concrete *deleteOp (no Operator child).
type deleteOpState struct {
	op *deleteOp
}

// sortOpState wraps a *sortOp whose child is an opNodeOperator bridge,
// so the child subtree uses concrete dispatch while sortOp is unchanged.
type sortOpState struct {
	op     *sortOp
	schema optimizer.Schema // pre-computed from *planner.Sort.Output()
}

type insertOpState struct {
	op *insertOp
}

type joinOpState struct {
	op     *joinOp
	schema optimizer.Schema // pre-computed from *planner.Join.Output()
}

// ---------------------------------------------------------------------------
// opNodeOperator — bridges a slab node into the Operator interface.
//
// Used when a legacy operator (sortOp, joinOp, …) needs an Operator child
// but the child is actually an OpNode in a slab. One extra function call per
// child Next() at this boundary; the child subtree still uses concrete
// switch dispatch.
// ---------------------------------------------------------------------------

type opNodeOperator struct {
	tree   *opTreeSlab // shared slab; valid after BuildFast returns
	idx    int32
	schema optimizer.Schema
	dst    Slot
}

func (w *opNodeOperator) Open(ctx *Context) error {
	return opOpen(w.tree, w.idx, ctx)
}

func (w *opNodeOperator) Next() (TupleSlot, error) {
	w.dst.Reset()
	if err := opNext(w.tree, w.idx, &w.dst); err != nil {
		return nil, err
	}
	if !w.dst.HasRow {
		return nil, nil // DML nil-row → propagate as nil TupleSlot
	}
	return &w.dst, nil
}

func (w *opNodeOperator) Close() error           { return opClose(w.tree, w.idx) }
func (w *opNodeOperator) Schema() optimizer.Schema { return w.schema }

// Rescan forwards the rescannable contract into the slab (M0146-0010): a
// nested loop's materialised inner reaches the join as an OpAdapter fronting
// a *materializeOp under the BuildFast path, and the join's Rescan must reach
// it. Same forwarder shape as BindLateralOuter below.
func (w *opNodeOperator) Rescan() error {
	if w.tree != nil && int(w.idx) >= 0 && int(w.idx) < len(w.tree.ops) {
		if s, ok := w.tree.ops[w.idx].state.(*opAdapterState); ok {
			if r, ok := s.op.(rescannable); ok {
				return r.Rescan()
			}
		}
	}
	return fmt.Errorf("opNodeOperator: slab node %d (%v) is not rescannable", w.idx, w.tree.ops[w.idx].Kind)
}

// BindLateralOuter forwards the lateral outer-row binding to the wrapped
// underlying operator when this opNodeOperator fronts a FROM-clause SRF
// (e.g. verify_heapam / pg_get_publication_tables) that implements
// lateralBindable. The BuildFast (OpNode) path — the server's simple-protocol
// execution path — wraps a Join's children in opNodeOperator, so without this
// forwarder joinOp.openLateral's `right.(lateralBindable)` fast-path would
// never fire and a correlated SRF argument (e.g. verify_heapam(relation :=
// c.oid) in the comma-join pg_amcheck emits) would evaluate against a nil
// outer slot ("column ref oid/0 on nil slot"). The SRF leaf is built via the
// default OpAdapter case, so the underlying op lives in an *opAdapterState.
// M0110-0003 gap #6.
func (w *opNodeOperator) BindLateralOuter(slot SlotView) {
	if w.tree == nil || int(w.idx) < 0 || int(w.idx) >= len(w.tree.ops) {
		return
	}
	if s, ok := w.tree.ops[w.idx].state.(*opAdapterState); ok {
		if b, ok := s.op.(lateralBindable); ok {
			b.BindLateralOuter(slot)
		}
	}
}

// ---------------------------------------------------------------------------
// OpIterator — wraps an opTreeSlab as an Operator for backward-compatible wiring.
//
// OpIterator implements both Operator and RowCounter so it can replace
// executor.Build in the server dispatch loop without changing the loop's
// interface. BuildFastIterator is the drop-in replacement for Build.
// ---------------------------------------------------------------------------

// OpIterator wraps an opTreeSlab as an Operator so the server dispatch
// loop can use concrete Phase C execution without structural changes.
type OpIterator struct {
	tree    *opTreeSlab
	rootIdx int32
	plan    optimizer.Node
	dst     Slot
	ctx     *Context
	// trig is the statement's AFTER trigger query level (M0146-0076).
	trig stmtAfterTriggers
	// held are the statement's tables.
	held HeldTables
	// readSets is the plan's index-scan read sets, computed on the first
	// Open (M0122-0012 C34); prevReadSets is the Context's value it
	// replaced, restored at Close so a nested statement leaves its caller's
	// sets in place.
	readSets     indexReadSets
	storedReads  storedReads
	readSetsDone bool
	prevReadSets indexReadSets
	prevStored   storedReads
}

// BuildFastIterator builds an OpNode tree via BuildFast and wraps it in an
// OpIterator. It is the drop-in replacement for executor.Build in dispatch.
func BuildFastIterator(plan optimizer.Node) (*OpIterator, error) {
	tree, rootIdx, err := BuildFast(plan)
	if err != nil {
		return nil, err
	}
	return &OpIterator{tree: tree, rootIdx: rootIdx, plan: plan}, nil
}

// Open implements Operator.
func (it *OpIterator) Open(ctx *Context) error {
	it.ctx = ctx
	if !it.readSetsDone {
		it.readSets, it.storedReads, it.readSetsDone = computeIndexReadSets(it.plan), computeStoredReads(it.plan), true
	}
	it.prevReadSets, ctx.indexReadSets = ctx.indexReadSets, it.readSets
	it.prevStored, ctx.storedReads = ctx.storedReads, it.storedReads
	it.trig = stmtAfterTriggers{}
	if it.held.session == nil {
		it.held = ctx.HoldTables()
	}
	saved := it.trig.swapIn(ctx)
	err := opOpen(it.tree, it.rootIdx, ctx)
	it.trig.noteErr(ctx, err)
	it.trig.swapOut(ctx, saved)
	return err
}

// Next implements Operator. Returns nil TupleSlot for DML nil-rows (preserving
// the legacy nil-slot convention that the dispatch loop checks with schema==nil).
func (it *OpIterator) Next() (TupleSlot, error) {
	it.dst.Reset()
	saved := it.trig.swapIn(it.ctx)
	err := opNext(it.tree, it.rootIdx, &it.dst)
	it.trig.noteErr(it.ctx, err)
	it.trig.swapOut(it.ctx, saved)
	if err != nil {
		return nil, err
	}
	if !it.dst.HasRow {
		return nil, nil
	}
	return &it.dst, nil
}

// Close implements Operator.
func (it *OpIterator) Close() error {
	defer it.held.Release()
	if it.ctx != nil {
		it.ctx.indexReadSets, it.ctx.storedReads = it.prevReadSets, it.prevStored
	}
	saved := it.trig.swapIn(it.ctx)
	defer it.trig.swapOut(it.ctx, saved)
	return it.trig.ended(it.trig.finish(it.ctx, opClose(it.tree, it.rootIdx)), nil)
}

// Schema implements Operator. For read plans, returns plan.Output(). For DML
// operators still in the adapter, delegates to the adapter's Schema() after
// Open (e.g. CALL with dynamic OUT-param schema). For migrated DML (OpUpdate,
// OpDelete), returns plan.Output() which carries the RETURNING schema or nil.
func (it *OpIterator) Schema() optimizer.Schema {
	if s := it.plan.Output(); s != nil {
		return s
	}
	if it.tree != nil && it.tree.ops[it.rootIdx].Kind == OpAdapter {
		return it.tree.ops[it.rootIdx].state.(*opAdapterState).op.Schema()
	}
	return nil
}

// RowsAffected implements RowCounter for DML operators.
// DDLProcessed forwards the root DDL operator's DDLProcessedReporter through
// the slab/tree wrapper (the postmaster's simple- and extended-query paths hold
// an *OpIterator, never the bare ddlOp) — the sibling of RowsAffected's
// OpAdapter arm.
func (it *OpIterator) DDLProcessed() (int64, bool) {
	if it.tree == nil {
		return 0, false
	}
	n := &it.tree.ops[it.rootIdx]
	if n.Kind != OpAdapter {
		return 0, false
	}
	if r, ok := n.state.(*opAdapterState).op.(DDLProcessedReporter); ok {
		return r.DDLProcessed()
	}
	return 0, false
}

func (it *OpIterator) RowsAffected() int64 {
	if it.tree == nil {
		return 0
	}
	n := &it.tree.ops[it.rootIdx]
	switch n.Kind {
	case OpUpdate:
		return n.state.(*updateOpState).op.RowsAffected()
	case OpDelete:
		return n.state.(*deleteOpState).op.RowsAffected()
	case OpInsert:
		return n.state.(*insertOpState).op.RowsAffected()
	case OpSort:
		// sortOp is a pass-through; rows-affected comes from its underlying child.
		// Sorts appear over DML in rare cases (RETURNING … ORDER BY); the child
		// RowCounter is not accessible here, so return 0 (correct for SELECT-sort).
		return 0
	case OpAdapter:
		if rc, ok := n.state.(*opAdapterState).op.(RowCounter); ok {
			return rc.RowsAffected()
		}
	}
	return 0
}

// markSlabSorts enables the TID side-channel (sortOp.wantCTIDs) on every
// OpSort kernel on the single-child spine below ops[idx], descending through
// the slab-native pass-throughs (OpProject/OpFilter/OpLimit) and through an
// OpSort's opNodeOperator bridge into its child subtree (child indices are
// built before their parents, so the descent strictly decreases and always
// terminates). An OpAdapter subtree is handed to markSortWantCTIDs. It stops
// at any other kind: joins and scans either consume slots row-wise or rebuild
// them, so a sort below one has no live consumer. Slab twin of markSortWantCTIDs. EX3-05 Cut A.
func markSlabSorts(tree *opTreeSlab, idx int32) {
	for idx != noChild {
		if tree == nil || int(idx) < 0 || int(idx) >= len(tree.ops) {
			return
		}
		n := &tree.ops[idx]
		switch n.Kind {
		case OpSort:
			s, ok := n.state.(*sortOpState)
			if !ok || s.op == nil {
				return
			}
			s.op.wantCTIDs = true
			// Descend through the bridge into the sort's child subtree
			// (covers Sort-above-Sort; the common single-sort shape
			// simply finds a non-sort child below and stops).
			if w, ok := s.op.child.(*opNodeOperator); ok && w.tree != nil {
				markSlabSorts(w.tree, w.idx)
			}
			return
		case OpProject, OpFilter, OpLimit:
			idx = n.childA
		case OpAdapter:
			// The consumer above reads this adapter's tids (fillFromTupleSlot
			// carries them), so hand the legacy subtree to the legacy marker —
			// a Gather or Gather Merge has no consumer of its own inside it
			// (M0146-0051).
			if a, ok := n.state.(*opAdapterState); ok && a.op != nil {
				markSortWantCTIDs(a.op)
			}
			return
		default:
			return
		}
	}
}

// ---------------------------------------------------------------------------
// opOpen — recursive tree-open. Called once before the first opNext.
// ---------------------------------------------------------------------------

// opOpen opens the op-tree node at ops[idx]. ctx is the execution context
// for the statement; all operators in the tree receive it.
// exprs is the shared expression-tree slab; filter and project nodes
// store it at Open time so filterOpNext / projectOpNext can call evalFastExpr.
func opOpen(tree *opTreeSlab, idx int32, ctx *Context) error {
	if idx == noChild {
		return nil
	}
	n := &tree.ops[idx]
	switch n.Kind {
	case OpSeqScan:
		op := n.state.(*seqScanOp)
		return op.Open(ctx)

	case OpFilter:
		s := n.state.(*filterState)
		s.ctx = ctx
		s.exprs = tree.exprs // wire in the shared slab for evalFastExpr
		// EX3-05 Cut A: a ctid predicate above a sort reads the sort's TID
		// side-channel — enable it before the child drains (legacy twin:
		// filterOp.Open → markSortWantCTIDs).
		if s.needsCTID {
			markSlabSorts(tree, n.childA)
		}
		return opOpen(tree, n.childA, ctx)

	case OpProject:
		s := n.state.(*projectState)
		s.ctx = ctx
		s.exprs = tree.exprs // wire in the shared slab for evalFastExpr
		// EX3-05 Cut A: same contract as OpFilter (`SELECT ctid ... ORDER
		// BY ...`; legacy twin: projectOp.Open → markSortWantCTIDs).
		if s.needsCTID {
			markSlabSorts(tree, n.childA)
		}
		ntargets := len(s.targExprs)
		if ntargets > 0 {
			if cap(s.outCells) < ntargets {
				s.outCells = make([]Datum, ntargets)
			}
			s.outCells = s.outCells[:ntargets]
		}
		return opOpen(tree, n.childA, ctx)

	case OpLimit:
		s := n.state.(*limitState)
		s.emitted = 0
		s.skipped = 0
		s.limitCount = -1
		s.offsetCount = 0
		s.inTiesPhase = false
		s.tieKeyVals = nil
		s.ctx = ctx
		s.limitCount, s.offsetCount, s.boundErr = evalLimitBounds(s.limitExprIdx, s.offsetExprIdx,
			func(idx int32) (Datum, error) {
				if idx == noExpr {
					return NullDatum, nil
				}
				return evalFastExpr(tree.exprs, idx, nil, ctx)
			})
		if s.boundErr != nil {
			s.childOpen = false
			return nil
		}
		s.childOpen = s.limitCount != 0
		if !s.childOpen {
			return openSkippedScans(ctx, s.childPlan) // LIMIT_EMPTY
		}
		setSlabTupleBound(tree, n.childA, tuplesNeeded(s.limitCount, s.offsetCount, s.withTies))
		return opOpen(tree, n.childA, ctx)

	case OpUpdate:
		s := n.state.(*updateOpState)
		return s.op.Open(ctx)

	case OpDelete:
		s := n.state.(*deleteOpState)
		return s.op.Open(ctx)

	case OpSort:
		s := n.state.(*sortOpState)
		return s.op.Open(ctx)

	case OpInsert:
		s := n.state.(*insertOpState)
		return s.op.Open(ctx)

	case OpJoin:
		s := n.state.(*joinOpState)
		return s.op.Open(ctx)

	case OpAdapter:
		s := n.state.(*opAdapterState)
		return s.op.Open(ctx)

	default:
		return &ExecError{Code: "XX000",
			Message: "opOpen: unknown OpKind"}
	}
}

// ---------------------------------------------------------------------------
// opClose — recursive tree-close. Called after iteration ends.
// ---------------------------------------------------------------------------

// opClose closes the op-tree node at ops[idx], releasing resources.
// Returns the first error encountered but continues closing remaining
// nodes.
func opClose(tree *opTreeSlab, idx int32) error {
	if idx == noChild {
		return nil
	}
	n := &tree.ops[idx]
	switch n.Kind {
	case OpSeqScan:
		op := n.state.(*seqScanOp)
		return op.Close()

	case OpFilter:
		return opClose(tree, n.childA)

	case OpProject:
		s := n.state.(*projectState)
		s.outCells = nil
		s.srcSlot.Reset()
		return opClose(tree, n.childA)

	case OpLimit:
		s := n.state.(*limitState)
		if !s.childOpen {
			return nil
		}
		s.childOpen = false
		return opClose(tree, n.childA)

	case OpUpdate:
		s := n.state.(*updateOpState)
		return s.op.Close()

	case OpDelete:
		s := n.state.(*deleteOpState)
		return s.op.Close()

	case OpSort:
		s := n.state.(*sortOpState)
		return s.op.Close()

	case OpInsert:
		s := n.state.(*insertOpState)
		return s.op.Close()

	case OpJoin:
		s := n.state.(*joinOpState)
		return s.op.Close()

	case OpAdapter:
		s := n.state.(*opAdapterState)
		return s.op.Close()

	default:
		return &ExecError{Code: "XX000",
			Message: "opClose: unknown OpKind"}
	}
}

// ---------------------------------------------------------------------------
// opNext — the single hot-path entry point.
// ---------------------------------------------------------------------------

// opNext advances the op-tree one row. On success the row data is in
// dst.Cells and dst.schema. Returns EOF when exhausted. Returns
// (nil, nil) from the legacy interface is represented as a zero-length
// dst.Cells with a nil error (callers should check len(dst.Cells)==0).
//
// dst is reused across calls; consumers that need to retain the row
// past the next opNext call must copy via dst.CopyTo.
func opNext(tree *opTreeSlab, idx int32, dst *Slot) error {
	if idx == noChild {
		return EOF
	}
	n := &tree.ops[idx]
	switch n.Kind {
	case OpSeqScan:
		return seqScanOpNext(n, dst)
	case OpFilter:
		return filterOpNext(tree, n, dst)
	case OpProject:
		return projectOpNext(tree, n, dst)
	case OpLimit:
		return limitOpNext(tree, n, dst)
	case OpUpdate:
		return updateOpKernelNext(n, dst)
	case OpDelete:
		return deleteOpKernelNext(n, dst)
	case OpSort:
		return sortOpKernelNext(n, dst)
	case OpInsert:
		return insertOpKernelNext(n, dst)
	case OpJoin:
		return joinOpKernelNext(n, dst)
	case OpAdapter:
		return adapterOpNext(n, dst)
	default:
		return &ExecError{Code: "XX000",
			Message: "opNext: unknown OpKind"}
	}
}

// ---------------------------------------------------------------------------
// Per-kind opNext kernels.
// ---------------------------------------------------------------------------

// seqScanOpNext drives the existing *seqScanOp.Next method. The call
// is a DIRECT method call (not interface dispatch) because the
// type assertion yields *seqScanOp, not Operator. The returned
// TupleSlot is materialised into dst.
func seqScanOpNext(n *OpNode, dst *Slot) error {
	op := n.state.(*seqScanOp) // direct concrete call below — NOT interface dispatch
	slot, err := op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot) // nil slot → HasRow=false; real slot → HasRow=true
	return nil
}

// filterOpNext applies the predicate and passes matching rows from
// childA into dst. Mirrors filterOp.Next() but calls opNext on the
// child (switch dispatch) instead of child.Next() (interface dispatch).
func filterOpNext(tree *opTreeSlab, n *OpNode, dst *Slot) error {
	s := n.state.(*filterState)
	rejected := 0
	for {
		// Cancellation check every 4096 rejected rows (M0062-followup).
		if rejected&0xFFF == 0 && s.ctx != nil && s.ctx.Ctx != nil {
			if err := s.ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		if err := opNext(tree, n.childA, dst); err != nil {
			return err
		}
		// DML / utility ops surface nil-row (HasRow=false).
		// Pass them through without evaluating the predicate.
		if !dst.HasRow {
			return nil
		}
		if s.early != nil && s.early.judged {
			return nil
		}
		v, err := evalFastExpr(s.exprs, s.predIdx, dst, s.ctx)
		if err != nil {
			return err
		}
		if !v.IsNull() && v.Kind == KindBool && v.BoolValue() {
			return nil // predicate passed; dst is already filled
		}
		rejected++
	}
}

// projectOpNext evaluates the target-list expressions against the
// child's output and writes the projected columns into dst.
// Mirrors projectOp.Next() but uses opNext for the child call.
func projectOpNext(tree *opTreeSlab, n *OpNode, dst *Slot) error {
	s := n.state.(*projectState)
	s.srcSlot.Reset()
	if err := opNext(tree, n.childA, &s.srcSlot); err != nil {
		return err
	}
	// DML / utility ops surface nil-row (HasRow=false).
	// Propagate without evaluating target-list expressions.
	if !s.srcSlot.HasRow {
		dst.Reset()
		return nil
	}
	ntargets := len(s.targExprs)
	if cap(s.outCells) < ntargets {
		s.outCells = make([]Datum, ntargets)
	}
	s.outCells = s.outCells[:ntargets]
	for i, predIdx := range s.targExprs {
		if predIdx == deadTarget {
			s.outCells[i] = NullDatum
			if seqScanDeformPoison {
				s.outCells[i] = deformPoisonDatum()
			}
			continue
		}
		// evalFastExpr would return the Datum in memory for every column. An
		// index out of range is left to it.
		if predIdx != noExpr && !s.ownNulls && !seqScanDeformPoison {
			if c := s.exprs[predIdx].column(); c >= 0 && c < len(s.srcSlot.Cells) {
				s.outCells[i] = s.srcSlot.Cells[c]
				if s.ownCells {
					s.outCells[i] = ownComputedValue(s.outCells[i])
				}
				continue
			}
		}
		v, err := evalFastExpr(s.exprs, predIdx, &s.srcSlot, s.ctx)
		if err != nil {
			return err
		}
		if s.ownCells || s.copyComputed && s.exprs[predIdx].Kind != ExprColumnRef {
			v = ownComputedValue(v)
		}
		if s.ownNulls && v.IsNullExtended() {
			v = NullDatum
		}
		s.outCells[i] = v
	}
	dst.Cells = s.outCells
	dst.schema = tree.schemas[s.schemaIdx] // pool lookup — no GC-traced pointer in projectState
	dst.HasRow = true                      // always a real row when we reach here
	// M0134-0074: propagate the ctid side-channel from the source slot so
	// CTIDExpr evaluation and cursor TID capture survive projection. Mirrors
	// the interpreted projectOp.Next() propagation (operators.go:366-378);
	// without this the fast path silently drops hasCTID (a sibling twin gap).
	dst.hasCTID = s.srcSlot.hasCTID
	dst.ctidBlock = s.srcSlot.ctidBlock
	dst.ctidOff = s.srcSlot.ctidOff
	return nil
}

// limitOpNext enforces LIMIT / OFFSET by skipping and counting rows
// from childA. Mirrors limitOp.Next() but uses opNext for the child.
// WITH TIES support added M0097-0042.
func limitOpNext(tree *opTreeSlab, n *OpNode, dst *Slot) error {
	s := n.state.(*limitState)
	if s.boundErr != nil {
		return s.boundErr
	}
	if !s.childOpen {
		return EOF
	}
	for s.skipped < s.offsetCount {
		if err := opNext(tree, n.childA, dst); err != nil {
			return err
		}
		s.skipped++
	}
	if s.limitCount >= 0 && s.emitted >= s.limitCount {
		if !s.withTies {
			return EOF
		}
		// WITH TIES: continue while ORDER BY key values equal those of
		// the last emitted row (saved in tieKeyVals). M0097-0042.
		//
		// No boundary row means no ties to keep: `FETCH FIRST 0 ROWS WITH
		// TIES` never emitted one, so tieKeyVals is still nil and the
		// comparison below would index an empty Row. PG returns zero rows for
		// a zero count (nodeLimit.c never enters the tie window)
		// (review/260831-2 EO2-5).
		if len(s.tieKeyVals) != len(s.tieKeyExprIdxs) {
			return EOF
		}
		if err := opNext(tree, n.childA, dst); err != nil {
			return err
		}
		// Evaluate ORDER BY key exprs on the new row and compare to tieKeyVals.
		for i, idx := range s.tieKeyExprIdxs {
			v, err := evalFastExpr(tree.exprs, idx, dst, s.ctx)
			if err != nil {
				return err
			}
			if datumKey(v) != datumKey(s.tieKeyVals[i]) {
				return EOF
			}
		}
		return nil
	}
	if err := opNext(tree, n.childA, dst); err != nil {
		return err
	}
	s.emitted++
	// Save ORDER BY key values of this row for WITH TIES comparison. M0097-0042.
	if s.withTies && s.limitCount >= 0 && s.emitted == s.limitCount {
		s.tieKeyVals = make(Row, len(s.tieKeyExprIdxs))
		for i, idx := range s.tieKeyExprIdxs {
			v, err := evalFastExpr(tree.exprs, idx, dst, s.ctx)
			if err != nil {
				return err
			}
			s.tieKeyVals[i] = ownComputedValue(v)
		}
	}
	return nil
}

// adapterOpNext drives a legacy Operator.Next() call and materialises
// the result into dst. One type assertion per call (cheap O(1) op),
// then a direct method call on the concrete Operator implementation.
// slot==nil → dst.HasRow=false (DML nil-row); slot!=nil → dst.HasRow=true.
func adapterOpNext(n *OpNode, dst *Slot) error {
	s := n.state.(*opAdapterState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot) // nil slot → HasRow=false; real slot → HasRow=true
	return nil
}

// updateOpKernelNext drives a concrete *updateOp directly (no interface dispatch).
// updateOp has no Operator child — it drives storage via extractScan internally.
func updateOpKernelNext(n *OpNode, dst *Slot) error {
	s := n.state.(*updateOpState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot)
	return nil
}

// deleteOpKernelNext drives a concrete *deleteOp directly (no interface dispatch).
func deleteOpKernelNext(n *OpNode, dst *Slot) error {
	s := n.state.(*deleteOpState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot)
	return nil
}

// sortOpKernelNext drives a concrete *sortOp directly. sortOp.Open() already
// collected and sorted all rows from its child (an opNodeOperator bridging the
// child OpNode, so the child ran on concrete dispatch). sortOp.Next() returns
// pre-sorted rows without calling child.Next() again.
func sortOpKernelNext(n *OpNode, dst *Slot) error {
	s := n.state.(*sortOpState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot)
	return nil
}

func insertOpKernelNext(n *OpNode, dst *Slot) error {
	s := n.state.(*insertOpState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot)
	return nil
}

func joinOpKernelNext(n *OpNode, dst *Slot) error {
	s := n.state.(*joinOpState)
	slot, err := s.op.Next()
	if err != nil {
		return err
	}
	dst.fillFromTupleSlot(slot)
	return nil
}

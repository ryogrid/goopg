package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// scanBorrowDisabled forces the per-tuple clone everywhere. Tests set it to
// compare a borrowing plan's results with the cloning path's.
var scanBorrowDisabled = false

// aggregateBorrowsScanRows reports whether agg provably keeps nothing of an
// input row past the row's own transition step, so a seq scan below it may
// hand up its reused row instead of a per-tuple clone (M0145-0008u).
//
// The seq scan's clone detaches the row slice (reused for the next tuple) and
// its arena-backed datums (the per-page arena resets at the next page). An
// aggregate is safe when every value it retains is detached by the aggregate
// itself or freshly computed:
//   - group keys: MaterializeArena'd at group creation (aggregateOp.Open);
//   - count / sum / avg: counters or freshly computed sums (numericAdd
//     always builds a new value), and so are the sums of a variance;
//   - min / max and passthrough columns: MaterializeArena'd when stored.
//
// Everything else is refused, because it can keep an input value as is: user
// aggregates (an sfunc may return its argument as the state), DISTINCT
// (seen-sets), ordered and ordered-set aggregates (collected rows), and the
// sorted strategy (the current group's key spans rows). A Finalize node reads
// a Gather, never a scan.
func aggregateBorrowsScanRows(agg *optimizer.Aggregate) bool {
	if scanBorrowDisabled || agg == nil || agg.Mode == optimizer.AggModeFinal || agg.Strategy == optimizer.AggStrategySorted {
		return false
	}
	return aggsKeepNoRow(agg)
}

func aggsKeepNoRow(agg *optimizer.Aggregate) bool {
	for i := range agg.Aggs {
		a := &agg.Aggs[i]
		if a.UserAgg != nil || a.Distinct || a.WithinGroup || len(a.OrderBy) > 0 || len(a.WithinGroupOrderBy) > 0 {
			return false
		}
		switch strings.ToLower(a.Name) {
		case "count", "sum", "avg", "min", "max":
		default:
			if !isVarianceAgg(a.Name) {
				return false
			}
		}
	}
	return true
}

func isVarianceAgg(name string) bool {
	switch strings.ToLower(name) {
	case "var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev":
		return true
	}
	return false
}

// aggregateBorrowsGatherRows reports whether agg reads each input row before
// pulling the next and keeps nothing of the row slice, so a Gather Merge
// directly below it may hand up a reused scratch row (gatherMergeOp.borrowOut,
// M0122-0012 slice 88). It is aggregateBorrowsScanRows without the two
// exclusions that exist for the seq scan's per-page arena: a Gather Merge
// row's values are detached already (every participant MaterializeArenas
// each cell it ships), so a passthrough column or the sorted strategy's
// group key keeping an input value as is keeps an owned value. What it still
// refuses keeps rows (ordered and ordered-set aggregates, DISTINCT) or may
// keep an argument in a state it later mutates (user aggregates), and a
// Finalize node combines partial states.
func aggregateBorrowsGatherRows(agg *optimizer.Aggregate) bool {
	if scanBorrowDisabled || agg == nil || agg.Mode == optimizer.AggModeFinal {
		return false
	}
	return aggsKeepNoRow(agg)
}

// markGatherMergeBorrow sets borrowOut on a Gather Merge that is op itself, and
// does the same for a foreign scan or a Merge Append, which can have a projection.
func markGatherMergeBorrow(op Operator) {
	if io, ok := op.(*instrumentedOp); ok {
		op = io.inner
	}
	switch o := op.(type) {
	case *gatherMergeOp:
		o.borrowOut = true
	case *foreignScanOp: // its values are its own, too
		o.borrowRows = true
	case *projectOp:
		if givesOwnValues(o.child) {
			markGatherMergeBorrow(o.child)
		}
	case *setOp:
		if o.mergesAll() && !scanBorrowDisabled {
			o.mergeBorrow = max(o.mergeBorrow, mergeBorrowsRows)
			markGatherMergeBorrow(o.left)
			markGatherMergeBorrow(o.right)
		}
	}
}

// BorrowRows lets the scans under op, which is not open yet, return rows that are
// valid only until the next one. The caller has to copy what it keeps
// (TupleSlot.Materialize).
func BorrowRows(op Operator) {
	if it, ok := op.(*OpIterator); ok {
		op = it.tree.borrowBelow(it.rootIdx)
	}
	markScanBorrowChain(op)
}

// givesOwnValues tells whether op is a foreign scan or a Merge Append.
func givesOwnValues(op Operator) bool {
	if io, ok := op.(*instrumentedOp); ok {
		op = io.inner
	}
	if s, ok := op.(*setOp); ok {
		return s.mergesAll()
	}
	_, ok := op.(*foreignScanOp)
	return ok
}

// markScanBorrowChain hands the seq scan at the bottom of op the borrow
// (M0145-0008u) when every operator between it and a borrowing aggregate
// passes each row up before pulling the next and keeps nothing of it — PG's
// slot discipline, where a scan slot's values stay valid until the next fetch
// and a node that keeps a tuple copies it (ExecMaterializeSlot).
//
// Two operators pass rows through that way:
//   - a Project evaluates its targets into its own reused row (projectOp.Next)
//     and returns before pulling again;
//   - a non-lateral hash join of any type reads its probe side one row at a
//     time. It holds only the prefetched first row (while it builds, with the
//     probe child not advanced) and the current row (while it emits that row's
//     matches or its null-extended self); a row a spilling batch defers is
//     deep-copied (spill.go). Its build side is kept in the hash table and
//     never borrows, and the RIGHT / FULL / RIGHT ANTI sweep after the last
//     probe row emits build rows only (PG's HJ_FILL_INNER_TUPLES).
//
// A parameterised nested loop (NestedLoopIndexJoin) passes its outer rows
// through the same way. Anything else stops the descent, a Filter included.
// A Gather ends it too, after marking its leader tree (see
// gatherOp.borrowLeader).
//
// Besides a borrowing aggregate, two roots start a descent: a hash join's
// build side (joinBorrowBuildChild) and a Gather worker's tree
// (gatherOp.runWorker), each of which copies every row it keeps. TPC-H Q17's lineitem probe, Aggregate → Hash Join → Project → Seq
// Scan, cloned all 6M rows because the borrow reached only a scan directly
// under the aggregate; TPC-H Q13's orders probe under a Hash Right Join
// cloned its 1.5M rows because the descent stopped at the RIGHT join.
func markScanBorrowChain(op Operator) {
	if scanBorrowDisabled {
		return
	}
	for op != nil {
		if io, ok := op.(*instrumentedOp); ok {
			op = io.inner
			continue
		}
		switch o := op.(type) {
		case *seqScanOp:
			o.borrowRows = true
			return
		case *bitmapHeapScanOp:
			// Same contract as the seq scan: a reused scanRow whose
			// arena-backed values live until the per-page arena resets in
			// a later Next(). TPC-H Q17's SubPlan, Aggregate(avg) over a
			// Bitmap Heap Scan on lineitem, cloned every fetched row
			// (M0122-0012 C21).
			o.borrowRows = true
			return
		case *foreignScanOp:
			// Only the row is reused, its values are memory of their own.
			o.borrowRows = true
			return
		case *projectOp:
			o.copyComputed, o.ownCells = true, false
			op = o.child
		case *opNodeOperator:
			op = o.tree.borrowBelow(o.idx)
		case *joinOp:
			if o.plan != nil && o.plan.Algo == optimizer.JoinAlgoNestedLoop {
				// The streaming nested loops (join_nl_stream.go, and
				// join_lateral_stream.go for a parameterised inner) pull
				// the next outer row only once the inner side is done with
				// the current one, and keep nothing of it afterwards. The
				// inner side is re-scanned (or, for LATERAL, re-opened) per
				// outer row; what it caches is keyed by formatted strings
				// (Memoize, the sublink caches) or reset per outer row (the
				// lateral CTE cache). PG's NestLoop holds the outer slot
				// across the inner rescans the same way. TPC-H Q3's orders
				// probe sits under one.
				//
				// The loop's own output passes up the same chain, so it is
				// borrowed too: the joined pair is emitted from the reused
				// buffer, not cloned per row (M0122-0012 slice 37).
				//
				// A LATERAL inner side that computes something from the outer
				// row is different: substr() of a borrowed value points into
				// the scan's page without an ArenaID, and whoever keeps the
				// joined row cannot see that. The loop then has its own copy
				// of the outer row.
				o.nlOuterBorrowed = !o.plan.Lateral || onlyScansTables(o.plan.Right)
				o.nlEmitBorrowed = true
				op = o.left
				continue
			}
			o.replayBorrowed = true
			op = joinBorrowProbeChild(o)
		case *nestedLoopIndexJoinOp:
			// The parameterised nested loop copies only the outer row's
			// slice (currentOuter) and pulls the next outer row only after
			// the inner probe is exhausted, so the outer scan's values stay
			// valid for every match it emits — PG's NestLoop holds the outer
			// slot across the inner rescans the same way. Its inner keeps
			// nothing of the outer row: the index probe reads the bound
			// slot at Rescan, and Memoize keys its cache by a formatted
			// string. TPC-H Q3's orders probe sits under one.
			op = o.outer
		case *gatherOp:
			// The leader's own rows pass straight up (gatherOp.Next); worker
			// rows are copied before they are queued either way.
			o.borrowLeader = true
			return
		case *setOp:
			// A streaming UNION ALL (Append / Parallel Append, nextStreaming)
			// returns each child slot as it is and keeps nothing between
			// calls — it drains one branch, then the other — so both branches
			// pass the borrow on (M0122-0012 slice 51; TPC-DS Q71's Parallel
			// Append over three Parallel Hash Joins cloned every probe row).
			// A Merge Append (nextMerge) holds each side's front row, but asks
			// that side again only when the row is used up. The other set
			// operations buffer, so they stop the walk.
			if o.mergesAll() {
				o.mergeBorrow = mergeBorrowsCells
			}
			if o.streaming {
				markScanBorrowChain(o.left)
				markScanBorrowChain(o.right)
			}
			return
		case *asyncAppendOp:
			for _, m := range o.members {
				markScanBorrowChain(m.op) // a member is asked again only when its row is used up
			}
			return
		default:
			return
		}
	}
}

// readsJoinCells reports whether the rows of n can have cells of a join below
// it. A hash join keeps the strings of its build side in memory that it gives
// back when it is closed or built again, and that can be before the statement
// ends: an Append closes each child at its end, a nested loop builds its inner
// side once for every outer row. A value computed from such a cell can point
// into it (ownComputedValue).
func readsJoinCells(n optimizer.Node) bool {
	switch p := n.(type) {
	case *optimizer.Join, *optimizer.NestedLoopIndexJoin:
		return true
	case *optimizer.Project:
		return readsJoinCells(p.Child)
	case *optimizer.Filter:
		return readsJoinCells(p.Child)
	case *optimizer.Limit:
		return readsJoinCells(p.Child)
	case *optimizer.LockRows:
		return readsJoinCells(p.Child)
	case *optimizer.SubqueryScan:
		return readsJoinCells(p.Child)
	case *optimizer.ProjectSet:
		return readsJoinCells(p.Child)
	case *optimizer.DistinctOn:
		return readsJoinCells(p.Child)
	case *optimizer.Gather:
		return readsJoinCells(p.Child)
	case *optimizer.CTEDMLPrefix:
		return readsJoinCells(p.Body)
	case *optimizer.Result:
		return p.Child != nil && readsJoinCells(p.Child)
	case *optimizer.SetOp:
		return readsJoinCells(p.Left) || readsJoinCells(p.Right)
	}
	return false
}

// onlyScansTables reports that the rows of n hold columns of tables and nothing that
// was computed, so that none of them shares memory with a row n was opened for.
func onlyScansTables(n optimizer.Node) bool {
	switch p := n.(type) {
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan, *optimizer.TidScan, *optimizer.ForeignScan:
		return true
	case *optimizer.Filter:
		return onlyScansTables(p.Child)
	case *optimizer.Materialize:
		return onlyScansTables(p.Child)
	case *optimizer.Memoize: // if not, what it keeps is computed from the join's copy
		return onlyScansTables(p.Child)
	case *optimizer.Project:
		for _, t := range p.Targets {
			if _, isColumn := t.(*optimizer.ColumnRef); !isColumn {
				return false
			}
		}
		return onlyScansTables(p.Child)
	case *optimizer.Join:
		return onlyScansTables(p.Left) && onlyScansTables(p.Right)
	case *optimizer.NestedLoopIndexJoin:
		return onlyScansTables(p.Outer) && onlyScansTables(p.Inner)
	case *optimizer.SetOp:
		return onlyScansTables(p.Left) && onlyScansTables(p.Right)
	}
	return false
}

// borrowBelow walks the slab's projections above idx's first operator as
// markScanBorrowChain does, and returns that operator.
func (tree *opTreeSlab) borrowBelow(idx int32) Operator {
	for idx != noChild {
		n := &tree.ops[idx]
		switch s := n.state.(type) {
		case *projectState:
			s.copyComputed, s.ownCells = true, false
			idx = n.childA
		case *seqScanOp:
			return s
		case *joinOpState:
			return s.op
		case *opAdapterState:
			return s.op
		default:
			return nil
		}
	}
	return nil
}

// joinBorrowBuildChild is the build-side child of a non-lateral hash join,
// or nil. Every build loop copies each row it keeps before pulling the next
// one: retainBuildRow re-homes arena payloads into the join's build arena
// (buildLoopLeft / buildLoopRight, which Parallel Hash participants also run),
// and the FOR UPDATE build clones in drainRowsCtxCTID. So the build side is a
// borrow root of its own, whatever sits above the join — PG's
// ExecHashTableInsert likewise copies the slot into the hash table
// (ExecFetchSlotMinimalTuple + memcpy). TPC-H Q10 and Q21 cloned every
// lineitem row that fed a Parallel Hash this way.
func joinBorrowBuildChild(o *joinOp) Operator {
	if joinBorrowProbeChild(o) == nil {
		return nil
	}
	if o.hashBuildIsLeft() {
		return o.left
	}
	return o.right
}

// joinBorrowProbeChild is the probe-side child of a hash join that passes its
// probe rows through without keeping them (markScanBorrowChain), or nil. The
// probe is the side the lazy-hash runtime does not build (hashBuildIsLeft,
// which forces semi/anti builds onto the right), not plan.BuildLeft's raw
// value.
func joinBorrowProbeChild(o *joinOp) Operator {
	if o.plan == nil || o.plan.Algo != optimizer.JoinAlgoHash || o.plan.Lateral {
		return nil
	}
	switch o.plan.Type {
	case optimizer.JoinTypeInner, optimizer.JoinTypeLeft, optimizer.JoinTypeRight, optimizer.JoinTypeFull,
		optimizer.JoinTypeSemi, optimizer.JoinTypeAnti, optimizer.JoinTypeRightSemi, optimizer.JoinTypeRightAnti:
		if o.hashBuildIsLeft() {
			return o.right
		}
		return o.left
	}
	return nil
}

package optimizer

import (
	"reflect"
	"sort"
	"sync"

	"github.com/goopg/goopg/internal/parser"
)

// renumberRTIDsFlatRtableOrder re-stamps every scan's RTID so that RTID
// order is PostgreSQL's flattened range-table order, which is the order
// EXPLAIN's set_rtable_names hands out `_N` suffixes in (M0146-0005df).
//
// RTIDs are allocated in planning first-encounter order (rtableScope.Alloc:
// outer FROM left-to-right, nested as reached), so a FROM subquery's
// relations are numbered in the middle of its parent's. PG builds
// glob->finalrtable differently (setrefs.c):
//
//  1. set_plan_references(root, top_plan) first adds the top query's own
//     range table (add_rtes_to_flat_rtable), every entry in rtindex order —
//     the query's FROM relations together with the relations of the
//     subqueries pull_up_subqueries flattened into it;
//  2. walking the top plan, each SubqueryScan PG kept (a subquery it could
//     not pull up) recurses set_plan_references into its subroot, adding
//     that level's range table at the point of the walk — outer input
//     before inner, so TPC-DS Q83's three grouped CTE subqueries take their
//     `item` / `date_dim` suffixes in join order (sr, wr, cr), not in
//     WITH-clause order;
//  3. the subplans (CTE bodies, sublink plans) follow, each the same way.
//
// Before stripTrivialSubqueryScans runs, a *SubqueryScan wrapper marks
// exactly the subqueries PG keeps as subquery RTEs (wrapped FROM subqueries
// and wrapInlinedCTEScans' inlined CTEs), so the levels are visible here
// and gone after the strip. Within one level the allocation order already
// is rtindex order. Subplans follow glob->subplans' post-order (a nested
// subplan finishes planning, and is appended, before the one holding it);
// siblings go in allocation order (smallest RTID) — CTE bodies are
// allocated before their consumers and sublink bodies as planning reaches
// them. The exact interleaving of a level's CTEs, its sublinks and the
// subplans of its kept subqueries is ledgered.
//
// RTID feeds only EXPLAIN's relation naming (explain_names.go), so the
// renumbering changes no plan and no result.
//
// M0148-0001i1: pulledViews marks expanded views planned without a
// SubqueryScan boundary. Their relations are a nested walk placed after the
// level's own entries and before its kept subquery levels — where
// pull_up_simple_subquery appends a pulled-up view's range table.
func renumberRTIDsFlatRtableOrder(root Node, pulledViews map[Node]bool) {
	if root == nil {
		return
	}
	var order []int32
	placed := map[int32]bool{}
	place := func(ids []int32) {
		for _, id := range ids {
			if id != 0 && !placed[id] {
				placed[id] = true
				order = append(order, id)
			}
		}
	}
	// collectLevel returns one query level's relations in flat-rtable
	// order — its own entries by allocation (rtindex) order, then each kept
	// subquery level in plan-walk order — and the subplans hanging off it.
	var collectLevel func(top Node) (ids []int32, subs []Node)
	collectLevel = func(top Node) (ids []int32, subs []Node) {
		var own []int32
		var kept, pulled []Node
		seen := map[Node]bool{}
		var walk func(n Node)
		walk = func(n Node) {
			if n == nil || seen[n] {
				return
			}
			seen[n] = true
			if n != top && pulledViews[n] {
				pulled = append(pulled, n)
				return
			}
			if id := nodeRTID(n); id != 0 {
				own = append(own, id)
			}
			own = append(own, foreignJoinRTIDs(n)...)
			// A partitionwise join's Append stands for its two parent
			// appendrels (apprelids): their RTEs stay in the range table
			// although no plan node carries them (M0148-0001c3a9).
			if so, ok := n.(*SetOp); ok && !so.SubpartitionMerge {
				for _, par := range so.PartitionwiseParents {
					if par != nil && par.RTID != 0 {
						own = append(own, par.RTID)
					}
				}
			}
			subs = append(subs, NodeSubplans(n)...)
			switch x := n.(type) {
			case *SubqueryScan:
				if n != top {
					// The subquery RTE itself is this level's entry (an
					// inlined CTE reference carries its RTID); its
					// contents are the kept level's.
					if cs, ok := x.Child.(*CTEScan); ok && cs.RTID != 0 {
						own = append(own, cs.RTID)
					}
					kept = append(kept, x.Child)
					return
				}
			case *SetOp:
				// A genuine set operation (M0146-0042) is a query whose
				// range table holds one subquery RTE per leaf
				// (plan_set_operations): each leaf branch is a level of its
				// own, added as the walk reaches its SubqueryScan — Parallel
				// Append's cost order, not written order (TPC-DS Q75's
				// `item`, `item_1`, `item_2` follow store, catalog, web).
				// Nested set-operation nodes belong to the same tree. A
				// UNION ALL that is not a UNION's dedupe input may be an
				// appendrel pulled into this level (pull_up_simple_union_all)
				// and keeps the level walk.
				if genuineSetOp(x) {
					var branches func(op *SetOp)
					branches = func(op *SetOp) {
						for _, c := range []Node{op.Left, op.Right} {
							if c == nil {
								continue
							}
							if inner, ok := c.(*SetOp); ok {
								seen[c] = true
								branches(inner)
								continue
							}
							kept = append(kept, c)
						}
					}
					branches(x)
					return
				}
			case *CTEScan:
				if x.Inlined() {
					// An inlined single-reference CTE is a subquery RTE
					// in PG: pulled up into this level, or — wrapped by
					// wrapInlinedCTEScans, reached as a kept level — a
					// level of its own (the body is walked below).
					walk(x.Child)
					return
				}
				// A materialized CTE's body is a subplan
				// (SS_process_ctes); its relations are not this level's.
				if x.Child != nil {
					subs = append(subs, x.Child)
				}
				return
			}
			kids, _ := planChildNodes(n)
			for _, k := range kids {
				walk(k)
			}
		}
		if sq, ok := top.(*SubqueryScan); ok {
			walk(sq.Child)
		} else {
			walk(top)
		}
		sort.SliceStable(own, func(i, j int) bool { return own[i] < own[j] })
		ids = own
		for _, p := range pulled {
			pids, psubs := collectLevel(p)
			ids = append(ids, pids...)
			subs = append(subs, psubs...)
		}
		for _, k := range kept {
			kids, ksubs := collectLevel(k)
			ids = append(ids, kids...)
			subs = append(subs, ksubs...)
		}
		return ids, subs
	}
	// placeSubplans follows glob->subplans: a subplan is appended once its
	// own planning finishes, so the subplans nested inside it (a sublink in
	// a CTE body — TPC-DS Q23's InitPlan under best_ss_customer) precede it.
	// Siblings go in allocation order.
	done := map[Node]bool{}
	var placeSubplans func(subs []Node)
	placeSubplans = func(subs []Node) {
		sort.SliceStable(subs, func(a, b int) bool { return minRTID(subs[a]) < minRTID(subs[b]) })
		for _, sp := range subs {
			if sp == nil || done[sp] {
				continue
			}
			done[sp] = true
			ids, nested := collectLevel(sp)
			placeSubplans(nested)
			place(ids)
		}
	}
	ids, subs := collectLevel(root)
	place(ids)
	switch root.(type) {
	case *Update, *Delete:
		// The WHERE clause is resolved before SET and RETURNING, but planned after.
		placeSubplans(NodeSubplans(root))
	}
	placeSubplans(subs)

	remap := make(map[int32]int32, len(order))
	for i, id := range order {
		remap[id] = int32(i + 1)
	}
	next := int32(len(order) + 1)
	parentsDone := map[*SetOp]bool{}
	foreignDone := map[*ForeignScan]bool{}
	var locked []*LockRows
	forEachPlanNodeDeep(root, func(n Node) {
		if fs, ok := n.(*ForeignScan); ok {
			for _, r := range fs.Rels {
				if nw, ok := remap[r.RTID]; ok && !foreignDone[r] {
					r.RTID = nw
				}
				foreignDone[r] = true
			}
			if _, agg := fs.Grouping(); agg != nil {
				// What it groups is not in the plan.
				for _, leaf := range RecheckLeaves(agg.Child) {
					in, ok := leaf.(*ForeignScan)
					if !ok {
						continue
					}
					for _, r := range in.BaseRels() {
						if nw, ok := remap[r.RTID]; ok && r != fs && !foreignDone[r] {
							r.RTID = nw
						}
						foreignDone[r] = true
					}
				}
			}
			if fs.localJoin != nil {
				// Its scans are of the same relations.
				for _, leaf := range RecheckLeaves(fs.localJoin) {
					f := rtidField(leaf)
					r, ok := leaf.(*ForeignScan)
					if !ok || foreignDone[r] || !f.IsValid() {
						continue
					}
					foreignDone[r] = true
					if nw, ok := remap[int32(f.Int())]; ok {
						f.SetInt(int64(nw))
					}
				}
			}
		}
		if lr, ok := n.(*LockRows); ok {
			locked = append(locked, lr)
		}
		if t := modifyTreeAt(n); t != nil {
			locked = append(locked, t.lock)
		}
		if so, ok := n.(*SetOp); ok {
			for _, par := range so.PartitionwiseParents {
				if par == nil || par.RTID == 0 || parentsDone[par] {
					continue
				}
				parentsDone[par] = true
				if nw, ok := remap[par.RTID]; ok {
					par.RTID = nw
				}
			}
		}
		f := rtidField(n)
		if !f.IsValid() || f.Int() == 0 {
			return
		}
		old := int32(f.Int())
		nw, ok := remap[old]
		if !ok {
			// Unreached by the level walk (should not happen): keep it
			// unique and after every placed relation.
			nw = next
			next++
			remap[old] = nw
		}
		f.SetInt(int64(nw))
	})
	for _, lr := range locked {
		members, rowTypes := map[int32]int32{}, map[int32]string{}
		for id, parent := range lr.members {
			nw, ok := remap[id]
			if !ok {
				continue // pruned
			}
			if members[nw] = remap[parent]; members[nw] == 0 {
				members[nw] = -parent // no Append is left of it
			}
			if name := lr.rowTypes[id]; name != "" {
				rowTypes[nw] = name
			}
		}
		lr.members, lr.rowTypes = members, rowTypes
	}
}

// genuineSetOp reports whether op is a set operation PG plans through
// plan_set_operations rather than an appendrel: an INTERSECT or EXCEPT, a
// UNION (distinct), or a link of the UNION ALL chain a UNION dedupes.
func genuineSetOp(op *SetOp) bool {
	return op.Op == parser.SetOpIntersect || op.Op == parser.SetOpExcept ||
		op.UnionDistinctInput || (op.Op == parser.SetOpUnion && !op.All)
}

// rtidField returns n's settable RTID field, or the zero Value.
func rtidField(n Node) reflect.Value {
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Ptr || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return reflect.Value{}
	}
	if i := planNodeFieldsOf(v.Type().Elem()).rtid; i != nil {
		return v.Elem().FieldByIndex(i)
	}
	return reflect.Value{}
}

// planNodeFields says where the nodes of a type have their RTID and their
// children: every plan is walked several times, and reflection finds a field by
// its name slowly.
type planNodeFields struct {
	rtid     []int // nil if none
	children []int // of type Node or []Node
}

var planNodeTypes sync.Map // reflect.Type -> *planNodeFields

func planNodeFieldsOf(t reflect.Type) *planNodeFields {
	if f, ok := planNodeTypes.Load(t); ok {
		return f.(*planNodeFields)
	}
	out := &planNodeFields{}
	if f, ok := t.FieldByName("RTID"); ok && f.Type.Kind() == reflect.Int32 {
		out.rtid = f.Index
	}
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() && (f.Type == nodeIfaceType || f.Type == nodeSliceType) {
			out.children = append(out.children, i)
		}
	}
	planNodeTypes.Store(t, out)
	return out
}

func nodeRTID(n Node) int32 {
	if f := rtidField(n); f.IsValid() {
		return int32(f.Int())
	}
	return 0
}

// minRTID is the smallest RTID anywhere in n's subtree, subplans included
// (0 when none).
func minRTID(n Node) int32 {
	var m int32
	forEachPlanNodeDeep(n, func(x Node) {
		if id := nodeRTID(x); id != 0 && (m == 0 || id < m) {
			m = id
		}
	})
	return m
}

// forEachPlanNodeDeep visits every plan node reachable from root through
// child links and sublink bodies, each once.
func forEachPlanNodeDeep(root Node, fn func(Node)) {
	seen := map[Node]bool{}
	var walk func(Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		fn(n)
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(root)
}

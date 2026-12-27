package optimizer

import (
	"reflect"
	"slices"
)

// countSublinksInExpr counts the pull-up candidates present in a predicate:
// IN / EXISTS / scalar sublinks that still carry an inner plan. Nested
// sublinks inside another sublink's plan are not counted — walkExprTree
// does not descend into Plan — which is what the driver loops want, since
// they only ever rewrite sublinks at this level.
func countSublinksInExpr(e Expr) int {
	n := 0
	walkExprTree(e, func(x Expr) {
		switch t := x.(type) {
		case *InExpr:
			if t.Plan != nil {
				n++
			}
		case *ExistsExpr:
			if t.Plan != nil {
				n++
			}
		case *SubqueryExpr:
			if t.Plan != nil {
				n++
			}
		}
	})
	return n
}

// walkPlanExprsDeep is walkPlanExprs with sublink descent (D3.3/S4b):
// every expression is reported together with its sublink-plan depth —
// the number of sublink `.Plan` boundaries between the walk root and
// the expression. A sublink's non-plan children (an IN's Operand and
// literal List) evaluate in the HOST scope and are therefore visited at
// the sublink's own depth; only entering the inner Plan increments it.
//
// The depth is what makes scope-escape analysis possible: an
// OuterColumnRef at planDepth d references, for Level L ≤ d, a scope
// inside the walk root's subtree (still valid if the root is pulled up
// as a join input — the ref's host is unchanged), while L > d reaches
// PAST the root. After a pull-up the outer query's row is no longer on
// the executor's OuterRows stack when the root runs as a join input, so
// such a ref would silently resolve against whatever occupies that
// stack slot — the grandparent-aliasing wrong-results hazard the
// shallow walkers cannot see.
func walkPlanExprsDeep(node Node, planDepth int, visit func(Expr, int)) {
	if node == nil {
		return
	}
	walkPlanExprs(node, func(e Expr) {
		visit(e, planDepth)
		deepVisitSublinkChildren(e, planDepth, visit)
	})
}

// walkExprTreeDeep is walkExprTree with the same sublink descent and
// depth contract as walkPlanExprsDeep.
func walkExprTreeDeep(e Expr, planDepth int, visit func(Expr, int)) {
	walkExprTree(e, func(sub Expr) {
		visit(sub, planDepth)
		deepVisitSublinkChildren(sub, planDepth, visit)
	})
}

// deepVisitSublinkChildren descends into the part of a sublink node the
// shallow walkers skip, the inner Plan, at depth+1.
func deepVisitSublinkChildren(e Expr, planDepth int, visit func(Expr, int)) {
	switch x := e.(type) {
	case *SubqueryExpr:
		walkPlanExprsDeep(x.Plan, planDepth+1, visit)
	case *ExistsExpr:
		walkPlanExprsDeep(x.Plan, planDepth+1, visit)
	case *InExpr:
		if x.Plan != nil {
			walkPlanExprsDeep(x.Plan, planDepth+1, visit)
		}
	case *ArraySubqueryExpr:
		walkPlanExprsDeep(x.Plan, planDepth+1, visit)
	case *MultiAssignSubqElem:
		if x.Row != nil && x.Row.Plan != nil {
			walkPlanExprsDeep(x.Row.Plan, planDepth+1, visit)
		}
	}
}

func extractEquijoinPair(a, b Expr) (*OuterColumnRef, *ColumnRef) {
	// Only a reference to the host's own row can be compared there.
	if o, ok := a.(*OuterColumnRef); ok && o.Level <= 1 {
		if c, ok := b.(*ColumnRef); ok {
			return o, c
		}
	}
	if o, ok := b.(*OuterColumnRef); ok && o.Level <= 1 {
		if c, ok := a.(*ColumnRef); ok {
			return o, c
		}
	}
	return nil, nil
}

func walkPlanExprs(node Node, visit func(Expr)) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *Join:
		walkPlanExprs(n.Left, visit)
		walkPlanExprs(n.Right, visit)
		if n.Predicate != nil {
			walkExprTree(n.Predicate, visit)
		}
		if n.LeftKey != nil {
			walkExprTree(n.LeftKey, visit)
		}
		if n.RightKey != nil {
			walkExprTree(n.RightKey, visit)
		}
	case *NestedLoopIndexJoin:
		// S6: a sublink's inner plan runs the full planning pipeline,
		// so it can contain NLI nodes. Without this case the
		// all-accounted OuterColumnRef check never looked inside them —
		// an outer ref hiding in an NLI residual or probe key escaped
		// accounting and the pull-up proceeded over an unbound
		// reference.
		walkPlanExprs(n.Outer, visit)
		walkPlanExprs(n.Inner, visit)
		if n.Predicate != nil {
			walkExprTree(n.Predicate, visit)
		}
	case *Filter:
		walkPlanExprs(n.Child, visit)
		if n.Predicate != nil {
			walkExprTree(n.Predicate, visit)
		}
	case *Project:
		walkPlanExprs(n.Child, visit)
		for _, t := range n.Targets {
			walkExprTree(t, visit)
		}
		for _, k := range n.orderBy {
			walkDroppedKey(k.Expr, visit)
		}
	case *OrdinalityWrap:
		walkPlanExprs(n.Child, visit)
	case *SubqueryScan:
		// M0146-0005w: labelling pass-through — the subplan's
		// expressions stay visible to every reader of this walker
		// (lowerNodeChildren descends it too; the two must stay in
		// lockstep per planContainsLateralJoin's contract).
		walkPlanExprs(n.Child, visit)
	case *Materialize:
		// M0146-0010: transparent wrapper — same visibility rule.
		walkPlanExprs(n.Child, visit)
	case *Gather:
		// C-19g's upper-rel-resident half: a Gather can now appear in the
		// tree BEFORE `Plan()`'s tail passes run, where previously the only
		// producer (`MaybeAddGather`) ran after all of them. Without these two
		// arms the walker stops dead at the Gather and `lowerSubPlanParams`
		// never discovers a sublink host inside the partial subtree — the
		// sublink stays on the legacy OuterRows path (slower, not wrong), and
		// every other reader of this walker silently under-reports.
		//
		// It cannot make the MUTATING readers (remapOuterRefsInSubplan)
		// see anything new in practice: those run while
		// planning a sublink's inner plan, and a nested planning scope is
		// refused a parallel candidate outright (`ParallelStatementOK`).
		walkPlanExprs(n.Child, visit)
	case *GatherMerge:
		walkPlanExprs(n.Child, visit)
	case *Aggregate:
		walkPlanExprs(n.Child, visit)
		for _, g := range n.GroupExprs {
			walkExprTree(g, visit)
		}
		for _, w := range n.Written {
			walkDroppedKey(w.Expr, visit)
		}
		for _, p := range n.Passthrough {
			walkExprTree(p, visit)
		}
		for _, a := range n.Aggs {
			if a.Arg != nil {
				walkExprTree(a.Arg, visit)
			}
			if a.Arg2 != nil {
				walkExprTree(a.Arg2, visit)
			}
			for _, ea := range a.ExtraArgs {
				walkExprTree(ea, visit)
			}
			if a.Filter != nil {
				walkExprTree(a.Filter, visit)
			}
			for _, sk := range a.OrderBy {
				walkExprTree(sk.Expr, visit)
			}
			for _, sk := range a.WithinGroupOrderBy {
				walkExprTree(sk.Expr, visit)
			}
		}
	case *Sort:
		walkPlanExprs(n.Child, visit)
		for _, k := range n.Keys {
			walkExprTree(k.Expr, visit)
		}
	case *Limit:
		walkPlanExprs(n.Child, visit)
		if n.Limit != nil {
			walkExprTree(n.Limit, visit)
		}
		if n.Offset != nil {
			walkExprTree(n.Offset, visit)
		}
	case *SeqScan:
		if ts := n.TableSample; ts != nil {
			for _, e := range ts.Args {
				walkExprTree(e, visit)
			}
			if ts.Repeatable != nil {
				walkExprTree(ts.Repeatable, visit)
			}
		}
	case *ForeignScan:
		for _, e := range n.FdwExprs {
			walkExprTree(e, visit)
		}
	case *IndexScan:
		if n.Key != nil {
			walkExprTree(n.Key, visit)
		}
		// Keys / SAOPKeys are probe keys like Key (M0146-0170). Without them a
		// correlated multi-column probe was invisible here, so
		// planContainsLateralJoin missed a lateral nestloop's inner probe and
		// lowerSubPlanParams turned its nestloop param into a SubPlan
		// parameter bound from the host row; planHasOuterRef could misclassify
		// the same probe as uncorrelated. The lowering walker
		// (subplan_lower_walk.go) and NodeSubplans (walk_export.go) visit them.
		for _, k := range n.Keys {
			walkExprTree(k, visit)
		}
		for _, k := range SAOPProbeExprs(n.SAOPKeys, n.SAOPTail) {
			walkExprTree(k, visit)
		}
		if n.LowKey != nil {
			walkExprTree(n.LowKey, visit)
		}
		if n.HighKey != nil {
			walkExprTree(n.HighKey, visit)
		}
		// M0145-0029 slice 2b: the equality prefix of a range probe.
		for _, k := range n.RangePrefix {
			walkExprTree(k, visit)
		}
		// R33 (K44): the residual filter can host sublinks (a sublink
		// in an indexqual-adjacent predicate); NodeSubplans already
		// enumerates it (walk_export.go), and an unvisited Cond hides
		// both outer refs (planHasOuterRef → IsNonCorrelated) and
		// parallel-pass sublink discovery.
		if n.Cond != nil {
			walkExprTree(n.Cond, visit)
		}
	case *IndexOnlyScan:
		// R33 (K44): mirrors NodeSubplans (walk_export.go); without
		// this arm the walker skips the node's entire subtree.
		if n.Key != nil {
			walkExprTree(n.Key, visit)
		}
		for _, k := range n.Keys {
			walkExprTree(k, visit)
		}
		for _, k := range SAOPProbeExprs(n.SAOPKeys, n.SAOPTail) {
			walkExprTree(k, visit)
		}
		if n.LowKey != nil {
			walkExprTree(n.LowKey, visit)
		}
		if n.HighKey != nil {
			walkExprTree(n.HighKey, visit)
		}
		if n.Cond != nil {
			walkExprTree(n.Cond, visit)
		}
	case *Result:
		// R33 (K44): the S6 min/max InitPlan hangs in Result.Targets
		// (plan.go:1557); mirrors NodeSubplans. Child recursion keeps
		// the subtree walk complete.
		walkPlanExprs(n.Child, visit)
		for _, t := range n.Targets {
			walkExprTree(t, visit)
		}
		if n.OneTimeFilter != nil {
			walkExprTree(n.OneTimeFilter, visit)
		}
	// The bitmap family (M0134-0185). These arms are CORRECTNESS, not
	// coverage hygiene: `planHasOuterRef` rides this walker to compute
	// `IsNonCorrelated`, and a correlated probe key inside a
	// `BitmapIndexScan` that this switch cannot see classifies the whole
	// sublink as evaluable-once — the executor then caches the first outer
	// binding's result for every subsequent row. Measured on TPC-H Q17 when
	// its SubPlan was given PG's bitmap shape: 413893.02 where the answer is
	// 340260.12 (DESIGN §19).
	case *BitmapHeapScan:
		if n.Cond != nil {
			walkExprTree(n.Cond, visit)
		}
		for _, q := range n.BitmapQual {
			walkExprTree(q, visit)
		}
		walkPlanExprs(n.Outer, visit)
	case *TidScan:
		for _, q := range n.TidQuals {
			walkExprTree(q, visit)
		}
	case *BitmapIndexScan:
		if n.Key != nil {
			walkExprTree(n.Key, visit)
		}
		for _, k := range n.Keys {
			walkExprTree(k, visit)
		}
		if n.LowKey != nil {
			walkExprTree(n.LowKey, visit)
		}
		if n.HighKey != nil {
			walkExprTree(n.HighKey, visit)
		}
		for _, q := range n.Pred {
			walkExprTree(q, visit)
		}
	case *BitmapAnd:
		for _, in := range n.Inputs {
			walkPlanExprs(in, visit)
		}
	case *BitmapOr:
		for _, in := range n.Inputs {
			walkPlanExprs(in, visit)
		}
	case *WindowAgg:
		walkPlanExprs(n.Child, visit)
		for _, p := range n.PartitionBy {
			walkExprTree(p, visit)
		}
		for _, p := range n.partition {
			walkDroppedKey(p, visit)
		}
		for _, k := range n.OrderBy {
			walkExprTree(k.Expr, visit)
		}
		for _, f := range n.Funcs {
			for _, a := range f.Args {
				walkExprTree(a, visit)
			}
			if f.Filter != nil {
				walkExprTree(f.Filter, visit)
			}
		}
		if n.Frame != nil {
			if n.Frame.StartOffset != nil {
				walkExprTree(n.Frame.StartOffset, visit)
			}
			if n.Frame.EndOffset != nil {
				walkExprTree(n.Frame.EndOffset, visit)
			}
		}
	case *Values:
		for _, row := range n.Rows {
			for _, e := range row {
				walkExprTree(e, visit)
			}
		}
	case *RecursiveUnion:
		walkPlanExprs(n.Anchor, visit)
		walkPlanExprs(n.Recursive, visit)
	case *CTEScan:
		walkPlanExprs(n.Child, visit)
	case *CTEDMLPrefix:
		for _, dml := range n.DMls {
			walkPlanExprs(dml, visit)
		}
		walkPlanExprs(n.Body, visit)
	case *SetOp:
		walkPlanExprs(n.Left, visit)
		walkPlanExprs(n.Right, visit)
	case *Distinct:
		walkPlanExprs(n.Child, visit)
	case *DistinctOn:
		walkPlanExprs(n.Child, visit)
	case *ProjectSet:
		walkPlanExprs(n.Child, visit)
		for _, e := range n.OtherExprs {
			walkExprTree(e, visit)
		}
		for _, uc := range n.UnnestCols {
			walkExprTree(uc.ArrExpr, visit)
		}
		// M0146-0050: every SRF's arguments, not only unnest's. They are
		// evaluated in this scope, and a reference to the outer row in
		// them (`SELECT generate_series(1, g)` inside a sublink) is what
		// makes the sublink correlated: unseen, the sublink was classed an
		// InitPlan and ran once for every outer row.
		for _, e := range n.SrfArgs {
			walkExprTree(e, visit)
		}
		for _, sc := range n.SrfCols {
			walkExprTree(sc.Start, visit)
			walkExprTree(sc.Stop, visit)
			walkExprTree(sc.Step, visit)
			walkExprTree(sc.Zone, visit)
		}
		for _, rc := range n.RegexpMatchesCols {
			walkExprTree(rc.StringExpr, visit)
			walkExprTree(rc.PatternExpr, visit)
			walkExprTree(rc.FlagsExpr, visit)
		}
		for _, uc := range n.UserSrfCols {
			for _, e := range uc.Args {
				walkExprTree(e, visit)
			}
		}
	case *LockRows:
		walkPlanExprs(n.Child, visit)
	case *Update, *Delete, *Insert, *Merge:
		// walkPlanExprsIncludingDML
	default:
		if v := reflect.ValueOf(node); v.Kind() == reflect.Pointer && !v.IsNil() && v.Elem().Kind() == reflect.Struct {
			walkFieldExprs(v.Elem(), visit)
		}
	}
}

// walkFieldExprs is walkPlanExprs for the exported fields of a struct.
func walkFieldExprs(v reflect.Value, visit func(Expr)) {
	for i := 0; i < v.NumField(); i++ {
		if v.Type().Field(i).IsExported() {
			walkFieldExpr(v.Field(i), visit)
		}
	}
}

func walkFieldExpr(f reflect.Value, visit func(Expr)) {
	if !carriesExprs(f.Type()) {
		return
	}
	switch f.Kind() {
	case reflect.Interface, reflect.Pointer:
		if f.IsNil() {
			return
		}
		switch x := f.Interface().(type) {
		case Node:
			walkPlanExprs(x, visit)
		case Expr:
			walkExprTree(x, visit)
		}
	case reflect.Slice:
		for i := 0; i < f.Len(); i++ {
			walkFieldExpr(f.Index(i), visit)
		}
	case reflect.Struct:
		walkFieldExprs(f, visit)
	}
}

// walkExprTree visits e and every expression below it that is evaluated in the
// same scope; the plan of a sublink is not entered. The children come from
// exprChildSlots, so a new kind of expression needs no second list here.
func walkExprTree(e Expr, visit func(Expr)) {
	if e == nil {
		return
	}
	visit(e)
	if x, ok := e.(*MultiAssignSubqElem); ok {
		// Visit the shared row node so planHasOuterRef can detect
		// the inner plan's outer references.
		visit(x.Row)
		return
	}
	var buf [4]exprSlot
	slots, _ := exprChildSlots(buf[:0], e)
	for _, s := range slots {
		if s.kind == slotSameScope && *s.expr != nil {
			walkExprTree(*s.expr, visit)
		}
	}
}

// rebindInnerMemo rebuilds a fused NLI's cache over a cloned or remapped
// inner. The cache keys are the probe's own key expressions (memoizeNodeFor),
// so they are read back off the new probe rather than carried over: the two
// lists stay one list read twice, in the clone's coordinates. The cost stamp,
// the entry estimate and the single-row flag describe the same probe and carry
// over unchanged. A nil memo, or an inner that is no longer a keyed probe,
// gets no cache — never a cache keyed on something the probe does not bind.
func rebindInnerMemo(old *Memoize, inner Node) *Memoize {
	if old == nil || inner == nil {
		return nil
	}
	_, key, keys, ok := nliInnerProbe(inner)
	if !ok {
		return nil
	}
	if len(keys) == 0 && key != nil {
		keys = []Expr{key}
	}
	if len(keys) != len(old.KeyExprs) {
		return nil
	}
	m := *old
	m.Child = inner
	m.KeyExprs = keys
	return &m
}

// remapSourceTableIdx shifts the SourceTableIdx of every schema column and
// embedded ColumnRef in node's own subtree by offset, without mutating node.
//
// Why this is needed (M0142-0008d/0008e, design doc §9): explainNames' bySrc
// map keys a relation's printed alias by the RAW SourceTableIdx a scan's OWN
// schema carries. The body of a pulled up sublink is an ordinary part of the
// join tree, so once the outer and (former) EXISTS-body trees
// are walked together by one EXPLAIN pass, any scan whose SourceTableIdx
// happens to collide with an outer-tree scan's value — and SourceTableIdx
// restarts at 1 per query level, so "first table in its own FROM list"
// collides constantly — has its printed alias overwritten by whichever scan
// collect() visits second (e.g. `cs1.x = cs1.x` instead of `cs1.x = cs2.x`).
// Shifting every inner-tree value by an offset larger than anything the
// outer tree uses makes that collision structurally impossible. Execution is
// unaffected either way: SourceTableIdx is read only by the EXPLAIN naming
// pass, never by evaluation (which is Index-based).
//
// OuterColumnRef is deliberately left untouched: it names another query
// level with its own independent numbering, not this level's collision space.
//
// Scan-node probe/residual expressions (IndexScan.Key/Keys/LowKey/HighKey/
// Cond, BitmapIndexScan.Key/Keys/Pred, BitmapHeapScan.Cond/BitmapQual) are
// deliberately NOT remapped: PostgreSQL's varprefix=false rule for scan
// quals means they always render unqualified regardless of SourceTableIdx
// (confirmed by M0142-0008d's repro), so their SourceTableIdx going stale is
// inert for display — remapping them would only add case-set surface beyond
// clonePlanReplacingOuter's own precedent for no visible effect.
func remapSourceTableIdx(node Node, offset int16) (Node, error) {
	if node == nil {
		return nil, nil
	}
	remapSchema := func(s Schema) Schema {
		if len(s) == 0 {
			return s
		}
		out := make(Schema, len(s))
		for i, c := range s {
			out[i] = c
			out[i].SourceTableIdx += offset
		}
		return out
	}
	remapExpr := func(e Expr) (Expr, error) { return remapExprSourceTableIdx(e, offset) }
	remapKeys := func(keys []SortKey) ([]SortKey, error) {
		if len(keys) == 0 {
			return keys, nil
		}
		out := make([]SortKey, len(keys))
		for i, k := range keys {
			ke, err := remapExpr(k.Expr)
			if err != nil {
				return nil, err
			}
			out[i] = SortKey{Expr: ke, Desc: k.Desc, NullsFirst: k.NullsFirst, TargetRef: k.TargetRef}
		}
		return out, nil
	}
	var err error
	switch n := node.(type) {
	case *SetOp: // a table with its partitions or children
		if !setOpExpandsTableHierarchy(n) || n.pinnedSchema != nil || n.Prune != nil {
			return nil, &PlanError{Pos: node.Pos(), Code: "XX000", Message: "remapSourceTableIdx: unsupported plan node"}
		}
		so := *n
		if so.Left, err = remapSourceTableIdx(n.Left, offset); err != nil {
			return nil, err
		}
		if so.Right, err = remapSourceTableIdx(n.Right, offset); err != nil {
			return nil, err
		}
		if so.MergeKeys, err = remapKeys(n.MergeKeys); err != nil {
			return nil, err
		}
		return &so, nil
	case *Join:
		jn := *n
		if jn.Left, err = remapSourceTableIdx(n.Left, offset); err != nil {
			return nil, err
		}
		if jn.Right, err = remapSourceTableIdx(n.Right, offset); err != nil {
			return nil, err
		}
		if jn.Predicate, err = remapExpr(n.Predicate); err != nil {
			return nil, err
		}
		if jn.LeftKey, err = remapExpr(n.LeftKey); err != nil {
			return nil, err
		}
		if jn.RightKey, err = remapExpr(n.RightKey); err != nil {
			return nil, err
		}
		jn.schema = remapSchema(n.schema)
		return &jn, nil
	case *NestedLoopIndexJoin:
		nl := *n
		if nl.Outer, err = remapSourceTableIdx(n.Outer, offset); err != nil {
			return nil, err
		}
		if nl.Inner, err = remapSourceTableIdx(n.Inner, offset); err != nil {
			return nil, err
		}
		if nl.Predicate, err = remapExpr(n.Predicate); err != nil {
			return nil, err
		}
		nl.schema = remapSchema(n.schema)
		// InnerMemo.Child aliases the pre-remap Inner (same reasoning as
		// clonePlanReplacingOuter's identical arm) — rebuild it over the
		// remapped scan rather than point the cache at the one it replaced.
		nl.InnerMemo = rebindInnerMemo(n.InnerMemo, nl.Inner)
		return &nl, nil
	case *Filter:
		f := *n
		if f.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		if f.Predicate, err = remapExpr(n.Predicate); err != nil {
			return nil, err
		}
		return &f, nil
	case *Project:
		p := *n
		if p.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		p.schema = remapSchema(n.schema)
		p.Targets = make([]Expr, len(n.Targets))
		for i, t := range n.Targets {
			if p.Targets[i], err = remapExpr(t); err != nil {
				return nil, err
			}
		}
		return &p, nil
	case *Aggregate:
		a := *n
		if a.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		a.schema = remapSchema(n.schema)
		a.GroupExprs = make([]Expr, len(n.GroupExprs))
		for i, g := range n.GroupExprs {
			if a.GroupExprs[i], err = remapExpr(g); err != nil {
				return nil, err
			}
		}
		a.Aggs = make([]AggregateCall, len(n.Aggs))
		for i, ag := range n.Aggs {
			a.Aggs[i] = ag
			if a.Aggs[i].Arg, err = remapExpr(ag.Arg); err != nil {
				return nil, err
			}
			if a.Aggs[i].Arg2, err = remapExpr(ag.Arg2); err != nil {
				return nil, err
			}
			if len(ag.ExtraArgs) > 0 {
				a.Aggs[i].ExtraArgs = make([]Expr, len(ag.ExtraArgs))
				for j, ea := range ag.ExtraArgs {
					if a.Aggs[i].ExtraArgs[j], err = remapExpr(ea); err != nil {
						return nil, err
					}
				}
			}
		}
		return &a, nil
	case *Sort:
		s := *n
		if s.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		if s.Keys, err = remapKeys(n.Keys); err != nil {
			return nil, err
		}
		return &s, nil
	case *Limit:
		l := *n
		if l.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		if l.Limit, err = remapExpr(n.Limit); err != nil {
			return nil, err
		}
		if l.Offset, err = remapExpr(n.Offset); err != nil {
			return nil, err
		}
		return &l, nil
	case *SeqScan:
		c := *n
		c.schema = remapSchema(n.schema)
		if c.TableSample, err = n.TableSample.rewrite(remapExpr); err != nil {
			return nil, err
		}
		return &c, nil
	case *ForeignScan:
		c := *n
		c.schema = remapSchema(n.schema)
		c.FdwExprs = make([]Expr, len(n.FdwExprs))
		for i, e := range n.FdwExprs {
			if c.FdwExprs[i], err = remapExpr(e); err != nil {
				return nil, err
			}
		}
		c.recheck = make([]Expr, len(n.recheck))
		for i, e := range n.recheck {
			if c.recheck[i], err = remapExpr(e); err != nil {
				return nil, err
			}
		}
		if n.localJoin != nil {
			if c.localJoin, err = remapSourceTableIdx(n.localJoin, offset); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *IndexScan:
		c := *n
		c.schema = remapSchema(n.schema)
		// Under a nested loop the keys read its outer side, whose columns have a
		// prefix in the Index Cond.
		for _, key := range []*Expr{&c.Key, &c.LowKey, &c.HighKey} {
			if *key, err = remapExpr(*key); err != nil {
				return nil, err
			}
		}
		c.Keys = slices.Clone(n.Keys)
		for i, key := range c.Keys {
			if c.Keys[i], err = remapExpr(key); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *BitmapHeapScan:
		c := *n
		c.schema = remapSchema(n.schema)
		return &c, nil
	case *TidScan:
		c := *n
		c.schema = remapSchema(n.schema)
		return &c, nil
	case *Values:
		c := *n
		c.schema = remapSchema(n.schema)
		c.Rows = make([][]Expr, len(n.Rows))
		for i, row := range n.Rows {
			c.Rows[i] = make([]Expr, len(row))
			for j, e := range row {
				if c.Rows[i][j], err = remapExpr(e); err != nil {
					return nil, err
				}
			}
		}
		return &c, nil
	case *SubqueryScan:
		// The plan below is a query of its own.
		c := *n
		c.schema = remapSchema(n.schema)
		if c.src != 0 {
			c.src += offset
		}
		return &c, nil
	case *CTEScan:
		c := *n
		c.schema = remapSchema(n.schema)
		if c.SourceIdx != 0 {
			c.SourceIdx += offset
		}
		return &c, nil
	case *MaterializedCTEScan:
		c := *n
		c.schema = remapSchema(n.schema)
		if c.SourceIdx != 0 {
			c.SourceIdx += offset
		}
		return &c, nil
	case *Gather:
		g := *n
		if g.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		g.schema = remapSchema(n.schema)
		return &g, nil
	case *GatherMerge:
		g := *n
		if g.Child, err = remapSourceTableIdx(n.Child, offset); err != nil {
			return nil, err
		}
		if g.Keys, err = remapKeys(n.Keys); err != nil {
			return nil, err
		}
		g.schema = remapSchema(n.schema)
		return &g, nil
	default:
		return nil, &PlanError{Pos: node.Pos(), Code: "XX000", Message: "remapSourceTableIdx: unsupported plan node"}
	}
}

// remapExprSourceTableIdx clones e with every ColumnRef's SourceTableIdx
// shifted by offset. Built on the exhaustive CloneExprReplacingColumnRefs
// walker (exprwalk.go) rather than a hand-written type switch, so a new Expr
// kind is covered automatically instead of silently passing through
// unremapped (the RC-1a defect class exprwalk.go exists to kill).
// OuterColumnRef is a distinct type from ColumnRef and is never touched —
// see remapSourceTableIdx's doc comment for why that is correct here.
func remapExprSourceTableIdx(e Expr, offset int16) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	out, ok := CloneExprReplacingColumnRefs(e, func(c *ColumnRef) Expr {
		cl := *c
		cl.SourceTableIdx += offset
		return &cl
	})
	if !ok {
		return nil, &PlanError{Pos: e.Pos(), Code: "XX000", Message: "remapSourceTableIdx: unenumerated expr type"}
	}
	return out, nil
}

// walkDroppedKey walks a key as written if it is constant: nothing sorts or groups
// by it, but the plan has it in a target list, so an outer reference in it makes a
// sublink a correlated one. The columns of other keys are not kept up to date.
func walkDroppedKey(e Expr, visit func(Expr)) {
	if e != nil && !readsRow(e) {
		walkExprTree(e, visit)
	}
}

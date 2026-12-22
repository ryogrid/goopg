package optimizer

import (
	"sync/atomic"
)

// subplan_lower.go — D4.1 (design bundle correlated-subquery-planning,
// stage S2b): the goopg analog of upstream's SS_replace_correlation_vars.
//
// After the whole statement is planned, every sublink that SURVIVED
// planning (was not unnested away) has the OuterColumnRefs inside its
// inner plan rewritten to ExecParamRef slots, and carries ParParam
// (slot IDs) + Args (host-side expressions that fill them per outer
// row). The executor's eval sites then bind the slots and run the inner
// plan WITHOUT pushing ctx.OuterRows.
//
// The pass is deliberately OPPORTUNISTIC and ATOMIC per sublink tree:
// a sublink is lowered only when every OuterColumnRef in its subtree is
// provably resolvable through the sublink chain, over a traversal that
// bails on any node or expression kind it does not model
// (subplan_lower_walk.go). Anything doubtful — refs crossing a LATERAL
// join scope (the operators_join_agg.go:270 push), refs escaping
// through an excluded sublink kind (ArraySubqueryExpr,
// MultiAssignSubqRow, row-constructor InExpr — their eval sites keep
// pushing OuterRows, ch.04 §2 scope note), refs whose Level exceeds the
// chain, or an unmodelled construct — leaves the WHOLE subtree
// untouched on the legacy stack path. Mixed lowering inside one subtree
// is never produced: a lowered eval site does not push OuterRows, so a
// half-rewritten subtree would leave surviving refs dangling.
//
// One flat slot space per statement (PG does the same — param IDs are
// global to the PlannerInfo tree). Level ≥ 2 refs forward through the
// intermediate sublink's ParParam/Args chain: the intermediate grows a
// param whose Arg is itself an ExecParamRef filled by ITS host, so an
// inner sublink's cache key (the param values) always reflects every
// outer row it truly depends on.

// subplanLowerMismatches counts sublinks whose recomputed correlation
// (len(ParParam) == 0) disagreed with the IsNonCorrelated flag computed
// at plan time. The param analysis is trusted (the flag is corrected);
// the counter exists so tests and debugging can notice drift.
var subplanLowerMismatches atomic.Int64

// SubplanLowerMismatches reports the number of IsNonCorrelated
// disagreements seen since process start. Test/debug API.
func SubplanLowerMismatches() int64 { return subplanLowerMismatches.Load() }

// paramAlloc is the per-statement flat slot allocator.
type paramAlloc struct{ next int }

func (a *paramAlloc) alloc() int { id := a.next; a.next++; return id }

// sublinkHandle unifies the three lowerable sublink node kinds.
type sublinkHandle struct {
	plan      Node
	setPlan   func(Node)
	params    func() []int
	setParams func(parParam []int, args []Expr)
	nonCorr   func() bool
	setNC     func(bool)
	// pad is the sublink's OuterRowPad: its host row is a localized leaf
	// row, so an immediate-host argument indexes it pad columns lower
	// than the inner plan's FROM-cumulative reference (M0146-0130).
	pad int
}

// handleFor returns a lowering handle for e, or nil when e is not a
// lowerable sublink (not a sublink at all, no plan, or an excluded
// kind — row-constructor IN stays on the stack path).
func handleFor(e Expr) *sublinkHandle {
	switch x := e.(type) {
	case *SubqueryExpr:
		if x.Plan == nil {
			return nil
		}
		return &sublinkHandle{
			plan:      x.Plan,
			setPlan:   func(n Node) { x.Plan = n },
			params:    func() []int { return x.ParParam },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
			pad:       x.OuterRowPad,
		}
	case *ExistsExpr:
		if x.Plan == nil {
			return nil
		}
		return &sublinkHandle{
			plan:      x.Plan,
			setPlan:   func(n Node) { x.Plan = n },
			params:    func() []int { return x.ParParam },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
			pad:       x.OuterRowPad,
		}
	case *InExpr:
		if x.Plan == nil {
			return nil
		}
		if _, isRow := x.Operand.(*RowExpr); isRow {
			return nil // evalRowConstructorInExpr — excluded eval site
		}
		return &sublinkHandle{
			plan:      x.Plan,
			setPlan:   func(n Node) { x.Plan = n },
			params:    func() []int { return x.ParParam },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
		}
	}
	return nil
}

// lowerSubPlanParams is the pass entry: called once on the finished
// statement plan (Plan() in planner.go). Finds host-level sublinks via
// the same walker the correlation analysis uses and lowers each
// eligible subtree. Sublinks the walker cannot see keep working on the
// stack path — the pass never has to be complete, only sound.
func lowerSubPlanParams(root Node) Node {
	if root == nil {
		return root
	}
	a := &paramAlloc{}
	// M0146-0015c slice 2: the pull-up may have pre-lowered a kept sublink
	// inside a pulled qual — escaping refs already ExecParamRefs on sentinel
	// ids, Args already in problem space. Renumber every sentinel block into
	// the flat space `a` mints BEFORE the ordinary walk allocates, and then
	// leave such sublinks alone: their binding is already correct, and
	// rewriteSublinkPlan's setParams would clobber it.
	renumberPulledSubplanParams(root, a)
	walkPlanExprsIncludingDML(root, func(e Expr) {
		if h := handleFor(e); h != nil {
			if len(h.params()) > 0 {
				return
			}
			lowerSublinkTree(h, a)
		}
	})
	return root
}

// walkPlanExprsIncludingDML is host discovery's DML-aware walker: it
// descends into a DML node's child plan (where the WHERE clause lives)
// and then delegates to walkPlanExprs, which handles every other node
// kind.
//
// R3-5: the DML cases live HERE rather than inside walkPlanExprs because
// that walker is shared by ten call sites, and two of them are not
// detectors that could absorb extra descent harmlessly:
// remapOuterRefsInSubplan (bushy.go) MUTATES OuterColumnRef.Index, and
// collectUnnestParams (unnest.go) HARVESTS equijoin pairs. DML nodes are
// already reachable from the shared walker through *CTEDMLPrefix, so
// teaching it the DML cases in place would newly expose CTE-DML bodies to
// both. planContainsLateralJoin additionally documents a paired-coverage
// contract with the lowering traversal ("under-detection is impossible …
// because that traversal bails on every node kind walkPlanExprs does not
// also cover"); widening the shared walker would perturb both sides of an
// argument that currently holds by construction.
//
// That contract still holds for this wrapper: it only makes host
// discovery see MORE, and the inner traversal (lowerTraverseNode) is
// never handed a DML node — a sublink's inner plan cannot be DML, since
// DML-in-CTE is the separate *CTEDMLPrefix shape.
//
// Scope: the child-plan predicate only. UPDATE … FROM / DELETE … USING
// loose predicates (FromPred/UsingPred) and their scan lists, MERGE
// clauses, and ON CONFLICT expressions deliberately stay on the legacy
// OuterRows-stack path — lowered Args there would need combined-schema
// SourceTableIdx values, which is a larger correctness argument with no
// measured workload behind it. Unlowered is slower, never wrong.
func walkPlanExprsIncludingDML(n Node, fn func(Expr)) {
	switch x := n.(type) {
	case *Update:
		walkPlanExprsIncludingDML(x.Child, fn)
		for _, m := range x.Members {
			walkPlanExprsIncludingDML(m, fn)
		}
		return
	case *Delete:
		walkPlanExprsIncludingDML(x.Child, fn)
		for _, m := range x.Members {
			walkPlanExprsIncludingDML(m, fn)
		}
		return
	case *Insert:
		walkPlanExprsIncludingDML(x.Source, fn)
		return
	}
	walkPlanExprs(n, fn)
}

// refKey identifies one distinct outer-value demand for slot dedup
// inside a single scope.
type refKey struct {
	scope  int // chain index of the scope that OWNS the value (0 = host of the outermost sublink)
	index  int
	source int16
	name   string
}

// lowerScope is one chain entry during lowering: the sublink plus the
// params it must receive from its host.
type lowerScope struct {
	h        *sublinkHandle
	slots    map[refKey]int
	parParam []int
	args     []Expr
}

// lowerSublinkTree analyses the sublink's subtree and, when every
// outer reference is resolvable, rewrites it. Atomic: on any doubt the
// subtree is left exactly as found (analysis mutates nothing).
func lowerSublinkTree(h *sublinkHandle, a *paramAlloc) {
	if !analyzeSublink(h.plan, 1) {
		return
	}
	rewriteSublinkPlan([]*lowerScope{{h: h, slots: map[refKey]int{}}}, a)
}

// analyzeSublink verifies (without mutating) that every OuterColumnRef
// in the plan of a sublink at chain depth `depth` (1 = outermost
// sublink being lowered) resolves within the lowered chain, that every
// nested sublink is either lowerable (recursed) or self-contained
// (excluded kinds), and that no LATERAL join scope intervenes.
func analyzeSublink(plan Node, depth int) bool {
	var fx lowerExprFn
	fx = func(e Expr) (Expr, bool, bool) {
		switch x := e.(type) {
		case *OuterColumnRef:
			return e, true, x.Level <= depth
		case *SubqueryExpr, *ExistsExpr, *InExpr:
			if h := handleFor(e); h != nil {
				if !analyzeSublink(h.plan, depth+1) {
					return e, true, false
				}
				// S4b fix: an IN's Operand and literal List evaluate in
				// the HOST scope (this plan), not inside the sublink —
				// handled=true above stops generic descent, so without
				// this explicit traversal an OuterColumnRef hiding in
				// the operand was invisible to the analysis: the
				// enclosing sublink got lowered (its eval site stopped
				// pushing OuterRows) and the un-lowered operand ref
				// dangled at runtime (matrix M21's XX000).
				if in, isIn := e.(*InExpr); isIn {
					if in.Operand != nil {
						if _, ok := lowerTraverseExpr(in.Operand, fx); !ok {
							return e, true, false
						}
					}
					for _, le := range in.List {
						if _, ok := lowerTraverseExpr(le, fx); !ok {
							return e, true, false
						}
					}
				}
				return e, true, true
			}
			// Row-constructor InExpr with a plan: excluded,
			// self-pushing at eval time.
			if in, isIn := e.(*InExpr); isIn && in.Plan != nil {
				if !excludedRefsWithin(in.Plan, 1) {
					return e, true, false
				}
			}
			// Sublink without a plan (literal IN list): descend
			// into operand/list normally.
			return e, false, true
		case *ArraySubqueryExpr:
			if x.Plan != nil && !excludedRefsWithin(x.Plan, 1) {
				return e, true, false
			}
			return e, true, true
		case *MultiAssignSubqRow:
			if x.Plan != nil && !excludedRefsWithin(x.Plan, 1) {
				return e, true, false
			}
			return e, true, true
		case *BinaryOp:
			// LATERAL hazard is a plan-shape property, not an expr
			// property — checked below via the node hook.
		}
		return e, false, true
	}
	return lowerTraverseNode(plan, fx) && !planContainsLateralJoin(plan)
}

// excludedRefsWithin reports whether an excluded sublink's plan
// references nothing beyond the scopes its own runtime pushes cover.
// `pushes` counts self-pushing eval sites enclosing a ref: the
// excluded sublink itself pushes one scope, and every nested sublink
// of ANY kind inside it stays unlowered (the pass never rewrites
// inside excluded plans), so each nested one pushes as well.
func excludedRefsWithin(plan Node, pushes int) bool {
	if planContainsLateralJoin(plan) {
		return false
	}
	return lowerTraverseNode(plan, func(e Expr) (Expr, bool, bool) {
		switch x := e.(type) {
		case *OuterColumnRef:
			return e, true, x.Level <= pushes
		case *SubqueryExpr:
			if x.Plan != nil {
				return e, true, excludedRefsWithin(x.Plan, pushes+1)
			}
		case *ExistsExpr:
			if x.Plan != nil {
				return e, true, excludedRefsWithin(x.Plan, pushes+1)
			}
		case *InExpr:
			if x.Plan != nil {
				return e, true, excludedRefsWithin(x.Plan, pushes+1)
			}
		case *ArraySubqueryExpr:
			if x.Plan != nil {
				return e, true, excludedRefsWithin(x.Plan, pushes+1)
			}
		case *MultiAssignSubqRow:
			if x.Plan != nil {
				return e, true, excludedRefsWithin(x.Plan, pushes+1)
			}
		}
		return e, false, true
	})
}

// selfContainedPlan reports, without mutating anything, whether every outer
// reference in plan resolves within the plan itself, given that `frames`
// enclosing frames are its own (M0122-0012 slice 91). It is the CTEScan arm's
// test of a CTE body, which the lowering walk never enters:
//   - an OuterColumnRef must have Level <= frames;
//   - a lateral Join drives its right child once per left row and pushes that
//     row as a frame (joinOp.openLateral), so its right child is walked one
//     frame deeper, as keptRebase.rebaseNode walks it — a parameterised
//     nested loop's probe key is such a ref, local to the body;
//   - a nested sublink's plan is walked one frame deeper (its eval site pushes
//     or binds that frame), and an IN's operand and list in this frame;
//   - an ExecParamRef refuses: a slot's binder cannot be told from here;
//   - every node or expression kind the walk does not model refuses, as in
//     the lowering walk itself.
func selfContainedPlan(plan Node, frames int) bool {
	var fx lowerExprFn
	fx = func(e Expr) (Expr, bool, bool) {
		switch x := e.(type) {
		case *OuterColumnRef:
			return e, true, x.Level <= frames
		case *ExecParamRef:
			return e, true, false
		case *SubqueryExpr:
			return e, true, x.Plan == nil || selfContainedPlan(x.Plan, frames+1)
		case *ExistsExpr:
			return e, true, x.Plan == nil || selfContainedPlan(x.Plan, frames+1)
		case *ArraySubqueryExpr:
			return e, true, x.Plan == nil || selfContainedPlan(x.Plan, frames+1)
		case *MultiAssignSubqRow:
			return e, true, x.Plan == nil || selfContainedPlan(x.Plan, frames+1)
		case *InExpr:
			if x.Plan == nil {
				return e, false, true
			}
			if x.Operand != nil {
				if _, ok := lowerTraverseExpr(x.Operand, fx); !ok {
					return e, true, false
				}
			}
			for _, le := range x.List {
				if _, ok := lowerTraverseExpr(le, fx); !ok {
					return e, true, false
				}
			}
			return e, true, selfContainedPlan(x.Plan, frames+1)
		}
		return e, false, true
	}
	hook := func(n Node) (bool, bool) {
		j, isJoin := n.(*Join)
		if !isJoin || !j.Lateral {
			return false, true
		}
		for _, p := range []Expr{j.Predicate, j.LeftKey, j.RightKey} {
			if _, ok := lowerTraverseExpr(p, fx); !ok {
				return true, false
			}
		}
		return true, selfContainedPlan(j.Left, frames) && selfContainedPlan(j.Right, frames+1)
	}
	return lowerTraverseNodeHooked(plan, fx, hook)
}

// planContainsLateralJoin reports whether any Join in the subtree has
// outer references in its RIGHT child — the shape the executor runs
// with the general-LATERAL per-iteration OuterRows push
// (operators_join_agg.go:270), which makes static Level bookkeeping
// unsound. Uses walkPlanExprs (the broad walker) for DETECTION only —
// over-detection is safe (a bail), under-detection is impossible for
// shapes the lowering traversal accepts, because that traversal bails
// on every node kind walkPlanExprs does not also cover.
func planContainsLateralJoin(plan Node) bool {
	found := false
	var walk func(Node)
	walk = func(n Node) {
		if n == nil || found {
			return
		}
		if j, ok := n.(*Join); ok {
			hasOuter := false
			walkPlanExprs(j.Right, func(e Expr) {
				if _, isO := e.(*OuterColumnRef); isO {
					hasOuter = true
				}
			})
			if hasOuter {
				found = true
				return
			}
		}
		for _, c := range lowerNodeChildren(n) {
			walk(c)
		}
	}
	walk(plan)
	return found
}

// lowerNodeChildren lists the child plan nodes for the LATERAL scan.
func lowerNodeChildren(n Node) []Node {
	switch x := n.(type) {
	case *Filter:
		return []Node{x.Child}
	case *Project:
		return []Node{x.Child}
	case *Aggregate:
		return []Node{x.Child}
	case *Sort:
		return []Node{x.Child}
	case *Limit:
		return []Node{x.Child}
	case *Distinct:
		return []Node{x.Child}
	case *DistinctOn:
		return []Node{x.Child}
	case *LockRows:
		return []Node{x.Child}
	case *Join:
		return []Node{x.Left, x.Right}
	case *NestedLoopIndexJoin:
		return []Node{x.Outer, x.Inner}
	case *SubqueryScan:
		// M0146-0005w: labelling pass-through — the subplan's own
		// subtree keeps its visibility to the lowering walkers, same
		// as when it sat unwrapped.
		return []Node{x.Child}
	case *Materialize:
		// M0146-0010: transparent wrapper — same visibility rule.
		return []Node{x.Child}
	}
	return nil
}

// slotFor returns the ParamExec slot through which chain[k] receives
// the value of outer reference `ref`, whose target scope sits `dist`
// hops above chain[k]'s plan scope (dist == ref.Level as seen from an
// expression directly inside chain[k]'s plan). Allocates and forwards
// through the chain on first demand; dedups per scope so one outer
// column referenced twice costs one slot.
func slotFor(chain []*lowerScope, k int, ref *OuterColumnRef, dist int, a *paramAlloc) int {
	sc := chain[k]
	key := refKey{scope: k - dist, index: ref.Index, source: ref.SourceTableIdx, name: ref.Name}
	if id, ok := sc.slots[key]; ok {
		return id
	}
	id := a.alloc()
	sc.slots[key] = id
	sc.parParam = append(sc.parParam, id)
	if dist == 1 {
		// Immediate host: evaluated by the eval site against the same
		// row OuterColumnRef{Level:1} used to resolve to.
		sc.args = append(sc.args, &ColumnRef{
			pos:            ref.pos,
			Index:          ref.Index - sc.h.pad,
			Name:           ref.Name,
			Type:           ref.Type,
			SourceTableIdx: ref.SourceTableIdx,
		})
	} else {
		// Forwarded deeper level: the host sublink supplies the value
		// through its own params and this scope's Arg reads that slot
		// — so Args are NOT always plain ColumnRefs (ch.04 §3.2).
		hostSlot := slotFor(chain, k-1, ref, dist-1, a)
		sc.args = append(sc.args, &ExecParamRef{pos: ref.pos, ID: hostSlot, Type: ref.Type})
	}
	return id
}

// rewriteSublinkPlan rewrites the innermost chain entry's plan:
// OuterColumnRefs become ExecParamRefs, nested lowerable sublinks
// recurse with the chain extended. Runs only after analyzeSublink
// approved the whole subtree, so every fx application succeeds by
// construction; the ok return is asserted anyway.
func rewriteSublinkPlan(chain []*lowerScope, a *paramAlloc) {
	k := len(chain) - 1
	sc := chain[k]
	var fx lowerExprFn
	fx = func(e Expr) (Expr, bool, bool) {
		switch x := e.(type) {
		case *OuterColumnRef:
			id := slotFor(chain, k, x, x.Level, a)
			return &ExecParamRef{pos: x.pos, ID: id, Type: x.Type}, true, true
		case *SubqueryExpr, *ExistsExpr, *InExpr:
			if h := handleFor(e); h != nil {
				if len(h.params()) > 0 {
					// A pull-up pre-lowered sublink (M0146-0015c): its
					// block was already renumbered into the flat space —
					// re-lowering would clobber ParParam/Args.
					return e, true, true
				}
				rewriteSublinkPlan(append(chain, &lowerScope{h: h, slots: map[refKey]int{}}), a)
				// S4b fix (mirror of analyzeSublink): the operand and
				// literal list are THIS plan's expressions — rewrite
				// their refs against the current chain position.
				if in, isIn := e.(*InExpr); isIn {
					if in.Operand != nil {
						if ne, ok := lowerTraverseExpr(in.Operand, fx); ok {
							in.Operand = ne
						} else {
							return e, true, false
						}
					}
					for i, le := range in.List {
						if ne, ok := lowerTraverseExpr(le, fx); ok {
							in.List[i] = ne
						} else {
							return e, true, false
						}
					}
				}
				return e, true, true
			}
			return e, false, true
		case *ArraySubqueryExpr, *MultiAssignSubqRow:
			// Excluded kinds keep their plans (and stack refs) as-is;
			// analysis proved they are self-contained.
			return e, true, true
		}
		return e, false, true
	}
	ok := lowerTraverseNode(sc.h.plan, fx)
	if !ok {
		// Cannot happen when analysis passed (same traversal); if it
		// ever does, the params recorded so far are still consistent
		// because slot IDs are never reused — but flag loudly.
		subplanLowerMismatches.Add(1)
		return
	}
	sc.h.setParams(sc.parParam, sc.args)
	derivedNonCorr := len(sc.parParam) == 0
	if sc.h.nonCorr() != derivedNonCorr {
		subplanLowerMismatches.Add(1)
		sc.h.setNC(derivedNonCorr)
	}
}

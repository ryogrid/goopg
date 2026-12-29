package optimizer

import (
	"sync/atomic"
)

// subplan_lower.go: the outer references of a sublink's plan become parameters,
// as SS_replace_correlation_vars and SS_process_sublinks (subselect.c) do it.
//
// A sublink gets ParParam, the PARAM_EXEC slots its plan reads, and Args, the
// expressions of the row it is evaluated for that fill them. The executor binds
// the slots and runs the plan without pushing that row on ctx.OuterRows, and its
// result cache is keyed by the bound values. Because Args are expressions of the
// sublink's own scope, relidsOfExpr counts them (as pull_varnos does) and every
// pass that moves a clause moves them with it.
//
// Sublinks are taken from the inside out. A reference to a level further out
// than the sublink's own row becomes an Arg that is itself such a reference, one
// level nearer, and so a parameter of the enclosing sublink: the values of an
// inner sublink's parameters show every outer row it depends on.
//
// A sublink is lowered as a whole or not at all, since the executor stops
// pushing the row. What cannot be lowered is one whose CTE reads an outer row:
// all references to the CTE share that plan. It stays on the ctx.OuterRows path.
//
// This runs on the finished statement, except for sublinks in clauses that the
// join search has to place (sublinkjoinclause.go, pulledsublink.go).

// subplanLowerMismatches counts sublinks whose recomputed correlation
// (len(ParParam) == 0) disagreed with the IsNonCorrelated flag computed
// at plan time. The param analysis is trusted (the flag is corrected);
// the counter exists so tests and debugging can notice drift.
var subplanLowerMismatches atomic.Int64

// SubplanLowerMismatches reports the number of IsNonCorrelated
// disagreements seen since process start. Test/debug API.
func SubplanLowerMismatches() int64 { return subplanLowerMismatches.Load() }

// paramAlloc is the per-statement flat slot allocator, kept in the planState.
type paramAlloc struct{ next int }

func (a *paramAlloc) alloc() int { id := a.next; a.next++; return id }

// sublinkHandle unifies the three lowerable sublink node kinds.
type sublinkHandle struct {
	plan      Node
	setPlan   func(Node)
	params    func() []int
	args      func() []Expr
	setParams func(parParam []int, args []Expr)
	nonCorr   func() bool
	setNC     func(bool)
	// pad is the sublink's OuterRowPad: its host row is a localized leaf
	// row, so an immediate-host argument indexes it pad columns lower
	// than the inner plan's FROM-cumulative reference (M0146-0130).
	pad int
	// hashed is where an EXISTS has its other plan, nil for other sublinks.
	hashed **InExpr
}

// handleFor returns a lowering handle for e, or nil when e is not a
// lowerable sublink: not a sublink at all, no plan, or the multi-column
// assignment of an UPDATE.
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
			args:      func() []Expr { return x.Args },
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
			args:      func() []Expr { return x.Args },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
			pad:       x.OuterRowPad,
			hashed:    &x.hashed,
		}
	case *InExpr:
		if x.Plan == nil {
			return nil
		}
		return &sublinkHandle{
			plan:      x.Plan,
			setPlan:   func(n Node) { x.Plan = n },
			params:    func() []int { return x.ParParam },
			args:      func() []Expr { return x.Args },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
		}
	case *ArraySubqueryExpr:
		if x.Plan == nil {
			return nil
		}
		return &sublinkHandle{
			plan:      x.Plan,
			setPlan:   func(n Node) { x.Plan = n },
			params:    func() []int { return x.ParParam },
			args:      func() []Expr { return x.Args },
			setParams: func(pp []int, a []Expr) { x.ParParam, x.Args = pp, a },
			nonCorr:   func() bool { return x.IsNonCorrelated },
			setNC:     func(b bool) { x.IsNonCorrelated = b },
		}
	}
	return nil
}

// lowerSubPlanParams is the pass entry: called once on the finished
// statement plan (Plan() in planner.go). Sublinks the walker cannot see keep
// working on the stack path — the pass never has to be complete, only sound.
func lowerSubPlanParams(root Node, a *paramAlloc) Node {
	if root == nil {
		return root
	}
	walkPlanExprsIncludingDML(root, func(e Expr) {
		h := handleFor(e)
		if h == nil || len(h.params()) > 0 {
			return
		}
		nonCorr := h.nonCorr()
		if lowerSublink(h, a, hostRowArg(h.pad)) && h.nonCorr() != nonCorr {
			subplanLowerMismatches.Add(1)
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
// that walker is shared by ten call sites, and one of them is not a
// detector that could absorb extra descent harmlessly:
// remapOuterRefsInSubplan (bushy.go) MUTATES OuterColumnRef.Index. DML nodes are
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
// measured workload behind it. An unlowered sublink is slower, and it reads
// the row as a whole: see readsWholeRow of the executor.
func walkPlanExprsIncludingDML(n Node, fn func(Expr)) {
	switch x := n.(type) {
	case *Update:
		walkPlanExprsIncludingDML(x.Child, fn)
		return
	case *Delete:
		walkPlanExprsIncludingDML(x.Child, fn)
		return
	case *Insert:
		walkPlanExprsIncludingDML(x.Source, fn)
		return
	case *Merge:
		if x.Tree != nil {
			walkPlanExprsIncludingDML(x.Source, fn)
			return
		}
	case *CTEDMLPrefix:
		for _, dml := range x.DMls {
			walkPlanExprsIncludingDML(dml, fn)
		}
		walkPlanExprsIncludingDML(x.Body, fn)
		return
	}
	walkPlanExprs(n, fn)
}

// outerArg gives the expression that supplies an outer reference, hops levels
// further out than the row the sublink is evaluated for.
type outerArg func(o *OuterColumnRef, hops int) (Expr, bool)

// hostRowArg is outerArg for a sublink evaluated for the row its references
// name, pad columns shorter (sublinkHandle.pad).
func hostRowArg(pad int) outerArg {
	return func(o *OuterColumnRef, hops int) (Expr, bool) {
		if hops > 0 {
			cp := *o
			cp.Level = hops
			return &cp, true
		}
		if o.Index == CTIDIndex {
			return &CTIDExpr{pos: o.pos}, true
		}
		return &ColumnRef{pos: o.pos, Index: o.Index - pad, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx}, true
	}
}

// outerRefKey identifies one outer value: the same value needs one slot.
type outerRefKey struct {
	hops   int
	index  int
	source int16
	name   string
}

// lowerSublink makes the outer references of h's plan, and of the sublinks in
// it, parameters. The plan is copied where it changes. False: h is unchanged.
func lowerSublink(h *sublinkHandle, a *paramAlloc, arg outerArg) bool {
	slots := map[outerRefKey]int{}
	var ids []int
	var args []Expr
	r := newPlanRewriter(nil)
	r.on = func(e Expr, depth int) (Expr, bool) {
		o, ok := e.(*OuterColumnRef)
		if !ok || o.Level <= depth {
			return e, false
		}
		hops := o.Level - depth - 1
		key := outerRefKey{hops, o.Index, o.SourceTableIdx, o.Name}
		i, ok := slots[key]
		if !ok {
			v, ok := arg(o, hops)
			if !ok {
				r.failed = true
				return e, false
			}
			i = len(ids)
			slots[key], ids, args = i, append(ids, a.alloc()), append(args, v)
		}
		return &ExecParamRef{pos: o.pos, ID: ids[i], Type: o.Type}, true
	}
	r.sublink = func(e Expr, depth int) (done, changed bool) {
		in := handleFor(e)
		if in == nil {
			return false, false
		}
		if len(in.params()) > 0 {
			return true, false
		}
		plan := in.plan
		if !lowerSublink(in, a, hostRowArg(in.pad)) {
			r.failed = true
			return true, false
		}
		in = handleFor(e)
		for i, v := range in.args() {
			in.args()[i], _ = r.on(v, depth)
		}
		return true, in.plan != plan || len(in.args()) > 0
	}
	r.leaveCTE = func(n *CTEScan, depth int) bool {
		if planEscapesBy(n.Child, depth+1, outerRefReachesPast) {
			r.failed = true
		}
		return true
	}
	plan := r.node(h.plan, 0)
	if r.failed {
		return false
	}
	h.setPlan(plan)
	h.setParams(ids, args)
	h.setNC(len(ids) == 0)
	if h.hashed != nil && *h.hashed != nil {
		*h.hashed = hashedByParams(*h.hashed, slots, ids)
	}
	return true
}

// hashedByParams gives the hashed form of an EXISTS the parameters of the other one
// for the columns of the outer row, as Args stay right where the row changes. nil: the
// other one does not read all of them.
func hashedByParams(in *InExpr, slots map[outerRefKey]int, ids []int) *InExpr {
	found := true
	operand, ok := cloneExprRefs(in.Operand, scopeVeto, exprRewriter{Rewrite: func(e Expr) Expr {
		c, isCol := e.(*ColumnRef)
		if !isCol {
			return e
		}
		i, ok := slots[outerRefKey{0, c.Index, c.SourceTableIdx, c.Name}]
		if !ok {
			found = false
			return e
		}
		return &ExecParamRef{pos: c.pos, ID: ids[i], Type: c.Type}
	}})
	if !ok || !found {
		return nil
	}
	cp := *in
	cp.Operand = operand
	return &cp
}

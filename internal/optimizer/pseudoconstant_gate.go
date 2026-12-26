package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
)

// gatePseudoconstantQuals is PG's gating plan for pseudoconstant quals
// (create_gating_plan, postgres/src/backend/optimizer/plan/createplan.c): a
// WHERE conjunct that reads nothing from the current query level and calls no
// volatile function has the same value for every row. PG does not evaluate it
// per row; it evaluates it once as a Result node's `resconstantqual`
// (`One-Time Filter:`) placed above the scan or join the qual belonged to, and
// the Result emits nothing when the qual is false or NULL. An uncorrelated
// sublink in such a qual is an InitPlan, run once.
//
//	SELECT a FROM t1 WHERE a > 1 AND EXISTS (SELECT 1 FROM t3)
//
//	Result
//	  One-Time Filter: (InitPlan 1).col1
//	  InitPlan 1
//	    ->  Seq Scan on t3
//	  ->  Seq Scan on t1
//	        Filter: (a > 1)
//
// The pass runs over one scope's FROM/WHERE tree after the join search and the
// post-hoc passes. It lifts pseudoconstant conjuncts out of the Filter chain at
// the top of that tree (the WHERE residual) and gates the tree with one Result
// above it. That is PG's placement for a WHERE-level pseudoconstant: its
// qualscope is the whole jointree. A pseudoconstant names no relation, so the
// join search cannot attribute it to a leaf and it always reaches this
// residual. The pass does not descend into the searched tree: leaf Filters
// there carry path costs and boundary maps, and a pseudoconstant below an
// outer join must stay where it is.
//
// Admission is a fail-closed whitelist (isPseudoconstantConjunct): at least one
// uncorrelated sublink, non-volatile function call or reference to an enclosing
// query level, and otherwise only constants and pure operators. A subquery that
// reads the outer row is opened again for the next one, and with it the gate.
func gatePseudoconstantQuals(node Node, cat catalog.Catalog) Node {
	if node == nil {
		return node
	}
	// M0146-0111: a constant FALSE or NULL WHERE conjunct makes the scope's
	// relation dummy (PG: relation_excluded_by_constraints for a base rel,
	// and a dummy input makes every inner join above it dummy —
	// set_dummy_rel_pathlist / is_dummy_rel). A dummy rel plans as a
	// childless Result whose resconstantqual is false: `Result  One-Time
	// Filter: false`, with nothing scanned or joined beneath it. The NOT
	// NULL reduction builds the same node for its always-false case.
	if hasConstantFalseConjunct(node) {
		schema := node.Output()
		dummy := &Result{
			pos:           node.Pos(),
			Targets:       identityResultTargets(schema),
			OneTimeFilter: &BooleanConst{pos: node.Pos(), Value: false},
			schema:        schema,
		}
		keepDroppedCTEs(dummy, node)
		return dummy
	}
	var gates []Expr
	rewritten := liftPseudoconstantConjuncts(node, cat, &gates)
	if len(gates) == 0 {
		return node
	}
	schema := rewritten.Output()
	targets := make([]Expr, len(schema))
	for i, c := range schema {
		targets[i] = &ColumnRef{pos: node.Pos(), Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	return &Result{
		pos:           node.Pos(),
		Targets:       targets,
		OneTimeFilter: combineAnd(gates),
		Child:         rewritten,
		schema:        schema,
	}
}

// liftPseudoconstantConjuncts removes the pseudoconstant conjuncts of the
// Filter chain at the top of n, appending them to gates, and returns the
// rewritten tree. A Filter left with no conjunct is spliced out.
func liftPseudoconstantConjuncts(n Node, cat catalog.Catalog, gates *[]Expr) Node {
	x, ok := n.(*Filter)
	if !ok {
		return n
	}
	var keep []Expr
	conjuncts := splitAnd(x.Predicate)
	for _, c := range conjuncts {
		if isPseudoconstantConjunct(c, cat) {
			*gates = append(*gates, c)
			continue
		}
		keep = append(keep, c)
	}
	child := liftPseudoconstantConjuncts(x.Child, cat, gates)
	if len(keep) == 0 {
		return child
	}
	if len(keep) == len(conjuncts) && child == x.Child {
		return x
	}
	cp := *x
	cp.Child = child
	cp.Predicate = combineAnd(keep)
	return &cp
}

// isPseudoconstantConjunct reports whether c is PG's pseudoconstant
// (is_pseudo_constant_clause: no Vars of the current level, no volatile
// functions) in the shape this pass admits: it contains at least one sublink,
// function call or outer reference, every sublink is uncorrelated (sublinkIsUncorrelated,
// binder-aware), no function is volatile (exprListHasVolatileBuiltin), and
// every other node is a constant or a pure operator from a known set. Any
// other node kind (a column, CTID, a whole-row reference, an unrecognised expression) makes it not pseudoconstant.
//
// A conjunct of constants and operators alone is left alone: PG's
// eval_const_expressions folds it, and a constant FALSE/NULL WHERE makes the
// relation dummy (a childless `Result  One-Time Filter: false`), which this
// pass does not model. M0146-0007h admitted the function-call arm: `now() =
// now()` (the 0007f pull-up's substituted join clause), `CURRENT_USER = …`
// and the like gate the scope as PG's do.
func isPseudoconstantConjunct(c Expr, cat catalog.Catalog) bool {
	parts := 0
	ok := true
	// scopeIgnore visits every same-scope slot, a sublink's operand included,
	// and does not descend into the sublink bodies, whose correlation is
	// decided by sublinkIsUncorrelated. An unrecognised node aborts the walk
	// (fail-closed).
	walked := walkExprRefs(c, scopeIgnore, exprVisitor{Visit: func(e Expr) bool {
		switch x := e.(type) {
		case *ExistsExpr:
			parts++
			if !sublinkIsUncorrelated(x.Plan, x.Args, x.ParParam) {
				ok = false
			}
		case *SubqueryExpr:
			parts++
			if !sublinkIsUncorrelated(x.Plan, x.Args, x.ParParam) {
				ok = false
			}
		case *InExpr:
			parts++
			if x.Plan == nil || !sublinkIsUncorrelated(x.Plan, x.Args, x.ParParam) {
				ok = false
			}
		case *FuncCall:
			if x.Star {
				ok = false
			}
			parts++
		case *OuterColumnRef:
			parts++
		case *BinaryOp, *UnaryOp, *BooleanConst, *IntegerConst, *NumericConst,
			*StringConst, *NullConst, *TypedStringLit, *IntervalLit, *CastExpr, *IsNullExpr, *IsBoolExpr:
		default:
			ok = false
		}
		return ok
	}})
	if !walked || !ok || parts == 0 {
		return false
	}
	return !exprListHasVolatileBuiltin([]Expr{c}, cat)
}

// SublinkIsInitPlan reports whether e is a sublink PG plans as an InitPlan: a
// value computed once per statement and read as `(InitPlan N).col1`, rather
// than a SubPlan evaluated per row. PG makes every uncorrelated EXPR or EXISTS
// sublink an initplan param (make_subplan, subselect.c). EXPLAIN uses this for
// the plan name and its subtree label, so the two always agree.
func SublinkIsInitPlan(e Expr) bool {
	switch x := e.(type) {
	case *SubqueryExpr:
		return x.IsNonCorrelated || x.ParamInitPlan
	case *ArraySubqueryExpr:
		// subselect.c make_subplan: an uncorrelated ARRAY_SUBLINK, like an
		// EXPR / ROWCOMPARE / MULTIEXPR one, becomes an initplan
		// (SS_make_initplan_from_plan) — evaluated once, charged as an
		// initplan, printed `InitPlan N` (M0122-0021).
		return x.IsNonCorrelated
	case *ExistsExpr:
		return sublinkIsUncorrelated(x.Plan, x.Args, x.ParParam)
	case *MultiAssignSubqRow:
		return x.IsNonCorrelated
	case *MultiAssignSubqElem:
		return x.Row.IsNonCorrelated
	}
	return false
}

// hasConstantFalseConjunct reports whether the Filter chain at the top of n
// (the scope's WHERE residual) holds a conjunct that is a constant FALSE or
// NULL — PG's eval_const_expressions folds such a WHERE to a constant, and
// a constant-false restriction empties the relation. A cast of either
// (`null::boolean`) is the same constant.
func hasConstantFalseConjunct(n Node) bool {
	for {
		f, ok := n.(*Filter)
		if !ok {
			return false
		}
		for _, c := range splitAnd(f.Predicate) {
			for {
				cast, isCast := c.(*CastExpr)
				if !isCast {
					break
				}
				c = cast.Operand
			}
			if b, ok := c.(*BooleanConst); ok && !b.Value {
				return true
			}
			if _, ok := c.(*NullConst); ok {
				return true
			}
		}
		n = f.Child
	}
}

// gateAppendMembers puts the one-time filter of an Append into its members: the
// condition belongs to the relation, and every child has a copy of it
// (apply_child_basequals, create_gating_plan). A subquery that was not pulled up
// keeps it above. This comes last, so that few passes have to look through the
// Results.
func gateAppendMembers(root Node) Node {
	seen := map[Node]bool{}
	var walk func(Node) Node
	walk = func(n Node) Node {
		if n == nil || seen[n] {
			return n
		}
		seen[n] = true
		if gate, ok := n.(*Result); ok && gate.OneTimeFilter != nil && passesColumnsThrough(gate) {
			below := gate.Child
			var over *Filter
			for f, ok := below.(*Filter); ok; f, ok = below.(*Filter) {
				if b, isConst := f.Predicate.(*BooleanConst); over == nil && !(isConst && b.Value) {
					over = f
				}
				below = f.Child
			}
			if so, ok := below.(*SetOp); ok && (isInheritanceAppendRel(so) || so.IsUnionAllAppendRel() || len(so.PartitionwiseParents) > 0) {
				gateMembers(so, gate.OneTimeFilter)
				// What the top of a query level carries goes on.
				if over != nil {
					n, over.InitPlanCharge = over, mergeCharge(over.InitPlanCharge, gate.InitPlanCharge)
				} else {
					n, so.InitPlanCharge = so, mergeCharge(so.InitPlanCharge, gate.InitPlanCharge)
				}
				seen[n] = true
			}
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
		setPlanChildrenInPlace(n, walk)
		return n
	}
	return walk(root)
}

func passesColumnsThrough(r *Result) bool {
	if r.Child == nil || len(r.Targets) != len(r.Child.Output()) {
		return false
	}
	for i, t := range r.Targets {
		if c, ok := t.(*ColumnRef); !ok || c.Index != i {
			return false
		}
	}
	return true
}

func gateMembers(so *SetOp, filter Expr) {
	for _, side := range []*Node{&so.Left, &so.Right} {
		if l, ok := (*side).(*SetOp); ok && l.All && l.Op == so.Op {
			gateMembers(l, filter)
			continue
		}
		out := (*side).Output()
		*side = &Result{pos: so.pos, Targets: identityResultTargets(out), OneTimeFilter: filter, Child: *side, schema: out}
	}
}

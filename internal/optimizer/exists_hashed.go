package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// A correlated EXISTS that did not become a join has two plans, as in make_subplan
// (subselect.c): the one that runs for each outer row, and one that reads the inner side
// once and makes a hash table of it. The first is priced while the query around it is
// planned; which one runs is decided at the end, when the number of outer rows is known
// (AlternativeSubPlan, fix_alternative_subplan of setrefs.c).
//
// The second is planned from the statement. rewriteExistsToAny takes the condition out of
// the first plan instead, which it cannot if a foreign scan or an index has it.

// planHashedExists is convert_EXISTS_to_ANY and the planning of its result: ANY over the
// inner sides of the `outer = inner` conditions of the body, nil if it has others that
// read the outer query.
func planHashedExists(body *parser.SelectStmt, negated bool, parent *resolveContext) *InExpr {
	st := planStateOf(parent.cat)
	if st == nil || !existsToAnyEnabled() || body == nil || body.Where == nil || body.With != nil {
		return nil
	}
	sub, ok := simplifyExistsQuery(body, parent.cat)
	if !ok {
		return nil
	}
	if readsPlannedCTE(sub, parent.cat) {
		return nil
	}
	keys, local, operands := hashedExistsKeys(sub, parent, st)
	if len(keys) == 0 {
		return nil
	}
	sub.Targets, sub.Where = keys, local
	noted := st.fdwErr
	defer func(saved bool) { st.hashedExists = saved }(st.hashedExists)
	st.hashedExists = st.hashedExists || noted == nil
	inner, err := planSelectWithParent(sub, parent.cat, parent, parent.settings, rtableScopeFrom(parent))
	if noted == nil && st.fdwErr == error(errFullJoinConditions) {
		st.fdwErr = nil // the condition that is taken out can have made it another join
		return nil
	}
	if err != nil {
		return nil // the other plan is a valid one, or reports it
	}
	if refs := escapingRefs(inner); !refs.ok || refs.own || refs.above || len(inner.Output()) != len(keys) {
		return nil
	}
	operand := operands[0]
	if len(operands) > 1 {
		row := &RowExpr{pos: body.Pos(), Elems: operands, Constructor: true}
		for _, o := range operands {
			row.Types = append(row.Types, exprType(o))
		}
		operand = row
	}
	return &InExpr{pos: body.Pos(), Operand: operand, Negated: negated, Plan: inner, IsNonCorrelated: true, UnknownEqFalse: true, cp: parent.settings.subPlanCosts()}
}

// readsPlannedCTE reports whether body reads a WITH query. The references of one are
// counted, and the count decides its plan, so such a body is planned once only.
func readsPlannedCTE(body *parser.SelectStmt, cat catalog.Catalog) bool {
	for name := range parser.BareNames(body) {
		if lookupPlannedCTE(cat, name) != nil {
			return true
		}
	}
	return false
}

// hashedExistsKeys divides the WHERE clause of an EXISTS body into the inner sides of its
// hash clauses, as a target list, what else it says, and the outer sides in the
// coordinates of parent. No keys: the body cannot be hashed.
func hashedExistsKeys(sub *parser.SelectStmt, parent *resolveContext, st *planState) (keys []parser.ResTarget, local parser.Expr, operands []Expr) {
	// Only names and types are wanted of the FROM clause.
	defer func(d *bool) { st.draft = d }(st.draft)
	st.draft = new(bool)
	scope := *parent
	scope.rtScope = newRtableScope()
	from := *sub
	from.Where = nil
	node, ctx, err := planPulledFrom(&from, false, &scope, parent.cat, parent.settings)
	if err != nil {
		return nil, nil, nil
	}
	if refs := escapingRefs(node); !refs.ok || refs.own || refs.above {
		return nil, nil, nil
	}
	for _, c := range splitParserAnd(sub.Where) {
		q, err := resolveExpr(c, ctx)
		if err != nil || exprListHasVolatileBuiltin([]Expr{q}, parent.cat) {
			return nil, nil, nil
		}
		if !exprReadsLevel(q, 1) {
			volatile := false
			walkSameScopeExprs(q, func(x Expr) {
				for _, p := range ExprSubplans(x) {
					volatile = volatile || planHasVolatileExpr(p, parent.cat)
				}
			})
			if volatile {
				return nil, nil, nil
			}
			if local == nil {
				local = c
			} else {
				local = parser.NewBinaryOp(c.Pos(), parser.OpAnd, local, c)
			}
			continue
		}
		written, ok := c.(*parser.BinaryOp)
		eq, isOp := q.(*BinaryOp)
		if !ok || !isOp || written.Op != parser.OpEq || eq.Op != parser.OpEq || eq.NoHash {
			return nil, nil, nil
		}
		outer, inner, innerWritten := eq.Left, eq.Right, written.Right
		if !exprReadsLevel(outer, 1) {
			outer, inner, innerWritten = eq.Right, eq.Left, written.Left
		}
		if exprReadsLevel(inner, 1) || exprHasSublinkPlan(outer) || !sameHashFamily(outer, inner, len(operands) == 0) {
			return nil, nil, nil
		}
		operand, ok := hostSideOf(outer, parent)
		if !ok {
			return nil, nil, nil
		}
		keys = append(keys, parser.ResTarget{Expr: innerWritten})
		operands = append(operands, operand)
	}
	if len(operands) > 1 {
		// The first one was let through as the only one.
		if r := operands[0]; hashFamilyOf(exprType(r)) == "" {
			return nil, nil, nil
		}
	}
	return keys, local, operands
}

// hostSideOf is the outer side of a condition as the query around the sublink has it.
func hostSideOf(e Expr, parent *resolveContext) (Expr, bool) {
	bad := false
	out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{Rewrite: func(x Expr) Expr {
		if o, isOuter := x.(*OuterColumnRef); isOuter {
			if o.Level != 1 || o.Index < 0 {
				bad = true
				return x
			}
			r := &ColumnRef{pos: o.pos, Index: o.Index, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx}
			if b, _ := virtualBinding(parent.bindings, r, parent.cat); b != nil {
				bad = true
			}
			return r
		}
		if len(ExprSubplans(x)) > 0 {
			bad = true
		}
		return x
	}})
	return out, ok && !bad && !readsBodyRow(e)
}

// readsBodyRow says that an outer side reads the body's own relations, too.
func readsBodyRow(e Expr) bool {
	own := false
	walkSameScopeExprs(e, func(x Expr) {
		if _, ok := x.(*ColumnRef); ok {
			own = true
		}
		if _, ok := x.(*CTIDExpr); ok {
			own = true
		}
		if _, ok := x.(*TableOidExpr); ok {
			own = true
		}
	})
	return own
}

// sameHashFamily says that values of the two sides are equal exactly if their hash keys
// are. A single key of any other type is compared as `x IN (SELECT …)` is.
func sameHashFamily(a, b Expr, single bool) bool {
	ta, tb := exprType(a), exprType(b)
	fa, fb := hashFamilyOf(ta), hashFamilyOf(tb)
	if fa == "" && fb == "" {
		return single && ta.Name != "" && ta.Name != "unknown" && ta.Name == tb.Name && ta.IsArray == tb.IsArray
	}
	if fa == "bpchar" {
		// The padding is known by the declared column.
		_, colA := a.(*OuterColumnRef)
		_, colB := b.(*ColumnRef)
		return fa == fb && colA && colB
	}
	return fa == fb
}

func hashFamilyOf(t catalog.Type) string {
	if t.IsArray {
		return ""
	}
	switch name := strings.ToLower(t.Name); name {
	case "int2", "int4", "int8", "smallint", "int", "integer", "bigint", "numeric", "decimal":
		return "numeric"
	case "text", "varchar", "character varying":
		return "text"
	case "bpchar", "char", "character":
		return "bpchar"
	case "bool", "boolean":
		return "bool"
	case "date", "bytea", "timestamp", "timestamptz":
		return name
	}
	return ""
}

// hashedExistsIn lists the second plans in a finished plan, those in them included.
func hashedExistsIn(root Node) []*InExpr {
	var out []*InExpr
	seen := map[*InExpr]bool{}
	var in func(Node)
	in = func(n Node) {
		forEachPlanNodeDeep(n, func(n Node) {
			for _, ref := range NodeSublinks(n) {
				if ex, ok := ref.Expr.(*ExistsExpr); ok && ex.hashed != nil && !seen[ex.hashed] {
					seen[ex.hashed] = true
					out = append(out, ex.hashed)
					in(ex.hashed.Plan)
				}
			}
		})
	}
	in(root)
	return out
}

// chooseSubPlans is fix_alternative_subplan for the places where goopg evaluates an EXISTS
// for each row: conditions and target lists.
func chooseSubPlans(root Node) {
	forEachPlanNodeDeep(root, func(n Node) {
		qual := func(e *Expr, row Schema) {
			*e = chooseSubPlansOf(*e, row, func() float64 { return 2 * legacyDisplayCostOf(n).PlanRows })
		}
		if x, ok := n.(*Filter); ok && x.Child != nil {
			qual(&x.Predicate, x.Child.Output())
		}
		if x, ok := n.(*Join); ok && x.Left != nil && x.Right != nil {
			qual(&x.Predicate, joinedRowSchema(x.Left, x.Right))
		}
		if x, ok := n.(*NestedLoopIndexJoin); ok && x.Outer != nil && x.Inner != nil {
			qual(&x.Predicate, joinedRowSchema(x.Outer, x.Inner))
		}
		if x, ok := n.(*IndexScan); ok {
			qual(&x.Cond, x.Output())
		}
		if x, ok := n.(*IndexOnlyScan); ok {
			qual(&x.Cond, x.Output())
		}
		if x, ok := n.(*BitmapHeapScan); ok {
			qual(&x.Cond, x.Output())
		}
		if x, ok := n.(*Project); ok && x.Child != nil {
			for i := range x.Targets {
				x.Targets[i] = chooseSubPlansOf(x.Targets[i], x.Child.Output(), func() float64 { return legacyDisplayCostOf(n).PlanRows })
			}
		}
	})
}

// chooseSubPlansOf does it for one expression, which is evaluated for times rows.
func chooseSubPlansOf(e Expr, row Schema, times func() float64) Expr {
	any := false
	walkSameScopeExprs(e, func(x Expr) {
		if ex, ok := x.(*ExistsExpr); ok && ex.hashed != nil {
			any = true
		}
	})
	if !any {
		return e
	}
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if ex, ok := x.(*ExistsExpr); ok {
			if in := ex.choose(row, times()); in != nil {
				return in
			}
		}
		return x
	}})
	if !ok {
		return e
	}
	return out
}

// choose returns the hashed form of the sublink if it is not dearer for the given number
// of rows.
func (x *ExistsExpr) choose(row Schema, times float64) *InExpr {
	h := x.hashed
	if h == nil || len(x.Args) != len(x.ParParam) || !inSubPlanHashed(h) {
		return nil
	}
	x.HasHashedForm = true
	startup, each := subPlanCostOps(x.Plan, sublinkExists, len(x.ParParam) > 0)
	pc := legacyDisplayCostOf(h.Plan)
	hashStartup, hashEach := pc.TotalCost/pgBootCPUOperatorCost+pc.PlanRows, 1.0
	if r, ok := h.Operand.(*RowExpr); ok {
		hashEach = float64(len(r.Elems))
	}
	if hashStartup+times*hashEach > startup+times*each {
		return nil
	}
	found := true
	operand, ok := cloneExprRefs(h.Operand, scopeVeto, exprRewriter{Rewrite: func(e Expr) Expr {
		if c, isCol := e.(*ColumnRef); isCol {
			i, ok := resolveHostColumnIdx(row, c.Name, c.Index-x.OuterRowPad)
			found = found && ok
			c.Index = i
		}
		if p, isParam := e.(*ExecParamRef); isParam { // hashedByParams
			i := slices.Index(x.ParParam, p.ID)
			if i >= 0 {
				if arg, ok := cloneExprRefs(x.Args[i], scopeIgnore, exprRewriter{Rewrite: func(a Expr) Expr { return a }}); ok {
					return arg
				}
			}
			found = false
		}
		return e
	}})
	if !ok || !found {
		return nil
	}
	in := *h
	in.pos, in.Operand, in.Negated = x.pos, operand, x.Negated
	return &in
}

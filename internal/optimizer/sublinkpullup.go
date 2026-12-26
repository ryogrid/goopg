package optimizer

// Sublink pull-up admissibility — M0142-0008a-3i-route-a step 1.
//
// This file answers ONE question about an unplanned sublink body: may it be
// flattened into the enclosing query's join list, or must it stay a plan of
// its own? It is goopg's port of `is_simple_subquery`
// (postgres/src/backend/optimizer/prep/prepjointree.c:1807), the gate
// `pull_up_subqueries` (:1083) consults before pulling a subquery RTE into
// the parent's range table.

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// sublinkBodyIsSimpleIn is sublinkBodyIsSimple with the catalog, which tells a
// set-returning function of the target list from the others.
func sublinkBodyIsSimpleIn(s *parser.SelectStmt, cat catalog.Catalog) bool {
	return sublinkBodyIsPlain(s, cat) && sublinkBodyFromIsFlat(s)
}

// sublinkBodyIsPlain is sublinkBodyIsSimpleIn whatever the FROM list is.
func sublinkBodyIsPlain(s *parser.SelectStmt, cat catalog.Catalog) bool {
	if s == nil {
		return false
	}
	// A grouping node stands for `( operand )` and holds no clauses of its
	// own; its value is the operand's. Refuse rather than descend — the
	// trailing ORDER BY/LIMIT it may carry belongs to the node ABOVE the
	// parenthesised query (see parser.SelectStmt.SetOpOperand), so the
	// answer for the pair is not the answer for the operand.
	if s.SetOpOperand != nil {
		return false
	}
	// `subquery->setOperations`.
	if s.SetOp != nil {
		return false
	}
	// `subquery->cteList`.
	if s.With != nil {
		return false
	}
	// `subquery->groupClause` / `groupingSets` / `havingQual`.
	if len(s.GroupBy) > 0 || s.Having != nil {
		return false
	}
	// `subquery->sortClause`.
	if len(s.OrderBy) > 0 {
		return false
	}
	// `subquery->distinctClause` — goopg splits plain DISTINCT from
	// DISTINCT ON across two fields; upstream has one clause for both.
	if s.Distinct || len(s.DistinctOn) > 0 {
		return false
	}
	// `subquery->limitCount` / `limitOffset`. WithTies cannot be set without
	// a Limit, but it is checked anyway so the arm does not silently depend
	// on that invariant holding.
	if s.Limit != nil || s.Offset != nil || s.WithTies {
		return false
	}
	// `subquery->hasForUpdate`. Upstream's comment: pulling up would make
	// the locking occur semantically higher than it should.
	if len(s.Locking) > 0 {
		return false
	}
	// A VALUES body has no FROM items to splice — see the header.
	if len(s.ValuesRows) > 0 {
		return false
	}
	// A body with no relation at all (`SELECT 1` with no FROM) likewise
	// offers the join search nothing.
	if len(s.From) == 0 && len(s.FromExprs) == 0 {
		return false
	}
	// `subquery->hasAggs` / `hasWindowFuncs` / `hasTargetSRFs`. goopg's
	// parser sets no such summary flags, so they are derived here from the
	// only two places a sublink body can carry one: its target list and its
	// WHERE. (GROUP BY/HAVING/ORDER BY are already refused above, so an
	// aggregate hiding in one of those cannot reach this point.) The SRF arm
	// is deliberately conservative — see selectListOrQualDisqualifies.
	return !selectListOrQualDisqualifies(s, cat)
}

// sublinkBodyFromIsFlat reports whether every FROM item in the body is a bare
// catalog table — the only thing step 2's splice can re-emit as a real outer
// join-list leaf. This is upstream's `pull_up_subqueries` shape constraint
// restated for goopg's AST: upstream walks the subquery's jointree and pulls
// each `RTE_RELATION` up, so anything that is not a bare relation entry —
// derived table, table function, LATERAL item — is not pullable.
//
// A USING/NATURAL join inside the body is refused for a goopg-specific
// reason: merged join columns share one output slot (`JOIN USING` drops the
// right column from the combined schema), so the body's own leaf-concat
// coordinates no longer line up with a plain scan-per-leaf decomposition.
// An OUTER join inside the body is refused because pooling its ON quals into
// a flat conjunct list would silently convert it to an inner join.
func sublinkBodyFromIsFlat(s *parser.SelectStmt) bool {
	for _, rv := range s.From {
		if !rangeVarIsPlainTable(rv) {
			return false
		}
	}
	for _, f := range s.FromExprs {
		if !rangeVarIsPlainTable(f.Base) {
			return false
		}
		for _, j := range f.Joins {
			if j.Type != parser.JoinInner && j.Type != parser.JoinCross {
				return false
			}
			if j.Natural || len(j.Using) > 0 {
				return false
			}
			if !rangeVarIsPlainTable(j.Right) {
				return false
			}
		}
	}
	return true
}

// rangeVarIsPlainTable is true only for `name [AS alias]` — a real relation
// reference. Anything else that can occupy a RangeVar slot (derived table,
// table function, LATERAL marker) disqualifies the whole body.
//
// A derived table, VALUES or function is a leaf too: planFromClause pulls a
// simple one up into its own leaves, as pull_up_subqueries does, and any other is
// one leaf of the outer search. flattenPulledBodyTree refuses one that reads
// another relation.
func rangeVarIsPlainTable(rv parser.RangeVar) bool {
	return (rv.Name != "" || rv.Subquery != nil || rv.TableFunc != nil) && !rv.Lateral
}

// selectListOrQualDisqualifies reports whether the body's target list or WHERE
// clause carries parse-tree evidence for one of upstream's three summary
// flags: `hasAggs`, `hasWindowFuncs` or `hasTargetSRFs`.
//
// The first two are decided precisely — an aggregate name, an `OVER`, a
// `WITHIN GROUP` or a `FILTER` decoration.
//
// `hasTargetSRFs` is decided CONSERVATIVELY, and the asymmetry is deliberate.
// goopg has no `proretset` equivalent for built-in functions: user routines
// carry `catalog.Routine.ReturnsSet`, but every built-in set-returning
// function (`generate_series`, `unnest`, the `json_*` family, …) is handled by
// name in the planner, and the only name predicate that exists
// (`isNestedSRFName`, planner.go:5364) covers `generate_series` alone. There
// is therefore no lookup — with or without a catalog argument — that can
// positively classify an arbitrary call as non-set-returning.
//
// So ANY function call in the TARGET LIST disqualifies the body. That is
// blunter than upstream, which pulls up `select upper(a) from t` happily, and
// the cost is real but one-directional: goopg forgoes pull-up opportunities
// it could legally take, and never pulls up a body whose row count the
// enclosing join cannot reproduce. A wrong answer in the other direction
// would silently change results, which is not a trade this predicate is
// allowed to make.
//
// The WHERE clause is NOT subject to the blunt rule — a set-returning call in
// a qual is an error in PG, so the only thing to look for there is the
// aggregate/window evidence.
//
// The narrowing fix, when someone needs it: a built-in SRF registry that
// `isNestedSRFName` and this predicate share. Tracked in the deferral ledger.
func selectListOrQualDisqualifies(s *parser.SelectStmt, cat catalog.Catalog) bool {
	if cat != nil {
		for _, t := range s.Targets {
			if exprHasAggregate(t.Expr) || exprHasUserAggregate(t.Expr, cat) || analyzer.ExprHasSRF(t.Expr, cat) || parserExprHasWindowFunc(t.Expr) {
				return true
			}
		}
		return exprHasAggregate(s.Where)
	}
	found := false
	aggOrWindow := func(fc *parser.FuncCall) error {
		if fc == nil {
			return nil
		}
		if fc.Over != nil || len(fc.WithinGroup) > 0 || fc.Filter != nil || isAggregateFuncName(fc) {
			found = true
		}
		return nil
	}
	// Target list: any call at all, for the reason in the header.
	anyCall := func(fc *parser.FuncCall) error {
		if fc != nil {
			found = true
		}
		return nil
	}
	for _, t := range s.Targets {
		_ = walkExpr(t.Expr, anyCall)
		if found {
			return true
		}
	}
	_ = walkExpr(s.Where, aggOrWindow)
	return found
}

// exprHasSublinkPlan reports whether an expression contains any sublink
// node. A planned sublink's `.Plan` reads `OuterColumnRef{Level:1}` in
// body-concat coordinates that only stay valid while the body evaluates
// as one unit — once the body is decomposed into search leaves those
// coordinates have no frame. Detection goes through ExprSubplans (the
// exprChildSlots slotInnerPlan/slotSubqRow enumeration), so every sublink
// kind the traversal layer knows about is covered without a new
// hand-written type switch, while an `InExpr` that is merely an
// `IN (…)` list — same-scope slots only — correctly does not trip it.
func exprHasSublinkPlan(e Expr) bool {
	found := false
	walkExprTree(e, func(x Expr) {
		if len(ExprSubplans(x)) > 0 {
			found = true
		}
	})
	return found
}

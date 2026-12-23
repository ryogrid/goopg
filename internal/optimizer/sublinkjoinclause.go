package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// sublinkjoinclause.go: the correlated sublinks in the clauses of a join search.
//
// PG replaces the outer references of a sublink by Params whose args are Vars of
// the scope the sublink stands in, before deconstruct_jointree, so pull_varnos
// counts them toward the clause's relids (distribute_qual_to_rels, initsplan.c).
// TPC-H Q17's `l_quantity < (SELECT 0.2 * avg(l_quantity) FROM lineitem WHERE
// l_partkey = p_partkey)` therefore is a join clause of {lineitem, part},
// evaluated as the Hash Join's Join Filter.
//
// goopg plans the sublink's body with OuterColumnRefs, which hold a position in
// the statement's row that no search step translates. lowerSublink gives such a
// clause its references as Args before the search looks at the clause.

// lowerClauseSublinks returns the clauses with the sublinks that read this
// scope's row lowered. A clause whose sublinks cannot be lowered is left as it
// was: a WHERE clause then stays above the searched tree, and the search declines
// an outer join with such a condition.
//
// Clauses of the WHERE (where) that the post-search unnest makes joins of keep
// their correlation, which that pass reads. So do clauses on one relation that
// partitionConjunctsForJoinPlanning places as they are.
func lowerClauseSublinks(clauses []Expr, where bool, scans []Node, spans []leafSpan, ctx *resolveContext) []Expr {
	if len(spans) < 2 {
		return clauses
	}
	var out []Expr
	for i, c := range clauses {
		if !sublinkReadsRow(c) || where && postSearchUnnests(c, ctx.cat) {
			continue
		}
		cl, ok := cloneExprRefs(c, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr { return n }})
		if !ok || !rebaseQualKeptSubplans(cl, nil, nil, len(ctx.schema), ctx, nil, nil) ||
			sublinkReadsRow(cl) || !sublinkArgsMatchLeaves(cl, scans, spans, ctx) {
			continue
		}
		if rs, ok := relidsOfExpr(cl, spans); ok && relLevel(rs) < 2 && correlatedScalarSublinkLeaf(c, spans) >= 0 {
			continue
		}
		if out == nil {
			out = append([]Expr(nil), clauses...)
		}
		out[i] = keptExistsToAnyQual(cl)
	}
	if out == nil {
		return clauses
	}
	return out
}

// postSearchUnnests reports whether unnestSubqueriesInPlan makes a join of the
// clause c.
func postSearchUnnests(c Expr, cat catalog.Catalog) bool {
	if !subqueryUnnestEnabled() {
		return false
	}
	negated := false
	if u, isNot := c.(*UnaryOp); isNot && u.Op == parser.OpNot {
		c, negated = u.Operand, true
	}
	switch x := c.(type) {
	case *InExpr:
		return !negated && canUnnestInExpr(x, cat)
	case *ExistsExpr:
		return canUnnestExistsExpr(x, cat)
	}
	return false
}

// exprCarriesSublink reports whether e holds a sublink at this scope. Such a
// clause is a hash key only when paramExecScalarSublinksOnly admits it, and
// never a merge key (restrictInfo.subplanKey).
func exprCarriesSublink(e Expr) bool {
	found := false
	walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if len(ExprSubplans(n)) > 0 {
				found = true
			}
			return !found
		},
	})
	return found
}

// paramExecScalarSublinksOnly reports whether every sublink e holds is a
// scalar SubPlan already lowered to PARAM_EXEC form: its outer references are
// same-scope Args (one per ParParam), and its body reads nothing from outside
// beyond those parameters. Such a SubPlan is an expression of its Args alone,
// so an equality over it can key a hash join on the side its Args come from,
// as PG hashes on `(SubPlan 1) = ps_supplycost` in TPC-H Q2 (M0146-0207).
// The executor evaluates a key against the merged row of its side, which is
// where the Args point.
func paramExecScalarSublinksOnly(e Expr) bool {
	found, ok := false, true
	walked := walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if !ok || len(ExprSubplans(n)) == 0 {
				return ok
			}
			x, isSub := n.(*SubqueryExpr)
			if !isSub || x.Plan == nil || len(x.Args) == 0 || len(x.Args) != len(x.ParParam) ||
				planHasOuterRef(x.Plan) {
				ok = false
				return false
			}
			found = true
			return true
		},
		OnUnknown: func(Expr) { ok = false },
	})
	return walked && ok && found
}

// sublinkReadsRow reports whether a sublink of e reads this scope's row through
// an OuterColumnRef. Its position is that of the statement's row and no search
// step translates it, so such a clause may only be evaluated above the searched
// tree, or with those references as Args.
func sublinkReadsRow(e Expr) bool {
	raw := false
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		for _, p := range ExprSubplans(n) {
			if !raw && planHasOuterRef(p) {
				walkPlanExprsDeep(p, 1, func(x Expr, depth int) {
					if o, ok := x.(*OuterColumnRef); ok && o.Level == depth {
						raw = true
					}
				})
			}
		}
		return !raw
	}})
	return raw
}

// sublinkArgsMatchLeaves reports whether every column that a sublink of e has as
// an Arg is the column of that position in the leaf.
func sublinkArgsMatchLeaves(e Expr, scans []Node, spans []leafSpan, ctx *resolveContext) bool {
	good := true
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		h := handleFor(n)
		if h == nil {
			return good
		}
		for _, a := range h.args() {
			if _, outer := a.(*OuterColumnRef); outer {
				continue
			}
			cr, isCol := a.(*ColumnRef)
			good = good && isCol
			if !good {
				break
			}
			leaf := tableForCol(cr, spans)
			good = leaf >= 0 && leaf < len(scans) && leaf < len(ctx.bindings) && ctx.bindings[leaf].offset == spans[leaf].lo
			if good {
				out, at := scans[leaf].Output(), cr.Index-spans[leaf].lo
				good = at < len(out) && strings.EqualFold(out[at].Name, cr.Name)
			}
		}
		return good
	}})
	return good
}

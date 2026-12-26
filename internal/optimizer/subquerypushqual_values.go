package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// A sublink that reads no row of the query, `(SELECT max(tot) FROM r)`, is an InitPlan
// in PostgreSQL: a condition with its value moves into a subquery like one with a
// parameter (qual_is_pushdown_safe). Here it is planned in the query that it is written
// in, where its names and the rights of its tables belong, and the moved condition has
// a parameter with a negative number for it.

// valueSublink is a sublink that a condition has replaced by the parameter ref.
type valueSublink struct {
	ref  *parser.ParamRef
	expr parser.Expr
}

// withoutValueSublinks is c with parameters for its scalar sublinks. They get
// their number from planValues.
func withoutValueSublinks(c parser.Expr, st *planState) (parser.Expr, []valueSublink) {
	if st == nil || !hasParserSublink(c) {
		return c, nil
	}
	var values []valueSublink
	out, _ := replaceParserExprs(c, func(e parser.Expr) (parser.Expr, bool, bool) {
		switch e.(type) {
		case *parser.SubqueryExpr, *parser.ArraySubqueryExpr:
			ref := parser.NewParamRef(e.Pos(), -1)
			values = append(values, valueSublink{ref, e})
			return ref, true, true
		}
		return nil, false, true
	})
	return out, values
}

// planValues plans the sublinks that withoutValueSublinks has just found. It fails if
// one of them reads a row of a query further out, or is a row.
func (st *planState) planValues(values []valueSublink, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) bool {
	planned := make([]Expr, 0, len(values))
	for _, v := range values {
		var body *parser.SelectStmt
		_, array := v.expr.(*parser.ArraySubqueryExpr)
		if array {
			body = v.expr.(*parser.ArraySubqueryExpr).Inner
		} else {
			body = v.expr.(*parser.SubqueryExpr).Inner
		}
		plan, err := planSelectWithParent(body, cat, nil, ps, scope)
		if err != nil || len(plan.Output()) != 1 || planHasOuterRef(plan) {
			return false // if this is an error of the user, planning the query finds it
		}
		if array {
			planned = append(planned, &ArraySubqueryExpr{pos: v.expr.Pos(), Plan: plan, IsNonCorrelated: true})
		} else {
			planned = append(planned, &SubqueryExpr{pos: v.expr.Pos(), Plan: plan, IsNonCorrelated: true})
		}
	}
	for i, e := range planned {
		st.values = append(st.values, e)
		values[i].ref.Number = -len(st.values)
	}
	return true
}

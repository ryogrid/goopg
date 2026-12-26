package optimizer

import (
	"reflect"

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

// movedInward is c, which has moved into a subquery, with copies of its values that know
// that the query they belong to is levels further out. The copies have the same plan,
// so it still runs once.
func (st *planState) movedInward(c parser.Expr, levels int) parser.Expr {
	if st == nil || len(st.values) == 0 {
		return c
	}
	out, _ := replaceParserExprs(c, func(e parser.Expr) (parser.Expr, bool, bool) {
		ref, ok := e.(*parser.ParamRef)
		if !ok || ref.Number >= 0 {
			return nil, false, true
		}
		moved := shallowExpr(st.values[-ref.Number-1])
		*moved.(interface{ level() *int }).level() += levels
		st.values = append(st.values, moved)
		return parser.NewParamRef(ref.Pos(), -len(st.values)), true, true
	})
	return out
}

func shallowExpr(e Expr) Expr {
	v := reflect.ValueOf(e)
	cp := reflect.New(v.Elem().Type())
	cp.Elem().Set(v.Elem())
	return cp.Interface().(Expr)
}

// valueLevel is in the sublinks that planValues makes. outward is the number of query
// levels between the sublink and the one that it belongs to: PostgreSQL makes the InitPlan
// of a condition before the condition moves.
type valueLevel struct{ outward int }

func (v *valueLevel) level() *int { return &v.outward }

func outwardOf(e Expr) int {
	if v, ok := e.(interface{ level() *int }); ok {
		return *v.level()
	}
	return 0
}

// MovedInward says that a sublink belongs to a query further out than the one it is in.
func MovedInward(e Expr) bool { return outwardOf(e) > 0 }

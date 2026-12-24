package optimizer

import (
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// CheckExecuteParam refuses what an argument of EXECUTE cannot contain
// (EXPR_KIND_EXECUTE_PARAMETER in parse_expr.c, parse_agg.c, parse_func.c).
func CheckExecuteParam(e parser.Expr, cat catalog.Catalog) error {
	var refused error
	refuse := func(x parser.Expr, code, message string) bool {
		refused = &PlanError{Code: code, Pos: x.Pos(), Message: message}
		return true
	}
	parserExprHasNode(reflect.ValueOf(&e), 0, func(x any) bool {
		switch x := x.(type) {
		case *parser.SelectStmt:
			return refuse(e, "0A000", "cannot use subquery in EXECUTE parameter")
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			return refuse(x.(parser.Expr), "0A000", "cannot use subquery in EXECUTE parameter")
		case *parser.GroupingCall:
			return refuse(x, "42803", "grouping operations are not allowed in EXECUTE parameters")
		case *parser.FuncCall:
			switch {
			case x.Over != nil:
				return refuse(x, "42P20", "window functions are not allowed in EXECUTE parameters")
			case isAggCall(x, cat):
				return refuse(x, "42803", "aggregate functions are not allowed in EXECUTE parameters")
			case analyzer.IsSRFCall(x, cat):
				return refuse(x, "0A000", "set-returning functions are not allowed in EXECUTE parameters")
			}
		}
		return false
	})
	return refused
}

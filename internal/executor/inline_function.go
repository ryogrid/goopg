package executor

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

func init() {
	optimizer.InlineBody = inlineBody
	optimizer.InlineError = inlineError
	optimizer.InlineQuery = inlineQuery
}

// inlineQuery is optimizer.InlineQuery.
func inlineQuery(cat catalog.Catalog, r *catalog.Routine) *optimizer.InlinedQuery {
	read := func() *parser.SelectStmt {
		stmts, err := parser.Parse(r.Body)
		if err != nil || len(stmts) != 1 {
			return nil
		}
		sel, _ := stmts[0].(*parser.SelectStmt)
		return sel
	}
	sel := read()
	if sel == nil {
		return nil
	}
	sess, ok := optimizer.FdwSessionOf(cat).(*Context)
	if !ok || sess == nil || checkRoutineExecute(sess, r, r.Name) != nil {
		return &optimizer.InlinedQuery{Query: sel}
	}
	types, names := routineInputParams(r)
	child := *sess
	if child.PlanCatalog == nil {
		child.PlanCatalog = optimizer.SessionCatalog(cat)
	}
	bindRoutineScope(&child, r, types)
	bound, _ := bindSQLFuncParams(&child, sel, r.Name, names).(*parser.SelectStmt)
	subst := func(args []parser.Expr) *parser.SelectStmt {
		stmt := bindSQLFuncParams(&child, read(), r.Name, names)
		out, _ := rewriteExprValue(reflect.ValueOf(stmt), func(e parser.Expr) (parser.Expr, bool) {
			if p, ok := e.(*parser.ParamRef); ok && p.Number >= 1 && p.Number <= len(args) {
				arg := args[p.Number-1]
				if r.InputCollation != "" && len(r.BodyPath) == 0 && optimizer.Collatable(cat, types[p.Number-1]) {
					c := parser.NewCollateExpr(arg.Pos(), arg, parser.ObjectName{Name: r.InputCollation})
					c.Implicit = true
					return c, true
				}
				return arg, true
			}
			return nil, false
		}, 0)
		sel, _ := out.Interface().(*parser.SelectStmt)
		return sel
	}
	return &optimizer.InlinedQuery{Query: bound, Cat: ctxPlanCatalog(&child), Params: types, Subst: subst}
}

// inlineBody is optimizer.InlineBody.
func inlineBody(cat catalog.Catalog, r *catalog.Routine) (parser.Expr, catalog.Catalog) {
	stmts, err := parser.Parse(r.Body)
	if err != nil || len(stmts) != 1 {
		return nil, nil
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok || !isBareExpression(sel) {
		return nil, nil
	}
	sess, ok := optimizer.FdwSessionOf(cat).(*Context)
	if !ok || sess == nil || checkRoutineExecute(sess, r, r.Name) != nil {
		return sel.Targets[0].Expr, nil
	}
	types, names := routineInputParams(r)
	child := *sess
	if child.PlanCatalog == nil {
		child.PlanCatalog = optimizer.SessionCatalog(cat)
	}
	bindRoutineScope(&child, r, types)
	sel, ok = bindSQLFuncParams(&child, sel, r.Name, names).(*parser.SelectStmt)
	if !ok {
		return nil, nil
	}
	return sel.Targets[0].Expr, ctxPlanCatalog(&child)
}

// isBareExpression reports whether s is `SELECT expression` and nothing else, without a
// subquery or a window function in the expression.
func isBareExpression(s *parser.SelectStmt) bool {
	if s.With != nil || s.Distinct || len(s.DistinctOn) > 0 || len(s.Targets) != 1 || len(s.From) > 0 || len(s.FromExprs) > 0 ||
		s.Where != nil || len(s.GroupBy) > 0 || s.Having != nil || len(s.OrderBy) > 0 || s.Limit != nil || s.Offset != nil ||
		s.SetOp != nil || s.SetOpOperand != nil || len(s.Locking) > 0 || len(s.ValuesRows) > 0 || len(s.WindowClause) > 0 || s.GroupingSets != nil {
		return false
	}
	return isPlainBody(reflect.ValueOf(s.Targets[0].Expr), 0)
}

func isPlainBody(v reflect.Value, depth int) bool {
	if depth > 400 {
		return false
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return true
		}
		switch x := v.Interface().(type) {
		case *parser.SelectStmt, *parser.StarExpr:
			return false
		case *parser.FuncCall:
			if x.Over != nil {
				return false
			}
		}
		return isPlainBody(v.Elem(), depth+1)
	case reflect.Slice:
		for i := range v.Len() {
			if !isPlainBody(v.Index(i), depth+1) {
				return false
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && !isPlainBody(v.Field(i), depth+1) {
				return false
			}
		}
	}
	return true
}

// inlineError is optimizer.InlineError.
func inlineError(err error, r *catalog.Routine) error {
	var ee *ExecError
	if !errors.As(planErrorAsExec(err), &ee) {
		return err
	}
	out := *ee
	if out.Pos > 0 && out.InternalQuery == "" {
		out.InternalQuery, out.InternalPos = r.Body, out.Pos
	}
	out.Pos = 0
	context := fmt.Sprintf("SQL function %q during inlining", r.Name)
	if out.Context != "" {
		context = out.Context + "\n" + context
	}
	out.Context = context
	return &out
}

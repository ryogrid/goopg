package executor

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// analysisErrors are the errors that parse analysis raises for a wrong name or type.
// goopg finds them when it plans, where there are others too, which PostgreSQL would
// not have before a call: a division by zero, or what goopg does not support.
var analysisErrors = map[string]bool{
	"3F000": true, "42601": true, "42702": true, "42703": true, "42704": true, "42725": true,
	"42803": true, "42804": true, "42846": true, "42883": true, "42P01": true, "42P02": true,
	"42P09": true, "42P10": true, "42P18": true, "22P02": true, "428C9": true,
}

// checkSQLBody is fmgr_sql_validator for the new routine r, which its body can call. A
// body without quotes is analyzed whatever check_function_bodies says.
func checkSQLBody(ctx *Context, r *catalog.Routine) error {
	if err := checkSQLSignature(ctx, r); err != nil {
		return err
	}
	unquoted := r.BeginAtomic || r.IsReturnForm
	if !unquoted && !checkFunctionBodies(ctx) {
		return nil
	}
	types, names := routineInputParams(r)
	if slices.ContainsFunc(types, func(t catalog.Type) bool { return isPolymorphicTypeName(t.Name) }) {
		return nil
	}
	stmts, err := parser.Parse(r.Body)
	if err != nil {
		return nil // reported before
	}
	child := *ctx
	child.PLpgSQLCommitChain = nil
	child.Params = make([]Datum, len(types))
	for i := range child.Params {
		child.Params[i] = NullDatum
	}
	bindRoutineScope(&child, r, types)
	for _, stmt := range stmts {
		if !isAnalyzed(stmt) {
			continue
		}
		ee := analysisError(&child, bindSQLFuncParams(&child, stmt, r.Name, names))
		if ee == nil {
			continue
		}
		if !ee.hasPosition() {
			out := *ee
			out.Context = "SQL function \"" + r.Name + "\""
			return &out
		}
		if unquoted {
			out := *ee
			out.Pos = positionInTokens(ctx.QueryText, r.Body, ee.Pos, r.IsReturnForm)
			return &out
		}
		return errorInBody(ctx, r.Body, ee)
	}
	return nil
}

// checkSQLSignature is the check of fmgr_sql_validator for the types of the result and of
// the arguments.
func checkSQLSignature(ctx *Context, r *catalog.Routine) error {
	c := functionCatalog(ctx)
	pseudo := func(t catalog.Type) (uint32, bool) {
		oid := c.TypeOID(t)
		ti := c.Type(oid)
		return oid, ti != nil && ti.TypType == 'p' && !parsefunc.IsPolymorphic(oid)
	}
	if oid, ok := pseudo(r.ReturnType); ok && !r.IsProcedure && oid != parsefunc.RecordOID && r.ReturnType.Name != "void" {
		return &ExecError{Code: "42P13", Message: "SQL functions cannot return type " + c.FormatTypeBE(oid)}
	}
	for i, t := range r.ArgTypes {
		if i < len(r.ArgModes) && (r.ArgModes[i] == "o" || r.ArgModes[i] == "t") {
			continue
		}
		if oid, ok := pseudo(t); ok {
			return &ExecError{Code: "42P13", Message: "SQL functions cannot have arguments of type " + c.FormatTypeBE(oid)}
		}
	}
	return nil
}

func isAnalyzed(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
		return true
	}
	return false
}

// analysisError is the error of the parse analysis of stmt, or nil.
func analysisError(ctx *Context, stmt parser.Stmt) *ExecError {
	_, ee := analyze(ctx, stmt)
	return ee
}

// planForAnalysis plans stmt for the errors of its analysis. It takes neither the values of
// parameters nor the scan settings of now into account, which the analysis does not know.
func planForAnalysis(ctx *Context, stmt parser.Stmt) (optimizer.Node, error) {
	return planNestedIn(ctx, stmt, func() catalog.Catalog { return optimizer.WithoutWrappers(ctxPlanCatalog(ctx)) })
}

// analyze plans stmt. The plan is nil also after an error that is none of the analysis.
func analyze(ctx *Context, stmt parser.Stmt) (optimizer.Node, *ExecError) {
	node, err := planForAnalysis(ctx, stmt)
	if err == nil {
		return node, nil
	}
	var ee *ExecError
	if !errors.As(planErrorAsExec(err), &ee) || !analysisErrors[ee.Code] && !optimizer.IsAnalysisError(err) {
		return nil, nil
	}
	return nil, ee
}

// checkRule is the parse analysis of transformRuleStmt: of the condition and the actions of
// a new rule of tbl.
func checkRule(ctx *Context, tbl *catalog.Table, s *parser.CreateRuleStmt, actions []parser.Stmt) error {
	if s.Qual != nil {
		where, whole, err := bindRuleRows(ctxPlanCatalog(ctx), tbl, s.Event, s.Qual, true)
		if err != nil {
			return err
		}
		if !whole {
			// A set is refused for the clause.
			_, err := planForAnalysis(ctx, &parser.SelectStmt{Targets: []parser.ResTarget{{Expr: parser.NewIntegerConst(0, 1)}}, Where: where})
			var set *ExecError
			if optimizer.IsAnalysisError(err) && errors.As(planErrorAsExec(err), &set) {
				return set
			}
			node, ee := analyze(ctx, &parser.SelectStmt{Targets: []parser.ResTarget{{Expr: where}}})
			if ee != nil {
				return ee
			}
			if node != nil && len(node.Output()) == 1 {
				if t := node.Output()[0].Type; t.IsArray || t.Name != "" && t.Name != "bool" && t.Name != "boolean" && t.Name != optimizer.UnknownTypeName {
					return &ExecError{Code: "42804", Pos: s.Qual.Pos(), Message: "argument of WHERE must be type boolean, not type " + formatTypeWithTypmod(ctx, functionCatalog(ctx).TypeOID(t), -1)}
				}
			}
		}
	}
	returning := false
	for _, stmt := range actions {
		if returningStmt(stmt) { // as DefineQueryRewrite
			what := ""
			switch {
			case returning:
				what = "cannot have multiple RETURNING lists in a rule"
			case s.Qual != nil:
				what = "RETURNING lists are not supported in conditional rules"
			case !s.Instead:
				what = "RETURNING lists are not supported in non-INSTEAD rules"
			}
			if returning = true; what != "" {
				return &ExecError{Code: "0A000", Message: what}
			}
		}
		if !isAnalyzed(stmt) {
			continue
		}
		bound, whole, err := bindRuleRows(ctxPlanCatalog(ctx), tbl, s.Event, stmt, false)
		if err == nil && !whole {
			if ee := analysisError(ctx, bound); ee != nil {
				err = ee
			}
		}
		if err != nil {
			out := *err.(*ExecError)
			at := strings.Index(ctx.QueryText, s.Action)
			if out.Pos > 0 && at >= 0 && at == strings.LastIndex(ctx.QueryText, s.Action) {
				out.Pos += at
			} else {
				out.Pos = 0
			}
			return &out
		}
	}
	return nil
}

// bindRuleRows puts constants in place of the columns of OLD and NEW in node, an expression
// or a statement. whole says that something stays: a use of all columns of a row. A
// condition can have the columns without OLD or NEW.
func bindRuleRows[T any](cat catalog.Catalog, tbl *catalog.Table, event string, node T, condition bool) (_ T, whole bool, err error) {
	row := func(name string) bool {
		if name != "old" && name != "new" {
			return false
		}
		if err == nil && (event == "INSERT" && name == "old" || event == "DELETE" && name == "new") {
			err = &ExecError{Code: "42P17", Message: fmt.Sprintf("ON %s rule cannot use %s", event, strings.ToUpper(name))}
		}
		return true
	}
	subquery := false
	out, _ := rewriteExprValue(reflect.ValueOf(&node).Elem(), func(e parser.Expr) (parser.Expr, bool) {
		switch x := e.(type) {
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.InExpr:
			subquery = true
		case *parser.StarExpr:
			whole = whole || row(x.Table)
		case *parser.ColumnRef:
			if x.Table == "" && (x.Column == "old" || x.Column == "new") {
				whole = true
			}
			if condition && x.Table == "" {
				i := slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == x.Column && !c.Dropped })
				switch {
				case i < 0:
				case subquery:
					whole = true // it may be one of the subquery
				case event == "UPDATE" && err == nil:
					err = &ExecError{Code: "42702", Pos: x.Pos(), Message: fmt.Sprintf("column reference \"%s\" is ambiguous", x.Column)}
				default:
					return typedDatumLiteral(x.Pos(), NullDatum, tbl.Columns[i].Type, cat), true
				}
				return nil, false
			}
			if x.Schema != "" || !row(x.Table) || err != nil {
				return nil, false
			}
			if x.Column == "*" || isSystemColumn(x.Column) {
				whole = true
				return nil, false
			}
			i := slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == x.Column && !c.Dropped })
			if i < 0 {
				err = &ExecError{Code: "42703", Pos: x.Pos(), Message: fmt.Sprintf("column %s.%s does not exist", x.Table, x.Column), Hint: missingRowColumnHint(tbl, x.Table, x.Column)}
				return nil, false
			}
			return typedDatumLiteral(x.Pos(), NullDatum, tbl.Columns[i].Type, cat), true
		}
		return nil, false
	}, 0)
	return out.Interface().(T), whole, err
}

// positionInTokens is where the token at pos of body stands in query. body has the
// tokens of a part of query, for RETURN after a SELECT. It is 0 if it cannot tell.
func positionInTokens(query, body string, pos int, afterSelect bool) int {
	in, err := parser.Lex(query)
	if err != nil {
		return 0
	}
	part, err := parser.Lex(body)
	if err != nil {
		return 0
	}
	if n := len(part); n > 0 && part[n-1].Kind == parser.TokenEOF {
		part = part[:n-1]
	}
	if afterSelect && len(part) > 0 {
		part = part[1:]
	}
	at := slices.IndexFunc(part, func(t parser.Token) bool { return t.Pos == pos })
	if at < 0 {
		return 0
	}
	found := 0
	for i := 0; i+len(part) <= len(in); i++ {
		if slices.EqualFunc(part, in[i:i+len(part)], func(a, b parser.Token) bool { return a.Kind == b.Kind && a.Value == b.Value }) {
			if found > 0 {
				return 0
			}
			found = in[i+at].Pos
		}
	}
	return found
}


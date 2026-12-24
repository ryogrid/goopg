package executor

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// PostgreSQL stores a view, CHECK constraint or default as a node tree that
// holds the OIDs of its operators. goopg stores SQL, which is resolved again at
// every use, so the user-defined operators in it are first qualified with the
// schema they were found in: OPERATOR(schema.op).

// operatorOf returns the operator of an expression node and its operands; left
// is nil for a prefix operator.
func operatorOf(e parser.Expr) (name parser.OperatorName, args []parser.Expr) {
	switch x := e.(type) {
	case *parser.FuncCall:
		if x.Operator != nil {
			return *x.Operator, x.Args
		}
	case *parser.BinaryOp:
		if x.Op != parser.OpAnd && x.Op != parser.OpOr {
			return parser.OperatorName{Name: x.Op.String()}, []parser.Expr{x.Left, x.Right}
		}
	case *parser.UnaryOp:
		if x.Op != parser.OpNot {
			return parser.OperatorName{Name: x.Op.String()}, []parser.Expr{x.Operand}
		}
	}
	return parser.OperatorName{}, nil
}

// mayUseUserOperator reports whether an operator anywhere in the tree v could
// be user-defined.
func mayUseUserOperator(cat catalog.Catalog, v any) bool {
	found := false
	rewriteExprValue(reflect.ValueOf(v), func(e parser.Expr) (parser.Expr, bool) {
		if name, _ := operatorOf(e); name.Name != "" && !found {
			_, named := e.(*parser.FuncCall)
			found = named || catalog.UserOperatorNamed(cat, name.Name)
		}
		return nil, false
	}, 0)
	return found
}

// watchOperators is the session's catalog with a record of the schemas of the
// unqualified user-defined operators found through it, by position.
func watchOperators(ctx *Context) (catalog.Catalog, map[int]string) {
	base := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx))
	watch := catalog.WithSearchPath(base, nil)
	if sp, ok := base.(*catalog.SearchPathCatalog); ok {
		*watch = *sp
	} else {
		watch.DBOid = ctx.CurrentDatabaseOid
	}
	found := map[int]string{}
	watch.OnUserOperator = func(pos int, schema string) { found[pos] = schema }
	return optimizer.WithSchemaOnly(optimizer.WithFdwSession(watch, ctx)), found
}

// qualifyOperators names the schema of the operators at the given positions.
func qualifyOperators(found map[int]string) func(parser.Expr) (parser.Expr, bool) {
	var repl func(parser.Expr) (parser.Expr, bool)
	repl = func(e parser.Expr) (parser.Expr, bool) {
		name, args := operatorOf(e)
		schema, ok := found[e.Pos()]
		if name.Name == "" || name.Schema != "" || !ok {
			return nil, false
		}
		name.Schema = schema
		var left parser.Expr
		if len(args) == 2 {
			left = rewriteParserExpr(args[0], repl)
		}
		return parser.NewOperatorCall(e.Pos(), name, left, rewriteParserExpr(args[len(args)-1], repl)), true
	}
	return repl
}

// qualifyOperatorText does the same in the statement's text. ok is false unless
// the text then parses as want; an operator with a precedence of its own can
// need parentheses in the OPERATOR() form.
func qualifyOperatorText(sql string, found map[int]string, parse func(string) (any, error), want any) (string, bool) {
	spans, err := parser.OperatorSpans(sql)
	if err != nil {
		return "", false
	}
	for i := len(spans) - 1; i >= 0; i-- {
		t := spans[i]
		if schema, ok := found[t.Start]; ok && t.Schema == "" {
			t.Schema = schema
			sql = replaceOperator(sql, t, t.OperatorName.String())
		}
	}
	got, err := parse(sql)
	return sql, err == nil && sameParse(reflect.ValueOf(got), reflect.ValueOf(want))
}

// replaceOperator puts op in the place of t, apart from the tokens around it.
func replaceOperator(sql string, t parser.OperatorSpan, op string) string {
	left, right := sql[:t.Start], sql[t.End:]
	if left != "" && !strings.ContainsAny(left[len(left)-1:], " \t\n(") {
		left += " "
	}
	if right != "" && !strings.ContainsAny(right[:1], " \t\n)") {
		right = " " + right
	}
	return left + op + right
}

// sameParse compares parse trees without the positions, which are unexported.
func sameParse(a, b reflect.Value) bool {
	if a.IsValid() != b.IsValid() || a.IsValid() && a.Type() != b.Type() {
		return false
	}
	if !a.IsValid() {
		return true
	}
	switch a.Kind() {
	case reflect.Interface, reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return sameParse(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := range a.NumField() {
			f := a.Type().Field(i)
			if f.IsExported() && !strings.HasSuffix(f.Name, "Pos") && !sameParse(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		for i := range a.Len() {
			if !sameParse(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map, reflect.Func, reflect.Chan:
		return true
	}
	return reflect.DeepEqual(a.Interface(), b.Interface())
}

func operatorNotStorable(what string) error {
	return &ExecError{Code: "0A000", Message: "cannot store a user-defined operator in " + what,
		Hint: "Put parentheses around each use of the operator and its operands."}
}

// bindViewOperators qualifies the user-defined operators of a view's query. ok
// is false when there is none.
func bindViewOperators(ctx *Context, rawDef string) (text string, query *parser.SelectStmt, ok bool, err error) {
	parse := func(sql string) (any, error) {
		stmts, err := parser.Parse(sql)
		if err != nil || len(stmts) != 1 {
			return nil, err
		}
		return stmts[0], nil
	}
	st, err := parse(rawDef)
	sel, isSelect := st.(*parser.SelectStmt)
	if err != nil || !isSelect || !mayUseUserOperator(ctxPlanCatalogBase(ctx), sel) {
		return "", nil, false, nil
	}
	cat, found := watchOperators(ctx)
	if _, err := optimizer.Plan(sel, cat); err != nil || len(found) == 0 {
		return "", nil, false, err
	}
	nv, _ := rewriteExprValue(reflect.ValueOf(sel), qualifyOperators(found), 0)
	want := nv.Interface().(*parser.SelectStmt)
	text, same := qualifyOperatorText(rawDef, found, parse, any(want))
	if !same {
		return "", nil, false, operatorNotStorable("this view")
	}
	st, _ = parse(text)
	return text, st.(*parser.SelectStmt), true, nil
}

// bindViewFunctions writes the references `relation.name` of a view's query that
// are calls as name(relation.*): the names of the view are looked up now. ok is
// false when there is none.
func bindViewFunctions(ctx *Context, rawDef string) (text string, query *parser.SelectStmt, ok bool, err error) {
	parse := func(sql string) *parser.SelectStmt {
		stmts, err := parser.Parse(sql)
		if err != nil || len(stmts) != 1 {
			return nil
		}
		sel, _ := stmts[0].(*parser.SelectStmt)
		return sel
	}
	sel := parse(rawDef)
	if sel == nil {
		return "", nil, false, nil
	}
	calls, err := optimizer.RowFunctionColumns(sel, withSchemaUsage(ctx, ctxPlanCatalogBase(ctx)))
	if err != nil || len(calls) == 0 {
		return "", nil, false, nil // planning the query gives the error
	}
	toks, err := parser.Lex(rawDef)
	if err != nil {
		return "", nil, false, err
	}
	text = rawDef
	for i := len(toks) - 1; i >= 0; i-- {
		if !calls[toks[i].Pos] {
			continue
		}
		last := i // the last name of relation.name
		for last+2 < len(toks) && toks[last+1].Kind == parser.TokenSymbol && toks[last+1].Value == "." {
			last += 2
		}
		if last == i || last+1 >= len(toks) {
			return "", nil, false, &ExecError{Code: "0A000", Message: "cannot store a call written as a column in this view"}
		}
		relation := strings.TrimSpace(rawDef[toks[i].Pos:toks[last-1].Pos])
		text = text[:toks[i].Pos] + pgQuoteIdent(toks[last].Value) + "(" + relation + ".*) " + text[toks[last+1].Pos:]
	}
	if query = parse(text); query == nil {
		return "", nil, false, &ExecError{Code: "0A000", Message: "cannot store a call written as a column in this view"}
	}
	return text, query, true, nil
}

// exprScope is where the columns of a stored expression come from.
type exprScope struct {
	// construct names the clause when it is a condition.
	construct string
	tables    []*catalog.Table
	aliases   []string
}

func tableScope(construct string, cols []catalog.Column) exprScope {
	return exprScope{construct: construct, tables: []*catalog.Table{{Name: "t", Columns: cols}}, aliases: []string{""}}
}

// bindExprOperators qualifies the user-defined operators of an expression, and
// returns them.
func bindExprOperators(ctx *Context, e parser.Expr, scope exprScope) (parser.Expr, map[int]string, error) {
	if e == nil || !mayUseUserOperator(ctxPlanCatalogBase(ctx), &e) {
		return e, nil, nil
	}
	cat, found := watchOperators(ctx)
	if _, err := optimizer.ResolveExprOver(e, cat, scope.construct, scope.tables, scope.aliases); err != nil {
		return nil, nil, err
	}
	return rewriteParserExpr(e, qualifyOperators(found)), found, nil
}

// bindCheck binds the operators and the names of a condition kept as text.
func bindCheck(ctx *Context, sql string, cols []catalog.Column) (string, error) {
	if err := checkLiterals(ctx, sql, cols); err != nil {
		return "", err
	}
	text, err := bindCheckOperators(ctx, sql, cols)
	if err != nil || text == "" {
		return text, err
	}
	return bindExprNames(ctx, text, tableScope("CHECK", cols)), nil
}

// bindDefault binds the operators and the names of a default.
func bindDefault(ctx *Context, e parser.Expr) (parser.Expr, error) {
	bound, err := bindTreeOperators(ctx, e, exprScope{}, "a default expression")
	if err != nil {
		return nil, err
	}
	bound, _ = bindTreeNames(ctx, bound, "", exprScope{})
	return bound, nil
}

// bindCheckOperators is bindExprOperators for a condition kept as text.
func bindCheckOperators(ctx *Context, sql string, cols []catalog.Column) (string, error) {
	if sql == "" {
		return "", nil
	}
	parse := func(s string) (any, error) {
		e, err := parser.ParseExpr(s)
		return &e, err
	}
	e, err := parser.ParseExpr(sql)
	if err != nil {
		return sql, nil
	}
	bound, found, err := bindExprOperators(ctx, e, tableScope("CHECK", cols))
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		// The position is in this text, not in the statement.
		return "", &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint}
	}
	if err != nil || len(found) == 0 {
		return sql, err
	}
	if text, ok := qualifyOperatorText(sql, found, parse, &bound); ok {
		return text, nil
	}
	text := defaultExprToSQL(bound)
	if got, err := parse(text); err != nil || !sameParse(reflect.ValueOf(got), reflect.ValueOf(&bound)) {
		return "", operatorNotStorable("this constraint")
	}
	return text, nil
}

// domainValueColumn is VALUE in a domain's constraint.
func domainValueColumn(base catalog.Type) []catalog.Column {
	return []catalog.Column{{Name: "value", Type: base}}
}

// bindTreeOperators is bindExprOperators for an expression kept as a parse tree
// and written to the catalogs by defaultExprToSQL.
func bindTreeOperators(ctx *Context, e parser.Expr, scope exprScope, what string) (parser.Expr, error) {
	bound, found, err := bindExprOperators(ctx, e, scope)
	if err != nil || len(found) == 0 {
		return e, err
	}
	if back, err := parser.ParseExpr(defaultExprToSQL(bound)); err != nil || !sameParse(reflect.ValueOf(&back), reflect.ValueOf(&bound)) {
		return nil, operatorNotStorable(what)
	}
	return bound, nil
}

// boundSource is the text of an expression after bindTreeOperators.
func boundSource(before, after parser.Expr, src string) string {
	if before == after {
		return src
	}
	return defaultExprToSQL(after)
}

// rejectUserOperators refuses user-defined operators where goopg evaluates the
// expression without the planner's operator lookup.
func rejectUserOperators(ctx *Context, e parser.Expr, cols []catalog.Column, what string) error {
	if e == nil || !mayUseUserOperator(ctxPlanCatalogBase(ctx), &e) {
		return nil
	}
	_, found, err := bindExprOperators(ctx, e, tableScope("", cols))
	if err != nil {
		return err
	}
	named := len(found) > 0
	rewriteExprValue(reflect.ValueOf(&e), func(x parser.Expr) (parser.Expr, bool) {
		c, ok := x.(*parser.FuncCall)
		named = named || ok && c.Operator != nil
		return nil, false
	}, 0)
	if named {
		return &ExecError{Code: "0A000", Message: "user-defined operators are not supported in " + what}
	}
	return nil
}

// bindTableOperators binds the expressions of a new table's definition.
func (o *ddlOp) bindTableOperators(s *parser.CreateTableStmt, cols []catalog.Column) (err error) {
	bind := func(sql *string) {
		if err == nil {
			*sql, err = bindCheck(o.ctx, *sql, cols)
		}
	}
	for i := range s.Constraints {
		if c := s.Constraints[i].Check; c != nil {
			bind(&c.Expr)
		}
	}
	if err != nil {
		return err
	}
	for i := range cols {
		if cols[i].DefaultExpr, err = bindDefault(o.ctx, cols[i].DefaultExpr); err != nil {
			return err
		}
		if err = checkGeneratedExpr(o.ctx, cols[i].GeneratedExpr, cols); err != nil {
			return err
		}
		cols[i].GeneratedExpr = bindExprNames(o.ctx, cols[i].GeneratedExpr, tableScope("", cols))
	}
	if s.PartitionBy != nil {
		for i, e := range s.PartitionBy.KeyExprs {
			if err = rejectUserOperators(o.ctx, e, cols, "partition key expressions"); err != nil {
				return err
			}
			s.PartitionBy.KeyExprs[i], _ = bindTreeNames(o.ctx, e, "", tableScope("", cols))
		}
	}
	return nil
}

// checkGeneratedExpr refuses what cookDefault does in a generation expression.
// The parsed text gives no position in the statement.
func checkGeneratedExpr(ctx *Context, sql string, cols []catalog.Column) error {
	if sql == "" {
		return nil
	}
	e, err := generatedExprAST(sql)
	if err != nil {
		return nil // reported where the expression is used
	}
	if err := rejectUserOperators(ctx, e, cols, "generated columns"); err != nil {
		return err
	}
	var refused *ExecError
	refuse := func(code, message, detail string) (parser.Expr, bool) {
		if refused == nil {
			refused = &ExecError{Code: code, Message: message, Detail: detail}
		}
		return nil, false
	}
	rewriteExprValue(reflect.ValueOf(&e), func(x parser.Expr) (parser.Expr, bool) {
		switch x := x.(type) {
		case *parser.ColumnRef:
			for i := range cols {
				if cols[i].Name == x.Column && !cols[i].Dropped && cols[i].GeneratedExpr != "" {
					return refuse("42P17", fmt.Sprintf("cannot use generated column \"%s\" in column generation expression", x.Column),
						"A generated column cannot reference another generated column.")
				}
			}
			if isSystemColumn(x.Column) && x.Column != "tableoid" {
				return refuse("42P10", fmt.Sprintf("cannot use system column \"%s\" in column generation expression", x.Column), "")
			}
		case *parser.FuncCall:
			name := strings.ToLower(x.Name.Name)
			if x.Over != nil {
				return refuse("42P20", "window functions are not allowed in column generation expressions", "")
			}
			if isBuiltinSRF(name) {
				return refuse("0A000", "set-returning functions are not allowed in column generation expressions", "")
			}
			if isKnownAggregate(name) || isUserDefinedAggregate(name, ctx) {
				return refuse("42803", "aggregate functions are not allowed in column generation expressions", "")
			}
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			return refuse("0A000", "cannot use subquery in column generation expression", "")
		}
		return nil, false
	}, 0)
	if refused != nil {
		return refused
	}
	if exprHasNonImmutableFunction(e, ctx.Catalog) {
		return &ExecError{Code: "42P17", Message: "generation expression is not immutable"}
	}
	return nil
}

// displayOperators prints the qualified operators of a stored expression as
// generate_operator_name does: without the schema when search_path finds them.
func displayOperators(ctx *Context, sql string) string {
	const mark = "OPERATOR("
	if ctx == nil {
		return sql
	}
	sql = displayNames(ctx, sql)
	if !strings.Contains(sql, mark) {
		return sql
	}
	var path []string
	if sp, ok := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx)).(*catalog.SearchPathCatalog); ok && sp.OperatorSchemas != nil {
		path = sp.OperatorPath()
	}
	im := catalog.BaseInMemory(ctx.Catalog)
	if im == nil || len(path) == 0 {
		return sql
	}
	visible := func(schema, name string) bool {
		if parser.ParseBinaryOp(name) != parser.OpUnknown || len(catalog.BuiltinOperatorsByName(name)) > 0 {
			return false // a built-in one could be meant without the schema
		}
		for _, s := range path {
			for _, op := range im.UserOperatorsByName(name, ctx.CurrentDatabaseOid) {
				if im.SchemaNameForOID(op.NamespaceOIDOrDefault()) == s {
					return s == schema
				}
			}
		}
		return false
	}
	toks, err := parser.OperatorSpans(sql)
	if err != nil {
		return sql
	}
	for i := len(toks) - 1; i >= 0; i-- {
		if t := toks[i]; visible(t.Schema, t.Name) {
			sql = replaceOperator(sql, t, t.Name)
		}
	}
	return sql
}

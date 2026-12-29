package executor

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// PostgreSQL stores a view, CHECK constraint or default as a node tree that
// holds the OIDs of its operators. goopg stores SQL, which is resolved again at
// every use, so the user-defined operators in it first get the stored name of
// what they mean (catalog.StoredName) in the place of the schema of
// OPERATOR(schema.op).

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
	case *parser.InExpr:
		if x.Subquery != nil || !x.Quantified && !x.AllOp || len(x.List) == 0 {
			break
		}
		name = parser.OperatorName{Name: optimizer.QuantifiedName(x), Quantifier: "ANY"}
		if x.AllOp {
			name.Quantifier = "ALL"
		}
		array := x.List[0]
		if x.SplicedArray {
			array = parser.NewArrayConstructorExpr(0, x.List)
		}
		return name, []parser.Expr{x.Operand, array}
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

// watchOperators is the session's catalog with a record of the user-defined
// operators found through it, by position.
func watchOperators(ctx *Context) (catalog.Catalog, map[int]uint32) {
	base := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx))
	watch := catalog.WithSearchPath(base, nil)
	if sp, ok := base.(*catalog.SearchPathCatalog); ok {
		*watch = *sp
	} else {
		watch.DBOid = ctx.CurrentDatabaseOid
	}
	found := map[int]uint32{}
	watch.OnUserOperator = func(pos int, oid uint32) { found[pos] = oid }
	return optimizer.WithSchemaOnly(optimizer.WithFdwSession(watch, ctx)), found
}

// qualifyOperators gives the operators at the given positions their stored names.
func qualifyOperators(found map[int]uint32) func(parser.Expr) (parser.Expr, bool) {
	var repl func(parser.Expr) (parser.Expr, bool)
	repl = func(e parser.Expr) (parser.Expr, bool) {
		name, args := operatorOf(e)
		oid, ok := found[e.Pos()]
		if name.Name == "" || catalog.IsStoredName(name.Schema) || !ok {
			return nil, false
		}
		name.Schema = catalog.StoredName(oid)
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
func qualifyOperatorText(sql string, found map[int]uint32, parse func(string) (any, error), want any) (string, bool) {
	spans, err := parser.OperatorSpans(sql)
	if err != nil {
		return "", false
	}
	for i := len(spans) - 1; i >= 0; i-- {
		t := spans[i]
		if oid, ok := found[t.Start]; ok && !catalog.IsStoredName(t.Schema) {
			t.Schema = catalog.StoredName(oid)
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
	column    *catalog.Column // for a default
}

func tableScope(construct, name string, cols []catalog.Column) exprScope {
	// The OID, of no object, makes it a relation: with tableoid.
	return exprScope{construct: construct, tables: []*catalog.Table{{OID: 1, Name: name, Columns: cols}}, aliases: []string{""}}
}

// setsRefused has the name of what an expression is for (ParseExprKindName).
var setsRefused = map[string]string{
	"this constraint":         "check constraints",
	"a default expression":    "DEFAULT expressions",
	"a generation expression": "column generation expressions",
	"this trigger":            "trigger WHEN conditions",
	"this policy":             "policy expressions",
	"a partition key":         "partition key expressions",
	"an index expression":     "index expressions",
	"an index predicate":      "index predicates",
	"a statistics expression": "statistics expressions",
}

// bindExprOperators qualifies the user-defined operators of an expression, and
// returns them.
func bindExprOperators(ctx *Context, e parser.Expr, scope exprScope, what string) (parser.Expr, map[int]uint32, error) {
	if err := checkCastTypes(ctx, e); err != nil {
		return nil, nil, err
	}
	if e == nil {
		return e, nil, nil
	}
	cat, found := watchOperators(ctx)
	var resolved optimizer.Expr
	err := optimizer.CheckExprOver(e, cat, scope.tables, scope.aliases)
	if err == nil {
		resolved, err = optimizer.ResolveExprOver(e, cat, scope.construct, scope.tables, scope.aliases)
	}
	if err == nil && scope.column != nil {
		err = optimizer.CheckDefault(cat, resolved, scope.column)
	}
	if optimizer.IsLiteralError(err) {
		return nil, nil, err
	}
	if err != nil {
		var pe *optimizer.PlanError
		if errors.As(err, &pe) && len(scope.tables) > 0 && pe.Message == `type "`+scope.tables[0].Name+`" does not exist` {
			return e, nil, nil // the row type of the table that is being made
		}
		if !mayUseUserOperator(ctxPlanCatalogBase(ctx), &e) && (!errors.As(err, &pe) || pe.Code[:2] != "42" && pe.Code != "3F000") {
			return e, nil, nil // of the value, or goopg cannot plan it
		}
		return nil, nil, err
	}
	if set := optimizer.SetCall(resolved, cat); set != nil && setsRefused[what] != "" {
		return nil, nil, &ExecError{Code: "0A000", Pos: set.Pos(), Message: "set-returning functions are not allowed in " + setsRefused[what]}
	}
	if len(found) == 0 {
		return e, nil, nil
	}
	return rewriteParserExpr(e, qualifyOperators(found)), found, nil
}

// bindCheck binds the operators and the names of a condition kept as text.
func bindCheck(ctx *Context, sql, name string, cols []catalog.Column) (string, error) {
	if e, err := parser.ParseExpr(sql); err == nil {
		if err := refuseKinds(ctx, e, "check constraints", nil); err != nil {
			return "", withoutPosition(err)
		}
	}
	if err := checkLiterals(ctx, sql, name, cols); err != nil {
		return "", err
	}
	text, err := bindTextOperators(ctx, sql, tableScope("CHECK", name, cols), "this constraint")
	if err != nil || text == "" {
		return text, err
	}
	return bindExprNames(ctx, text, tableScope("CHECK", name, cols)), nil
}

// bindDefault binds the operators, the names and the literals of the default e of col.
func bindDefault(ctx *Context, e parser.Expr, col catalog.Column) (parser.Expr, error) {
	bound, err := bindTreeOperators(ctx, e, exprScope{column: &col}, "a default expression")
	if err != nil {
		return nil, err
	}
	bound, _ = bindTreeNames(ctx, bound, "", exprScope{})
	return bindDefaultLiteral(ctx, bound, col.Type), nil
}

// checkArgDefault refuses the default of a parameter with an invalid literal.
func checkArgDefault(ctx *Context, a parser.FunctionArg, typ catalog.Type) error {
	cat := ctxPlanCatalog(ctx)
	e, err := optimizer.ResolveExprOver(a.Default, cat, "", nil, nil)
	if err == nil {
		err = optimizer.CheckDefault(cat, e, &catalog.Column{Name: a.Name, Type: typ})
	}
	if optimizer.IsLiteralError(err) {
		return planErrorAsExec(err)
	}
	return nil
}

// bindTextOperators is bindTreeOperators for an expression kept as text.
func bindTextOperators(ctx *Context, sql string, scope exprScope, what string) (string, error) {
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
	bound, found, err := bindExprOperators(ctx, e, scope, what)
	var pe *optimizer.PlanError
	var ee *ExecError
	if errors.As(err, &ee) {
		return "", withoutPosition(ee)
	}
	if errors.As(err, &pe) {
		// The position is in this text, not in the statement.
		return "", &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Context: pe.Context}
	}
	if err != nil || len(found) == 0 {
		return sql, err
	}
	if text, ok := qualifyOperatorText(sql, found, parse, &bound); ok {
		return text, nil
	}
	text := defaultExprToSQL(bound)
	if got, err := parse(text); err != nil || !sameParse(reflect.ValueOf(got), reflect.ValueOf(&bound)) {
		return "", operatorNotStorable(what)
	}
	return text, nil
}

// domainValueColumn is VALUE in a domain's constraint, typed as compileDomainChecker types it.
func domainValueColumn(ctx *Context, base catalog.Type) []catalog.Column {
	if im := catalog.BaseInMemory(ctx.Catalog); im != nil && !base.IsArray {
		if below, ok := im.DomainBaseType(base.Name, ctx.CurrentDatabaseOid); ok {
			base = below
		}
	}
	return []catalog.Column{{Name: "value", Type: base}}
}

// bindTreeOperators is bindExprOperators for an expression kept as a parse tree
// and written to the catalogs by defaultExprToSQL.
func bindTreeOperators(ctx *Context, e parser.Expr, scope exprScope, what string) (parser.Expr, error) {
	bound, found, err := bindExprOperators(ctx, e, scope, what)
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

// bindKeyOperators is bindTreeOperators for an expression that must be immutable,
// whose value is stored or decides where a row goes.
func bindKeyOperators(ctx *Context, e parser.Expr, name string, cols []catalog.Column, what, mutable string) (parser.Expr, error) {
	if err := checkOperatorsImmutable(ctx, e, name, cols, mutable); err != nil {
		return nil, err
	}
	return bindTreeOperators(ctx, e, tableScope("", name, cols), what)
}

// checkOperatorsImmutable raises mutable for a user-defined operator whose
// function is not immutable (contain_mutable_functions_after_planning).
func checkOperatorsImmutable(ctx *Context, e parser.Expr, name string, cols []catalog.Column, mutable string) error {
	calls, err := userOperatorCalls(ctx, e, name, cols)
	if err != nil || mutable == "" {
		return err
	}
	for _, op := range calls {
		volatile := op.Volatile != 'i'
		if rs := ctx.Catalog.Routines(); rs != nil {
			if r := rs.LookupByOID(op.Proc); r != nil {
				volatile = routineIsMutable(r, ctx)
			}
		}
		if volatile {
			return &ExecError{Code: "42P17", Message: mutable}
		}
	}
	return nil
}

func userOperatorCalls(ctx *Context, e parser.Expr, name string, cols []catalog.Column) (calls []*optimizer.OperatorCall, err error) {
	cat := ctxPlanCatalogBase(ctx)
	if e == nil || !mayUseUserOperator(cat, &e) {
		return nil, nil
	}
	scope := tableScope("", name, cols)
	resolved, err := optimizer.ResolveExprOver(e, withSchemaUsage(ctx, cat), "", scope.tables, scope.aliases)
	if err != nil {
		return nil, err
	}
	optimizer.WalkExprTree(resolved, func(x optimizer.Expr) {
		if f, ok := x.(*optimizer.FuncCall); ok && f.Op != nil && f.Op.ProcSchema != "" {
			calls = append(calls, f.Op)
		}
	})
	return calls, nil
}

// bindTableOperators binds the expressions of a new table's definition.
func (o *ddlOp) bindTableOperators(s *parser.CreateTableStmt, cols []catalog.Column) (err error) {
	bind := func(sql *string) {
		if err == nil {
			*sql, err = bindCheck(o.ctx, *sql, s.Name.Name, cols)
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
		if cols[i].DefaultExpr, err = bindDefault(o.ctx, cols[i].DefaultExpr, cols[i]); err != nil {
			return planErrorAsExec(err)
		}
		if cols[i].GeneratedExpr, err = bindGenerated(o.ctx, cols[i], s.Name.Name, cols); err != nil {
			return err
		}
	}
	return nil
}

// bindPartitionKey binds the operators and names of the expressions in a key.
func bindPartitionKey(ctx *Context, pb *parser.PartitionByClause, name string, cols []catalog.Column) error {
	for i, e := range pb.KeyExprs {
		if e == nil {
			continue // a column
		}
		e, err := bindKeyOperators(ctx, e, name, cols, "a partition key", "functions in partition key expression must be marked IMMUTABLE")
		if err != nil {
			return withoutPosition(err)
		}
		tbl := &catalog.Table{Name: name, Columns: cols}
		constant, err := checkPlanned(ctx, e, tbl, 0, "functions in partition key expression must be marked IMMUTABLE")
		if err != nil {
			return withoutPosition(err)
		}
		if constant || !anyColumnRef(reflect.ValueOf(e), func(*parser.ColumnRef) bool { return true }) {
			return &ExecError{Code: "42P17", Message: "cannot use constant expression as partition key"}
		}
		pb.KeyExprs[i], _ = bindTreeNames(ctx, e, "", tableScope("", name, cols))
	}
	return nil
}

// bindGenerated checks the generation expression of col, one of cols, and binds
// its operators and names.
func bindGenerated(ctx *Context, col catalog.Column, name string, cols []catalog.Column) (string, error) {
	if col.GeneratedExpr == "" {
		return "", nil
	}
	if err := checkGeneratedExpr(ctx, col.GeneratedExpr, cols); err != nil {
		return "", err
	}
	if e, err := generatedExprAST(col.GeneratedExpr); err == nil {
		const mutable = "generation expression is not immutable"
		calls, err := userOperatorCalls(ctx, e, name, cols)
		if err == nil && col.GeneratedVirtual && len(calls) > 0 {
			err = &ExecError{Code: "0A000", Message: "generation expression uses user-defined function",
				Detail: "Virtual generated columns that make use of user-defined functions are not yet supported."}
		}
		if err == nil {
			err = checkOperatorsImmutable(ctx, e, name, cols, mutable)
		}
		if err != nil {
			return "", withoutPosition(err)
		}
	}
	scope := tableScope("", name, cols)
	text, err := bindTextOperators(ctx, col.GeneratedExpr, scope, "a generation expression")
	if err != nil {
		return "", err
	}
	return bindExprNames(ctx, text, scope), nil
}

// refuseKinds refuses what no stored expression can have: subqueries, aggregates and the
// like. kind is the plural of ParseExprKindName, column checks the columns.
func refuseKinds(ctx *Context, e parser.Expr, kind string, column func(*parser.ColumnRef) *ExecError) error {
	var refused *ExecError
	refuse := func(x parser.Expr, code, message string) (parser.Expr, bool) {
		if refused == nil {
			refused = &ExecError{Code: code, Pos: x.Pos(), Message: message}
		}
		return nil, false
	}
	rewriteExprValue(reflect.ValueOf(&e), func(x parser.Expr) (parser.Expr, bool) {
		subquery := false
		switch x := x.(type) {
		case *parser.ColumnRef:
			if column != nil && refused == nil {
				refused = column(x)
			}
		case *parser.FuncCall:
			name := strings.ToLower(x.Name.Name)
			if x.Over != nil {
				return refuse(x, "42P20", "window functions are not allowed in "+kind)
			}
			if isBuiltinSRF(name) {
				return refuse(x, "0A000", "set-returning functions are not allowed in "+kind)
			}
			if isKnownAggregate(name) || isUserDefinedAggregate(name, ctx) {
				return refuse(x, "42803", "aggregate functions are not allowed in "+kind)
			}
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			subquery = true
		case *parser.InExpr:
			subquery = x.Subquery != nil
		}
		if subquery {
			return refuse(x, "0A000", "cannot use subquery in "+strings.TrimSuffix(kind, "s"))
		}
		return nil, false
	}, 0)
	if refused != nil {
		return refused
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
	err = refuseKinds(ctx, e, "column generation expressions", func(x *parser.ColumnRef) *ExecError {
		for i := range cols {
			if cols[i].Name == x.Column && !cols[i].Dropped && cols[i].GeneratedExpr != "" {
				return &ExecError{Code: "42P17", Message: fmt.Sprintf("cannot use generated column \"%s\" in column generation expression", x.Column),
					Detail: "A generated column cannot reference another generated column."}
			}
		}
		if isSystemColumn(x.Column) && x.Column != "tableoid" {
			return &ExecError{Code: "42P10", Message: fmt.Sprintf("cannot use system column \"%s\" in column generation expression", x.Column)}
		}
		return nil
	})
	if err != nil {
		return withoutPosition(err)
	}
	return withoutPosition(checkMutable(ctx, e, &catalog.Table{Columns: cols}, 0, "generation expression is not immutable"))
}

// displayOperators prints the qualified operators of a stored expression as
// generate_operator_name does: without the schema when search_path finds them.
func displayOperators(ctx *Context, sql string) string {
	if ctx == nil {
		return sql
	}
	sql = displayNames(ctx, sql)
	if !strings.Contains(sql, "OPERATOR(") {
		return sql
	}
	var path []string
	sp, ok := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx)).(*catalog.SearchPathCatalog)
	if ok && sp.OperatorSchemas != nil {
		path = sp.OperatorPath()
	}
	im := catalog.BaseInMemory(ctx.Catalog)
	if im == nil {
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
		t, stored := toks[i], false
		if oid, ok := catalog.StoredOID(t.Schema); ok {
			op := im.LookupUserOperatorByOID(oid)
			if op == nil {
				continue
			}
			t.Schema, stored = userOperatorSchema(im, op), true
			if len(path) > 0 && parsefunc.NewCatalog(sp).OperatorVisible(oid) {
				sql = replaceOperator(sql, t, t.Name)
				continue
			}
		}
		if visible(t.Schema, t.Name) {
			sql = replaceOperator(sql, t, t.Name)
		} else if stored {
			sql = replaceOperator(sql, t, t.OperatorName.String())
		}
	}
	return sql
}

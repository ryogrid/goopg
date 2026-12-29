package executor

import (
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// paramNames are the names that a statement can use for parameters or variables.
type paramNames interface {
	// param is what x stands for if it is no column, or nil.
	param(x *parser.ColumnRef) parser.Expr
	// star is what `x.*` stands for if x is no relation, or nil.
	star(x *parser.StarExpr) parser.Expr
	// fields are the columns of `x.*` in a list, or nil if star gives them.
	fields(x *parser.StarExpr) []parser.ResTarget
}

// nameConflict says what a name is that a parameter and a column have.
type nameConflict int

const (
	columnWins    nameConflict = iota
	parameterWins              // plpgsql_pre_column_ref
	noneWins                   // an error
)

// nameBinder is told by the analyzer which references are columns.
type nameBinder struct {
	paramNames
	columns map[sqlFuncRef]bool // true: several columns, which is an error without a parameter
	order   []*parser.ColumnRef // the columns as they were analyzed
}

// sqlFuncRef is a reference in the text; the analyzer may see a copy of a node.
type sqlFuncRef struct {
	pos  int
	name string
}

func (p *nameBinder) Column(x *parser.ColumnRef) {
	p.add(x, false)
}

func (p *nameBinder) Ambiguous(x *parser.ColumnRef) {
	p.add(x, true)
}

func (p *nameBinder) add(x *parser.ColumnRef, several bool) {
	ref := sqlFuncRef{x.Pos(), x.Column}
	if _, known := p.columns[ref]; !known {
		p.order = append(p.order, x)
	}
	p.columns[ref] = p.columns[ref] || several
}

func (p *nameBinder) Param(x *parser.ColumnRef) bool { return p.param(x) != nil }

// sqlFuncParams resolves the parameter names in the body of an SQL function
// (sql_fn_post_column_ref).
type sqlFuncParams struct {
	function string
	names    []string
}

func (p *sqlFuncParams) number(pos int, name string) parser.Expr {
	for i, n := range p.names {
		if n != "" && n == name {
			return parser.NewParamRef(pos, i+1)
		}
	}
	return nil
}

func (p *sqlFuncParams) fields(*parser.StarExpr) []parser.ResTarget { return nil }

func (p *sqlFuncParams) star(x *parser.StarExpr) parser.Expr {
	if x.Schema != "" && x.Schema != p.function {
		return nil
	}
	if to := p.number(x.Pos(), x.Table); to != nil {
		return parser.NewIndirectionStar(x.Pos(), to)
	}
	return nil
}

// param is what x stands for if it is no column: A, function.A, or a field
// A.f or function.A.f of a composite parameter.
func (p *sqlFuncParams) param(x *parser.ColumnRef) parser.Expr {
	field := func(e parser.Expr) parser.Expr {
		if e == nil {
			return nil
		}
		return parser.NewFieldSelect(x.Pos(), e, x.Column)
	}
	switch {
	case x.Schema != "":
		if x.Schema != p.function {
			return nil
		}
		return field(p.number(x.Pos(), x.Table))
	case x.Table != "":
		if x.Table == p.function {
			if e := p.number(x.Pos(), x.Column); e != nil {
				return e
			}
		}
		return field(p.number(x.Pos(), x.Table))
	}
	return p.number(x.Pos(), x.Column)
}

// bindSQLFuncParams puts $n in place of the names of parameters in a statement
// of an SQL function. A column, or a relation of the statement, has precedence.
func bindSQLFuncParams(child *Context, stmt parser.Stmt, function string, names []string) parser.Stmt {
	if len(names) == 0 {
		return stmt
	}
	out, _, _ := bindParamNames(ctxPlanCatalog(child), stmt, &sqlFuncParams{function: function, names: names}, columnWins)
	return out
}

// bindParamNames puts what names say in place of the references in stmt that are no
// columns. both is the first reference that is a column too, and several says that it is
// more than one. stmt is not changed.
func bindParamNames(cat catalog.Catalog, stmt parser.Stmt, names paramNames, wins nameConflict) (_ parser.Stmt, both *parser.ColumnRef, several bool) {
	used, stars := false, false
	look := func(e parser.Expr) (parser.Expr, bool) {
		switch x := e.(type) {
		case *parser.ColumnRef:
			used = used || names.param(x) != nil
		case *parser.StarExpr:
			if x.Table != "" && names.star(x) != nil {
				used, stars = true, true
			}
		}
		return nil, false
	}
	rewriteExprValue(reflect.ValueOf(stmt), look, 0)
	if !used {
		return stmt, nil, false
	}
	p := &nameBinder{paramNames: names, columns: map[sqlFuncRef]bool{}}
	scan := stmtNames{relations: map[string]bool{}, outputs: map[*parser.ColumnRef]bool{}, positions: map[string]bool{}, items: map[*parser.ColumnRef]bool{}, groups: map[*parser.ColumnRef]bool{}}
	scan.walk(reflect.ValueOf(stmt), 0)
	if stars {
		if v, expanded := expandFields(reflect.ValueOf(stmt), func(x *parser.StarExpr) []parser.ResTarget {
			if x.Table == "" || scan.relations[x.Table] {
				return nil
			}
			return names.fields(x)
		}, 0); expanded {
			stmt = v.Interface().(parser.Stmt)
			scan.targets, scan.outputs, scan.groups = nil, map[*parser.ColumnRef]bool{}, map[*parser.ColumnRef]bool{}
			scan.walk(v, 0)
		}
	}
	if len(scan.relations) > 0 && wins != parameterWins {
		// An error of the statement comes again when it is planned.
		analyzer.AnalyzeNames(stmt, withColumnParams(cat, p))
	}
	if r, ok := names.(interface{ forget() }); ok {
		r.forget()
	}
	outputs := map[sqlFuncRef]bool{}
	for x := range scan.outputs {
		outputs[sqlFuncRef{x.Pos(), x.Column}] = true
	}
	if wins == noneWins {
		for _, x := range p.order {
			ref := sqlFuncRef{x.Pos(), x.Column}
			if !outputs[ref] && names.param(x) != nil {
				return stmt, x, p.columns[ref]
			}
		}
	}
	param := func(x *parser.ColumnRef) parser.Expr {
		_, column := p.columns[sqlFuncRef{x.Pos(), x.Column}]
		if scan.outputs[x] || column || wins != parameterWins && (scan.groups[x] || x.Table != "" && scan.relations[x.Table]) {
			return nil
		}
		to := names.param(x)
		if scan.positions[x.Column] { // a constant is the number of a column, or refused
			switch to.(type) {
			case *parser.IntegerConst:
				return parser.NewCastExpr(x.Pos(), to, parser.ObjectName{Name: "int4"}, nil)
			case *parser.BooleanConst:
				return parser.NewCastExpr(x.Pos(), to, parser.ObjectName{Name: "bool"}, nil)
			case *parser.NumericConst:
				return parser.NewCastExpr(x.Pos(), to, parser.ObjectName{Name: "numeric"}, nil)
			case *parser.StringConst, *parser.NullConst:
				if scan.items[x] { // elsewhere its type can come from the context
					return parser.NewCastExpr(x.Pos(), to, parser.ObjectName{Name: "text"}, nil)
				}
			}
		}
		return to
	}
	// The name in the text still names the output column (FigureColname).
	titles := make([]string, len(scan.targets))
	for i, t := range scan.targets {
		titles[i] = parser.OutputName(*t)
	}
	out, changed := rewriteExprValue(reflect.ValueOf(stmt), func(e parser.Expr) (parser.Expr, bool) {
		switch x := e.(type) {
		case *parser.ColumnRef:
			to := param(x)
			return to, to != nil
		case *parser.StarExpr:
			if x.Table == "" || scan.relations[x.Table] {
				return nil, false
			}
			to := names.star(x)
			return to, to != nil
		}
		return nil, false
	}, 0)
	if !changed {
		return stmt, both, several
	}
	scan.targets = nil
	scan.walk(out, 0)
	for i, t := range scan.targets {
		if _, star := t.Expr.(*parser.StarExpr); !star && i < len(titles) && parser.OutputName(*t) != titles[i] {
			t.Alias = titles[i]
		}
	}
	return out.Interface().(parser.Stmt), both, several
}

var (
	targetListType = reflect.TypeOf([]parser.ResTarget(nil))
	exprListType   = reflect.TypeOf([]parser.Expr(nil))
	funcCallType   = reflect.TypeOf(parser.FuncCall{})
)

// expandFields puts the fields of a record in place of `x.*` in target lists, VALUES and
// ROW, in a copy of v.
func expandFields(v reflect.Value, fields func(*parser.StarExpr) []parser.ResTarget, depth int) (reflect.Value, bool) {
	if depth > 400 {
		return v, false
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return v, false
		}
		inner, changed := expandFields(v.Elem(), fields, depth+1)
		if !changed {
			return v, false
		}
		if v.Kind() == reflect.Pointer {
			p := reflect.New(v.Type().Elem())
			p.Elem().Set(inner)
			return p, true
		}
		return inner, true
	case reflect.Struct:
		out, changed := v, false
		whole := false // f(x.*) is f(x), ROW(x.*) has the fields
		if v.Type() == funcCallType {
			name := v.FieldByName("Name").Interface().(parser.ObjectName)
			whole = name.Schema != "" || name.Name != "row"
		}
		for i := range v.NumField() {
			if !v.Type().Field(i).IsExported() || whole && v.Type().Field(i).Type == exprListType {
				continue
			}
			if f, ok := expandFields(v.Field(i), fields, depth+1); ok {
				if !changed {
					out = reflect.New(v.Type()).Elem()
					out.Set(v)
					changed = true
				}
				out.Field(i).Set(f)
			}
		}
		return out, changed
	case reflect.Slice:
		out, changed := reflect.MakeSlice(v.Type(), 0, v.Len()), false
		for i := range v.Len() {
			var star *parser.StarExpr
			switch v.Type() {
			case targetListType:
				star, _ = v.Index(i).Interface().(parser.ResTarget).Expr.(*parser.StarExpr)
			case exprListType:
				star, _ = v.Index(i).Interface().(*parser.StarExpr)
			}
			if star != nil {
				if columns := fields(star); columns != nil {
					changed = true
					for _, c := range columns {
						if v.Type() == exprListType {
							out = reflect.Append(out, reflect.ValueOf(c.Expr))
						} else {
							out = reflect.Append(out, reflect.ValueOf(c))
						}
					}
					continue
				}
			}
			e, ok := expandFields(v.Index(i), fields, depth+1)
			changed = changed || ok
			out = reflect.Append(out, e)
		}
		if !changed {
			return v, false
		}
		return out, true
	}
	return v, false
}

func withColumnParams(cat catalog.Catalog, p *nameBinder) catalog.Catalog {
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.ColumnParams = p
		return &cp
	}
	w := catalog.WithSearchPath(cat, nil)
	w.ColumnParams = p
	return w
}

// stmtNames are the names of the relations of a statement, its target lists, and
// the items of ORDER BY and GROUP BY that are names of output columns.
type stmtNames struct {
	targets   []*parser.ResTarget
	relations map[string]bool
	outputs   map[*parser.ColumnRef]bool
	groups    map[*parser.ColumnRef]bool // GROUP BY takes a column before the name of an output column
	items     map[*parser.ColumnRef]bool // would name a column if they were a number
	positions map[string]bool            // the names in items, which are the same constant everywhere
}

func (n *stmtNames) walk(v reflect.Value, depth int) {
	if depth > 400 {
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			if s, ok := v.Interface().(*parser.SelectStmt); ok {
				n.outputNames(s)
			}
			n.walk(v.Elem(), depth+1)
		}
	case reflect.Slice:
		for i := range v.Len() {
			n.walk(v.Index(i), depth+1)
		}
	case reflect.Struct:
		if v.CanAddr() {
			if t, ok := v.Addr().Interface().(*parser.ResTarget); ok {
				n.targets = append(n.targets, t)
			}
		}
		if rv, ok := v.Interface().(parser.RangeVar); ok {
			name := rv.Alias
			if name == "" {
				name = rv.Name
			}
			n.relations[name] = true
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				n.walk(v.Field(i), depth+1)
			}
		}
	}
}

func (n *stmtNames) outputNames(s *parser.SelectStmt) {
	names := map[string]bool{}
	for _, t := range s.Targets {
		names[parser.OutputName(t)] = true
	}
	item := func(e parser.Expr, outputs map[*parser.ColumnRef]bool) {
		if c, ok := e.(*parser.ColumnRef); ok {
			if n.items[c], n.positions[c.Column] = true, true; c.Table == "" && names[c.Column] {
				outputs[c] = true
			}
		}
	}
	for _, o := range s.OrderBy {
		item(o.Expr, n.outputs)
	}
	for _, g := range s.GroupBy {
		item(g, n.groups)
	}
	for _, d := range s.DistinctOn {
		item(d, n.outputs)
	}
}

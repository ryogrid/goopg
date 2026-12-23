package executor

import (
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// sqlFuncParams resolves the parameter names in the body of an SQL function
// (sql_fn_post_column_ref). The analyzer tells which references are columns.
type sqlFuncParams struct {
	function string
	names    []string
	columns  map[sqlFuncRef]bool
}

// sqlFuncRef is a reference in the text; the analyzer may see a copy of a node.
type sqlFuncRef struct {
	pos  int
	name string
}

func (p *sqlFuncParams) Column(x *parser.ColumnRef) {
	if p.param(x) != nil {
		p.columns[sqlFuncRef{x.Pos(), x.Column}] = true
	}
}

func (p *sqlFuncParams) Param(x *parser.ColumnRef) bool { return p.param(x) != nil }

func (p *sqlFuncParams) number(pos int, name string) parser.Expr {
	for i, n := range p.names {
		if n != "" && strings.EqualFold(n, name) {
			return parser.NewParamRef(pos, i+1)
		}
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
		if !strings.EqualFold(x.Schema, p.function) {
			return nil
		}
		return field(p.number(x.Pos(), x.Table))
	case x.Table != "":
		if strings.EqualFold(x.Table, p.function) {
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
	p := &sqlFuncParams{function: function, names: names, columns: map[sqlFuncRef]bool{}}
	if len(names) == 0 {
		return stmt
	}
	used := false
	look := func(e parser.Expr) (parser.Expr, bool) {
		switch x := e.(type) {
		case *parser.ColumnRef:
			used = used || p.param(x) != nil
		case *parser.StarExpr:
			used = used || x.Table != ""
		}
		return nil, false
	}
	rewriteExprValue(reflect.ValueOf(stmt), look, 0)
	if !used {
		return stmt
	}
	scan := stmtNames{relations: map[string]bool{}, outputs: map[*parser.ColumnRef]bool{}}
	scan.walk(reflect.ValueOf(stmt), 0)
	if len(scan.relations) > 0 {
		// An error of the statement comes again when it is planned.
		_ = analyzer.Analyze(stmt, withColumnParams(ctxPlanCatalog(child), p))
	}
	param := func(x *parser.ColumnRef) parser.Expr {
		if scan.outputs[x] || p.columns[sqlFuncRef{x.Pos(), x.Column}] || x.Table != "" && scan.relations[strings.ToLower(x.Table)] {
			return nil
		}
		return p.param(x)
	}
	// The name in the text still names the output column (FigureColname).
	for _, t := range scan.targets {
		if x, ok := t.Expr.(*parser.ColumnRef); ok && t.Alias == "" && param(x) != nil {
			t.Alias = x.Column
		}
	}
	out, changed := rewriteExprValue(reflect.ValueOf(stmt), func(e parser.Expr) (parser.Expr, bool) {
		switch x := e.(type) {
		case *parser.ColumnRef:
			to := param(x)
			return to, to != nil
		case *parser.StarExpr:
			if x.Table == "" || scan.relations[strings.ToLower(x.Table)] {
				return nil, false
			}
			if x.Schema != "" && !strings.EqualFold(x.Schema, p.function) {
				return nil, false
			}
			to := p.number(x.Pos(), x.Table)
			if to == nil {
				return nil, false
			}
			return parser.NewIndirectionStar(x.Pos(), to), true
		}
		return nil, false
	}, 0)
	if !changed {
		return stmt
	}
	return out.Interface().(parser.Stmt)
}

func withColumnParams(cat catalog.Catalog, p *sqlFuncParams) catalog.Catalog {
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
			n.relations[strings.ToLower(name)] = true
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
		if t.Alias != "" {
			names[strings.ToLower(t.Alias)] = true
		} else if c, ok := t.Expr.(*parser.ColumnRef); ok {
			names[strings.ToLower(c.Column)] = true
		}
	}
	item := func(e parser.Expr) {
		if c, ok := e.(*parser.ColumnRef); ok && c.Table == "" && names[strings.ToLower(c.Column)] {
			n.outputs[c] = true
		}
	}
	for _, o := range s.OrderBy {
		item(o.Expr)
	}
	for _, g := range s.GroupBy {
		item(g)
	}
}

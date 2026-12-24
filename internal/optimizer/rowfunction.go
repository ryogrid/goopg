package optimizer

import (
	"errors"
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// `relation.name` is the call name(relation.*) when the relation has no column
// of that name (ParseFuncOrColumn, parse_func.c). The analyzer finds these
// references, and the statement is planned with the calls in their place.

// columnRefKey is a reference in the text: the analyzer may see a copy of a node.
type columnRefKey struct {
	pos    int
	column string
}

// RowFunction implements analyzer.RowFunctions.
func (c *stmtCatalog) RowFunction(x *parser.ColumnRef) {
	if c.st.rowFunctions == nil {
		c.st.rowFunctions = map[columnRefKey]bool{}
	}
	c.st.rowFunctions[columnRefKey{x.Pos(), x.Column}] = true
}

func rowFunctionCall(x *parser.ColumnRef) *parser.FuncCall {
	return parser.NewFuncCall(x.Pos(), parser.ObjectName{Name: x.Column}, []parser.Expr{parser.NewStarExpr(x.Pos(), x.Schema, x.Table)}, false)
}

// analyzeStmt analyzes s, which can be another statement then.
func analyzeStmt[S parser.Stmt](s S, cat catalog.Catalog) (S, error) {
	st := planStateOf(cat)
	if st != nil {
		st.rowFunctions = nil
	}
	err := analyzer.Analyze(s, cat)
	if err != nil {
		return s, toPlanError(err)
	}
	if st == nil || len(st.rowFunctions) == 0 {
		return s, nil
	}
	calls := st.rowFunctions
	v, _ := parser.RewriteExprValue(reflect.ValueOf(s), func(e parser.Expr) (parser.Expr, bool) {
		x, ok := e.(*parser.ColumnRef)
		if !ok || x.Table == "" || !calls[columnRefKey{x.Pos(), x.Column}] {
			return nil, false
		}
		return rowFunctionCall(x), true
	}, 0)
	s = v.Interface().(S)
	if err := analyzer.Analyze(s, cat); err != nil {
		return s, toPlanError(err)
	}
	return s, nil
}

// RowFunctionColumns returns the positions of the references of s that are calls.
func RowFunctionColumns(s *parser.SelectStmt, cat catalog.Catalog) (map[int]bool, error) {
	cat = &stmtCatalog{Catalog: cat, st: &planState{}}
	if err := analyzer.Analyze(s, cat); err != nil {
		return nil, toPlanError(err)
	}
	var out map[int]bool
	for k := range planStateOf(cat).rowFunctions {
		if out == nil {
			out = map[int]bool{}
		}
		out[k.pos] = true
	}
	return out, nil
}

// fieldFunctionOf is the call that `(expr).name` means, whose resolution as a
// field failed with err, or nil.
func fieldFunctionOf(x *parser.FieldSelect, err error, cat catalog.Catalog, resolve func(parser.Expr) (Expr, error)) (call *parser.FuncCall) {
	var pe *PlanError
	if !errors.As(err, &pe) || pe.Code != "42703" && pe.Code != "42809" || cat == nil {
		return nil
	}
	arg, err := resolve(x.Arg)
	if err != nil {
		return nil
	}
	c := parsefunc.NewCatalog(cat)
	typ, ok := certainTypeOf(c, arg)
	if !ok || !c.RowTypeFunction(typ, x.Field) {
		return nil
	}
	return parser.NewFuncCall(x.Pos(), parser.ObjectName{Name: x.Field}, []parser.Expr{x.Arg}, false)
}

// certainTypeOf is the type of e, if it is known.
func certainTypeOf(c *parsefunc.Catalog, e Expr) (oid uint32, ok bool) {
	defer func() {
		if p := recover(); p != nil {
			if _, unresolved := p.(parsefunc.Unresolved); !unresolved {
				panic(p)
			}
			oid, ok = 0, false
		}
	}()
	return argTyper{c}.typeOf(e), true
}

// columnProjection resolves the call `name(row)` that reads a column of the row
// (ParseComplexProjection), when there is no function for it. ok is false if x
// is no such call.
func columnProjection(cat catalog.Catalog, x *parser.FuncCall, resolve func(parser.Expr) (Expr, error)) (e Expr, ok bool, err error) {
	if len(x.Args) != 1 || x.Name.Schema != "" || x.Star || x.Distinct || x.ArgNames != nil || x.VariadicArray != nil || x.Over != nil ||
		x.Filter != nil || len(x.OrderBy) > 0 || len(x.WithinGroup) > 0 || cat == nil || x.ExplicitArray() || unlistedFuncNames[x.Name.Name] {
		return nil, false, nil
	}
	known := DispatchesByName(x.Name.Name)
	switch x.Args[0].(type) {
	case *parser.ColumnRef, *parser.StarExpr:
	default:
		if known {
			return nil, false, nil // not worth a second look at the argument
		}
	}
	arg, err := resolve(x.Args[0])
	if err != nil {
		return nil, false, nil
	}
	if _, row := arg.(*RowExpr); known && !row {
		return nil, false, nil
	}
	c := parsefunc.NewCatalog(cat)
	typ, ok := certainTypeOf(c, arg)
	if !ok || !c.IsRowType(typ) {
		return nil, false, nil
	}
	_, missing := c.ResolveFunction(parsefunc.FuncName{Name: x.Name.Name}, []parsefunc.Arg{{Type: typ}})
	if missing == nil {
		return nil, false, nil
	}
	if e, err := resolve(parser.NewFieldSelect(x.Pos(), x.Args[0], x.Name.Name)); err == nil {
		return e, true, nil
	}
	if known {
		return nil, false, nil
	}
	return nil, false, analysisError(x.Pos(), missing)
}

// rowFunctionOf is the call that x means, whose resolution as a column failed
// with err, or nil. It is for the statements that the analyzer does not see.
func rowFunctionOf(x *parser.ColumnRef, err error, ctx *resolveContext) *parser.FuncCall {
	var pe *PlanError
	if !errors.As(err, &pe) || pe.Code != "42703" || ctx.cat == nil {
		return nil
	}
	row, err := resolveExpr(parser.NewStarExpr(x.Pos(), x.Schema, x.Table), ctx)
	if err != nil {
		return nil
	}
	r, ok := row.(*RowExpr)
	if !ok {
		return nil
	}
	typ := r.RowTypeOID
	if typ == 0 {
		typ = parsefunc.RecordOID
	}
	if !parsefunc.NewCatalog(ctx.cat).RowTypeFunction(typ, x.Column) {
		return nil
	}
	return rowFunctionCall(x)
}

package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ParamTyper deduces the types of parameters the client did not declare
// (parse_param.c, setup_parse_variable_parameters): the first use that needs a
// type decides it. The planning catalog carries it
// (catalog.SearchPathCatalog.ParamTyper) while a Parse message is analysed.
type ParamTyper interface {
	// ParamType returns the type deduced so far for $n.
	ParamType(n int) (catalog.Type, bool)
	// Deduce finds the operators and functions of e as PostgreSQL does and
	// keeps the types that gives to parameters.
	Deduce(e Expr)
	// Settle says that $n is used as a t.
	Settle(n int, t catalog.Type)
}

func paramTyper(cat catalog.Catalog) ParamTyper {
	for cat != nil {
		if c, ok := cat.(interface{ ParameterTyper() any }); ok {
			if t, ok := c.ParameterTyper().(ParamTyper); ok {
				return t
			}
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}

// openParam returns the parameter e is, if its type is still unknown.
func openParam(t ParamTyper, e Expr) *ParamRef {
	p, ok := e.(*ParamRef)
	if !ok || p.Type.Name != UnknownTypeName {
		return nil
	}
	if _, known := t.ParamType(p.Number); known {
		return nil
	}
	return p
}

// deduceParams looks at the parameters that are direct operands of n, which
// was made for e; those deeper down had their turn.
func deduceParams(cat catalog.Catalog, e parser.Expr, n Expr) {
	switch e.(type) {
	case *parser.ColumnRef, *parser.IntegerConst, *parser.StringConst, *parser.NumericConst, *parser.ParamRef,
		*parser.NullConst, *parser.BooleanConst, *parser.TypedStringLit, *parser.RowExpr:
		return
	}
	if t := paramTyper(cat); t != nil {
		deduceNode(t, n)
	}
}

func deduceNode(t ParamTyper, n Expr) {
	settle := func(e Expr, typ catalog.Type) {
		if p := openParam(t, e); p != nil && typ.Name != "" && typ.Name != UnknownTypeName {
			t.Settle(p.Number, typ)
		}
	}
	text, boolean := catalog.Type{Name: "text"}, catalog.Type{Name: "bool"}
	switch x := n.(type) {
	case *CastExpr:
		settle(x.Operand, exprType(x))
		return
	case *LikeEscapePattern:
		settle(x.Pattern, text)
		settle(x.Escape, text)
		return
	case *IsBoolExpr:
		settle(x.Operand, boolean)
		return
	case *BinaryOp:
		if l, ok := RowConstructor(x.Left); ok {
			deduceRow(t, x.Op, l, x.Right)
			return
		}
		// The coercions goopg adds to a comparison itself.
		for _, side := range []Expr{x.Left, x.Right} {
			if c, ok := side.(*CastExpr); ok && !c.Explicit {
				settle(c.Operand, exprType(c))
			}
		}
	case *CaseExpr: // coerceCaseResults
		results := []Expr{x.Else}
		for _, w := range x.Whens {
			results = append(results, w.Then)
		}
		for _, r := range results {
			if c, ok := r.(*CastExpr); ok && !c.Explicit {
				settle(c.Operand, exprType(c))
			}
		}
	case *FuncCall:
		if x.Op != nil { // resolved already, with the coercions of its operands
			for _, a := range x.Args {
				if c, ok := a.(*CastExpr); ok && !c.Explicit {
					settle(c.Operand, exprType(c))
				}
			}
		}
	case *InExpr:
		if l, ok := x.Operand.(*RowExpr); ok {
			for _, item := range x.List {
				deduceRow(t, parser.OpEq, l, item)
			}
			return
		}
		if x.Plan != nil {
			if out := x.Plan.Output(); len(out) == 1 {
				settle(x.Operand, out[0].Type)
			}
			return
		}
	}
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], n)
	if !ok {
		return
	}
	if !anyOpen(t, slots) {
		return
	}
	t.Deduce(n)
	if !anyOpen(t, slots) {
		return
	}
	// Something else in n is beyond Deduce, for example a subquery. Its type is
	// all that matters.
	c, ok := shallowCloneExpr(n)
	if !ok {
		return
	}
	cs, _ := exprChildSlots(buf[:0], c)
	for i, s := range cs {
		if s.expr == nil {
			continue
		}
		switch (*s.expr).(type) {
		case nil, *ParamRef, *StringConst, *IntegerConst, *NumericConst, *NullConst, *BooleanConst, *TypedStringLit:
		default:
			*s.expr = &ColumnRef{Index: i, Name: "?column?", Type: exprType(*s.expr)}
		}
	}
	t.Deduce(c)
	if b, ok := n.(*BinaryOp); ok && anyOpen(t, slots) {
		switch b.Op {
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			settle(b.Left, exprType(b.Right))
			settle(b.Right, exprType(b.Left))
		}
	}
}

// deduceFuncArgs is deduceParams for a function in FROM, whose arguments are
// resolved one by one.
func deduceFuncArgs(cat catalog.Catalog, tf *parser.TableFuncRef, ctx *resolveContext) {
	t := paramTyper(cat)
	if t == nil {
		return
	}
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	call := func(name string, args []parser.Expr) {
		fc := &FuncCall{Name: name}
		for _, a := range args {
			e, err := resolveExpr(a, ctx)
			if err != nil {
				return
			}
			fc.Args = append(fc.Args, e)
		}
		deduceNode(t, fc)
	}
	call(tf.Name, tf.Args)
	for _, f := range tf.RowsFuncs {
		call(f.Name, f.Args)
	}
}

func anyOpen(t ParamTyper, slots []exprSlot) bool {
	for _, s := range slots {
		if s.expr != nil && openParam(t, *s.expr) != nil {
			return true
		}
	}
	return false
}

// deduceRow is make_row_comparison_op: one operator per pair.
func deduceRow(t ParamTyper, op parser.OpCode, l *RowExpr, right Expr) {
	r, ok := RowConstructor(right)
	if !ok || len(l.Elems) != len(r.Elems) {
		return
	}
	for i := range l.Elems {
		deduceNode(t, &BinaryOp{Op: op, Left: l.Elems[i], Right: r.Elems[i]})
	}
}

// deduceSetOpParams gives a parameter that is a column of one branch of a set
// operation the type of the other branch, text if that is unknown as well.
func deduceSetOpParams(cat catalog.Catalog, left, right Node, n int) {
	t := paramTyper(cat)
	if t == nil {
		return
	}
	column := func(n Node, i int) (p *ParamRef, typ catalog.Type) {
		if pr, ok := n.(*Project); ok {
			if p = openParam(t, pr.Targets[i]); p != nil || isUntypedLiteral(pr.Targets[i]) {
				return p, catalog.Type{Name: "text"}
			}
		}
		return nil, n.Output()[i].Type
	}
	for i := 0; i < n; i++ {
		lp, lt := column(left, i)
		rp, rt := column(right, i)
		if lp != nil {
			t.Settle(lp.Number, rt)
		}
		if rp != nil {
			t.Settle(rp.Number, lt)
		}
	}
}

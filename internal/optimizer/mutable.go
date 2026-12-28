package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// PlannedTraits is what the planner makes of an expression.
type PlannedTraits struct {
	Mutable  bool // it calls something that is not immutable
	Constant bool
	// Known is false for an expression with something that nodeProc does not know.
	Known bool
}

// TraitsAfterPlanning is contain_mutable_functions_after_planning for an expression over
// tbl. The error is one of the planning, as of a function whose body is not valid.
func TraitsAfterPlanning(e parser.Expr, cat catalog.Catalog, tbl *catalog.Table) (traits PlannedTraits, err error) {
	ctx := singleBindingContext(tbl, tbl.Name, DefaultPlannerSettings())
	ctx.cat = withPlanState(cat)
	r, err := resolveExpr(e, ctx)
	st := planStateOf(ctx.cat)
	if err != nil || st == nil {
		return traits, nil // it was analyzed before
	}
	st.statement = true
	if r, err = foldValue(r, ctx.cat); err != nil {
		return traits, err
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			traits, err = PlannedTraits{}, nil
		}
	}()
	f := newFolder(ctx.cat)
	t := f.typer()
	known := true
	done := walkExprRefs(r, scopeVeto, exprVisitor{Visit: func(n Expr) bool {
		if _, ok := n.(*ColumnRef); ok {
			return true
		}
		p := f.nodeProc(t, n)
		if p == nil {
			known = false
			return true
		}
		traits.Mutable = traits.Mutable || p.volatile != 'i'
		c, ok := n.(*CastExpr)
		return !ok || !isUntypedString(c.Operand)
	}})
	traits.Known = known && done
	_, traits.Constant = isConstForm(r)
	return traits, nil
}

package optimizer

import (
	"errors"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Where a set-returning function is not allowed, beside the clauses that function
// knows (check_srf_call_placement).

// returnsSet reports that the function x means returns a set.
func (w *aggWalker) returnsSet(x *parser.FuncCall) bool {
	if !isSetCall(x, w.cat) || alwaysReturnsSet(x, w.cat) {
		return isSetCall(x, w.cat)
	}
	defer pauseWatch(w.cat)()
	// Subqueries in the arguments get no numbers of the statement, and only their types count.
	own := planState{analysisOnly: true}
	if st := planStateOf(w.cat); st != nil {
		own.ctes, own.settings = st.ctes, st.settings
	}
	cat := &stmtCatalog{Catalog: w.cat, st: &own}
	ctx := w.columns(len(w.scopes)-1, cat)
	bc, err := bindRoutineCall(cat, funcCallAsWritten(x), func(e parser.Expr) (Expr, error) { return resolveExpr(e, ctx) })
	return err == nil && bc != nil && bc.routine != nil && expandsAsUserSRF(bc.routine)
}

// columns resolves the columns of the i-th level and of those above. The positions
// of the columns mean nothing.
func (w *aggWalker) columns(i int, cat catalog.Catalog) *resolveContext {
	if i < 0 {
		if w.ctx != nil {
			return w.ctx
		}
		return &resolveContext{cat: cat, settings: DefaultPlannerSettings()}
	}
	sc := w.enter(i)
	var bindings []rangeBinding
	var schema Schema
	for n, r := range sc.rels {
		bindings = append(bindings, rangeBinding{table: r.Table, alias: r.Alias, offset: len(schema), sourceIdx: int16(n + 1), qualifiedOnly: r.QualifiedOnly, scalar: r.Scalar, view: r.NoSystem, belowJoin: r.BelowJoin})
		schema = append(schema, tableSchemaWithSource(r.Table, int16(n+1))...)
	}
	ctx := newResolveContext(bindings, schema, DefaultPlannerSettings())
	ctx.cat, ctx.parent = cat, w.columns(i-1, cat)
	return ctx
}

func (w *aggWalker) setMisplaced(construct string) error {
	return &PlanError{Pos: w.lastSet.Pos(), Code: "0A000", Message: "set-returning functions are not allowed in " + construct,
		Hint: "You might be able to move the set-returning function into a LATERAL FROM item."}
}

func notASet(construct string) string { return "argument of " + construct + " must not return a set" }

// IsAnalysisError reports an error that parse analysis or the rewriter raises though
// its code is not of class 42: a set-returning function at a place where none is
// allowed, a target that cannot be changed.
func IsAnalysisError(err error) bool {
	var pe *PlanError
	return errors.As(err, &pe) && (pe.analysis || pe.Code == "0A000" && slices.ContainsFunc([]string{
		"set-returning functions are not allowed", "set-returning functions must appear",
		"aggregate function calls cannot contain set-", "window function calls cannot contain set-",
	}, func(s string) bool { return strings.HasPrefix(pe.Message, s) }))
}

// boolean is walk for an expression that coerce_to_boolean takes.
func (w *aggWalker) boolean(e parser.Expr, construct string) error {
	last := w.lastSet
	if err := w.expr(e); err != nil || w.lastSet == last {
		return err
	}
	return &PlanError{Pos: writtenLeftmostPos(e), Code: "42804", Message: notASet(construct)}
}

// condition is walk for an expression that has conditions. done tells that e is one.
func (w *aggWalker) condition(e parser.Expr) (done bool, err error) {
	booleans := func(construct string, es ...parser.Expr) (bool, error) {
		for _, e := range es {
			if err := w.boolean(e, construct); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	switch x := e.(type) {
	case *parser.BinaryOp:
		switch x.Op {
		case parser.OpAnd:
			return booleans("AND", x.Left, x.Right)
		case parser.OpOr:
			return booleans("OR", x.Left, x.Right)
		}
	case *parser.UnaryOp:
		if x.Op == parser.OpNot {
			done, err := booleans("NOT", x.Operand)
			if b, ok := x.Operand.(*parser.BinaryOp); ok && b.Pos() == x.Pos() { // NOT BETWEEN is < OR > (transformAExprBetween)
				if pe, ok := err.(*PlanError); ok && pe.Message == notASet("AND") {
					pe.Message = notASet("OR")
				}
			}
			return done, err
		}
	case *parser.IsBoolExpr:
		construct := "UNKNOWN"
		if x.TestTrue {
			construct = "TRUE"
		} else if x.TestFalse {
			construct = "FALSE"
		}
		if x.Negated {
			construct = "NOT " + construct
		}
		return booleans("IS "+construct, x.Operand)
	case *parser.CaseExpr:
		last := w.lastSet
		if err := w.expr(x.Operand); err != nil {
			return true, err
		}
		for _, c := range x.Whens {
			if err := w.boolean(c.When, "CASE/WHEN"); err != nil {
				return true, err
			}
			if err := w.expr(c.Then); err != nil {
				return true, err
			}
		}
		if err := w.expr(x.Else); err != nil {
			return true, err
		}
		if w.lastSet != last {
			return true, w.setMisplaced("CASE")
		}
		return true, nil
	case *parser.InExpr:
		if x.Subquery != nil || x.Quantified || len(x.List) == 0 {
			return false, nil
		}
		// transformAExprIn compares with an array of the items without a column, if
		// there are two at least, and with each of the others.
		last := w.lastSet
		if err := w.expr(x.Operand); err != nil {
			return true, err
		}
		operand := w.lastSet != last
		single := len(x.List) - countFunc(x.List, func(e parser.Expr) bool { return !w.hasColumn(e) })
		if len(x.List)-single < 2 {
			single = len(x.List)
		}
		refused := false
		for _, item := range x.List {
			last := w.lastSet
			if err := w.expr(item); err != nil {
				return true, err
			}
			if single == len(x.List) || w.hasColumn(item) {
				refused = refused || operand || w.lastSet != last
			}
		}
		if refused {
			return true, &PlanError{Pos: writtenLeftmostPos(x.Operand), Code: "42804", Message: notASet("IN")}
		}
		return true, nil
	}
	return false, nil
}

func countFunc(es []parser.Expr, f func(parser.Expr) bool) (n int) {
	for _, e := range es {
		if f(e) {
			n++
		}
	}
	return n
}

// hasColumn is contain_vars_of_level for the current level.
func (w *aggWalker) hasColumn(e parser.Expr) bool {
	found := false
	replaceWritten(e, func(e parser.Expr) parser.Expr {
		if c, ok := e.(*parser.ColumnRef); ok {
			found = found || w.level(c) == 0
		}
		return nil
	})
	return found
}

// writtenLeftmostPos is exprLocation of an operator expression.
func writtenLeftmostPos(e parser.Expr) int {
	for {
		b, ok := e.(*parser.BinaryOp)
		if !ok {
			return e.Pos()
		}
		e = b.Left
	}
}

// tableFunction is walk for a function in FROM, with the checks of
// transformRangeFunction.
func (w *aggWalker) tableFunction(f *parser.TableFuncRef) error {
	calls := [][]parser.Expr{f.Args}
	for _, r := range f.RowsFuncs {
		calls = append(calls, r.Args)
	}
	for _, args := range calls {
		last := w.lastSet
		if err := w.exprs(args); err != nil {
			return err
		}
		if w.placeSets && w.lastSet != last {
			return &PlanError{Pos: w.lastSet.Pos(), Code: "0A000", Message: "set-returning functions must appear at top level of FROM"}
		}
	}
	return nil
}

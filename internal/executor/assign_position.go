package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// PostgreSQL coerces a literal that is assigned to a column at parse time, so its error
// points at the literal. Here the value meets the type of the column when the row is
// made; the position is looked up when that fails.

// coerceAssigned is coerceRowForConstraintChecks for a statement: source gives the
// expression that row[i] comes from, nil if there is none.
func coerceAssigned(cols []catalog.Column, row Row, include func(i int) bool, ctx *Context, pos int, source func(i int) optimizer.Expr) error {
	at := -1
	err := coerceRowForConstraintChecks(cols, row, func(i int) bool { at = i; return include(i) }, ctx, pos)
	ee, ok := err.(*ExecError)
	if !ok || ee.Pos != 0 || !inputErrorCode(ee) {
		return err
	}
	if lit, ok := source(at).(*optimizer.StringConst); ok {
		ee.Pos = lit.Pos()
	}
	return err
}

// inputErrorCode excludes what the length coercion raises: that is a function call,
// which has no position.
func inputErrorCode(ee *ExecError) bool {
	switch ee.Code {
	case "22001", "22026":
		return false
	}
	return ee.Message != "numeric field overflow"
}

// assignedBy finds the expression of column i of the row that child, which runs
// plan.Source, returned last.
func assignedBy(plan *optimizer.Insert, child Operator, i int) optimizer.Expr {
	var exprs []optimizer.Expr
	switch src := plan.Source.(type) {
	case *optimizer.Project:
		exprs = src.Targets
	case *optimizer.Values:
		if v := planValuesOp(child); v != nil && v.idx > 0 && v.idx <= len(v.rows) {
			exprs = v.rows[v.idx-1]
		}
	}
	for from, to := range plan.ColumnIndex {
		if to == i && from < len(exprs) {
			return exprs[from]
		}
	}
	return nil
}

// planValuesOp is planMaterializeOp for a Values node.
func planValuesOp(op Operator) *valuesOp {
	switch t := op.(type) {
	case *valuesOp:
		return t
	case *instrumentedOp:
		return planValuesOp(t.underlying())
	case *opNodeOperator:
		if st, ok := t.tree.ops[t.idx].state.(*opAdapterState); ok {
			return planValuesOp(st.op)
		}
	}
	return nil
}

// assignTo coerces a value to the type of a column with its length or precision,
// as an assignment does.
func assignTo(ctx *Context, col *catalog.Column, d Datum) (Datum, error) {
	row := Row{d}
	if err := coerceRowForConstraintChecks([]catalog.Column{*col}, row, func(int) bool { return true }, ctx, 0); err != nil {
		return Datum{}, err
	}
	if d = row[0]; d.Kind == KindString && !col.Type.IsArray {
		s, err := coerceTextLikeDatum(col.Type, d)
		return NewStringDatum(s), err
	}
	return d, nil
}

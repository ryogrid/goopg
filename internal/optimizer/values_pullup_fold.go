package optimizer

// M0150-0147 — pull_up_simple_values before eval_const_expressions.
//
// PostgreSQL replaces a query level's only FROM item, a single-row VALUES of
// non-volatile expressions, by its row (prepjointree.c pull_up_simple_values,
// is_simple_values), so the columns become those expressions and
// eval_const_expressions then folds `ts + interval '1 s'` to one timestamp
// and a constant qual away. goopg keeps the Values leaf and only showed the
// row in EXPLAIN (EntryOf), so the expression was never folded. The fold pass
// now does the substitution first for a Project or Filter directly over such
// a Values, when the row's cells are literals: the literal replaces the
// column, and the expression folds as if it had been written with it.

// singleRowValues is v when n is a one-row VALUES of the statement (not a
// virtual catalog), the leaf pull_up_simple_values replaces.
func singleRowValues(n Node) *Values {
	v, ok := n.(*Values)
	if !ok || v.VirtualSource != nil || len(v.Rows) != 1 || v.defaultsFrom > 0 {
		return nil
	}
	return v
}

// valuesRowLiterals are the folded cells of v's row that are literals of
// the column's type; nil at a cell that is not.
func (f *folder) valuesRowLiterals(v *Values) []Expr {
	out := v.Output()
	lits := make([]Expr, len(v.Rows[0]))
	any := false
	for i, cell := range v.Rows[0] {
		if i >= len(out) {
			break
		}
		switch c := f.fold(cell).(type) {
		case *IntegerConst, *StringConst, *NumericConst, *BooleanConst, *TypedStringLit, *IntervalLit:
			if t := exprType(c); !t.IsArray && !out[i].Type.IsArray && t.Name != "" && t.Name == out[i].Type.Name {
				lits[i], any = c, true
			}
		}
	}
	if !any {
		return nil
	}
	return lits
}

// pullUpValuesRow is e with each reference to a column of the one-row
// VALUES below replaced by that column's literal. A reference whose name
// does not match the column is left alone, as is e when it has a sublink.
func pullUpValuesRow(e Expr, lits []Expr, out Schema) Expr {
	if e == nil || lits == nil {
		return e
	}
	res, ok := cloneExprRefs(e, scopeVeto, exprRewriter{Rewrite: func(x Expr) Expr {
		cr, isRef := x.(*ColumnRef)
		if !isRef || cr.Index < 0 || cr.Index >= len(lits) || cr.Index >= len(out) || lits[cr.Index] == nil {
			return x
		}
		if cr.Name != "" && cr.Name != out[cr.Index].Name || cr.Type.Name != out[cr.Index].Type.Name || cr.Type.IsArray {
			return x
		}
		lit, ok := cloneExprRefs(lits[cr.Index], scopeVeto, exprRewriter{})
		if !ok {
			return x
		}
		return lit
	}})
	if !ok {
		return e
	}
	return res
}

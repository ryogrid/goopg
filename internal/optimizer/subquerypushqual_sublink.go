package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// pushValuesIntoSublinks takes the constants of WHERE into the subqueries of IN and
// EXISTS: in `x = 1 AND x IN (SELECT k ...)` the subquery needs only the rows with
// k = 1, and so does `EXISTS (SELECT ... WHERE k = x)`. PostgreSQL makes joins of
// these first and has x and k in one equivalence class, whose constant
// set_subquery_pathlist then takes into a view or a grouped subquery.
//
// NOT EXISTS is no different, as no row with another x is kept. NOT IN is: a NULL
// among the values of k counts.
func pushValuesIntoSublinks(s *parser.SelectStmt, cat catalog.Catalog, scope *rtableScope) *parser.SelectStmt {
	where := splitParserConjuncts(s.Where, nil)
	if len(where) < 2 || !slices.ContainsFunc(where, func(c parser.Expr) bool { return sublinkOf(c) != nil }) {
		return s
	}
	items, ok := qualItemsOf(s, s.FromExprs, cat)
	if !ok {
		return s
	}
	values := columnValues(s, where, items, cat)
	if len(values) == 0 {
		return s
	}
	valueOf := func(e parser.Expr) (columnValue, bool) {
		col, ok := e.(*parser.ColumnRef)
		if !ok {
			return columnValue{}, false
		}
		at, ok := resolveQualColumn(col, items)
		v, known := values[at]
		return v, ok && known
	}
	changed := false
	for i, c := range where {
		sub := sublinkOf(c)
		if sub == nil {
			continue
		}
		switch x := c.(type) {
		case *parser.InExpr:
			v, ok := valueOf(x.Operand)
			if !ok {
				continue
			}
			body := newQualItem(parser.RangeVar{Subquery: x.Subquery, Alias: anyDerivedAlias}, 0, 0, false, cat)
			if body.body == nil || len(body.names) != 1 || !v.fits(body.typeOf(0, cat)) {
				continue
			}
			cond := parser.NewBinaryOp(c.Pos(), parser.OpEq, parser.NewColumnRef(c.Pos(), []string{body.names[0]}), v.value)
			if !body.push(pushedQual{cond: cond, column: 0, value: v.value, pos: c.Pos()}, []int{0}) {
				continue
			}
			rv, ok := body.withQuals(planStateOf(cat), scope)
			if !ok {
				continue
			}
			in := *x
			in.Subquery = rv.Subquery
			where[i], changed = &in, true
		default:
			inner, ok := qualItemsOf(sub, sub.FromExprs, cat)
			if !ok {
				continue
			}
			conds := splitParserConjuncts(sub.Where, nil)
			written := len(conds)
			for _, link := range conds[:written] {
				l, r, ok := columnEquality(link)
				if !ok {
					continue
				}
				own, ok := resolveQualColumn(l, inner)
				if !ok {
					l, r = r, l
					own, ok = resolveQualColumn(l, inner)
				}
				if !ok || !readsOuterQuery(r, inner) {
					continue
				}
				if v, ok := valueOf(r); ok && v.fits(inner[own.item].typeOf(own.column, cat)) {
					conds = append(conds, parser.NewBinaryOp(link.Pos(), parser.OpEq, l, v.value))
				}
			}
			if len(conds) == written {
				continue
			}
			body := *sub
			body.Where = andParserConjuncts(conds)
			where[i], changed = withSublink(c, &body), true
		}
	}
	if !changed {
		return s
	}
	out := *s
	out.Where = andParserConjuncts(where)
	return &out
}

// sublinkOf is the subquery of `x IN (SELECT ...)`, `x = ANY (SELECT ...)` or [NOT]
// EXISTS.
func sublinkOf(c parser.Expr) *parser.SelectStmt {
	switch x := c.(type) {
	case *parser.InExpr:
		if !x.Negated && !x.NotEqualAny && !x.AllOp && (x.AnyOp == 0 || x.AnyOp == parser.OpEq) {
			return x.Subquery
		}
	case *parser.ExistsExpr:
		return x.Subquery
	case *parser.UnaryOp:
		if e, ok := x.Operand.(*parser.ExistsExpr); ok && x.Op == parser.OpNot {
			return e.Subquery
		}
	}
	return nil
}

// columnValue is what a column is always equal to.
type columnValue struct {
	value parser.Expr
	sig   string // the type of the column that the value was written for
}

// fits says that a column of type sig can be compared with the value instead.
func (v columnValue) fits(sig string) bool {
	_, whole := v.value.(*parser.IntegerConst)
	return whole || sig != "" && sig == v.sig
}

// columnValues finds the columns of items that WHERE, or the ON of an inner join
// together with it, equates to a constant.
func columnValues(s *parser.SelectStmt, where []parser.Expr, items []*qualItem, cat catalog.Catalog) map[itemColumn]columnValue {
	values := map[itemColumn]columnValue{}
	conds := slices.Clone(where)
	for _, f := range s.FromExprs {
		for _, j := range f.Joins {
			if j.Type != parser.JoinInner {
				break // of a join above it the ON restricts still, but that is rare
			}
			conds = splitParserConjuncts(j.On, conds)
		}
	}
	for _, c := range conds {
		if col, value, ok := columnIsValue(c); ok {
			if at, ok := resolveQualColumn(col, items); ok {
				if _, known := values[at]; !known {
					values[at] = columnValue{value, items[at.item].typeOf(at.column, cat)}
				}
			}
		}
	}
	for again := len(values) > 0; again; {
		again = false
		for _, c := range conds {
			a, b, ok := columnEquality(c)
			if !ok {
				continue
			}
			l, okL := resolveQualColumn(a, items)
			r, okR := resolveQualColumn(b, items)
			if !okL || !okR {
				continue
			}
			vl, knownL := values[l]
			vr, knownR := values[r]
			switch {
			case knownL && !knownR && vl.fits(items[r.item].typeOf(r.column, cat)):
				values[r], again = vl, true
			case knownR && !knownL && vr.fits(items[l.item].typeOf(l.column, cat)):
				values[l], again = vr, true
			}
		}
	}
	return values
}

// readsOuterQuery says that r is no column of items.
func readsOuterQuery(r *parser.ColumnRef, items []*qualItem) bool {
	if r.Table != "" {
		return ofOuterQuery(r, items)
	}
	return r.Schema == "" && !slices.ContainsFunc(items, func(x *qualItem) bool {
		return x.names == nil || slices.Contains(x.names, r.Column)
	})
}

// withSublink is EXISTS or NOT EXISTS with another subquery.
func withSublink(c parser.Expr, body *parser.SelectStmt) parser.Expr {
	switch x := c.(type) {
	case *parser.UnaryOp:
		not := *x
		not.Operand = withSublink(x.Operand, body)
		return &not
	case *parser.ExistsExpr:
		exists := *x
		exists.Subquery = body
		return &exists
	}
	return c
}

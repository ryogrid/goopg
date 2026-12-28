package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// compareSortValues compares two values of the sort key e that are not NULL,
// in ascending order.
func compareSortValues(ctx *Context, e optimizer.Expr, a, b Datum, pos int) (int, error) {
	u, ok := e.(*optimizer.SortUsing)
	if !ok {
		return compareValues(ctx, a, b, pos, e)
	}
	d, err := evalExpr(u.Compare, Row{a, b}, ctx)
	if err != nil {
		return 0, err
	}
	if d.IsNull() {
		return 0, &ExecError{Code: "XX000", Message: "comparison function " + u.Compare.(*optimizer.FuncCall).Name + " returned NULL"}
	}
	return int(d.Int), nil
}

// anySortUsing reports whether a key does not sort by its type's own order.
func anySortUsing(keys []optimizer.SortKey) bool {
	for i := range keys {
		if _, ok := keys[i].Expr.(*optimizer.SortUsing); ok {
			return true
		}
	}
	return false
}

// evalBtreeCompare calls the comparison function of a built-in btree operator
// class that compares as goopg sorts.
func evalBtreeCompare(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	var v [2]Datum
	for i := range v {
		d, err := evalExprSlot(x.Args[i], slot, ctx)
		if err != nil || d.IsNull() {
			return NullDatum, err
		}
		v[i] = d
	}
	if strings.EqualFold(x.Name, "bpcharcmp") {
		v[0], v[1] = trimStringDatum(v[0]), trimStringDatum(v[1])
	}
	switch strings.ToLower(x.Name) { // which give the difference
	case "btint2cmp":
		return NewIntDatum(v[0].Int - v[1].Int), nil
	case "btcharcmp":
		a, b := append([]byte(v[0].StringValue()), 0), append([]byte(v[1].StringValue()), 0)
		return NewIntDatum(int64(a[0]) - int64(b[0])), nil
	}
	c, err := compareDatumTyped(v[0], v[1], x.Pos(), x.Args[0])
	return NewIntDatum(int64(c)), err
}

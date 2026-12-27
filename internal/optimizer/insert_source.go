package optimizer

import (
	"reflect"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// selectScan is the scan of the SELECT of an INSERT, which transformInsertStmt
// makes a subquery of that name.
func selectScan(sel Node) *SubqueryScan {
	schema := slices.Clone(sel.Output())
	seen := map[string]int{}
	for i, c := range schema {
		schema[i].Name = uniqueColumnName(c.Name, seen)
	}
	return &SubqueryScan{pos: sel.Pos(), Alias: "*SELECT*", Child: sel, schema: schema, kept: true}
}

// uniqueColumnName is make_colname_unique.
func uniqueColumnName(name string, seen map[string]int) string {
	n, dup := seen[name]
	if !dup {
		seen[name] = 0
		return name
	}
	for {
		n++
		out := name + "_" + strconv.Itoa(n)
		if _, taken := seen[out]; !taken {
			seen[name], seen[out] = n, 0
			return out
		}
	}
}

// keepsSelectScan says that the plan has the scan of the SELECT: it is not
// simple enough to be pulled up (is_simple_subquery, is_simple_union_all), and
// the row it returns is not the new row of tbl (trivial_subqueryscan). used are
// its outputs that are stored, into the columns mapped.
func keepsSelectScan(s *parser.SelectStmt, sel Node, tbl *catalog.Table, used, mapped []int, cat catalog.Catalog) bool {
	return !isSimpleSelect(s, sel, cat) && !isNewRow(sel.Output(), tbl, used, mapped)
}

func isSimpleSelect(s *parser.SelectStmt, sel Node, cat catalog.Catalog) bool {
	if len(s.OrderBy) > 0 || s.Limit != nil || s.Offset != nil || s.WithTies || s.With != nil || len(s.Locking) > 0 {
		return false
	}
	if s.SetOp != nil || s.SetOpOperand != nil {
		so, ok := PrintedNode(sel).(*SetOp)
		return ok && so.All && so.Op == parser.SetOpUnion && !unionAllChainTypesDiffer(so)
	}
	if len(s.GroupBy) > 0 || s.GroupingSets != nil || s.Having != nil || s.Distinct || len(s.DistinctOn) > 0 {
		return false
	}
	switch x := PrintedNode(sel).(type) {
	case *Aggregate, *WindowAgg, *ProjectSet:
		return false
	case *ForeignScan:
		if up, _ := x.Grouping(); up != nil {
			return false
		}
	}
	p, ok := sel.(*Project)
	return !ok || !slices.ContainsFunc(p.Targets, func(t Expr) bool { return targetIsVolatile(t, cat) })
}

// isSimpleSubquery is is_simple_subquery as far as the statement alone tells.
func isSimpleSubquery(s *parser.SelectStmt) bool {
	return s.With == nil && s.SetOp == nil && s.SetOpOperand == nil && len(s.OrderBy) == 0 && s.Limit == nil && s.Offset == nil && !s.WithTies &&
		len(s.Locking) == 0 && len(s.GroupBy) == 0 && s.GroupingSets == nil && s.Having == nil && !s.Distinct && len(s.DistinctOn) == 0 &&
		len(s.WindowClause) == 0 && !slices.ContainsFunc(s.Targets, func(t parser.ResTarget) bool { return t.Expr != nil && (exprHasAggregate(t.Expr) || parserExprHasWindowFunc(t.Expr)) })
}

// sameTypeAs compares two types. Only the type of a stored column has a Class.
func sameTypeAs(a, b catalog.Type) bool {
	a.Class, b.Class = 0, 0
	return reflect.DeepEqual(a, b)
}

// isNewRow says that the outputs used are the columns of tbl one by one, without
// any coercion.
func isNewRow(out Schema, tbl *catalog.Table, used, mapped []int) bool {
	if len(used) != len(tbl.Columns) || len(used) != len(out) || len(tbl.DroppedBefore) > 0 {
		return false
	}
	for i, from := range used {
		if from != i || mapped[from] != i || !sameTypeAs(out[i].Type, tbl.Columns[i].Type) {
			return false
		}
	}
	return true
}

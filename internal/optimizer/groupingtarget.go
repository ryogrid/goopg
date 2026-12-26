package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// columnsAboveGrouping are the columns of the grouping that the statement reads
// above it, in the order of the grouping's target in PostgreSQL
// (make_sort_input_target): the select list, then what only ORDER BY has, then what
// only GROUP BY has. An aggregate that only HAVING reads is not among them. nil
// means that all columns are read.
func columnsAboveGrouping(s *parser.SelectStmt, agg *aggregateSurface) []int {
	if len(s.DistinctOn) > 0 || agg.node.GroupingSets != nil {
		return nil
	}
	simple := func(e parser.Expr) bool { return !hasParserSublink(e) && !parserExprHasWindowFunc(e) }
	for _, t := range s.Targets {
		if !simple(t.Expr) {
			return nil
		}
	}
	exprs, _, err := resolveTargetsAfterAggregate(s.Targets, agg)
	if err != nil {
		return nil // reported by the real resolution
	}
	for _, o := range s.OrderBy {
		e := resolveOrderBySubstitution(o.Expr, s.Targets)
		if targetNumber(e, s.Targets) >= 0 {
			continue
		}
		if !simple(e) {
			return nil
		}
		r, err := resolveExprAfterAggregate(e, agg)
		if err != nil {
			return nil
		}
		exprs = append(exprs, r)
	}
	read := []int{}
	place := func(i int) {
		if !slices.Contains(read, i) {
			read = append(read, i)
		}
	}
	known := true
	for _, e := range exprs {
		visitColumnRefNodes(e, func(c *ColumnRef) { place(c.Index) }, func() { known = false })
	}
	for i := range agg.node.GroupExprs {
		place(i)
	}
	if !known || slices.ContainsFunc(read, func(i int) bool { return i < 0 || i >= len(agg.node.schema) }) {
		return nil
	}
	return read
}

// readsOnly reports that targets and keys, in the columns of n, read none that
// columnsAboveGrouping left out.
func (n *Aggregate) readsOnly(targets []Expr, keys []SortKey) bool {
	if n.read == nil {
		return true
	}
	ok := true
	visit := func(e Expr) {
		visitColumnRefNodes(e, func(c *ColumnRef) { ok = ok && slices.Contains(n.read, c.Index) }, func() { ok = false })
	}
	for _, e := range targets {
		visit(e)
	}
	for _, k := range keys {
		visit(k.Expr)
	}
	return ok
}

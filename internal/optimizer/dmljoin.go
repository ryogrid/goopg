package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// planJoinedItems plans the FROM list of an UPDATE or the USING list of a DELETE.
// bindings has the target, whose row has width columns; the rows of the items
// follow it. It returns the bindings, the plans and the columns of the items.
func planJoinedItems(items []parser.RangeVar, bindings []rangeBinding, width int, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) ([]rangeBinding, []Node, Schema, error) {
	var scans []Node
	var schema Schema
	source := int16(1)
	if len(items) > 1 && slices.ContainsFunc(items[1:], parser.RangeVar.MayBeLateral) {
		// A LATERAL item reads those before it.
		join := parser.FromExpr{Base: items[0]}
		if j, ok := items[0].GroupedJoin(); ok {
			join = parser.FromExpr{Base: j.Base, Joins: slices.Clone(j.Joins)}
		}
		for _, rv := range items[1:] {
			join.Joins = append(join.Joins, parser.JoinExpr{Type: parser.JoinCross, Right: rv})
		}
		items = []parser.RangeVar{groupedJoinOf(join)}
	}
	for _, rv := range items {
		source++
		node, b, err := planScanRangeVar(rv, cat, source, nil, ps, scope)
		if err != nil {
			return nil, nil, nil, err
		}
		if b.alias == "" {
			b.alias = rv.Alias
			if b.alias == "" {
				b.alias = rv.Name
			}
		}
		out := tableSchemaWithSource(b.table, source)
		if n := node.Output(); len(n) > len(out) {
			out = n // it has system columns
		}
		if b.ctidColIdx == 0 && bindingIsRelation(b) && scope.ctidWants(b.alias, b.table.Name, b.table.ForeignServerName == "") {
			// The combined row has the identity of the target's row only.
			b.ctidColIdx = len(out)
			node = wrapWithCtid(node, source, rv.Pos())
			out = append(out[:len(out):len(out)], SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: source})
		}
		b.offset = width
		grouped, err := groupedJoinBindings(rv, cat, b, len(b.table.Columns), scope)
		if err != nil {
			return nil, nil, nil, err
		}
		if grouped != nil {
			bindings = append(bindings, grouped...)
			source += int16(len(grouped) - 1)
		} else {
			bindings = append(bindings, b)
		}
		width += len(out)
		schema = append(schema, out...)
		scans = append(scans, node)
	}
	return bindings, scans, schema, nil
}

// JoinQuals divides the condition of a join whose rows consist of parts with
// these widths, the target's first. alone[i] are the conjuncts that read part i
// only, equal the equalities between two parts, which a join looks at first, and
// rest the others.
func JoinQuals(pred Expr, widths ...int) (alone [][]Expr, equal, rest []Expr) {
	alone = make([][]Expr, len(widths))
	if pred == nil {
		return alone, nil, nil
	}
	for _, c := range splitConjuncts(pred, nil) {
		b, isBinary := c.(*BinaryOp)
		parts, known := readParts(c, widths)
		switch {
		case known && len(parts) == 1:
			alone[parts[0]] = append(alone[parts[0]], c)
		case known && isBinary && b.Op == parser.OpEq && joinsParts(b, widths):
			equal = append(equal, c)
		default:
			rest = append(rest, c)
		}
	}
	return alone, equal, rest
}

// joinsParts says whether each side of an equality reads one part.
func joinsParts(b *BinaryOp, widths []int) bool {
	l, _ := readParts(b.Left, widths)
	r, _ := readParts(b.Right, widths)
	return len(l) == 1 && len(r) == 1
}

// readParts returns the parts of the row that e reads. They are not known if e
// has a subquery.
func readParts(e Expr, widths []int) (parts []int, known bool) {
	add := func(i int) {
		if !slices.Contains(parts, i) {
			parts = append(parts, i)
		}
	}
	known = walkExprRefs(e, scopeVeto, exprVisitor{Visit: func(x Expr) bool {
		if c, ok := x.(*ColumnRef); ok {
			at := 0
			for i, w := range widths {
				if c.Index >= at && c.Index < at+w {
					add(i)
				}
				at += w
			}
		}
		// The other relations of the join have columns for these.
		if _, ok := x.(*CTIDExpr); ok {
			add(0)
		}
		if t, ok := x.(*TableOidExpr); ok && t.SourceTableIdx <= 1 {
			add(0)
		}
		return true
	}})
	return parts, known
}

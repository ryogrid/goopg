package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// mergedColumn is the column that FULL JOIN USING or NATURAL makes of the two
// equally named ones, COALESCE(left, right) (buildMergedJoinVar, parse_clause.c).
// The binding that has the left one carries it: the unqualified name and * mean
// the merged column, the qualified name the table's own.
type mergedColumn struct {
	col  int
	expr Expr // as if the binding were at offset 0
}

// mergeFullColumn gives the bindings of a FULL JOIN the merged column col.
func mergeFullColumn(pos int, col string, bindings []rangeBinding, leftCtx, rightCtx *resolveContext) error {
	ref := &parser.ColumnRef{Column: col}
	l, err := resolveColumnRef(ref, leftCtx)
	if err != nil {
		return err
	}
	r, err := resolveColumnRef(ref, rightCtx)
	if err != nil {
		return err
	}
	e := &FuncCall{pos: pos, Name: "coalesce", Args: []Expr{l, r}}
	if err := coerceCommonTypeArgs(e); err != nil {
		return err
	}
	for k := range bindings[:len(leftCtx.bindings)] {
		b := &bindings[k]
		if b.qualifiedOnly || b.pulledHidden || b.hidesColumn(col) {
			continue
		}
		for i, c := range b.table.Columns {
			if strings.EqualFold(c.Name, col) {
				kept := slices.DeleteFunc(slices.Clone(b.merged), func(m mergedColumn) bool { return m.col == i })
				b.merged = append(kept, mergedColumn{col: i, expr: shiftMergedColumn(e, -b.offset, 0)})
				return nil
			}
		}
	}
	return &PlanError{Pos: pos, Code: "XX000", Message: "column \"" + col + "\" of a FULL JOIN has no table"}
}

func (b *rangeBinding) hidesColumn(name string) bool {
	return slices.ContainsFunc(b.usingHidden, func(h string) bool { return strings.EqualFold(h, name) })
}

// mergedAt is the merged column that column i of b stands for, read from a
// subquery level below, or nil.
func (b *rangeBinding) mergedAt(i, level int) Expr {
	for _, m := range b.merged {
		if m.col == i {
			return shiftMergedColumn(m.expr, b.offset, level)
		}
	}
	return nil
}

// shiftMergedColumn shifts the columns of a merged column's expression and reads them
// from a subquery level below.
func shiftMergedColumn(e Expr, by, level int) Expr {
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if c, isCol := x.(*ColumnRef); isCol {
			moved := *c
			moved.Index += by
			if level > 0 {
				return outerRefOf(&moved, level)
			}
			return &moved
		}
		return x
	}})
	if !ok {
		panic("shiftMergedColumn: a merged column is not cloneable") // COALESCE and casts of columns
	}
	return out
}

// isMergedColumn reports whether x is the unqualified name of a merged column.
func isMergedColumn(x *parser.ColumnRef, ctx *resolveContext) bool {
	if x.Table != "" || x.Schema != "" {
		return false
	}
	for i := range ctx.bindings {
		b := &ctx.bindings[i]
		for _, m := range b.merged {
			if !b.hidesColumn(x.Column) && strings.EqualFold(b.table.Columns[m.col].Name, x.Column) {
				return true
			}
		}
	}
	return false
}

package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Helpers for moving conditions of WHERE into subqueries on the syntax tree, before
// these are planned: subquerypushqual_unionall.go and subquerypushqual_body.go.

// pushQualItem is one FROM position of the statement.
type pushQualItem struct {
	rv       parser.RangeVar
	alias    string
	names    map[string]int // lower-cased exposed name → count
	namesOK  bool
	nullable bool
	chain    int // FROM item index
	chainPos int // 0 = Base, k = Joins[k-1].Right
}

func newPushQualItem(rv parser.RangeVar, chain, pos int, nullable bool, cat catalog.Catalog) *pushQualItem {
	x := &pushQualItem{rv: rv, chain: chain, chainPos: pos, nullable: nullable}
	x.alias = rv.Alias
	if x.alias == "" {
		x.alias = rv.Name
	}
	switch {
	case rv.Subquery != nil:
		if len(rv.Columns) == 0 {
			x.names, x.namesOK = targetOutputNames(rv.Subquery)
		}
	case rv.TableFunc != nil || rv.Name == "":
	default:
		if rv.Schema == "" {
			if e := plannedCTEsOf(cat)[strings.ToLower(rv.Name)]; e != nil {
				x.names = map[string]int{}
				for _, c := range e.schema {
					x.names[strings.ToLower(c.Name)]++
				}
				x.namesOK = true
				break
			}
		}
		if cat != nil && len(rv.Columns) == 0 {
			if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name}); ok && tbl != nil {
				x.names = map[string]int{}
				for _, c := range tbl.Columns {
					x.names[strings.ToLower(c.Name)]++
				}
				x.namesOK = true
			}
		}
	}
	return x
}

// targetOutputNames is the exposed column-name multiset of a SELECT's target
// list; false when a star (or an unnameable target) makes it unknown.
func targetOutputNames(b *parser.SelectStmt) (map[string]int, bool) {
	names := map[string]int{}
	for _, t := range b.Targets {
		n, ok := targetOutputName(t)
		if !ok {
			return nil, false
		}
		names[n]++
	}
	return names, true
}

func targetOutputName(t parser.ResTarget) (string, bool) {
	if t.Alias != "" {
		return strings.ToLower(t.Alias), true
	}
	switch e := t.Expr.(type) {
	case *parser.ColumnRef:
		if e.Column == "" || e.Column == "*" {
			return "", false
		}
		return strings.ToLower(e.Column), true
	case *parser.StarExpr:
		return "", false
	case *parser.FuncCall:
		return strings.ToLower(e.Name.Name), true
	}
	return "?column?", true
}

// resolvePushQualColumn finds the one FROM position a column reference names.
func resolvePushQualColumn(cr *parser.ColumnRef, items []*pushQualItem) (int, bool) {
	if cr == nil || cr.Schema != "" || cr.Column == "" || cr.Column == "*" {
		return 0, false
	}
	name := strings.ToLower(cr.Column)
	found := -1
	for i, x := range items {
		if cr.Table != "" {
			if !strings.EqualFold(x.alias, cr.Table) {
				continue
			}
			if found >= 0 || !x.namesOK || x.names[name] != 1 {
				return 0, false
			}
			found = i
			continue
		}
		if !x.namesOK {
			return 0, false
		}
		switch x.names[name] {
		case 0:
		case 1:
			if found >= 0 {
				return 0, false
			}
			found = i
		default:
			return 0, false
		}
	}
	return found, found >= 0
}

// columnEquality reports `a = b` over two column references.
func columnEquality(e parser.Expr) (*parser.ColumnRef, *parser.ColumnRef, bool) {
	b, ok := e.(*parser.BinaryOp)
	if !ok || b.Op != parser.OpEq {
		return nil, nil, false
	}
	l, lok := b.Left.(*parser.ColumnRef)
	r, rok := b.Right.(*parser.ColumnRef)
	return l, r, lok && rok
}

// pushQualConst admits a literal, optionally under a cast.
func pushQualConst(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.IntegerConst, *parser.NumericConst, *parser.StringConst,
		*parser.TypedStringLit, *parser.BooleanConst:
		return true
	case *parser.CastExpr:
		return pushQualConst(x.Operand)
	}
	return false
}

func splitParserConjuncts(e parser.Expr, out []parser.Expr) []parser.Expr {
	if e == nil {
		return out
	}
	if b, ok := e.(*parser.BinaryOp); ok && b.Op == parser.OpAnd {
		out = splitParserConjuncts(b.Left, out)
		return splitParserConjuncts(b.Right, out)
	}
	return append(out, e)
}

func andParserConjuncts(cs []parser.Expr) parser.Expr {
	var out parser.Expr
	for _, c := range cs {
		if out == nil {
			out = c
			continue
		}
		out = parser.NewBinaryOp(c.Pos(), parser.OpAnd, out, c)
	}
	return out
}

// cloneFromJoins copies a FROM list and each item's join chain, so join
// types can be rewritten without touching the statement's AST.
func cloneFromJoins(items []parser.FromExpr) []parser.FromExpr {
	out := make([]parser.FromExpr, len(items))
	for i, it := range items {
		out[i] = it
		out[i].Joins = append([]parser.JoinExpr(nil), it.Joins...)
	}
	return out
}

// reducedFromOr is the reduced FROM list when the FROM walk recorded one,
// else from.
func (c *resolveContext) reducedFromOr(from []parser.FromExpr) []parser.FromExpr {
	if c != nil && c.reducedFrom != nil {
		return c.reducedFrom
	}
	return from
}

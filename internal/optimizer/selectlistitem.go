package optimizer

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// selectListNames looks up ORDER BY, GROUP BY and DISTINCT ON items among the
// output columns, as findTargetlistEntrySQL92 (parse_clause.c) does.
type selectListNames struct {
	targets []parser.ResTarget
	// resolve returns the output columns that one target makes.
	resolve func([]parser.ResTarget) ([]Expr, Schema, error)
}

// find returns the select-list item that a position or a bare name stands for:
// the expression as written or, for a column of a `*`, the resolved one. Both
// are nil when e is an expression of its own.
func (l selectListNames) find(e parser.Expr, clause string) (parser.Expr, Expr, error) {
	switch x := e.(type) {
	case *parser.IntegerConst:
		n := int64(0)
		for i, t := range l.targets {
			if !isStarTarget(t) {
				if n++; n == int64(x.Value) {
					return t.Expr, nil, nil
				}
				continue
			}
			cols, _, err := l.resolve(l.targets[i : i+1])
			if err != nil {
				return nil, nil, err
			}
			if at := int64(x.Value) - n - 1; at >= 0 && at < int64(len(cols)) {
				return nil, withPos(cols[at], x.Pos()), nil
			}
			n += int64(len(cols))
		}
		return nil, nil, &PlanError{Pos: x.Pos(), Code: "42P10",
			Message: fmt.Sprintf("%s position %d is not in select list", clause, x.Value)}
	case *parser.ColumnRef:
		if x.Schema != "" || x.Table != "" {
			return nil, nil, nil
		}
		var syntax parser.Expr
		var found Expr
		same := func(t parser.Expr, c Expr) (bool, error) {
			if syntax == nil && found == nil {
				syntax, found = t, c
				return true, nil
			}
			if t != nil && syntax != nil && sameSyntax(reflect.ValueOf(t), reflect.ValueOf(syntax)) {
				return true, nil
			}
			a, err := l.resolved(syntax, found)
			if err != nil {
				return false, err
			}
			b, err := l.resolved(t, c)
			return err == nil && exprEqual(a, b), err
		}
		for i, t := range l.targets {
			var items []Expr
			if isStarTarget(t) {
				cols, schema, err := l.resolve(l.targets[i : i+1])
				if err != nil {
					return nil, nil, err
				}
				for k := range cols {
					if schema[k].Name == x.Column {
						items = append(items, cols[k])
					}
				}
			} else if parser.OutputName(t) == x.Column {
				items = []Expr{nil}
			}
			for _, c := range items {
				var written parser.Expr
				if c == nil {
					written = t.Expr
				}
				ok, err := same(written, c)
				if err != nil {
					return nil, nil, err
				}
				if !ok {
					return nil, nil, ambiguousItem(x, clause)
				}
			}
		}
		if found != nil {
			found = withPos(found, x.Pos())
		}
		return syntax, found, nil
	}
	return nil, nil, nil
}

// targetIndex returns the target that e is, by name, position or as an equal
// expression, or -1. The select list has no `*`.
func (l selectListNames) targetIndex(e parser.Expr, clause string) (int, error) {
	x, _, err := l.find(e, clause)
	if err != nil {
		return -1, err
	}
	if x == nil {
		x = e
	}
	for i, t := range l.targets {
		if sameSyntax(reflect.ValueOf(t.Expr), reflect.ValueOf(x)) {
			return i, nil
		}
	}
	if own, err := l.resolved(x, nil); err == nil {
		for i, t := range l.targets {
			if c, err := l.resolved(t.Expr, nil); err == nil && exprEqual(c, own) {
				return i, nil
			}
		}
	}
	return -1, nil
}

// sortItems are the ORDER BY and DISTINCT ON items of s.
func sortItems(s *parser.SelectStmt) []parser.Expr {
	items := slices.Clone(s.DistinctOn)
	for _, sb := range s.OrderBy {
		items = append(items, sb.Expr)
	}
	return items
}

func (l selectListNames) resolved(syntax parser.Expr, e Expr) (Expr, error) {
	if e != nil {
		return e, nil
	}
	cols, _, err := l.resolve([]parser.ResTarget{{Expr: syntax}})
	if err != nil {
		return nil, err
	}
	return cols[0], nil
}

func ambiguousItem(x *parser.ColumnRef, clause string) error {
	return &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("%s %q is ambiguous", clause, x.Column)}
}

// findOutputColumn is find over the finished columns of a set operation or a
// VALUES list, which are all different.
func findOutputColumn(e parser.Expr, clause string, out Schema) (Expr, error) {
	at := -1
	switch x := e.(type) {
	case *parser.IntegerConst:
		if x.Value < 1 || int64(x.Value) > int64(len(out)) {
			return nil, &PlanError{Pos: x.Pos(), Code: "42P10",
				Message: fmt.Sprintf("%s position %d is not in select list", clause, x.Value)}
		}
		at = int(x.Value) - 1
	case *parser.ColumnRef:
		if x.Schema != "" || x.Table != "" {
			return nil, nil
		}
		for i, c := range out {
			if c.Name != x.Column || c.Resjunk {
				continue
			}
			if at >= 0 {
				return nil, ambiguousItem(x, clause)
			}
			at = i
		}
	}
	if at < 0 {
		return nil, nil
	}
	return &ColumnRef{pos: e.Pos(), Index: at, Name: out[at].Name, Type: out[at].Type, SourceTableIdx: out[at].SourceTableIdx}, nil
}

func isStarTarget(t parser.ResTarget) bool {
	_, ok := t.Expr.(*parser.StarExpr)
	return ok
}

func hasStarTarget(ts []parser.ResTarget) bool { return slices.ContainsFunc(ts, isStarTarget) }

func withPos(e Expr, pos int) Expr {
	if c, ok := e.(*ColumnRef); ok {
		ref := *c
		ref.pos = pos
		return &ref
	}
	return e
}

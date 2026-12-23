package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// distinctOnItem is a DISTINCT ON or ORDER BY expression, with the target of the
// select list it names put in, as written and resolved below the projection.
type distinctOnItem struct {
	syntax   parser.Expr
	resolved Expr
}

func (a distinctOnItem) equal(b distinctOnItem) bool {
	return exprEqual(a.resolved, b.resolved) || sameSyntax(reflect.ValueOf(a.syntax), reflect.ValueOf(b.syntax))
}

type distinctOnClause struct {
	stmt  *parser.SelectStmt
	keys  []distinctOnItem // one for each of stmt.DistinctOn
	order []distinctOnItem // one for each of stmt.OrderBy
}

// match is transformDistinctOnClause (parse_clause.c): the ORDER BY has to start
// with the DISTINCT ON expressions, in any order. It returns the sort keys of
// those the ORDER BY does not have.
func (d *distinctOnClause) match() ([]SortKey, error) {
	mismatch := func(i int) error {
		return &PlanError{Pos: exprLocationPos(d.stmt.DistinctOn[i]), Code: "42P10",
			Message: "SELECT DISTINCT ON expressions must match initial ORDER BY expressions"}
	}
	find := func(list []distinctOnItem, x distinctOnItem) int {
		for i := range list {
			if list[i].equal(x) {
				return i
			}
		}
		return -1
	}
	skipped := false
	for _, o := range d.order {
		if i := find(d.keys, o); i < 0 {
			skipped = true
		} else if skipped {
			return nil, mismatch(i)
		}
	}
	var rest []SortKey
	for i, k := range d.keys {
		if find(d.order, k) >= 0 || find(d.keys[:i], k) >= 0 {
			continue
		}
		if skipped {
			return nil, mismatch(i)
		}
		if !orderItemPinnedByWhere(k.syntax, d.stmt) {
			rest = append(rest, SortKey{Expr: k.resolved})
		}
	}
	return rest, nil
}

// column returns the output column that holds x, which is added as a resjunk
// column when the select list has none.
func (d *distinctOnClause) column(x distinctOnItem, written []parser.ResTarget, targets *[]Expr, schema *Schema) int {
	for i, t := range *targets {
		if exprEqual(t, x.resolved) || len(written) == len(*targets) && sameSyntax(reflect.ValueOf(written[i].Expr), reflect.ValueOf(x.syntax)) {
			return i
		}
	}
	*targets = append(*targets, x.resolved)
	name := "?column?"
	if c, ok := x.resolved.(*ColumnRef); ok {
		name = c.Name
	}
	*schema = append(*schema, SchemaColumn{Name: name, Type: exprType(x.resolved), Resjunk: true})
	return len(*targets) - 1
}

// below puts the DISTINCT ON on the sorted n, under the select list, for a
// select list whose set-returning functions run after it.
func (d *distinctOnClause) below(n Node) Node {
	in := n.Output()
	schema := slices.Clone(in)
	targets := make([]Expr, len(in))
	for i, c := range in {
		targets[i] = &ColumnRef{pos: n.Pos(), Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	var cols []int
	for _, k := range d.keys {
		cols = append(cols, d.column(k, nil, &targets, &schema))
	}
	if len(targets) > len(in) {
		n = &Project{pos: n.Pos(), Child: n, Targets: targets, schema: schema}
	}
	return firstColumns(&DistinctOn{pos: n.Pos(), Child: n, KeyCols: cols, schema: schema}, len(in))
}

// firstColumns drops the columns of n from width on.
func firstColumns(n Node, width int) Node {
	in := n.Output()
	if len(in) <= width {
		return n
	}
	p := &Project{pos: n.Pos(), Child: n, schema: in[:width:width]}
	for i, c := range p.schema {
		p.Targets = append(p.Targets, &ColumnRef{pos: n.Pos(), Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	return p
}

// stripResjunk is the junk filter above n.
func stripResjunk(n Node) Node {
	in := n.Output()
	p := &Project{pos: n.Pos(), Child: n}
	for i, c := range in {
		if !c.Resjunk {
			p.Targets = append(p.Targets, &ColumnRef{pos: n.Pos(), Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
			p.schema = append(p.schema, c)
		}
	}
	if len(p.Targets) == len(in) {
		return n
	}
	return p
}

// sameSyntax is equal() for syntax trees: everything but positions counts.
func sameSyntax(a, b reflect.Value) bool {
	if a.IsValid() != b.IsValid() {
		return false
	}
	if !a.IsValid() {
		return true
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface, reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return a.Kind() == reflect.Pointer && a.Pointer() == b.Pointer() || sameSyntax(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			name := a.Type().Field(i).Name
			if strings.EqualFold(name, "pos") || strings.HasSuffix(name, "Pos") {
				continue
			}
			if !sameSyntax(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		for i := 0; i < a.Len(); i++ {
			if !sameSyntax(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.String:
		return a.String() == b.String()
	case reflect.Bool:
		return a.Bool() == b.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() == b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return a.Uint() == b.Uint()
	case reflect.Float32, reflect.Float64:
		return a.Float() == b.Float()
	}
	return false
}

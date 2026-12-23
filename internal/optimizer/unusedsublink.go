package optimizer

import (
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// removeUnusedSublinkOutputs is remove_unused_subquery_outputs (allpaths.c) for
// outputs that hold a sublink: n is the plan of the subquery rv.Subquery, and an
// output that stmt, the statement with rv in FROM, does not read becomes NULL.
// PostgreSQL does it for all outputs. A sublink is the case that must not wait
// for that, since it may fail with "more than one row returned". Whatever cannot
// be judged by name counts as read.
func removeUnusedSublinkOutputs(n Node, names []string, rv *parser.RangeVar, stmt parser.Stmt, cat catalog.Catalog) Node {
	s := rv.Subquery
	// UPDATE, DELETE, MERGE and a locking clause read the row (preprocess_rowmarks).
	if sel, ok := stmt.(*parser.SelectStmt); !ok || sel == nil || len(sel.Locking) > 0 {
		return n
	}
	if s == nil || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct || len(s.DistinctOn) > 0 ||
		len(s.GroupBy) > 0 || s.GroupingSets != nil || len(s.OrderBy) > 0 {
		return n
	}
	switch x := n.(type) {
	case *Limit:
		if child := removeUnusedSublinkOutputs(x.Child, names, rv, stmt, cat); child != x.Child {
			c := *x
			c.Child = child
			return &c
		}
	case *Project:
		var u *outputUses
		var out *Project
		for i, t := range x.Targets {
			if i >= len(names) || !exprHasSublinkPlan(t) || targetIsVolatile(t, cat) {
				continue
			}
			if u == nil {
				u = &outputUses{rv: rv, words: map[string]bool{}, seen: map[uintptr]bool{}}
				u.walk(reflect.ValueOf(stmt), 0)
			}
			if !u.found || u.all || u.words[strings.ToLower(names[i])] {
				continue
			}
			if out == nil {
				c := *x
				c.Targets = append([]Expr(nil), x.Targets...)
				out = &c
			}
			out.Targets[i] = &NullConst{pos: t.Pos(), Type: x.schema[i].Type}
		}
		if out != nil {
			return out
		}
	}
	return n
}

func targetIsVolatile(t Expr, cat catalog.Catalog) bool {
	if exprListHasVolatileBuiltin([]Expr{t}, cat) {
		return true
	}
	volatile := false
	walkExprTree(t, func(x Expr) {
		for _, sub := range ExprSubplans(x) {
			volatile = volatile || planHasVolatileExpr(sub, cat)
		}
	})
	return volatile
}

// outputUses is every word of a statement outside the subquery rv: a name that is
// not among them is not read, however it could be written (USING, a function
// call for a column, ...).
type outputUses struct {
	rv    *parser.RangeVar
	words map[string]bool
	found bool // rv is in the statement
	all   bool // a star, a row or NATURAL reads every column
	seen  map[uintptr]bool
}

var (
	starType            = reflect.TypeOf(parser.StarExpr{})
	indirectionStarType = reflect.TypeOf(parser.IndirectionStar{})
	columnRefType       = reflect.TypeOf(parser.ColumnRef{})
	rangeVarType        = reflect.TypeOf(parser.RangeVar{})
)

func (u *outputUses) walk(v reflect.Value, depth int) {
	if u.all || !v.IsValid() {
		return
	}
	if depth > 512 {
		u.all = true
		return
	}
	switch v.Kind() {
	case reflect.String:
		u.words[strings.ToLower(v.String())] = true
	case reflect.Interface:
		u.walk(v.Elem(), depth+1)
	case reflect.Ptr:
		if v.IsNil() || v.Pointer() == reflect.ValueOf(u.rv.Subquery).Pointer() || u.seen[v.Pointer()] {
			return
		}
		u.seen[v.Pointer()] = true
		u.walk(v.Elem(), depth+1)
	case reflect.Struct:
		alias := u.rv.Alias
		switch v.Type() {
		case starType, indirectionStarType:
			u.all = true
			return
		case columnRefType:
			if strings.EqualFold(v.FieldByName("Column").String(), alias) {
				u.all = true
				return
			}
		case rangeVarType:
			ref := v.FieldByName("Alias").String()
			if ref == "" {
				ref = v.FieldByName("Name").String()
			}
			if v.FieldByName("pos").Int() == int64(u.rv.Pos()) && strings.EqualFold(ref, alias) {
				u.found = true
				return // its column aliases are names
			}
		}
		if f := v.FieldByName("Natural"); f.IsValid() && f.Kind() == reflect.Bool && f.Bool() {
			u.all = true
			return
		}
		for i := 0; i < v.NumField(); i++ {
			u.walk(v.Field(i), depth+1)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			u.walk(v.Index(i), depth+1)
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			u.walk(iter.Key(), depth+1)
			u.walk(iter.Value(), depth+1)
		}
	}
}

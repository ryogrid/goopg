package optimizer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// removeUnusedOutputs is remove_unused_subquery_outputs (allpaths.c): n is the
// plan of the subquery rv.Subquery, and a computed output that stmt, the
// statement with rv in FROM, does not read becomes NULL, so that it cannot fail
// and costs nothing. Whatever cannot be judged by name counts as read.
// PostgreSQL does it before it plans the subquery, and so for plain columns too.
func removeUnusedOutputs(n Node, names []string, rv *parser.RangeVar, stmt parser.Stmt, cat catalog.Catalog) Node {
	s := rv.Subquery
	if !losesOutputs(s, stmt) {
		return n
	}
	keys := sortGroupKeys(s)
	switch x := n.(type) {
	case *Limit:
		if child := removeUnusedOutputs(x.Child, names, rv, stmt, cat); child != x.Child {
			c := *x
			c.Child = child
			return &c
		}
	case *Sort:
		child := removeUnusedOutputs(x.Child, names, rv, stmt, cat)
		read := make([]bool, len(names))
		for _, k := range x.Keys {
			AddColumns([]Expr{k.Expr}, read)
		}
		if replacesOnly(x.Child, child, read) {
			c := *x
			c.Child = child
			return &c
		}
	case *DistinctOn:
		child := removeUnusedOutputs(x.Child, names, rv, stmt, cat)
		read := make([]bool, len(names))
		for _, k := range x.KeyCols {
			read[k] = true
		}
		if replacesOnly(x.Child, child, read) {
			c := *x
			c.Child = child
			return &c
		}
	case *Project:
		var u *outputUses
		var out *Project
		for i, t := range x.Targets {
			if i >= len(names) || isPlainOutput(t) || isSortGroupKey(keys, i, len(x.Targets), s.Targets) || targetIsVolatile(t, cat) {
				continue
			}
			if u == nil {
				u = &outputUses{rv: rv, words: map[string]bool{}, seen: map[uintptr]bool{}}
				u.walk(reflect.ValueOf(stmt), 0)
			}
			if !u.found || u.all || u.words[names[i]] {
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

// losesOutputs reports whether stmt can leave outputs of its subquery s away.
func losesOutputs(s *parser.SelectStmt, stmt parser.Stmt) bool {
	// UPDATE, DELETE, MERGE and a locking clause read the row (preprocess_rowmarks).
	if sel, ok := stmt.(*parser.SelectStmt); !ok || sel == nil || len(sel.Locking) > 0 {
		return false
	}
	return s != nil && s.SetOp == nil && s.SetOpOperand == nil && !(s.Distinct && len(s.DistinctOn) == 0) && s.GroupingSets == nil
}

// unreadAggregates is the part of removeUnusedOutputs that has to be done before
// the subquery is planned: its aggregates that only outputs contain which stmt
// does not read. It returns the outputs that are left.
func unreadAggregates(rv *parser.RangeVar, stmt parser.Stmt, cat catalog.Catalog) []parser.ResTarget {
	s := rv.Subquery
	if !losesOutputs(s, stmt) {
		return nil
	}
	var u *outputUses
	kept := []parser.ResTarget{}
	keys := sortGroupKeys(s)
	for i, t := range s.Targets {
		aggregates, stays := false, false
		var call func(fc *parser.FuncCall) error
		call = func(fc *parser.FuncCall) error {
			stays = stays || fc.Over != nil || parserFuncVolatile(fc, cat)
			if isAggregateFunc(fc) || isUserAggregateFunc(fc, cat) {
				aggregates = true
				inputs := append(slices.Clone(fc.Args), fc.Filter) // walkExpr leaves them out
				for _, o := range slices.Concat(fc.OrderBy, fc.WithinGroup) {
					inputs = append(inputs, o.Expr)
				}
				for _, e := range inputs {
					stays = stays || hasParserSublink(e)
					if err := walkExpr(e, call); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := walkExpr(t.Expr, call); err != nil {
			return nil
		}
		name, ok := targetOutputName(t)
		if !ok {
			return nil // the outputs have no numbers here
		}
		if i < len(rv.Columns) && rv.Columns[i] != "" {
			name = rv.Columns[i]
		}
		if aggregates && !stays && !hasParserSublink(t.Expr) && !isSortGroupKey(keys, i, len(s.Targets), s.Targets) {
			if u == nil {
				u = &outputUses{rv: rv, words: map[string]bool{}, seen: map[uintptr]bool{}}
				u.walk(reflect.ValueOf(stmt), 0)
			}
			if u.found && !u.all && !u.words[name] {
				continue
			}
		}
		kept = append(kept, t)
	}
	if len(kept) == len(s.Targets) {
		return nil
	}
	return kept
}

// replacesOnly reports whether by is n with other outputs replaced than those
// that the node above reads.
func replacesOnly(n, by Node, read []bool) bool {
	if by == n {
		return false
	}
	for {
		switch x := n.(type) {
		case *Sort:
			n, by = x.Child, by.(*Sort).Child
		case *Limit:
			n, by = x.Child, by.(*Limit).Child
		case *DistinctOn:
			n, by = x.Child, by.(*DistinctOn).Child
		case *Project:
			for i, t := range by.(*Project).Targets {
				if t != x.Targets[i] && i < len(read) && read[i] {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
}

// isPlainOutput reports a column, a constant or a parameter: nothing to compute.
func isPlainOutput(t Expr) bool {
	slots, known := exprChildSlots(t)
	return known && len(slots) == 0
}

// sortGroupKeys are the expressions that give an entry of the select list a
// ressortgroupref.
func sortGroupKeys(s *parser.SelectStmt) []parser.Expr {
	keys := append(slices.Clone(s.GroupBy), s.DistinctOn...)
	for _, o := range s.OrderBy {
		keys = append(keys, o.Expr)
	}
	return keys
}

// isSortGroupKey reports whether output i of n is a key. For a column of a star
// that cannot be told; a plain one is no matter here.
func isSortGroupKey(keys []parser.Expr, i, n int, targets []parser.ResTarget) bool {
	if len(keys) == 0 {
		return false
	}
	star := func(t parser.ResTarget) bool {
		_, fields := t.Expr.(*parser.IndirectionStar)
		return fields || isPullupStarTarget(t.Expr)
	}
	t := i
	if first := slices.IndexFunc(targets, star); first >= 0 && i >= first {
		if t = i - n + len(targets); t <= first || slices.ContainsFunc(targets[t:], star) {
			return true
		}
	}
	if t >= len(targets) {
		return true
	}
	return slices.ContainsFunc(keys, func(k parser.Expr) bool {
		if c, ok := k.(*parser.IntegerConst); ok {
			return c.Value == int64(i+1)
		}
		return namesOutput(k, targets[t:t+1]) || parserExprsSame(targets[t].Expr, k)
	})
}

func targetIsVolatile(t Expr, cat catalog.Catalog) bool {
	volatile := false
	known := WalkExprHostScope(t, func(x Expr) {
		volatile = volatile || exprListHasVolatileBuiltin([]Expr{x}, cat)
		for _, sub := range ExprSubplans(x) {
			volatile = volatile || planHasVolatileExpr(sub, cat)
		}
	})
	return volatile || !known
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
	funcCallType        = reflect.TypeOf(parser.FuncCall{})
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
		u.words[v.String()] = true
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
			if v.FieldByName("Column").String() == alias {
				u.all = true
				return
			}
		case rangeVarType:
			ref := v.FieldByName("Alias").String()
			if ref == "" {
				ref = v.FieldByName("Name").String()
			}
			if v.FieldByName("pos").Int() == int64(u.rv.Pos()) && ref == alias {
				u.found = true
				return // its column aliases are names
			}
		}
		if f := v.FieldByName("Natural"); f.IsValid() && f.Kind() == reflect.Bool && f.Bool() {
			u.all = true
			return
		}
		// count(*) cannot be column count of a row.
		call := v.Type() == funcCallType && (v.FieldByName("Star").Bool() || v.FieldByName("Args").Len() != 1)
		for i := 0; i < v.NumField(); i++ {
			if call && v.Type().Field(i).Name == "Name" {
				continue
			}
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

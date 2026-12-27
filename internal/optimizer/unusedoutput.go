package optimizer

import (
	"reflect"
	"slices"
	"strings"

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
	// UPDATE, DELETE, MERGE and a locking clause read the row (preprocess_rowmarks).
	if sel, ok := stmt.(*parser.SelectStmt); !ok || sel == nil || len(sel.Locking) > 0 {
		return n
	}
	if s == nil || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct && len(s.DistinctOn) == 0 || s.GroupingSets != nil {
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
				u = usesIn(stmt, rv)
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

// subqueryUse is a subquery in the FROM list of stmt.
type subqueryUse struct {
	rv   *parser.RangeVar
	stmt parser.Stmt
}

// dropUnusedAggregates replaces the aggregates in the select list of s, the
// subquery of u, that the statement does not read, so that nobody computes them:
// removeUnusedOutputs comes when the grouping is planned.
func (u *subqueryUse) dropUnusedAggregates(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) (*parser.SelectStmt, error) {
	if u == nil || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct && len(s.DistinctOn) == 0 || s.GroupingSets != nil ||
		slices.ContainsFunc(s.Targets, isStarTarget) || !mayNeedAggregateStage(s, cat) {
		return s, nil
	}
	if sel, ok := u.stmt.(*parser.SelectStmt); !ok || sel == nil || len(sel.Locking) > 0 {
		return s, nil
	}
	own := func(e parser.Expr) (*parser.FuncCall, error) {
		if fc, ok := e.(*parser.FuncCall); ok && fc.Over == nil {
			agg, err := ownAggCall(fc, ctx, cat)
			if agg == parser.Expr(fc) || err != nil {
				return fc, err
			}
		}
		return nil, nil
	}
	var uses *outputUses
	keys, targets := sortGroupKeys(s), s.Targets
	for i, t := range s.Targets {
		fc, err := own(t.Expr)
		if err != nil {
			return nil, err
		} else if fc == nil || isSortGroupKey(keys, i, len(s.Targets), s.Targets) {
			continue
		}
		name := t.Alias
		if name == "" {
			name = strings.ToLower(fc.Name.Name)
		}
		as := name
		if i < len(u.rv.Columns) && u.rv.Columns[i] != "" {
			as = u.rv.Columns[i]
		}
		if uses == nil {
			uses = usesIn(u.stmt, u.rv)
		}
		if !uses.found || uses.all || uses.words[as] {
			continue
		}
		agg, err := buildAggregateCall(fc, ctx, cat)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(append(aggregateArgExprs(&agg), agg.Filter), func(e Expr) bool { return e != nil && targetIsVolatile(e, cat) }) {
			continue
		}
		null := parser.NewCastExpr(fc.Pos(), parser.NewNullConst(fc.Pos()), parser.ObjectName{Name: agg.Type.Name}, nil)
		if as, err := resolveExpr(null, ctx); err != nil || !reflect.DeepEqual(exprType(as), agg.Type) {
			continue
		}
		if &targets[0] == &s.Targets[0] {
			targets = slices.Clone(targets)
		}
		targets[i].Expr, targets[i].Alias = null, name
	}
	if len(targets) == 0 || &targets[0] == &s.Targets[0] {
		return s, nil
	}
	c := *s
	c.Targets = targets
	if !needsAggregateStage(&c, ctx, cat) {
		return s, nil // still one row
	}
	ctx.droppedAggs = true
	return &c, nil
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
	var buf [4]exprSlot
	slots, known := exprChildSlots(buf[:0], t)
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
// call for a column, ...). Names of relations and of outputs read nothing, nor does a
// column of another relation.
type outputUses struct {
	rv    *parser.RangeVar
	words map[string]bool
	// qualified are the columns by their qualifier. rels are the names of relations, and
	// joins those of joins, which can have the columns of rv.
	qualified   map[string][]string
	rels, joins map[string]bool
	stars       map[string]bool // qualifiers of a star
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
	resTargetType       = reflect.TypeOf(parser.ResTarget{})
)

func usesIn(stmt parser.Stmt, rv *parser.RangeVar) *outputUses {
	u := &outputUses{rv: rv, words: map[string]bool{}, seen: map[uintptr]bool{},
		qualified: map[string][]string{}, rels: map[string]bool{}, joins: map[string]bool{}, stars: map[string]bool{}}
	u.walk(reflect.ValueOf(stmt), 0)
	for ref, cols := range u.qualified {
		if u.rels[ref] && !u.joins[ref] {
			continue
		}
		u.words[ref], u.all = true, u.all || u.stars[ref]
		for _, c := range cols {
			u.words[c] = true
		}
	}
	return u
}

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
		case starType:
			ref := v.FieldByName("Table").String()
			if ref == "" || ref == alias {
				u.all = true
			} else if _, known := u.qualified[ref]; !known {
				u.qualified[ref] = nil
			}
			u.stars[ref] = true
			return
		case indirectionStarType:
			u.all = true
			return
		case columnRefType:
			if v.FieldByName("Column").String() == alias {
				u.all = true
				return
			}
			if ref := v.FieldByName("Table").String(); ref != "" && ref != alias {
				u.qualified[ref] = append(u.qualified[ref], v.FieldByName("Column").String())
				return
			}
		case resTargetType:
			u.walk(v.FieldByName("Expr"), depth+1)
			return
		case rangeVarType:
			ref := v.FieldByName("Alias").String()
			if ref == "" {
				ref = v.FieldByName("Name").String()
			}
			if v.FieldByName("pos").Int() == int64(u.rv.Pos()) && ref == alias {
				u.found = true
				return // its column aliases are names
			}
			if v.FieldByName("groupedJoin").Bool() || v.FieldByName("GroupedJoinUnaliased").Bool() {
				u.joins[ref] = true
			} else {
				u.rels[ref] = true
			}
		}
		if f := v.FieldByName("Natural"); f.IsValid() && f.Kind() == reflect.Bool && f.Bool() {
			u.all = true
			return
		}
		// count(*) cannot be column count of a row.
		call := v.Type() == funcCallType && (v.FieldByName("Star").Bool() || v.FieldByName("Args").Len() != 1)
		for i := 0; i < v.NumField(); i++ {
			switch name := v.Type().Field(i).Name; {
			case call && name == "Name", v.Type() == rangeVarType && (name == "Schema" || name == "Name" || name == "Alias"):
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

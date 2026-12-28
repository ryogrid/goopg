package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// removeUnusedOutputs is remove_unused_subquery_outputs (allpaths.c): n is the
// plan of the subquery of, and a computed output that the statement around it
// does not read becomes NULL, so that it cannot fail
// and costs nothing. Whatever cannot be judged by name counts as read.
// PostgreSQL does it before it plans the subquery, and so for plain columns too.
func removeUnusedOutputs(n Node, names []string, of *subqueryUse, cat catalog.Catalog) Node {
	s := of.rv.Subquery
	// UPDATE, DELETE, MERGE and a locking clause read the row (preprocess_rowmarks).
	if of.readsRow() {
		return n
	}
	if s == nil || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct && len(s.DistinctOn) == 0 || s.GroupingSets != nil {
		return n
	}
	keys := sortGroupKeys(s)
	switch x := n.(type) {
	case *Limit:
		if child := removeUnusedOutputs(x.Child, names, of, cat); child != x.Child {
			c := *x
			c.Child = child
			return &c
		}
	case *Sort:
		child := removeUnusedOutputs(x.Child, names, of, cat)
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
		child := removeUnusedOutputs(x.Child, names, of, cat)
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
				u = of.uses()
			}
			if !u.found || u.all || u.words[names[i]] {
				continue
			}
			if checkLiterals(t, cat) != nil {
				continue // the folding reports it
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
	up   *subqueryUse // that of stmt
	read *outputUses
	// loneMember is set for a UNION ALL (loneAppendMember).
	loneMember int
}

// ofMembers is u for the members of a UNION ALL, whose columns are named by targets, the
// select list of the first one; nil if the names are not known.
func (u *subqueryUse) ofMembers(targets []parser.ResTarget) *subqueryUse {
	names, ok := namesOfTargets(targets)
	if !ok || len(u.rv.Columns) > len(names) {
		return nil
	}
	copy(names, u.rv.Columns)
	rv := *u.rv
	rv.Columns = names
	return &subqueryUse{rv: &rv, stmt: u.stmt, up: u.up}
}

// names are those that stmt has for the outputs of the subquery.
func (u *subqueryUse) names(outputs Schema) []string {
	out := outputNames(outputs)
	for i, name := range u.rv.Columns {
		if i < len(out) && name != "" {
			out[i] = name
		}
	}
	return out
}

// readsRow is for a statement that reads the row, or that is no query.
func (u *subqueryUse) readsRow() bool {
	s, ok := u.stmt.(*parser.SelectStmt)
	return !ok || s == nil || len(s.Locking) > 0
}

// dropUnusedCalls replaces the aggregates and window functions in the select list of s,
// the subquery of u, that the statement does not read, so that nobody computes them:
// removeUnusedOutputs comes when the grouping and the windows are planned.
func (u *subqueryUse) dropUnusedCalls(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) (*parser.SelectStmt, error) {
	if u == nil || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct && len(s.DistinctOn) == 0 || s.GroupingSets != nil ||
		slices.ContainsFunc(s.Targets, isStarTarget) || !mayNeedAggregateStage(s, cat) && !needsWindowStage(s) {
		return s, nil
	}
	if u.readsRow() {
		return s, nil
	}
	own := func(e parser.Expr) (*parser.FuncCall, error) {
		if fc, ok := e.(*parser.FuncCall); ok && fc.Over != nil {
			return fc, nil
		} else if ok {
			agg, err := ownAggCall(fc, ctx, cat)
			if agg == parser.Expr(fc) || err != nil {
				return fc, err
			}
		}
		return nil, nil
	}
	var uses *outputUses
	aggregates := false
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
			uses = u.uses()
		}
		if !uses.found || uses.all || uses.words[as] {
			continue
		}
		var args []Expr
		var typ catalog.Type
		if fc.Over != nil {
			var ok bool
			if args, typ, ok = windowCallParts(fc, ctx, cat); !ok {
				continue
			}
		} else {
			agg, err := buildAggregateCall(fc, ctx, cat)
			if err != nil {
				return nil, err
			}
			args, typ = append(aggregateArgExprs(&agg), agg.Filter), agg.Type
		}
		for _, e := range args {
			if err := checkLiterals(e, cat); err != nil {
				return nil, err
			}
		}
		if slices.ContainsFunc(args, func(e Expr) bool { return e != nil && targetIsVolatile(e, cat) }) {
			continue
		}
		null := parser.NewCastExpr(fc.Pos(), parser.NewNullConst(fc.Pos()), parser.ObjectName{Name: typ.Name}, nil)
		if as, err := resolveExpr(null, ctx); err != nil || !sameTypeAs(exprType(as), typ) {
			continue
		}
		if &targets[0] == &s.Targets[0] {
			targets = slices.Clone(targets)
		}
		targets[i].Expr, targets[i].Alias = null, name
		aggregates = aggregates || fc.Over == nil
	}
	if len(targets) == 0 || &targets[0] == &s.Targets[0] {
		return s, nil
	}
	c := *s
	c.Targets = targets
	if aggregates && !needsAggregateStage(&c, ctx, cat) {
		return s, nil // still one row
	}
	ctx.droppedAggs = ctx.droppedAggs || aggregates
	return &c, nil
}

// checkWindowConstants reports the constants in the windows of s that cannot be computed.
// They are in the target list also if nobody reads the window function. Those
// over a grouping are left to the planning of the window.
func checkWindowConstants(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) error {
	calls, err := collectWindowCalls(s)
	if err != nil || len(calls) == 0 {
		return err
	}
	var defs []*parser.WindowDef
	for _, w := range s.WindowClause {
		defs = append(defs, w.Def)
	}
	for _, fc := range calls {
		defs = append(defs, fc.Over)
	}
	for _, w := range defs {
		if w == nil {
			continue
		}
		written := slices.Clone(w.PartitionBy)
		for _, o := range w.OrderBy {
			written = append(written, o.Expr)
		}
		if w.Frame != nil {
			written = append(written, w.Frame.StartOffset, w.Frame.EndOffset)
		}
		for _, x := range written {
			if x == nil {
				continue
			}
			e, err := resolveExpr(x, ctx)
			if err != nil || exprHasSublinkPlan(e) {
				continue
			}
			if _, err := foldValue(e, cat); err != nil {
				return err
			}
		}
	}
	return nil
}

// windowCallParts are the expressions of a window function and its window, and its type.
// It fails if the planning of the window has an error to report, or if they need the
// grouping of the query.
func windowCallParts(fc *parser.FuncCall, ctx *resolveContext, cat catalog.Catalog) ([]Expr, catalog.Type, bool) {
	f, err := buildWindowFunc(fc, ctx, nil)
	if err != nil {
		return nil, catalog.Type{}, false
	}
	parts := append(slices.Clone(f.Args), f.Filter)
	for _, p := range fc.Over.PartitionBy {
		e, err := resolveExpr(p, ctx)
		if err != nil {
			return nil, catalog.Type{}, false
		}
		parts = append(parts, e)
	}
	var order []SortKey
	for _, o := range fc.Over.OrderBy {
		e, err := resolveExpr(o.Expr, ctx)
		if err != nil {
			return nil, catalog.Type{}, false
		}
		k, err := sortKey(cat, o, e)
		if err != nil {
			return nil, catalog.Type{}, false
		}
		if parts = append(parts, e); !repeatsSortKey(order, k) {
			order = append(order, k)
		}
	}
	if checkRangeOffsets(cat, fc.Over, order) != nil || slices.ContainsFunc(parts, func(e Expr) bool { return e != nil && (holdsSet(e, cat) || exprHasSublinkPlan(e)) }) {
		return nil, catalog.Type{}, false
	}
	frame, err := resolveWindowFrame(fc.Over.Frame, ctx, nil)
	if err != nil {
		return nil, catalog.Type{}, false
	}
	if frame != nil {
		parts = append(parts, frame.StartOffset, frame.EndOffset)
	}
	return parts, f.Type, true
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
// call for a column, ...). Literals and names of relations and of outputs read nothing, nor does a
// column of another relation.
type outputUses struct {
	rv    *parser.RangeVar
	words map[string]bool
	// qualified are the columns by their qualifier. rels are the names of relations, and
	// joins those of joins, which can have the columns of rv.
	qualified   map[string][]string
	rels, joins map[string]bool
	stars       map[string]bool // qualifiers of a star
	// open are the columns that other subqueries return as they are. They are read if the
	// output is.
	open []openOutput
	skip map[uintptr]map[int]bool // the targets in open, by their list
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
	stringConstType     = reflect.TypeOf(parser.StringConst{})
	selectStmtType      = reflect.TypeOf(parser.SelectStmt{})
	withItemType        = reflect.TypeOf(parser.CommonTableExpr{})
	resTargetType       = reflect.TypeOf(parser.ResTarget{})
)

func (of *subqueryUse) uses() *outputUses {
	if of.read != nil {
		return of.read
	}
	u := &outputUses{rv: of.rv, words: map[string]bool{}, seen: map[uintptr]bool{},
		qualified: map[string][]string{}, rels: map[string]bool{}, joins: map[string]bool{}, stars: map[string]bool{}, skip: map[uintptr]map[int]bool{}}
	of.read = u
	if up := of.up; up != nil && !up.readsRow() {
		if above := up.uses(); above.found && !above.all {
			u.readThroughStar(of.stmt.(*parser.SelectStmt), up.rv, above)
			u.leaveOpen(of.stmt.(*parser.SelectStmt), up.rv.Alias, up.rv.Columns)
			u.open = slices.DeleteFunc(u.open, func(o openOutput) bool { return !above.words[o.name] })
			for _, o := range u.open {
				u.walk(reflect.ValueOf(o.expr), 0)
			}
			u.open = nil
		}
	}
	// The WITH queries of the statement cannot read its FROM list, unless one was pulled up.
	if s, ok := of.stmt.(*parser.SelectStmt); ok && s != nil && s.With != nil {
		u.seen[reflect.ValueOf(s.With).Pointer()] = true
		if u.walk(reflect.ValueOf(s), 0); !u.found {
			clear(u.seen)
		}
	}
	u.walk(reflect.ValueOf(of.stmt), 0)
	for again := true; again && !u.all; {
		again = false
		for i := 0; i < len(u.open); i++ {
			if o := u.open[i]; u.reads(o) {
				u.open = slices.Delete(u.open, i, i+1)
				u.walk(reflect.ValueOf(o.expr), 0)
				again = true
				break
			}
		}
	}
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

// readThroughStar takes what above, the statement around the subquery rv, reads of it for
// its select list, if that is a * whose columns keep their names: s is the subquery.
func (u *outputUses) readThroughStar(s *parser.SelectStmt, rv *parser.RangeVar, above *outputUses) {
	if s == nil || len(s.Targets) != 1 || rv.Alias == "" || len(rv.Columns) > 0 || above.words[rv.Alias] ||
		s.SetOp != nil || s.SetOpOperand != nil || s.Distinct || s.GroupingSets != nil || len(s.Locking) > 0 {
		return
	}
	if star, ok := s.Targets[0].Expr.(*parser.StarExpr); !ok || star.Table != "" {
		return
	}
	if slices.ContainsFunc(sortGroupKeys(s), func(e parser.Expr) bool { _, number := e.(*parser.IntegerConst); return number }) {
		return
	}
	for w := range above.words {
		u.words[w] = true
	}
	u.skip[reflect.ValueOf(s).Pointer()] = map[int]bool{0: true}
}

type openOutput struct {
	of, name string
	expr     *parser.ColumnRef
}

func (u *outputUses) reads(o openOutput) bool {
	if u.words[o.name] || u.words[o.of] || u.stars[o.of] {
		return true
	}
	for ref, cols := range u.qualified {
		if (ref == o.of || !u.rels[ref] || u.joins[ref]) && (u.stars[ref] || slices.Contains(cols, o.name)) {
			return true
		}
	}
	return false
}

// leaveOpen puts the plain columns in the select list of the subquery alias into open,
// except those that removeUnusedOutputs would keep.
func (u *outputUses) leaveOpen(s *parser.SelectStmt, alias string, columns []string) {
	if s == nil || alias == "" || s.SetOp != nil || s.SetOpOperand != nil || s.Distinct || s.GroupingSets != nil || len(s.Locking) > 0 || slices.ContainsFunc(s.Targets, isStarTarget) || len(s.Targets) == 0 {
		return
	}
	keys, skip := sortGroupKeys(s), map[int]bool{}
	for i, t := range s.Targets {
		c, ok := t.Expr.(*parser.ColumnRef)
		if !ok || isSortGroupKey(keys, i, len(s.Targets), s.Targets) {
			continue
		}
		name := t.Alias
		if i < len(columns) && columns[i] != "" {
			name = columns[i]
		} else if name == "" {
			name = c.Column
		}
		skip[i] = true
		u.open = append(u.open, openOutput{alias, name, c})
	}
	u.skip[reflect.ValueOf(s).Pointer()] = skip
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
		case stringConstType:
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
		case withItemType:
			// The names of its columns read nothing.
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).Name != "Columns" {
					u.walk(v.Field(i), depth+1)
				}
			}
			return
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
				if s, ok := v.FieldByName("Subquery").Interface().(*parser.SelectStmt); ok {
					u.leaveOpen(s, ref, v.FieldByName("Columns").Interface().([]string))
				}
			}
		}
		if f := v.FieldByName("Natural"); f.IsValid() && f.Kind() == reflect.Bool && f.Bool() {
			u.all = true
			return
		}
		if v.Type() == selectStmtType && v.CanAddr() {
			if skip := u.skip[v.Addr().Pointer()]; len(skip) > 0 {
				for i := 0; i < v.NumField(); i++ {
					if v.Type().Field(i).Name != "Targets" {
						u.walk(v.Field(i), depth+1)
						continue
					}
					for t := 0; t < v.Field(i).Len(); t++ {
						if !skip[t] {
							u.walk(v.Field(i).Index(t), depth+1)
						}
					}
				}
				return
			}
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

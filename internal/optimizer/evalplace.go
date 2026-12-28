package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The place where a select list is evaluated (make_sort_input_target,
// planner.c; design postgres-fdw/14 §3).
//
// planSelect builds Project(Limit(Sort(x))): everything is computed last. In
// PostgreSQL a Limit does not project, so the list is computed below it, also
// for the rows OFFSET skips. Below the Sort are computed the columns that
// ORDER BY, GROUP BY or DISTINCT names, once, and the others unless they are
// volatile, return a set, or are expensive and there is a reason to wait.
//
// placeTargets moves the lists of a finished plan. It runs last, so that no
// path, cost or rewrite sees the additional projections.

// evalPlace says what placeTargets has to know about a query level.
type evalPlace struct {
	// limited: there is a LIMIT, or not all rows are wanted.
	limited bool
	// refs are the select-list entries that DISTINCT ON names, in addition to
	// those of the sort keys.
	refs []int
	// all: SELECT DISTINCT names every entry.
	all bool
}

type targetPlacer struct {
	cat  catalog.Catalog
	done map[Node]Node
}

// placeTargets returns the plan with the select lists moved. firstRows is set
// for a cursor, which may not fetch all rows.
func placeTargets(root Node, cat catalog.Catalog, firstRows bool) Node {
	w := &targetPlacer{cat: cat, done: map[Node]Node{}}
	return w.place(root, firstRows)
}

// place handles n and all below. partly says that the level above may not
// fetch all rows (the tuple_fraction it hands to subquery_planner).
func (w *targetPlacer) place(n Node, partly bool) Node {
	if n == nil {
		return nil
	}
	if r, ok := w.done[n]; ok {
		return r
	}
	w.done[n] = n
	for _, e := range nodeOwnExprs(n) {
		w.placeSublinks(e)
	}
	stamped := false
	if d, ok := n.(*DistinctOn); ok {
		top, isProject := d.Child.(*Project)
		stamped = isProject && top.place != nil
	}
	below := false
	switch x := n.(type) {
	case *Limit:
		below = partly || x.Limit != nil
	case *Project, *Filter, *SubqueryScan, *LockRows:
		below = partly
	case *SetOp:
		below = partly && x.Op == parser.SetOpUnion && x.All
	}
	replacePlanChildren(n, func(c Node) Node { return w.place(c, below) })

	out := n
	switch x := n.(type) {
	case *Project:
		if x.place != nil {
			p := *x.place
			p.limited = p.limited || partly
			x.place = nil
			out = w.arrange(x, &p)
		}
	case *DistinctOn:
		// Its input is the projection, which was arranged without a limit.
		if top, ok := x.Child.(*Project); ok && stamped {
			out = distinctBelowTargets(x, top)
		}
	}
	w.done[n], w.done[out] = out, out
	return out
}

func (w *targetPlacer) placeSublinks(e Expr) {
	walkExprTree(e, func(sub Expr) {
		var buf [4]exprSlot
		slots, ok := exprChildSlots(buf[:0], sub)
		if !ok {
			return
		}
		// make_subplan: EXISTS wants one row, ANY and ALL half of them.
		partly := false
		switch sub.(type) {
		case *ExistsExpr, *InExpr:
			partly = true
		}
		for _, sl := range slots {
			switch {
			case sl.kind == slotInnerPlan && sl.plan != nil && *sl.plan != nil:
				*sl.plan = w.place(*sl.plan, partly)
			case sl.kind == slotSubqRow && sl.row != nil && *sl.row != nil && (*sl.row).Plan != nil:
				(*sl.row).Plan = w.place((*sl.row).Plan, false)
			}
		}
	})
}

// replacePlanChildren is mapPlanChildren in place.
func replacePlanChildren(n Node, fn func(Node) Node) {
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Ptr || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return
	}
	set := func(f reflect.Value) {
		if f.IsNil() {
			return
		}
		old := f.Interface().(Node)
		if c := fn(old); c != old {
			f.Set(reflect.ValueOf(c))
		}
	}
	e := v.Elem()
	for _, c := range childFieldsOf(e.Type()) {
		f := e.Field(c.at)
		if !c.list {
			set(f)
			continue
		}
		for j := 0; j < f.Len(); j++ {
			set(f.Index(j))
		}
	}
}

// levelSort returns the parts of n if it is the Sort of its query level's
// ORDER BY.
func levelSort(n Node) (keys []SortKey, child *Node, ok bool) {
	switch x := n.(type) {
	case *Sort:
		keys, child = x.Keys, &x.Child
	case *IncrementalSort:
		keys, child = x.Keys, &x.Child
	default:
		return nil, nil, false
	}
	return keys, child, len(keys) > 0 && keys[0].TargetRef != 0
}

// arrange places the select list top of one query level.
func (w *targetPlacer) arrange(top *Project, p *evalPlace) Node {
	cur := top.Child
	lim, _ := cur.(*Limit)
	if lim != nil {
		cur = lim.Child
	}
	if set, ok := cur.(*ProjectSet); ok && set.place != nil {
		set.place = nil
		// The Sort is below the set-returning functions. The columns they
		// and their wrappers read keep their numbers.
		if keys, child, ok := levelSort(set.Child); ok {
			a := w.newArrangement(set.OtherExprs, p, keys)
			a.set(true, nil)
			if a.build(child, true) {
				w.mark((*child).(*Project))
				a.bindKeys(set.Child, nil)
				copy(set.OtherExprs, a.upper)
			}
		}
		return top
	}

	node := cur
	merge, _ := cur.(*GatherMerge)
	if merge != nil {
		node = merge.Child
	}
	var ties []Expr
	if lim != nil && lim.WithTies {
		ties = lim.TiesKeys
	}
	keys, child, sorted := levelSort(node)
	if sorted {
		if set, ok := (*child).(*ProjectSet); ok && set.place != nil {
			set.place = nil
			return w.postponeAboveSet(top, lim, set, keys, p)
		}
		a := w.newArrangement(top.Targets, p, keys)
		a.schema = top.schema
		a.set(false, ties)
		if merge == nil || a.parallelSafe(w.cat) {
			if a.build(child, false) {
				a.bindKeys(node, merge)
				top.Targets, ties = a.upper, a.ties
				w.mark((*child).(*Project))
				w.mark(top)
			}
			return w.finishTargets(top, lim, cur, ties, a.late)
		}
	}
	late := false
	for _, t := range top.Targets {
		late = late || !plainTarget(t)
	}
	return w.finishTargets(top, lim, cur, ties, late)
}

// plainTarget says that it does not matter where e is evaluated.
func plainTarget(e Expr) bool {
	switch x := e.(type) {
	case nil, *ColumnRef, *OuterColumnRef, *ParamRef, *ExecParamRef, *CTIDExpr, *TableOidExpr:
		return true
	case *SubqueryExpr:
		return InitPlanEvaluatedByLeader(x)
	}
	return isConstantPlanExpr(e)
}

// finishTargets puts lim and the projection top over n. With late, top
// computes something, and the Limit goes above it.
func (w *targetPlacer) finishTargets(top *Project, lim *Limit, n Node, ties []Expr, late bool) Node {
	top.late = late
	if lim == nil {
		top.Child = n
		return top
	}
	lim.TiesKeys = ties
	if !late {
		lim.Child, top.Child = n, lim
		return top
	}
	top.Child = n
	w.mark(top)
	lim.Child = top
	if !lim.WithTies {
		lim.InitPlanCharge = mergeCharge(lim.InitPlanCharge, top.InitPlanCharge)
		top.InitPlanCharge = InitPlanCharge{}
		return lim
	}
	// The Limit compares the sort keys: they go along as additional columns.
	out := &Project{pos: top.pos, Child: lim, schema: top.schema, InitPlanCharge: top.InitPlanCharge}
	top.InitPlanCharge = InitPlanCharge{}
	for i, c := range top.schema {
		out.Targets = append(out.Targets, &ColumnRef{pos: top.pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	top.Targets = top.Targets[:len(top.Targets):len(top.Targets)]
	top.schema = top.schema[:len(top.schema):len(top.schema)]
	lim.TiesKeys = make([]Expr, len(ties))
	for i, e := range ties {
		c := SchemaColumn{Name: "?column?", Type: exprType(e), Resjunk: true}
		lim.TiesKeys[i] = &ColumnRef{pos: e.Pos(), Index: len(top.Targets), Name: c.Name, Type: c.Type}
		top.Targets, top.schema = append(top.Targets, e), append(top.schema, c)
	}
	return out
}

// mergeCharge moves what the top of a level carries to the node that replaces it.
func mergeCharge(a, b InitPlanCharge) InitPlanCharge {
	if a == (InitPlanCharge{}) {
		return b
	}
	if b == (InitPlanCharge{}) {
		return a
	}
	a.initPlanCharge += b.initPlanCharge
	a.mergedLevels += b.mergedLevels
	a.levelTop = a.levelTop || b.levelTop
	a.queryLevelTop = a.queryLevelTop || b.queryLevelTop
	a.partialWall = a.partialWall || b.partialWall
	a.loneMember = a.loneMember || b.loneMember
	if b.elided && !a.elided {
		a.setElided(b.elidedAs)
	}
	if a.perms == nil {
		a.perms = b.perms
	}
	a.dropped = mergeDroppedCTEs(a.dropped, b.dropped)
	return a
}

// arrangement is the division of one select list at its Sort.
type arrangement struct {
	targets []Expr
	keys    []SortKey
	now     []bool // computed below the Sort
	late    bool   // something is left to be computed above
	ties    []Expr // WITH TIES: the keys, over the Sort's output
	extra   []int  // the keys to be computed below, in addition to their target
	tieKeys []int  // the key that each of ties is, or -1

	upper  []Expr       // the targets over the Sort's output
	inputs []*ColumnRef // the column of each key
	schema Schema       // the names of the targets, if known
}

func (w *targetPlacer) newArrangement(targets []Expr, p *evalPlace, keys []SortKey) *arrangement {
	a := &arrangement{targets: targets, keys: keys, now: make([]bool, len(targets))}
	ref := make([]bool, len(targets))
	for _, k := range keys {
		if j := k.TargetRef - 1; j >= 0 && j < len(ref) {
			ref[j] = true
		}
	}
	for _, j := range p.refs {
		ref[j] = true
	}
	expensive := make([]bool, len(targets))
	sets, anyVolatile, anyExpensive := false, false, false
	for j, t := range targets {
		switch {
		case t == nil: // a set-returning function, above the Sort
			sets = true
		case plainTarget(t):
		case ref[j] || p.all:
			a.now[j] = true
		case w.volatile(t):
			anyVolatile = true
		default:
			a.now[j] = true
			if w.targetOps(t) > 10 {
				expensive[j], anyExpensive = true, true
			}
		}
	}
	if sets || anyVolatile || anyExpensive && p.limited {
		for j := range targets {
			a.now[j] = a.now[j] && !expensive[j]
		}
	}
	for j, t := range targets {
		a.late = a.late || t != nil && !a.now[j] && !plainTarget(t)
	}
	return a
}

func (w *targetPlacer) volatile(e Expr) bool {
	found := exprListHasVolatileBuiltin([]Expr{e}, w.cat)
	walkExprTree(e, func(x Expr) {
		fc, ok := x.(*FuncCall)
		found = found || ok && fc.Op != nil && fc.Op.Volatile == 'v'
	})
	return found
}

// targetOps is the evaluation cost of a target in units of cpu_operator_cost,
// with the procost of the user's functions.
func (w *targetPlacer) targetOps(e Expr) float64 {
	_, ops := targetExprOps(e)
	add := func(x Expr) {
		fc, ok := x.(*FuncCall)
		if !ok || fc.Op != nil {
			return
		}
		if r := fc.Routine(w.cat); r != nil {
			ops += routineProCost(r) - 1
		}
	}
	walkExprTree(e, func(x Expr) {
		add(x)
		// The costs of plans do not count the functions of a select list.
		for _, p := range ExprSubplans(x) {
			if planHasOuterRef(p) || planReadsParams(p) {
				walkPlanExprsDeep(p, 0, func(x Expr, _ int) { add(x) })
			}
		}
	})
	return ops
}

// set chooses the keys that need a column of their own.
func (a *arrangement) set(always bool, ties []Expr) {
	a.ties = append([]Expr(nil), ties...)
	for _, t := range ties {
		key := -1
		for n, k := range a.keys {
			if k.Expr == t || exprEqual(k.Expr, t) {
				key = n
			}
		}
		a.tieKeys = append(a.tieKeys, key)
	}
	need := false
	for _, now := range a.now {
		need = need || now
	}
	for _, t := range ties {
		need = need || !plainTarget(t)
	}
	if !need {
		return
	}
	for i := range a.keys {
		k := &a.keys[i]
		if j := k.TargetRef - 1; j >= 0 && j < len(a.now) && a.now[j] && regSortOperand(k.Expr) == nil {
			continue
		}
		a.extra = append(a.extra, i)
	}
}

// regSortOperand returns x of a key x::regclass with a number x: those types
// sort by it (evalSortKeyValue).
func regSortOperand(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok {
		switch c.TargetType {
		case "regclass", "regproc", "regprocedure", "regtype", "regoper", "regoperator", "regrole",
			"regnamespace", "regcollation", "regconfig", "regdictionary":
			switch t := exprType(c.Operand).Name; t {
			case "oid", "int2", "int4", "int8", "integer", "bigint", "smallint":
				return c.Operand
			}
		}
	}
	return nil
}

func (a *arrangement) parallelSafe(cat catalog.Catalog) bool {
	for j, t := range a.targets {
		if a.now[j] && !isParallelSafeExpr(t, cat) {
			return false
		}
	}
	for _, i := range a.extra {
		if !isParallelSafeExpr(a.keys[i].Expr, cat) {
			return false
		}
	}
	return true
}

// build puts the projection over *child, or returns false if there is nothing
// to compute. With whole, the columns of *child keep their numbers.
func (a *arrangement) build(child *Node, whole bool) bool {
	if len(a.extra) == 0 {
		any := false
		for _, now := range a.now {
			any = any || now
		}
		if !any {
			return false
		}
	}
	if !whole {
		*child = a.throughColumns(*child)
	}
	in := (*child).Output()
	below := &Project{pos: (*child).Pos(), Child: *child}
	add := func(e Expr, c SchemaColumn) int {
		below.Targets, below.schema = append(below.Targets, e), append(below.schema, c)
		return len(below.Targets) - 1
	}
	at := map[int]int{}
	column := func(i int) (int, bool) {
		if i < 0 || i >= len(in) {
			return 0, false
		}
		n, ok := at[i]
		if !ok {
			n = add(&ColumnRef{pos: below.pos, Index: i, Name: in[i].Name, Type: in[i].Type, SourceTableIdx: in[i].SourceTableIdx}, in[i])
			at[i] = n
		}
		return n, true
	}
	all := func() {
		below.Targets, below.schema = nil, nil
		at = map[int]int{}
		for i := range in {
			column(i)
		}
	}
	a.upper = make([]Expr, len(a.targets))
	above := func(j int) bool {
		if whole {
			a.upper[j] = a.targets[j]
			return true
		}
		var ok bool
		a.upper[j], ok = moveColumns(a.targets[j], column)
		return ok
	}
	// In the order of make_sort_input_target: the list without what waits, then
	// the columns for that.
	fill := func() bool {
		for j, t := range a.targets {
			if a.now[j] {
				c := SchemaColumn{Name: "?column?", Type: exprType(t)}
				if j < len(a.schema) {
					c = a.schema[j]
				}
				a.upper[j] = &ColumnRef{pos: t.Pos(), Index: add(t, c), Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
			} else if t != nil && plainTarget(t) && !above(j) {
				return false
			}
		}
		for j, t := range a.targets {
			if t != nil && !a.now[j] && !plainTarget(t) && !above(j) {
				return false
			}
		}
		return true
	}
	if whole {
		all()
	}
	if !fill() {
		// Something reads the row in a way that cannot be renumbered.
		whole = true
		all()
		fill()
	}
	own := map[int]bool{}
	for _, i := range a.extra {
		own[i] = true
	}
	a.inputs = make([]*ColumnRef, len(a.keys))
	for i := range a.keys {
		k := &a.keys[i]
		if !own[i] {
			ref := *a.upper[k.TargetRef-1].(*ColumnRef)
			ref.Type = exprType(k.Expr)
			a.inputs[i] = &ref
			continue
		}
		e := SortOperand(k.Expr)
		if x := regSortOperand(e); x != nil {
			e = x
		}
		if cr, ok := e.(*ColumnRef); ok {
			if n, ok := column(cr.Index); ok {
				ref := *cr
				ref.Index = n
				a.inputs[i] = &ref
				continue
			}
		}
		c := SchemaColumn{Name: "?column?", Type: exprType(e), Resjunk: true}
		a.inputs[i] = &ColumnRef{pos: e.Pos(), Index: add(e, c), Name: c.Name, Type: c.Type}
	}
	ties := make([]Expr, len(a.ties))
	for i, t := range a.ties {
		if n := a.tieKeys[i]; n >= 0 {
			ties[i] = a.inputs[n]
		} else { // a key that sorts nothing
			c := SchemaColumn{Name: "?column?", Type: exprType(t), Resjunk: true}
			ties[i] = &ColumnRef{pos: t.Pos(), Index: add(t, c), Name: c.Name, Type: c.Type}
		}
	}
	a.ties = ties
	*child = below
	return true
}

// throughColumns returns the input of n if n only selects columns, and moves the
// expressions there: one projection does it.
func (a *arrangement) throughColumns(n Node) Node {
	p, ok := n.(*Project)
	if !ok || p.isFromJoinSearch() || p.IsolatedScope || p.InitPlanCharge != (InitPlanCharge{}) {
		return n
	}
	for _, t := range p.Targets {
		if _, ok := t.(*ColumnRef); !ok {
			return n
		}
	}
	fits := true
	move := func(e Expr) Expr {
		if e == nil {
			return nil
		}
		m, ok := moveColumns(e, func(i int) (int, bool) {
			if i < 0 || i >= len(p.Targets) {
				return 0, false
			}
			return p.Targets[i].(*ColumnRef).Index, true
		})
		fits = fits && ok
		return m
	}
	targets, keys, ties := make([]Expr, len(a.targets)), append([]SortKey(nil), a.keys...), make([]Expr, len(a.ties))
	for i, t := range a.targets {
		targets[i] = move(t)
	}
	for i := range keys {
		keys[i].Expr = move(keys[i].Expr)
	}
	for i, t := range a.ties {
		ties[i] = move(t)
	}
	if !fits {
		return n
	}
	a.targets, a.keys, a.ties = targets, keys, ties
	return p.Child
}

// bindKeys makes the keys of the Sort, and of a Gather Merge over it, read the
// columns that build made.
func (a *arrangement) bindKeys(srt Node, merge *GatherMerge) {
	keys := append([]SortKey(nil), a.keys...)
	for i := range keys {
		keys[i].Input = a.inputs[i]
		if j := keys[i].TargetRef - 1; j >= 0 && j < len(a.now) && a.now[j] && regSortOperand(keys[i].Expr) == nil {
			keys[i].Expr = withSortOperand(keys[i].Expr, a.targets[j]) // one SubPlan and not two
		}
	}
	switch x := srt.(type) {
	case *Sort:
		x.Keys, x.InputTarget, x.InputTargetKnown = keys, nil, false
	case *IncrementalSort:
		x.Keys = keys
	}
	if merge != nil {
		merge.Keys, merge.schema = keys, srt.Output()
	}
}

// moveColumns is e with its columns renumbered, or false if that cannot be done.
func moveColumns(e Expr, column func(int) (int, bool)) (Expr, bool) {
	fits := true
	out, ok := cloneExprRefs(e, scopeSignal, exprRewriter{
		Rewrite: func(x Expr) Expr {
			switch x := x.(type) {
			case *ColumnRef:
				n, ok := column(x.Index)
				fits = fits && ok
				x.Index = n
			case *MergeWholeRowRef:
				fits = false
			}
			return x
		},
		OnScope: func(n Node) {
			// Its references to this row have numbers of their own.
			fits = fits && !planHasOuterRef(n)
		},
	})
	return out, ok && fits
}

// distinctBelowTargets puts DISTINCT ON below the targets that the projection
// top still computes: only for the rows that are returned.
func distinctBelowTargets(d *DistinctOn, top *Project) Node {
	late := false
	for _, t := range top.Targets {
		late = late || !plainTarget(t)
	}
	if !late {
		return d
	}
	cols := make([]int, 0, len(d.KeyCols))
	for _, k := range d.KeyCols {
		switch t := top.Targets[k].(type) {
		case *ColumnRef:
			cols = append(cols, t.Index)
		default:
			if !plainTarget(t) {
				return d
			}
			// The same in all rows.
		}
	}
	d.KeyCols, d.Child, d.schema = cols, top.Child, top.Child.Output()
	top.Child = d
	top.InitPlanCharge, d.InitPlanCharge = mergeCharge(top.InitPlanCharge, d.InitPlanCharge), InitPlanCharge{}
	return top
}

// postponeAboveSet is the case that the Sort is above the set-returning
// functions, since one of them is a key: they are computed below, and of the
// other entries those that wait are computed above the Sort.
func (w *targetPlacer) postponeAboveSet(top *Project, lim *Limit, set *ProjectSet, keys []SortKey, p *evalPlace) Node {
	entries := make([]Expr, len(set.OtherExprs))
	for j, t := range set.OtherExprs {
		if entries[j] = t; t == nil {
			entries[j] = &NullConst{} // nothing is postponed because of it
		}
	}
	a := w.newArrangement(entries, p, keys)
	in := set.Child.Output()
	column := func(i int) (int, bool) {
		if i < 0 || i >= len(in) {
			return 0, false
		}
		for j, t := range set.OtherExprs {
			if cr, ok := t.(*ColumnRef); ok && cr.Index == i {
				return j, true
			}
		}
		c := in[i]
		c.Resjunk = true
		set.OtherExprs = append(set.OtherExprs, &ColumnRef{pos: set.pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
		set.schema = append(set.schema[:len(set.schema):len(set.schema)], c)
		return len(set.OtherExprs) - 1, true
	}
	late := false
	for i, t := range top.Targets {
		cr, ok := t.(*ColumnRef)
		if !ok || cr.Index >= len(entries) || a.now[cr.Index] || plainTarget(entries[cr.Index]) {
			continue
		}
		e, ok := moveColumns(entries[cr.Index], column)
		if !ok {
			continue
		}
		top.Targets[i], late = e, true
		set.OtherExprs[cr.Index] = &NullConst{pos: e.Pos()}
	}
	var ties []Expr
	n := top.Child
	if lim != nil {
		ties, n = lim.TiesKeys, lim.Child
	}
	return w.finishTargets(top, lim, n, ties, late)
}

// orderByDistinctOn adds the DISTINCT ON expressions that ORDER BY does not
// name at its end, as transformDistinctOnClause extends the sort order.
func orderByDistinctOn(s *parser.SelectStmt) *parser.SelectStmt {
	if len(s.DistinctOn) == 0 {
		return s
	}
	c := *s
	c.OrderBy = append([]parser.SortBy(nil), s.OrderBy...)
	for _, d := range s.DistinctOn {
		e, found := resolveOrderBySubstitution(d, s.Targets), false
		for _, sb := range c.OrderBy {
			found = found || parserExprsSame(e, resolveOrderBySubstitution(sb.Expr, s.Targets))
		}
		if !found {
			c.OrderBy = append(c.OrderBy, parser.SortBy{Expr: d})
		}
	}
	return &c
}

func hasSortKey(keys []SortKey, key SortKey) bool {
	for _, k := range keys {
		if exprEqual(SortOperand(k.Expr), SortOperand(key.Expr)) {
			return true
		}
	}
	return false
}

// repeatsSortKey reports whether rows that are equal in keys are equal in key, as
// it has the expression and the operator family of one (pathkey_is_redundant). The
// direction does not matter. Equal volatile keys are one target (targetIsInSortList).
func repeatsSortKey(keys []SortKey, key SortKey) bool {
	return sortsByDefault(key) &&
		slices.ContainsFunc(keys, func(k SortKey) bool { return sortsByDefault(k) && exprEqual(k.Expr, key.Expr) })
}

// sortsByDefault is true for a key without USING of an operator of its own.
func sortsByDefault(k SortKey) bool {
	_, using := k.Expr.(*SortUsing)
	return !using
}

// resolveKey resolves an item of namedItems below the select list.
func resolveKey(e parser.Expr, ctx *resolveContext, agg *aggregateSurface, win *windowSurface) (Expr, error) {
	if c, ok := e.(*starColumn); ok {
		return c.value, nil
	}
	switch {
	case win != nil:
		return resolveExprAfterWindow(e, win)
	case agg != nil:
		return resolveExprAfterAggregate(e, agg)
	}
	return resolveExpr(e, ctx)
}

// checkDistinctOn is the check of transformDistinctOnClause: the first ORDER BY
// expressions are DISTINCT ON expressions, in any order, until all are named.
// s is from namedItems, clause has the DISTINCT ON as written.
func checkDistinctOn(s *parser.SelectStmt, clause []parser.Expr, written int, ctx *resolveContext, agg *aggregateSurface, win *windowSurface) error {
	mismatch := func(i int) error {
		return &PlanError{Pos: exprLocationPos(clause[i]), Code: "42P10",
			Message: "SELECT DISTINCT ON expressions must match initial ORDER BY expressions"}
	}
	on := make([]Expr, len(s.DistinctOn))
	named := make([]bool, len(on))
	for i, d := range s.DistinctOn {
		var err error
		if on[i], err = resolveKey(d, ctx, agg, win); err != nil {
			return err
		}
	}
	// entry is the entry of the select list an item names, or the first one that
	// is equal to it (findTargetlistEntrySQL99).
	entry := func(item parser.Expr, e Expr) int {
		if j := slices.IndexFunc(s.Targets, func(t parser.ResTarget) bool { return t.Expr == item }); j >= 0 {
			return j
		}
		return slices.IndexFunc(s.Targets, func(t parser.ResTarget) bool {
			if _, star := t.Expr.(*parser.StarExpr); star {
				return false
			}
			own, err := resolveKey(t.Expr, ctx, agg, win)
			return parserExprsSame(t.Expr, item) || err == nil && exprEqual(own, e)
		})
	}
	other := false
	for _, sb := range s.OrderBy[:written] {
		e, err := resolveKey(sb.Expr, ctx, agg, win)
		if err != nil {
			return err
		}
		found := false
		for i, d := range s.DistinctOn {
			same := exprEqual(on[i], e) || parserExprsSame(d, sb.Expr)
			// Two entries of the select list differ even if they are the same expression.
			if m, n := entry(d, on[i]), entry(sb.Expr, e); m >= 0 && n >= 0 {
				same = m == n
			}
			if same {
				if other {
					return mismatch(i)
				}
				found, named[i] = true, true
			}
		}
		other = other || !found
	}
	for i := range s.DistinctOn {
		if other && !named[i] {
			return mismatch(i)
		}
	}
	return nil
}

// targetNumber is the entry of the select list that is e, or -1. It compares
// what is written, since two resolved sublinks are never equal.
func targetNumber(e parser.Expr, list []parser.ResTarget) int {
	for j, t := range list {
		if t.Expr == e {
			return j
		}
	}
	for j, t := range list {
		if _, star := t.Expr.(*parser.StarExpr); !star && parserExprsSame(t.Expr, e) {
			return j
		}
	}
	return -1
}

// outputNumber is the output column that is the expression written, resolved
// as e, or -1.
func outputNumber(written parser.Expr, e Expr, list []parser.ResTarget, targets []Expr) int {
	if j := targetNumber(written, list); j >= 0 {
		before, stars := 0, 0
		for i, t := range list {
			if _, star := t.Expr.(*parser.StarExpr); star {
				stars++
				if i < j {
					before++
				}
			}
		}
		switch {
		case before == 0:
			return j
		case stars == 1:
			return j + len(targets) - len(list)
		}
	}
	for j, t := range targets {
		if t != nil && e != nil && exprEqual(t, e) {
			return j
		}
	}
	return -1
}

// stampSortTargets notes in the Sort of an ORDER BY which output column each
// key is. A path may have dropped keys that sort nothing.
func stampSortTargets(n Node, keys []SortKey, output func(int) int) {
	stamp := func(have []SortKey) {
		next := 0
		for i := range have {
			have[i].TargetRef = -1
			for j := next; j < len(keys); j++ {
				if len(have) == len(keys) && j != i {
					continue
				}
				if len(have) == len(keys) || have[i].Expr == keys[j].Expr || exprEqual(have[i].Expr, keys[j].Expr) {
					have[i].TargetRef, next = output(j)+1, j+1
					break
				}
			}
			if have[i].TargetRef == 0 {
				have[i].TargetRef = -1
			}
		}
	}
	if m, ok := n.(*GatherMerge); ok {
		n = m.Child
	}
	switch x := n.(type) {
	case *Sort:
		stamp(x.Keys)
	case *IncrementalSort:
		stamp(x.Keys)
	}
}

// holdsSet reports a set-returning function in e.
func holdsSet(e Expr, cat catalog.Catalog) bool { return SetCall(e, cat) != nil }

// SetCall returns a set-returning function in e, or nil.
func SetCall(e Expr, cat catalog.Catalog) *FuncCall {
	return findFirstNestedSRFWith(e, func(fc *FuncCall) bool {
		if isNestedSRFName(fc.Name) || strings.EqualFold(fc.Name, "regexp_matches") {
			return true
		}
		if r := fc.Routine(cat); r != nil && expandsAsUserSRF(r) {
			return true
		}
		return false
	})
}

// sortsBySet reports whether ORDER BY has a set-returning function, or
// something that is only known after the expansion.
func sortsBySet(s *parser.SelectStmt, set *ProjectSet, ctx *resolveContext, agg *aggregateSurface, win *windowSurface, cat catalog.Catalog) bool {
	for _, sb := range s.OrderBy {
		if j := targetNumber(sb.Expr, s.Targets); j >= 0 && j < len(set.OtherExprs) {
			if set.OtherExprs[j] == nil {
				return true
			}
			continue
		}
		if e, err := resolveKey(sb.Expr, ctx, agg, win); err != nil || holdsSet(e, cat) {
			return true
		}
	}
	return false
}

// distinctOnBelowSet puts DISTINCT ON between the Sort n and the set-returning
// functions, which expand the rows that are left. A key that is no column of n is
// computed for it. The caller knows that no key returns a set (sortsBySet).
func distinctOnBelowSet(s *parser.SelectStmt, n Node, ctx *resolveContext, agg *aggregateSurface, win *windowSurface) Node {
	if len(s.DistinctOn) == 0 {
		return nil
	}
	in := n.Output()
	targets, schema := columnRefsOf(in), in[:len(in):len(in)]
	cols := make([]int, len(s.DistinctOn))
	for i, d := range s.DistinctOn {
		e, err := resolveKey(d, ctx, agg, win)
		if err != nil {
			return nil
		}
		if cr, ok := e.(*ColumnRef); ok && cr.Index >= 0 {
			cols[i] = cr.Index
			continue
		}
		cols[i] = len(targets)
		targets = append(targets, e)
		schema = append(schema, SchemaColumn{Name: "?column?", Type: exprType(e), Resjunk: true})
	}
	if len(targets) == len(in) {
		return &DistinctOn{pos: s.Pos(), Child: n, KeyCols: cols, schema: in}
	}
	n = &Project{pos: s.Pos(), Child: n, Targets: targets, schema: schema}
	n = &DistinctOn{pos: s.Pos(), Child: n, KeyCols: cols, schema: schema}
	return &Project{pos: s.Pos(), Child: n, Targets: columnRefsOf(in), schema: in}
}

// columnFor is the column of the ProjectSet n that is the sort key e, which is
// over the input of n. One that is not in the select list is added.
func (n *ProjectSet) columnFor(written parser.Expr, e Expr, list []parser.ResTarget) Expr {
	j := outputNumber(written, e, list, n.OtherExprs)
	if j < 0 {
		j = len(n.OtherExprs)
		n.OtherExprs = append(n.OtherExprs, e)
		n.schema = append(n.schema[:j:j], SchemaColumn{Name: "?column?", Type: exprType(e), Resjunk: true})
	}
	return &ColumnRef{pos: e.Pos(), Index: j, Name: n.schema[j].Name, Type: exprType(e)}
}

// mark is for the walks that run on the finished plan.
func (w *targetPlacer) mark(p *Project) {
	p.moved, p.leaderOnly = true, !exprListParallelSafe(w.cat, p.Targets)
}

// movedTargetsSafe reports whether workers can run the projection n, if
// placeTargets made it.
func movedTargetsSafe(n Node) bool {
	p, ok := n.(*Project)
	return !ok || !p.leaderOnly
}

// unplacedSort is the Sort as it was before placeTargets, for its costs.
func unplacedSort(s *Sort) *Sort {
	p, ok := s.Child.(*Project)
	if !ok || !p.moved {
		return s
	}
	c := *s
	c.Child = p.Child
	return &c
}

// planReadsParams reports whether a sublink's plan is correlated after
// lowerSubPlanParams.
func planReadsParams(p Node) bool {
	found := false
	walkPlanExprsDeep(p, 0, func(e Expr, _ int) {
		_, ok := e.(*ExecParamRef)
		found = found || ok
	})
	return found
}

// PlanReadsParams is planReadsParams for the executor.
func PlanReadsParams(p Node) bool { return planReadsParams(p) }

// Placed reports whether placeTargets made or moved the projection.
func (n *Project) Placed() bool { return n.moved }

// UnplacedInput is the input of a Sort for which its keys' Expr are written:
// that of the projection that placeTargets put between.
func UnplacedInput(n Node) Node {
	if p, ok := n.(*Project); ok && p.moved {
		return p.Child
	}
	return n
}

// PlacedTarget is PlacedExpr of target i of p.
func PlacedTarget(p *Project, i int) (Expr, Node) { return PlacedExpr(p.Targets[i], p.Child) }

// PlacedExpr returns e, an expression over the output of over, as it was before
// placeTargets split the target list, and the node that it is over then. For
// EXPLAIN.
func PlacedExpr(e Expr, over Node) (Expr, Node) {
	for {
		below := over
		for {
			if _, child, ok := levelSort(below); ok {
				below = *child
			} else if l, ok := below.(*Limit); ok {
				below = l.Child
			} else if m, ok := below.(*GatherMerge); ok {
				below = m.Child
			} else if d, ok := below.(*DistinctOn); ok {
				below = d.Child
			} else {
				break
			}
		}
		q, ok := below.(*Project)
		if !ok || !q.moved {
			return e, over
		}
		if c, ok := e.(*ColumnRef); ok {
			if c.Index < 0 || c.Index >= len(q.Targets) {
				return e, over
			}
			e, over = q.Targets[c.Index], q.Child
			continue
		}
		moved, ok := moveColumns(e, func(n int) (int, bool) {
			if n < 0 || n >= len(q.Targets) {
				return 0, false
			}
			c, ok := q.Targets[n].(*ColumnRef)
			if !ok {
				return 0, false
			}
			return c.Index, true
		})
		if !ok {
			return e, over
		}
		e, over = moved, q.Child
	}
}

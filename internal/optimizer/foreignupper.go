package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Grouping, ORDER BY and LIMIT that the server of the foreign tables computes.
// PostgreSQL asks the wrapper at every upper relation. goopg builds these stages
// as plan nodes while it analyses the query, so here the finished nodes above the
// FROM list are offered together, and what the server can do replaces them.

// FdwUpperRoutine is implemented by a wrapper that can compute what comes after
// the joins.
type FdwUpperRoutine interface {
	FdwPlanRoutine
	// GetForeignGroupingPaths can add a path for the grouping c.Upper with
	// c.AddPath, and sets the rows of c.Rel. It leaves c.Private nil if the
	// server cannot do it.
	GetForeignGroupingPaths(c *FdwRelContext) error
	// GetForeignFinalPath returns a path for c that also sorts or limits its
	// rows, or nil.
	GetForeignFinalPath(c *FdwRelContext, f *FdwFinal) (*Path, error)
}

// FdwUpper describes the grouping of an FdwRelContext.
type FdwUpper struct {
	Input *FdwRelContext
	// GroupBy and the arguments of Aggs are in the coordinates of the output of
	// Input (OutputRef).
	GroupBy []Expr
	Aggs    []AggregateCall
	// Clause is GROUP BY as written.
	Clause []FdwGroupItem
	// Pinned are keys of GROUP BY that are constant or that a condition pins to a
	// constant. The groups are the same without them.
	Pinned []Expr
	// pinnedInputs are the columns of the input that Pinned are, or -1.
	pinnedInputs []int
	// Having are the conjuncts of HAVING, and Target is what the query computes
	// from the groups: its select list, then what else ORDER BY and GROUP BY
	// name. A column n of theirs is GroupBy[n], and those of Aggs and
	// Pinned follow.
	Having, Target []Expr
	// Rows are goopg's estimate of the rows before HAVING.
	Rows float64
	// TransCost per input row and FinalCost per group are get_agg_clause_costs,
	// InputCost and TargetCost those of evaluating GroupBy and Target.
	TransCost, FinalCost, InputCost, TargetCost float64

	// Out is set by the wrapper: the columns of the scan.
	Out []FdwUpperColumn
	// ColumnAt says which column of the scan has an entry of these
	// three lists, and TargetAt which one has all of a Target; -1 is none.
	ColumnAt, TargetAt []int
	above              []Expr // see target
}

// FdwGroupItem is an item of GROUP BY: column Column in the terms of Target, and
// the entry of Target it stands for, or -1.
type FdwGroupItem struct{ Column, Target int }

// NumGroupKeys is the length of processed_groupClause: the keys that are neither
// constants nor another key again.
func (u *FdwUpper) NumGroupKeys() int {
	n := 0
	for i, e := range u.GroupBy {
		constant := true
		visitColumnRefNodes(e, func(*ColumnRef) { constant = false }, func() { constant = false })
		if !constant && !slices.ContainsFunc(u.GroupBy[:i], func(b Expr) bool { return exprEqual(b, e) }) {
			n++
		}
	}
	return n
}

// FdwUpperColumn is a column that a grouping returns. It shows column Col of a
// table if Rel is set.
type FdwUpperColumn struct {
	Name string
	Type catalog.Type
	Rel  *ForeignScan
	Col  int
	// Expr is what it computes, in the terms of FdwUpper.Target.
	Expr Expr
}

// FdwFinal is the last sort and LIMIT of a query.
type FdwFinal struct {
	// Sort says that the query has ORDER BY. SortKeys are in the terms of
	// FdwUpper.Target, or like QueryPathkeys if there is no grouping.
	Sort     bool
	SortKeys []PathKey
	// HasLimit says that LIMIT or OFFSET has an effect.
	HasLimit      bool
	Limit, Offset Expr
	est           limitEstimates
}

// LimitTuples is how many rows are needed, or -1 if that is not known.
func (f *FdwFinal) LimitTuples() float64 {
	if f.est.count > 0 && f.est.offset >= 0 {
		return float64(f.est.count + f.est.offset)
	}
	return -1
}

// AdjustLimit is adjust_limit_rows_costs.
func (f *FdwFinal) AdjustLimit(rows, startup, total float64) (float64, float64, float64) {
	return adjustLimitRowsCosts(rows, startup, total, f.est)
}

// SortCost is cost_sort for rows of the relation that cost input to make.
func (c *FdwRelContext) SortCost(input, rows float64, width int, limitTuples float64) (startup, total float64) {
	cost := costSortRunWithWidth(c.Env.Settings.costParams(), rows, c.Rel.NCols, c.Rel.AvgVarBytes, limitTuples, width, "foreign")
	return input + cost.Startup, input + cost.Total
}

// toOutput moves expressions from the terms of Target to the columns of the
// scan.
func (u *FdwUpper) toOutput(list []Expr) ([]Expr, error) {
	out := make([]Expr, len(list))
	for i, e := range list {
		found := true
		at := func(i int) int {
			if i < 0 || i >= len(u.ColumnAt) || u.ColumnAt[i] < 0 {
				found = false
				return 0
			}
			return u.ColumnAt[i]
		}
		r := newPlanRewriter(func(x Expr, depth int) (Expr, bool) {
			if c, ok := x.(*ColumnRef); ok && depth == 0 {
				return u.column(at(c.Index), c.pos), true
			}
			if o, ok := x.(*OuterColumnRef); ok && depth > 0 && o.Level == depth { // in a sublink of e
				c := u.column(at(o.Index), o.pos)
				o.Index, o.Name, o.Type, o.SourceTableIdx = c.Index, c.Name, c.Type, 0
				return o, true
			}
			return x, false
		})
		out[i] = r.expr(e, 0)
		if r.failed || !found {
			return nil, &PlanError{Code: "XX000", Message: "an expression above a foreign grouping cannot be rewritten"}
		}
	}
	return out, nil
}

func (u *FdwUpper) column(at, pos int) *ColumnRef {
	return &ColumnRef{pos: pos, Index: at, Name: u.Out[at].Name, Type: u.Out[at].Type}
}

// target is Target[i] above the scan.
func (u *FdwUpper) target(i int) (Expr, error) {
	if at := u.TargetAt[i]; at >= 0 {
		return u.column(at, u.Target[i].Pos()), nil
	}
	if u.above == nil {
		u.above = make([]Expr, len(u.Target))
	}
	if u.above[i] == nil { // once: a sublink is known by its address
		out, err := u.toOutput(u.Target[i : i+1])
		if err != nil {
			return nil, err
		}
		u.above[i] = out[0]
	}
	return u.above[i], nil
}

// Grouping returns what the server computes for an upper relation and the node
// that it replaces; nil for other scans.
func (n *ForeignScan) Grouping() (*FdwUpper, *Aggregate) {
	if n.ctx == nil || n.ctx.Upper == nil {
		return nil, nil
	}
	return n.ctx.Upper, n.grouping
}

// upperInput is the FROM list below the upper stages.
type upperInput struct {
	ctx *FdwRelContext
	// cols are the columns of the node in the output of ctx.
	cols []Expr
	// rebuild puts a scan of ctx in the place of the one there is.
	rebuild func(scan Node) Node
}

// foreignInputOf finds the foreign relation that is all of n. There is none if a
// condition is checked in between, or if it is the only member that is left of a
// partitioned table or a UNION ALL: the input is their relation then, which no wrapper
// has. The members are grouped one by one in partitionwise aggregation (memberForeign).
func foreignInputOf(n Node) *upperInput {
	if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
		// The relation of the search counts even if its own path lost: the
		// server may still be the best place for the grouping.
		if rel := s.searchedRel(); rel != nil && rel.memberForeign != nil {
			return rel.memberForeign.upperInput()
		} else if rel != nil && rel.foreign != nil && rel.foreign.Private != nil && !rel.foreign.isMember() {
			if in := searchedInput(n, rel.foreign); in != nil {
				return in
			}
		}
	}
	through := func(child Node, rebuild func(Node) Node) *upperInput {
		in := foreignInputOf(child)
		if in == nil {
			return nil
		}
		below := in.rebuild
		in.rebuild = func(scan Node) Node { return rebuild(below(scan)) }
		return in
	}
	switch x := n.(type) {
	case *ForeignScan:
		if !x.Planned || x.ctx == nil || x.ctx.Upper != nil || x.limited || x.ctx.Private == nil || x.ctx.isMember() {
			return nil
		}
		in := &upperInput{ctx: x.ctx, rebuild: func(scan Node) Node { return scan }}
		for i := range x.schema {
			in.cols = append(in.cols, x.ctx.OutputRef(i))
		}
		return in
	case *Sort:
		return through(x.Child, func(c Node) Node { return c })
	case *Filter:
		_, onScan := x.Child.(*ForeignScan)
		if b, ok := x.Predicate.(*BooleanConst); !(ok && b.Value) && !(x.LeafLocal && onScan) {
			return nil // the relation knows its own local conditions
		}
		return through(x.Child, func(c Node) Node { return c })
	case *Project:
		in := through(x.Child, func(c Node) Node {
			cp := *x
			cp.Child, cp.searchedTree = c, searchedTree{}
			return &cp
		})
		if in == nil {
			return nil
		}
		cols := make([]Expr, len(x.Targets))
		for i, t := range x.Targets {
			// PostgreSQL does not pull up a subquery with a volatile output.
			moved, ok := replaceColumns(t, in.cols)
			if !ok || targetIsVolatile(t, in.ctx.Env.Cat) {
				return nil
			}
			cols[i] = moved
		}
		in.cols = cols
		return in
	}
	return nil
}

// isMember reports that c is, or contains, a member of a partitioned table or of a
// UNION ALL, and not a relation of the query.
func (c *FdwRelContext) isMember() bool {
	return c != nil && slices.ContainsFunc(c.BaseContexts(), func(b *FdwRelContext) bool {
		return b.Scan.alone || b.Scan.LockParentOID != 0 || b.Scan.InheritParentOID != 0
	})
}

// searchedInput is the input for the root n of a join search whose relations are
// all foreign and together c. Its columns are the coordinates of the search.
func searchedInput(n Node, c *FdwRelContext) *upperInput {
	schema := n.Output()
	in := &upperInput{ctx: c}
	same := len(schema) == len(c.Scan.schema)
	for i := range schema {
		if at := c.OutputColumn(i); at >= 0 {
			in.cols = append(in.cols, c.OutputRef(at))
			same = same && at == i
		} else {
			in.cols = append(in.cols, &NullConst{pos: n.Pos()})
			same = false
		}
	}
	in.rebuild = func(scan Node) Node {
		if same {
			return scan
		}
		p := &Project{pos: n.Pos(), Child: scan, schema: schema}
		for i, col := range schema {
			if at := c.OutputColumn(i); at >= 0 {
				p.Targets = append(p.Targets, &ColumnRef{pos: n.Pos(), Index: at, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx})
			} else {
				p.Targets = append(p.Targets, &NullConst{pos: n.Pos()})
			}
		}
		return p
	}
	return in
}

// replaceColumns puts cols in place of the columns that e reads. It fails for a
// subquery on the current row, whose references are not seen here.
func replaceColumns(e Expr, cols []Expr) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	if !onlyInitPlans(e) {
		return nil, false
	}
	found := true
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		cr, isCol := x.(*ColumnRef)
		if !isCol {
			return x
		}
		if cr.Index < 0 || cr.Index >= len(cols) || cols[cr.Index] == nil {
			found = false
			return x
		}
		return cols[cr.Index]
	}})
	return out, ok && found
}

func replaceKeyColumns(keys []SortKey, cols []Expr) ([]SortKey, bool) {
	out := slices.Clone(keys)
	for i := range out {
		var ok bool
		if out[i].Expr, ok = replaceColumns(out[i].Expr, cols); !ok {
			return nil, false
		}
	}
	return out, true
}

// overInput is the call with arguments in the output of in.
func (a AggregateCall) overInput(in *upperInput) (AggregateCall, bool) {
	good := true
	move := func(e Expr) Expr {
		if e == nil {
			return nil
		}
		out, ok := replaceColumns(e, in.cols)
		good = good && ok
		return out
	}
	a.Arg, a.Arg2, a.Filter = move(a.Arg), move(a.Arg2), move(a.Filter)
	a.ExtraArgs = slices.Clone(a.ExtraArgs)
	for i := range a.ExtraArgs {
		a.ExtraArgs[i] = move(a.ExtraArgs[i])
	}
	var ok1, ok2 bool
	a.OrderBy, ok1 = replaceKeyColumns(a.OrderBy, in.cols)
	a.WithinGroupOrderBy, ok2 = replaceKeyColumns(a.WithinGroupOrderBy, in.cols)
	return a, good && ok1 && ok2
}

// sortedOn is the order of the groups if they are made from sorted rows. Those of a
// server come in none, and add_path prefers the sorted ones at the same cost.
func (agg *Aggregate) sortedOn() (keys []PathKey) {
	if agg.Strategy == AggStrategySorted {
		for _, e := range agg.GroupExprs {
			keys = append(keys, PathKey{Expr: e})
		}
	}
	return keys
}

// groupForeign offers the grouping agg to the wrapper. The relation starts with
// the local plan of cost local, so that its paths compete with it. The result is
// nil if the server cannot do it.
func groupForeign(agg *Aggregate, having, target []Expr, local PlanCost, cat catalog.Catalog) (*FdwRelContext, error) {
	if agg.Mode != AggModeSimple || agg.GroupingSets != nil || len(agg.GroupingMasks) > 0 {
		return nil, nil
	}
	in := foreignInputOf(agg.Child)
	if in == nil {
		return nil, nil
	}
	r, ok := in.ctx.Scan.Routine.(FdwUpperRoutine)
	if !ok {
		return nil, nil
	}
	for _, b := range in.ctx.BaseContexts() {
		if b.Scan.RowMark != 0 {
			return nil, nil // of a subquery
		}
	}
	u := &FdwUpper{Input: in.ctx, Having: having, Target: target, Rows: float64(estimateAggregate(agg))}
	for _, e := range agg.GroupExprs {
		moved, ok := replaceColumns(e, in.cols)
		if !ok {
			return nil, nil
		}
		u.GroupBy = append(u.GroupBy, moved)
	}
	var pinnedInputs []int // of u.Pinned
	pinned := slices.Clone(agg.PrunedGroupInputs)
	for _, e := range agg.Passthrough {
		cr, ok := e.(*ColumnRef)
		if !ok || !slices.Contains(agg.PrunedGroupInputs, cr.Index) {
			return nil, nil
		}
		u.Pinned = append(u.Pinned, in.cols[cr.Index])
		pinnedInputs = append(pinnedInputs, cr.Index)
		pinned = slices.DeleteFunc(pinned, func(i int) bool { return i == cr.Index })
	}
	for _, i := range pinned {
		if i < 0 || i >= len(in.cols) {
			return nil, nil
		}
		u.Pinned = append(u.Pinned, in.cols[i])
		pinnedInputs = append(pinnedInputs, i)
	}
	for _, a := range agg.Aggs {
		moved, ok := a.overInput(in)
		if !ok {
			return nil, nil
		}
		u.Aggs = append(u.Aggs, moved)
	}
	for _, e := range slices.Concat(having, target) {
		inside := true
		walkForeignExpr(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok && (cr.Index < 0 || cr.Index >= len(agg.schema)) {
				inside = false
			}
		})
		if sublinkReadsParams(e) || !inside {
			return nil, nil
		}
	}
	for _, w := range agg.Written {
		item := FdwGroupItem{Column: w.Key, Target: w.Target}
		is := func(e Expr) bool { cr, ok := e.(*ColumnRef); return ok && cr.Index == item.Column }
		if w.Key < 0 {
			at := slices.Index(pinnedInputs, w.Input)
			if w.Input < 0 { // a constant
				if !onlyInitPlans(w.Expr) {
					return nil, nil
				}
				value, err := foldValue(w.Expr, cat)
				if err != nil {
					return nil, err
				}
				at = len(u.Pinned)
				u.Pinned, pinnedInputs = append(u.Pinned, value), append(pinnedInputs, -1)
				is = func(e Expr) bool { return exprEqual(e, w.Expr) }
			}
			if at < 0 {
				return nil, nil
			}
			item.Column = len(u.GroupBy) + len(u.Aggs) + at
		}
		if item.Target >= len(target) || item.Target >= 0 && !is(target[item.Target]) {
			item.Target = -1
		}
		if item.Target < 0 {
			item.Target = slices.IndexFunc(target, is)
		}
		u.Clause = append(u.Clause, item)
	}
	if agg.GroupedNoKeys && len(u.Pinned) == 0 {
		return nil, nil
	}
	u.pinnedInputs = pinnedInputs
	u.Target = slices.Clone(target)
	for i, e := range target {
		if readsRow(e) {
			continue
		}
		// The folded one is what is above the scan in the end.
		var err error
		if u.Target[i], err = foldValue(e, cat); err != nil {
			return nil, err
		}
	}
	rel := newRelOptInfo(1, u.Rows, tupleWidth(agg.Output()))
	rel.NCols = len(agg.Output())
	c := &FdwRelContext{Env: in.ctx.Env, Rel: rel, Upper: u}
	scan := *in.ctx.Scan
	scan.PlanCost, scan.searchedTree, scan.InitPlanCharge = PlanCost{}, searchedTree{}, InitPlanCharge{}
	scan.Rels, scan.relCols, scan.schema = in.ctx.Scan.BaseRels(), nil, nil
	scan.Alias, scan.RTIndex, scan.RTID, scan.need = "", 0, 0, nil
	scan.CtidColumn, scan.NeedCtid, scan.MarkCtid, scan.TableoidColumn, scan.SkipIfVanished = false, false, false, false, false
	scan.marker, scan.Known = false, nil
	scan.LockParentOID, scan.InheritParentOID = 0, 0
	scan.Table = &catalog.Table{ForeignServerName: scan.Table.ForeignServerName, DBOid: scan.Table.DBOid}
	scan.grouping = agg
	c.Scan = &scan
	for i := range u.Clause {
		if g := &u.Clause[i]; g.Target < 0 {
			g.Target = len(u.Target)
			u.Target = append(slices.Clip(u.Target), c.UpperColumn(g.Column))
		}
	}

	cp := c.Env.Settings.costParams()
	costs := aggClauseCosts(cp, agg, aggSplitSimple)
	u.TransCost, u.FinalCost = costs.transPerTuple, costs.finalPerGroup
	_, u.InputCost = c.QualCost(u.GroupBy)
	// The local aggregation is not charged for its grouping expressions at all;
	// counting the casts of their arguments too would only favour it more.
	u.InputCost -= mathCastOps(u.GroupBy) * c.Env.Settings.CPUOperatorCost
	_, u.TargetCost = c.QualCost(target)

	mine := &Path{Kind: PathPrebuilt, Rel: rel, Rows: local.PlanRows, Cost: Cost{Startup: local.StartupCost, Total: local.TotalCost},
		Pathkeys: agg.sortedOn()}
	addPath(rel, mine, "local")
	if err := r.GetForeignGroupingPaths(c); err != nil {
		return nil, noteFdwError(cat, err)
	}
	if c.Private == nil {
		return nil, nil
	}
	for i, col := range u.Out {
		stored := catalog.Column{Name: col.Name, Type: col.Type}
		if col.Rel != nil {
			stored = col.Rel.Table.Columns[col.Col]
		}
		stored.Ordinal = i
		scan.Table.Columns = append(scan.Table.Columns, stored)
		scan.schema = append(scan.schema, SchemaColumn{Name: col.Name, Type: col.Type})
		scan.relCols = append(scan.relCols, foreignRelCol{col.Rel, col.Col})
		c.Needed = append(c.Needed, true)
	}
	return c, nil
}

// foreignStage is a query's plan after the joins, taken apart. Each node is nil
// if there is none.
type foreignStage struct {
	proj   *Project
	limit  *Limit
	sort   *Sort
	having *Filter
	agg    *Aggregate
	locks  bool // a LockRows would be needed
}

// pushForeignUpper replaces the grouping, the last sort and the LIMIT below the
// projection proj by what the server can do of them. keys is ORDER BY in the
// columns of the grouping or of the FROM list. In a query with a stage in
// between, such as DISTINCT or window functions, only the grouping is pushed.
func pushForeignUpper(proj *Project, s *parser.SelectStmt, keys []SortKey, cat catalog.Catalog) (*Project, error) {
	if st := planStateOf(cat); st == nil || !st.foreignLeaves || st.localFinal == s {
		return proj, nil
	}
	q := foreignStage{proj: proj, locks: len(s.Locking) > 0}
	n := proj.Child
	if l, ok := n.(*Limit); ok && !l.WithTies {
		q.limit, n = l, l.Child
	}
	switch x := n.(type) {
	case *Sort:
		q.sort, n = x, x.Child
	case *IncrementalSort:
		// The part that is sorted already is so in the local plan only.
		q.sort, n = &Sort{pos: x.pos, Child: x.Child, Keys: x.Keys}, x.Child
		stampPlanCost(q.sort, &Path{Cost: Cost{Startup: x.StartupCost, Total: x.TotalCost}, Rows: x.PlanRows})
	}
	below := n
	if f, ok := n.(*Filter); ok {
		if _, isAgg := f.Child.(*Aggregate); isAgg {
			q.having, n = f, f.Child
		}
	}
	q.agg, _ = n.(*Aggregate)
	simple := !s.Distinct && len(s.DistinctOn) == 0 && !s.WithTies
	if q.agg != nil && simple {
		out, err := q.pushGrouped(keys, len(s.OrderBy) > 0, cat)
		if out == nil && err == nil {
			out = proj
		}
		return out, err
	}
	if q.agg == nil && simple && q.limit != nil {
		if out, err := q.pushLimit(below, keys, len(s.OrderBy) > 0, cat); out != nil || err != nil {
			return out, err
		}
	}
	if q.agg == nil && simple && q.sort != nil {
		if out, err := q.pushSort(below, keys, cat); out != nil || err != nil {
			return out, err
		}
	}
	if s.Distinct && len(s.DistinctOn) == 0 {
		keys = nil // DISTINCT sorts what it needs
	}
	return proj, pushForeignGroupingBelow(proj, keys, nil, cat)
}

func sortKeysAsPathKeys(keys []SortKey) []PathKey {
	out := make([]PathKey, len(keys))
	for i, k := range keys {
		out[i] = PathKey{Expr: k.Expr, SortAsc: !k.Desc, NullsFirst: k.NullsFirst}
	}
	return out
}

// final is what remains to be done after the joins or the grouping.
func (q *foreignStage) final(keys []SortKey, ordered bool) *FdwFinal {
	f := &FdwFinal{Sort: ordered, SortKeys: sortKeysAsPathKeys(keys)}
	if q.limit != nil {
		f.HasLimit, f.Limit, f.Offset = true, q.limit.Limit, q.limit.Offset
		f.est = limitEstimatesOf(q.limit)
	}
	return f
}

func (f *FdwFinal) shippable() bool {
	return (f.Limit == nil || onlyInitPlans(f.Limit)) && (f.Offset == nil || onlyInitPlans(f.Offset))
}

// moveSortKeys brings the sort keys of f from the columns of the node to the
// coordinates of the relation.
func (in *upperInput) moveSortKeys(f *FdwFinal) bool {
	for i := range f.SortKeys {
		moved, ok := replaceColumns(f.SortKeys[i].Expr, in.cols)
		if ok && in.ctx.Join == nil {
			moved, ok = shiftColumns(moved, in.ctx.Offset)
		}
		if !ok {
			return false
		}
		f.SortKeys[i].Expr = moved
	}
	return true
}

// pushSort is the path in the order of ORDER BY for joins that no search made
// (pushForeignSubqueries); the search offers it for its own.
func (q *foreignStage) pushSort(below Node, keys []SortKey, cat catalog.Catalog) (*Project, error) {
	in := foreignInputOf(below)
	if in == nil || in.ctx.Join == nil || in.ctx.search != nil || q.locks {
		return nil, nil
	}
	c := in.ctx
	r, ok := c.Scan.Routine.(FdwUpperRoutine)
	limit := q.final(keys, true)
	f := &FdwFinal{Sort: true, SortKeys: limit.SortKeys}
	if !ok || !in.moveSortKeys(f) {
		return nil, nil
	}
	best, err := r.GetForeignFinalPath(c, f)
	if best == nil || err != nil {
		return nil, noteFdwError(cat, err)
	}
	// Both are paths of the join. A sorted one that costs about the same removes
	// the other there.
	sorted, plain := *best, *c.Rel.CheapestTotal
	sorted.Pathkeys, plain.Pathkeys = f.SortKeys, nil
	join := newRelOptInfo(1, best.Rows, 0)
	addPath(join, &plain, "foreign")
	addPath(join, &sorted, "foreign")
	whole := *best
	pc := limit.limited(PlanCost{StartupCost: best.Cost.Startup, TotalCost: best.Cost.Total, PlanRows: best.Rows})
	whole.Rows, whole.Cost = pc.PlanRows, Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
	if slices.Contains(join.Pathlist, &plain) && !cheaperThan(&whole, limit.limited(upperInputPathCost(q.sort))) {
		return nil, nil
	}
	scan, quals, err := c.plan(best)
	if err != nil {
		return nil, noteFdwError(cat, err)
	}
	stampPlanCost(scan, best)
	var n Node = scan
	if len(quals) > 0 {
		n = &Filter{pos: scan.pos, Child: n, Predicate: combineAnd(quals), LeafLocal: true}
		stampPlanCost(n, best)
	}
	n = in.rebuild(n)
	if q.limit != nil {
		l := *q.limit
		l.Child = n
		stampPlanCost(&l, &whole)
		n = &l
	}
	return q.over(n), nil
}

// pushLimit is add_foreign_final_paths for a query without grouping. The order
// is part of the paths of the relation already.
func (q *foreignStage) pushLimit(below Node, keys []SortKey, ordered bool, cat catalog.Catalog) (*Project, error) {
	in := foreignInputOf(below)
	if in == nil {
		return nil, nil
	}
	c := in.ctx
	r, ok := c.Scan.Routine.(FdwUpperRoutine)
	if !ok {
		return nil, nil
	}
	f := q.final(keys, ordered)
	if !f.shippable() || !in.moveSortKeys(f) {
		return nil, nil
	}
	best, err := r.GetForeignFinalPath(c, f)
	if best == nil || err != nil {
		return nil, noteFdwError(cat, err)
	}
	local := upperInputPathCost(q.limit.Child)
	if q.locks {
		local.TotalCost += c.Env.Settings.CPUTupleCost * local.PlanRows
	}
	local = f.limited(local)
	if !cheaperThan(best, local) {
		return nil, nil
	}
	scan, quals, err := c.plan(best)
	if err != nil {
		return nil, noteFdwError(cat, err)
	}
	if len(quals) > 0 {
		return nil, noteFdwError(cat, &PlanError{Code: "XX000", Message: "a foreign scan with a LIMIT leaves conditions to be checked"})
	}
	scan.limited = true
	stampPlanCost(scan, best)
	return q.over(in.rebuild(scan)), nil
}

func (q *foreignStage) over(n Node) *Project {
	cp := *q.proj
	cp.Child = n
	return &cp
}

func shiftColumns(e Expr, by int) (Expr, bool) {
	return cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if cr, ok := x.(*ColumnRef); ok {
			cp := *cr
			cp.Index += by
			return &cp
		}
		return x
	}})
}

// limited is the cost with a LIMIT that goopg applies.
func (f *FdwFinal) limited(pc PlanCost) PlanCost {
	if f.HasLimit {
		pc.PlanRows, pc.StartupCost, pc.TotalCost = f.AdjustLimit(pc.PlanRows, pc.StartupCost, pc.TotalCost)
	}
	return pc
}

// cheaperThan is add_path and set_cheapest for the path p after a local plan.
func cheaperThan(p *Path, local PlanCost) bool { return cheaperThanSorted(p, local, nil) }

// cheaperThanSorted is cheaperThan if the local plan has an order that p has not.
func cheaperThanSorted(p *Path, local PlanCost, order []PathKey) bool {
	rel := newRelOptInfo(1, p.Rows, 0)
	mine := *p
	mine.Pathkeys = nil // both have the order that is needed
	addPath(rel, &Path{Kind: PathPrebuilt, Rel: rel, Rows: local.PlanRows, Cost: Cost{Startup: local.StartupCost, Total: local.TotalCost}, Pathkeys: order}, "local")
	addPath(rel, &mine, "foreign")
	setCheapest(rel)
	return rel.CheapestTotal == &mine
}

// pushGrouped replaces a grouping, and ORDER BY and LIMIT if they can follow it
// to the server. It returns nil if the local plan stays.
func (q *foreignStage) pushGrouped(keys []SortKey, ordered bool, cat catalog.Catalog) (*Project, error) {
	var having []Expr
	groupedLocal := upperInputPathCost(q.agg)
	if q.having != nil {
		having = splitAnd(q.having.Predicate)
		groupedLocal = upperInputPathCost(q.having)
	}
	target := slices.Clone(q.proj.Targets)
	place := func(e Expr) int {
		if i := slices.IndexFunc(target, func(t Expr) bool { return exprEqual(t, e) }); i >= 0 {
			return i
		}
		target = append(target, e)
		return len(target) - 1
	}
	sortAt := make([]int, len(keys))
	for i, k := range keys {
		if q.sort != nil && len(q.sort.Keys) == len(keys) && q.sort.Keys[i].TargetRef > 0 {
			sortAt[i] = q.sort.Keys[i].TargetRef - 1 // a sublink has no equal
			continue
		}
		sortAt[i] = place(k.Expr)
	}
	c, err := groupForeign(q.agg, having, target, groupedLocal, cat)
	if c == nil || err != nil {
		return nil, err
	}
	f := q.final(keys, ordered)

	// The local plan first, then the foreign grouping with the rest done here,
	// then with the rest done there.
	local := upperInputPathCost(q.proj.Child)
	if q.limit != nil {
		local = f.limited(upperInputPathCost(q.limit.Child))
	}
	var order []PathKey // of local, which the server's rows have not
	if len(keys) == 0 {
		order = q.agg.sortedOn()
	}
	grouped := c.foreignPath()
	var best *Path
	if grouped != nil {
		pc := PlanCost{StartupCost: grouped.Cost.Startup, TotalCost: grouped.Cost.Total, PlanRows: grouped.Rows, PlanWidth: c.Rel.Width}
		if len(keys) > 0 {
			pc.StartupCost, pc.TotalCost = c.SortCost(pc.TotalCost, pc.PlanRows, pc.PlanWidth, f.LimitTuples())
		}
		pc = f.limited(pc)
		if p := (&Path{Kind: PathForeign, Rel: c.Rel, Rows: pc.PlanRows, Cost: Cost{Startup: pc.StartupCost, Total: pc.TotalCost}}); cheaperThanSorted(p, local, order) {
			best, local, order = grouped, pc, nil
		}
	}
	all := false
	if (f.Sort || f.HasLimit) && f.shippable() {
		r := c.Scan.Routine.(FdwUpperRoutine)
		p, err := r.GetForeignFinalPath(c, f)
		if err != nil {
			return nil, noteFdwError(cat, err)
		}
		if p != nil && cheaperThanSorted(p, local, order) {
			best, all = p, true
		} else if f.HasLimit && f.Sort {
			// The sort alone can still go.
			sorted := *f
			sorted.HasLimit = false
			if p, err = r.GetForeignFinalPath(c, &sorted); err != nil {
				return nil, noteFdwError(cat, err)
			}
			if p != nil {
				pc := f.limited(PlanCost{StartupCost: p.Cost.Startup, TotalCost: p.Cost.Total, PlanRows: p.Rows})
				if cheaperThan(&Path{Kind: PathForeign, Rel: c.Rel, Rows: pc.PlanRows, Cost: Cost{Startup: pc.StartupCost, Total: pc.TotalCost}}, local) {
					best, sortAt = p, nil
				}
			}
		}
	}
	if best == nil {
		return nil, nil
	}
	scan, quals, err := c.plan(best)
	if err != nil {
		return nil, noteFdwError(cat, err)
	}
	stampPlanCost(scan, best)
	var n Node = scan
	if len(quals) > 0 {
		n = &Filter{pos: scan.pos, Child: n, Predicate: combineAnd(quals), LeafLocal: true}
		stampPlanCost(n, best)
	}
	u := c.Upper
	if all {
		scan.limited = f.HasLimit
	} else {
		if len(sortAt) > 0 {
			x := &Sort{pos: q.proj.pos, Child: n, Keys: slices.Clone(keys)}
			for i, at := range sortAt {
				if x.Keys[i].TargetRef = -1; at < len(q.proj.Targets) {
					x.Keys[i].TargetRef = at + 1 // evaluated once, below the Sort
				}
				if x.Keys[i].Expr, err = u.target(at); err != nil {
					return nil, noteFdwError(cat, err)
				}
			}
			startup, total := c.SortCost(best.Cost.Total, best.Rows, c.Rel.Width, f.LimitTuples())
			stampPlanCost(x, &Path{Kind: PathSort, Rel: c.Rel, Rows: best.Rows, Cost: Cost{Startup: startup, Total: total}})
			n = x
		}
		if q.limit != nil {
			cp := *q.limit
			cp.Child = n
			n = &cp
		}
	}
	out := q.over(n)
	out.Targets = slices.Clone(out.Targets)
	for i := range out.Targets {
		if out.Targets[i], err = u.target(i); err != nil {
			return nil, noteFdwError(cat, err)
		}
	}
	return out, nil
}

// foreignPath is the wrapper's path if it is not worse than the local plan.
func (c *FdwRelContext) foreignPath() *Path {
	for _, p := range c.Rel.Pathlist {
		if p.Kind == PathForeign {
			return p
		}
	}
	return nil
}

// pushForeignGroupingBelow replaces a grouping somewhere below n by a scan with
// the same columns. order is the order that n needs of its input: the grouping
// can have it without a Sort. needs is what is read above n.
func pushForeignGroupingBelow(n Node, order []SortKey, needs *windowNeeds, cat catalog.Catalog) error {
	var child *Node
	switch x := n.(type) {
	case *Project:
		child, needs = &x.Child, windowNeedsOf(x, order)
	case *Limit:
		child = &x.Child
	case *Sort:
		child, order = &x.Child, nil
	case *IncrementalSort:
		child, order = &x.Child, x.Keys[:x.PresortedCount]
	case *Filter:
		child = &x.Child
	case *WindowAgg:
		needs.enter(x)
		child, order = &x.Child, nil
		for _, e := range x.PartitionBy {
			order = append(order, SortKey{Expr: e})
		}
		order = append(order, x.OrderBy...)
	case *ProjectSet:
		child = &x.Child
	default:
		return nil
	}
	agg, having, ok := groupingOf(*child)
	if x, isProject := n.(*Project); isProject {
		sorted, isSort := (*child).(*Sort)
		if isSort {
			if agg, having, ok = groupingOf(sorted.Child); ok {
				order = sorted.Keys
			}
		}
		if ok {
			if done, err := x.pushGroupingTarget(agg, having, sorted, order, cat); done || err != nil {
				return err
			}
		}
		ok = ok && !isSort
	}
	if !ok {
		if _, isProject := (*child).(*Project); isProject && len(order) > 0 {
			return nil // the keys are about its columns
		}
		return pushForeignGroupingBelow(*child, order, needs, cat)
	}
	local := upperInputPathCost(*child)
	p, c, err := foreignGrouping(agg, having, needs.input(agg), local, cat)
	if p == nil || err != nil {
		return err
	}
	best := c.foreignPath()
	sorted := *best
	if len(order) > 0 {
		sorted.Cost.Startup, sorted.Cost.Total = c.SortCost(best.Cost.Total, best.Rows, c.Rel.Width, -1)
	}
	if !cheaperThan(&sorted, local) {
		return nil
	}
	*child = p
	if len(order) > 0 {
		x := &Sort{pos: agg.pos, Child: p, Keys: order}
		stampPlanCost(x, &sorted)
		*child = x
	}
	return nil
}

// groupingOf is the grouping that n is, and its HAVING.
func groupingOf(n Node) (agg *Aggregate, having []Expr, ok bool) {
	if f, isFilter := n.(*Filter); isFilter {
		if agg, ok = f.Child.(*Aggregate); ok {
			having = splitAnd(f.Predicate)
		}
		return agg, having, ok
	}
	agg, ok = n.(*Aggregate)
	return agg, having, ok
}

// pushGroupingTarget replaces the grouping agg below p by a scan that returns
// what p computes: the grouping has the target of the select list and ORDER BY in
// PostgreSQL (make_sort_input_target). sorted is the Sort between them, which
// planSelect may take out again, or nil.
func (p *Project) pushGroupingTarget(agg *Aggregate, having []Expr, sorted *Sort, order []SortKey, cat catalog.Catalog) (bool, error) {
	target := slices.Clone(p.Targets)
	place := func(e Expr) int {
		if i := slices.IndexFunc(target, func(t Expr) bool { return exprEqual(t, e) }); i >= 0 {
			return i
		}
		target = append(target, e)
		return len(target) - 1
	}
	at := make([]int, len(order))
	for i, k := range order {
		if sorted != nil && k.TargetRef > 0 {
			at[i] = k.TargetRef - 1 // a sublink has no equal
			continue
		}
		at[i] = place(k.Expr)
	}
	local := upperInputPathCost(p.Child)
	n, above, c, err := foreignGroupingTarget(agg, having, target, local, cat)
	if n == nil || err != nil {
		return false, err
	}
	path := *c.foreignPath()
	var x *Sort
	if len(order) > 0 {
		path.Cost.Startup, path.Cost.Total = c.SortCost(path.Cost.Total, path.Rows, c.Rel.Width, -1)
		x = &Sort{pos: agg.pos}
		if sorted != nil {
			*x = *sorted
		}
		x.Child, x.Keys = n, slices.Clone(order)
		for i := range x.Keys {
			x.Keys[i].Expr, x.Keys[i].TargetRef = above[at[i]], -1
			if at[i] < len(p.Targets) {
				x.Keys[i].TargetRef = at[i] + 1 // evaluated once, below the Sort
			}
		}
		stampPlanCost(x, &path)
		n = x
	}
	if !cheaperThan(&path, local) {
		return false, nil
	}
	if sorted != nil {
		*sorted = *x
		n = sorted
	}
	p.Child, p.Targets = n, above[:len(p.Targets):len(p.Targets)]
	return true, nil
}

// foreignGrouping is a plan with the columns of agg in which the server does the
// grouping, and its relation. The server returns first what is in first. It is
// nil if the server cannot, or if the plan that costs local is better.
func foreignGrouping(agg *Aggregate, having, first []Expr, local PlanCost, cat catalog.Catalog) (Node, *FdwRelContext, error) {
	schema := agg.Output()
	read := agg.read
	if read == nil {
		for i := range schema {
			read = append(read, i)
		}
	}
	target := slices.Clip(first)
	at := make([]int, len(schema)) // -1: nothing reads the column
	for i := range at {
		at[i] = slices.IndexFunc(target, func(e Expr) bool { c, ok := e.(*ColumnRef); return ok && c.Index == i })
	}
	for _, i := range read {
		if at[i] < 0 {
			at[i] = len(target)
			col := schema[i]
			target = append(target, &ColumnRef{pos: agg.pos, Index: i, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx})
		}
	}
	n, above, c, err := foreignGroupingTarget(agg, having, target, local, cat)
	if n == nil || err != nil {
		return nil, nil, err
	}
	targets := make([]Expr, len(schema))
	for i, col := range schema {
		if at[i] < 0 {
			targets[i] = &NullConst{pos: agg.pos, Type: col.Type}
			continue
		}
		targets[i] = above[at[i]]
	}
	return &Project{pos: agg.pos, Child: n, Targets: targets, schema: schema}, c, nil
}

// windowNeeds is what the windows of a query level read of a grouping below
// them: the entries of the query's target list, over the input of the WindowAgg
// that was visited last. The entries from the index groups on are keys of windows,
// which follow those of GROUP BY.
type windowNeeds struct {
	list   []windowNeed
	keys   []Expr
	groups int
}

// windowNeed is one entry. If it has the result of a window function, reads are
// what is needed to compute it.
type windowNeed struct {
	reads []Expr
	above bool
}

func windowNeedsOf(p *Project, order []SortKey) *windowNeeds {
	w := &windowNeeds{}
	for _, t := range p.Targets {
		w.list = append(w.list, windowNeed{reads: []Expr{t}})
	}
	for _, k := range order {
		w.list = append(w.list, windowNeed{reads: []Expr{k.Expr}})
	}
	w.groups = len(w.list)
	return w
}

func (w *windowNeeds) enter(x *WindowAgg) {
	if w == nil {
		return
	}
	width := len(x.Child.Output())
	for i := range w.list {
		n := &w.list[i]
		for _, e := range slices.Clone(n.reads) {
			walkExprTree(e, func(sub Expr) {
				if c, ok := sub.(*ColumnRef); ok && c.Index >= width && c.Index-width < len(x.Funcs) {
					f := &x.Funcs[c.Index-width]
					n.above = true
					if n.reads = append(n.reads, f.Args...); f.Filter != nil {
						n.reads = append(n.reads, f.Filter)
					}
				}
			})
		}
	}
	keys := x.PartitionBy
	for i := len(x.OrderBy) - 1; i >= 0; i-- {
		keys = append([]Expr{x.OrderBy[i].Expr}, keys...)
	}
	for _, k := range keys {
		w.keys = append(w.keys, k)
		w.list = append(w.list, windowNeed{reads: []Expr{k}})
	}
}

// input is the order of make_window_input_target: the keys of windows and groups
// as the query's list has them, then the columns of the rest. nil if there are no
// windows.
func (w *windowNeeds) input(agg *Aggregate) []Expr {
	if w == nil || len(w.keys) == 0 {
		return nil
	}
	column := func(i int) Expr {
		c := agg.schema[i]
		return &ColumnRef{pos: agg.pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	list := slices.Clone(w.list[:w.groups])
	for i := range agg.GroupExprs {
		list = append(list, windowNeed{reads: []Expr{column(i)}})
	}
	list = append(list, w.list[w.groups:]...)
	var out []Expr
	add := func(e Expr) {
		if !slices.ContainsFunc(out, func(o Expr) bool { return exprEqual(o, e) }) {
			out = append(out, e)
		}
	}
	isKey := func(n windowNeed) bool {
		if n.above {
			return false
		}
		if c, ok := n.reads[0].(*ColumnRef); ok && c.Index < len(agg.GroupExprs) {
			return true
		}
		return slices.ContainsFunc(w.keys, func(k Expr) bool { return exprEqual(k, n.reads[0]) })
	}
	for _, n := range list {
		if isKey(n) {
			add(n.reads[0])
		}
	}
	for _, n := range list {
		if isKey(n) {
			continue
		}
		for _, e := range n.reads {
			walkExprTree(e, func(x Expr) {
				if c, ok := x.(*ColumnRef); ok && c.Index < len(agg.schema) {
					add(column(c.Index))
				}
			})
		}
	}
	return out
}

// foreignGroupingTarget is the scan of foreignGrouping and target in its
// columns.
func foreignGroupingTarget(agg *Aggregate, having, target []Expr, local PlanCost, cat catalog.Catalog) (Node, []Expr, *FdwRelContext, error) {
	c, err := groupForeign(agg, having, target, local, cat)
	if c == nil || err != nil {
		return nil, nil, nil, err
	}
	best := c.foreignPath()
	if best == nil {
		return nil, nil, nil, nil
	}
	scan, quals, err := c.plan(best)
	if err != nil {
		return nil, nil, nil, noteFdwError(cat, err)
	}
	stampPlanCost(scan, best)
	var out Node = scan
	if len(quals) > 0 {
		out = &Filter{pos: scan.pos, Child: out, Predicate: combineAnd(quals), LeafLocal: true}
		stampPlanCost(out, best)
	}
	above := make([]Expr, len(target))
	for i := range target {
		if above[i], err = c.Upper.target(i); err != nil {
			return nil, nil, nil, noteFdwError(cat, err)
		}
	}
	return out, above, c, nil
}

// UpperColumn is column i of those that FdwUpper.Target reads.
func (c *FdwRelContext) UpperColumn(i int) Expr {
	agg := c.Scan.grouping
	if i >= len(agg.schema) {
		pinned := c.Upper.Pinned[i-len(agg.GroupExprs)-len(agg.Aggs)]
		if !readsRow(pinned) {
			return pinned
		}
		return &ColumnRef{pos: agg.pos, Index: i, Name: exprName(pinned), Type: exprType(pinned)}
	}
	col := agg.schema[i]
	return &ColumnRef{pos: agg.pos, Index: i, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}
}

func exprName(e Expr) string {
	if cr, ok := e.(*ColumnRef); ok {
		return cr.Name
	}
	return "?column?"
}

// foreignScanIsAll reports a query that one foreign scan answers. It has locked
// the rows too, so that no LockRows is needed. As in PostgreSQL that is up to a
// wrapper that plans the final step. The local join is no longer needed then.
func foreignScanIsAll(n Node) bool {
	for {
		switch x := n.(type) {
		case *ForeignScan:
			_, ok := x.Routine.(FdwUpperRoutine)
			if ok = ok && x.Planned; ok {
				x.localJoin, x.localCols = nil, nil
			}
			return ok
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		default:
			return false
		}
	}
}

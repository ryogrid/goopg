package postgresfdw

import (
	"slices"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/rexpr"
)

// Port of the parts of postgres_fdw.c that push grouping, the last sort and
// LIMIT down.

// GetForeignGroupingPaths is add_foreign_grouping_paths.
func (Routine) GetForeignGroupingPaths(c *optimizer.FdwRelContext) error {
	p := foreignGroupingOK(c)
	if p == nil {
		return nil
	}
	c.Private = p
	p.localCondsSel = 1
	if len(p.localConds) > 0 {
		p.localCondsSel = c.Selectivity(p.localConds)
	}
	var err error
	if p.rows, p.width, p.startup, p.total, err = p.estimatePathCostSize(c, nil, pathExtra{}); err != nil {
		return err
	}
	c.Rel.Rows, c.Rel.Width = p.rows, p.width
	c.AddPath(c.NewPath(p.rows, p.startup, p.total, nil, &pathPrivate{}))
	return nil
}

// foreignGroupingOK is foreign_grouping_ok; nil means no.
func foreignGroupingOK(c *optimizer.FdwRelContext) *relPrivate {
	u := c.Upper
	in, _ := u.Input.Private.(*relPrivate)
	// Local conditions have to be applied before the grouping.
	if in == nil || len(in.localConds) > 0 {
		return nil
	}
	p := &relPrivate{scanSettings: in.scanSettings, ctx: in.ctx, cat: in.cat, userID: in.userID, conn: in.conn,
		relStartup: -1, relTotal: -1, retrievedRows: -1,
		relName: &relName{aggregate: in.relName}}
	r := &RelInfo{Kind: UpperRel, Server: in.rel.Server, Outer: in.rel}
	p.rel = r

	// What the query computes from the groups refers to these.
	scope := *in.scope
	var columns []rexpr.Node
	key := func(e optimizer.Expr) bool {
		n, reason := scope.Resolve(e)
		if reason != "" || !IsForeignExpr(p.cat, r, n) || IsForeignParam(r, n) {
			return false
		}
		columns = append(columns, n)
		return true
	}
	for _, e := range u.GroupBy {
		if !key(e) {
			return nil
		}
	}
	for _, a := range u.Aggs {
		n, reason := scope.ResolveAggregate(a)
		if reason != "" || !IsForeignExpr(p.cat, r, n) {
			return nil
		}
		columns = append(columns, n)
	}
	for _, e := range u.Pinned {
		if !key(e) {
			return nil
		}
	}
	scope.Computed = columns
	p.scope = &scope
	isKey := func(i int) bool { return i < len(u.GroupBy) || i >= len(u.GroupBy)+len(u.Aggs) }

	u.ColumnAt = make([]int, len(columns))
	for i := range u.ColumnAt {
		u.ColumnAt[i] = -1
	}
	// add puts n on the target list, if it is not there or an item of GROUP BY.
	add := func(n rexpr.Node, e optimizer.Expr, item bool) int {
		if !item {
			if at := p.tlistAt(n); at >= 0 {
				return at
			}
		}
		out := optimizer.FdwUpperColumn{Name: "?column?", Type: optimizer.ExprType(e), Expr: e}
		if cr, ok := e.(*optimizer.ColumnRef); ok {
			out.Name = cr.Name
		}
		if _, ok := n.(*rexpr.Const); ok && out.Type.Name == optimizer.UnknownTypeName && n.Type() == textOID {
			out.Type.Name = "text"
		}
		if v, ok := n.(*rexpr.Var); ok {
			if out.Rel, out.Col = tableColumn(u.Input, v); out.Rel == nil {
				return -1
			}
			out.Type = out.Rel.Table.Columns[out.Col].Type
		} else if scope.TypeOID(out.Type) != n.Type() {
			// goopg would read the value as another type. For some aggregates
			// (bool_and, percentile_cont) it only declares another one.
			if _, ok := n.(*rexpr.Aggref); !ok || n.Type() >= parsefunc.FirstGenbkiObjectID {
				return -1
			}
			out.Type = p.paramType(e, n.Type())
		}
		r.GroupedTlist = append(r.GroupedTlist, rexpr.TargetEntry{Expr: n})
		u.Out = append(u.Out, out)
		return len(u.Out) - 1
	}
	// parts adds what of n has to come from the server if goopg computes n.
	parts := func(e optimizer.Expr) bool {
		used := make([]bool, len(columns))
		optimizer.AddColumns([]optimizer.Expr{e}, used)
		for i := range used {
			if used[i] && !isKey(i) {
				if add(columns[i], c.UpperColumn(i), false) < 0 {
					return false
				}
			}
		}
		return true
	}
	u.TargetAt = make([]int, len(u.Target))
	for i, e := range u.Target {
		u.TargetAt[i] = -1
		n, reason := scope.Resolve(e)
		if reason == "" && IsForeignExpr(p.cat, r, n) && !IsForeignParam(r, n) {
			u.TargetAt[i] = add(n, e, slices.ContainsFunc(u.Clause, func(g optimizer.FdwGroupItem) bool { return g.Target == i }))
		}
		if u.TargetAt[i] < 0 && !parts(e) {
			return nil
		}
	}
	for _, e := range u.Having {
		nodes, reason := scope.ResolveQual(e)
		if reason == "" && !slices.ContainsFunc(nodes, func(n rexpr.Node) bool { return !IsForeignExpr(p.cat, r, n) }) {
			r.RemoteConds = append(r.RemoteConds, nodes...)
			p.remoteHaving = append(p.remoteHaving, e)
			continue
		}
		p.localConds = append(p.localConds, e)
		if !parts(e) {
			return nil
		}
	}
	// All keys are sent, whether the query shows them or not.
	for i, g := range u.Clause {
		n, at := columns[g.Column], -1
		if g.Target >= 0 {
			at = u.TargetAt[g.Target]
		}
		if at < 0 {
			at = add(n, c.UpperColumn(g.Column), false)
		}
		if at < 0 {
			return nil
		}
		t := &r.GroupedTlist[at]
		if t.Ref == 0 {
			t.Ref = i + 1
			eq := uint32(0)
			if _, op, _, ok := p.cat.SortOperators(n.Type()); ok {
				eq = op
			}
			r.GroupClause = append(r.GroupClause, rexpr.SortGroupClause{Ref: t.Ref, EqOp: eq})
		}
	}
	for i, n := range columns {
		u.ColumnAt[i] = p.tlistAt(n)
	}
	return p
}

// tableColumn is the column of a table of c that v names.
func tableColumn(c *optimizer.FdwRelContext, v *rexpr.Var) (*optimizer.ForeignScan, int) {
	for _, b := range c.BaseContexts() {
		if b.Scan.RTIndex != v.RTIndex {
			continue
		}
		for i, col := range b.Scan.Table.Columns {
			if col.Ordinal == v.AttNo-1 && !col.Dropped {
				return b.Scan, i
			}
		}
	}
	return nil, 0
}

// GetForeignFinalPath is add_foreign_ordered_paths and add_foreign_final_paths.
func (Routine) GetForeignFinalPath(c *optimizer.FdwRelContext, f *optimizer.FdwFinal) (*optimizer.Path, error) {
	p := c.Private.(*relPrivate)
	x := pathExtra{finalSort: f.Sort && (f.HasLimit || p.rel.Kind == UpperRel)}
	if f.Sort {
		var ok bool
		if p.rel.Kind == UpperRel {
			x.sortKeys, ok = p.groupedSortKeys(f.SortKeys)
		} else {
			x.sortKeys, ok = p.remoteSortKeys(c, f.SortKeys)
		}
		if !ok {
			return nil, nil
		}
	}
	if f.HasLimit {
		// Local conditions have to be applied before the LIMIT.
		if len(p.localConds) > 0 {
			return nil, nil
		}
		x.limit = f
		for _, l := range []struct {
			e optimizer.Expr
			n *rexpr.Node
		}{{f.Limit, &x.limitCount}, {f.Offset, &x.limitOffset}} {
			if l.e == nil {
				continue
			}
			n, reason := p.scope.ResolveLimit(l.e)
			if reason != "" || !IsForeignExpr(p.cat, p.rel, n) {
				return nil, nil
			}
			*l.n = n
		}
	}
	rows, _, startup, total, err := p.estimatePathCostSize(c, nil, x)
	if err != nil {
		return nil, err
	}
	return c.NewPath(rows, startup, total, nil, &pathPrivate{pathExtra: x}), nil
}

// groupedSortKeys translates ORDER BY above a grouping. Each key has to be among
// what the server computes.
func (p *relPrivate) groupedSortKeys(keys []optimizer.PathKey) ([]SortKey, bool) {
	var out []SortKey
	for _, k := range keys {
		n, reason := p.scope.Resolve(k.Expr)
		if reason != "" || containVolatileFunctions(p.cat, n) {
			return nil, false
		}
		if _, isConst := n.(*rexpr.Const); isConst {
			continue
		}
		lt, _, gt, ok := p.cat.SortOperators(n.Type())
		if !ok || !IsForeignSortKey(p.cat, p.rel, n, btreeFamily) || p.tlistAt(n) < 0 {
			return nil, false
		}
		if slices.ContainsFunc(out, func(o SortKey) bool { return rexpr.Equal(o.Expr, n) }) {
			continue
		}
		key := SortKey{Expr: n, SortOp: lt, NullsFirst: k.NullsFirst}
		if !k.SortAsc {
			key.SortOp = gt
		}
		out = append(out, key)
	}
	return out, true
}

func (p *relPrivate) tlistAt(n rexpr.Node) int {
	return slices.IndexFunc(p.rel.GroupedTlist, func(t rexpr.TargetEntry) bool { return rexpr.Equal(t.Expr, n) })
}

// groupingCosts is the part of estimate_path_cost_size for upper relations
// without remote estimates.
func (p *relPrivate) groupingCosts(c *optimizer.FdwRelContext, ps *optimizer.PlannerSettings) {
	u := c.Upper
	in := u.Input.Private.(*relPrivate)
	inputRows, numGroups := in.rows, clampRowEst(u.Rows)
	p.retrievedRows = numGroups
	rows := numGroups
	if len(u.Having) > 0 {
		if len(p.remoteHaving) > 0 {
			p.retrievedRows = clampRowEst(numGroups * c.Selectivity(p.remoteHaving))
		}
		rows = clampRowEst(p.retrievedRows * p.localCondsSel)
	}
	c.Rel.Rows = rows
	p.relStartup = in.relStartup + (u.TransCost+ps.CPUOperatorCost*float64(u.NumGroupKeys()))*inputRows
	run := in.relTotal - in.relStartup + u.InputCost*inputRows
	run += (u.FinalCost + ps.CPUTupleCost) * numGroups
	_, remote := c.QualCost(p.remoteHaving)
	_, local := c.QualCost(p.localConds)
	run += remote*numGroups + local*p.retrievedRows + u.TargetCost*rows
	p.relTotal = p.relStartup + run
}

// sortedGroupingCost is adjust_foreign_grouping_path_cost. If the keys are not
// all from GROUP BY, the server needs a sort of its own.
func (p *relPrivate) sortedGroupingCost(c *optimizer.FdwRelContext, x pathExtra, startup, total, retrieved float64, width int) (float64, float64) {
	grouped := true
	for _, g := range p.rel.GroupClause {
		lt, _, _, ok := p.cat.SortOperators(sortGroupTarget(g.Ref, p.rel.GroupedTlist).Expr.Type())
		grouped = grouped && ok && lt != 0
	}
	for _, k := range x.sortKeys {
		at := p.tlistAt(k.Expr)
		grouped = grouped && at >= 0 && p.rel.GroupedTlist[at].Ref != 0
	}
	if !grouped {
		limit := -1.0
		if x.limit != nil {
			limit = x.limit.LimitTuples()
		}
		return c.SortCost(total, retrieved, width, limit)
	}
	const multiplier = 1 + (defaultFdwSortMultiplier-1)*0.25
	return startup * multiplier, total * multiplier
}

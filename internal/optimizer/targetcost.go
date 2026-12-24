package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// targetCost is PathTarget.cost, in units of cpu_operator_cost: what a node
// pays, once and for each row, to compute the expressions it returns.
type targetCost struct{ startup, perTuple float64 }

// asResult adds what a Result costs that is there for the target alone
// (create_projection_path).
func (t targetCost) asResult(cp costParams) targetCost {
	t.perTuple += cp.cpuTupleCost / cp.cpuOperatorCost
	return t
}

func (t *targetCost) add(e Expr) {
	s, p := targetExprOps(e)
	t.startup += s
	t.perTuple += p
}

// over returns c with the target computed for rows rows.
func (t targetCost) over(cp costParams, c Cost, rows float64) Cost {
	s := t.startup * cp.cpuOperatorCost
	c.Startup += s
	c.Total += s + t.perTuple*cp.cpuOperatorCost*rows
	return c
}

// scanJoinTarget is the cost of the scan/join target (grouping_planner,
// planner.c), known before the search as the target is there. Vars are free, so
// only the expressions that the scan or the topmost join computes count: the
// group keys (make_group_input_target), the keys of the windows
// (make_window_input_target), or the select list and the sort keys, less what is
// computed above the Sort (make_sort_input_target).
func (ctx *resolveContext) scanJoinTarget(s *parser.SelectStmt, cat catalog.Catalog) (t targetCost) {
	if st := planStateOf(cat); st != nil && st.change != nil && st.change.stmt == s {
		// Only the SET list is computed here. RETURNING is computed by the change, and
		// from the new row, so nothing resolved here may stand for it.
		set := *s
		set.Targets = s.Targets[:len(st.change.set)]
		t = ctx.selectListTarget(&set, cat)
		ctx.resolved = nil
		return t
	}
	var keys []parser.Expr
	add := func(e parser.Expr) {
		e = resolveOrderBySubstitution(e, s.Targets)
		if slices.ContainsFunc(keys, func(k parser.Expr) bool { return parserExprsSame(k, e) }) {
			return
		}
		keys = append(keys, e)
	}
	windows := needsWindowStage(s)
	if grouped := needsAggregateStage(s, ctx, cat); !grouped && !windows {
		return ctx.selectListTarget(s, cat)
	} else if grouped {
		for _, g := range s.GroupBy {
			add(g)
		}
	} else if calls, err := collectWindowCalls(s); err == nil {
		for _, c := range calls {
			for _, p := range c.Over.PartitionBy {
				add(p)
			}
			for _, o := range c.Over.OrderBy {
				add(o.Expr)
			}
		}
	}
	for _, e := range keys {
		// The stage above plans the sublink again.
		if !hasParserSublink(e) {
			if r, err := resolveExpr(e, ctx); err == nil {
				t.add(r)
			}
		}
	}
	return t
}

// selectListTarget is scanJoinTarget of a query without a grouping and without
// windows. What it resolves is kept for the select list (ctx.resolved): a sublink
// is planned once.
func (ctx *resolveContext) selectListTarget(s *parser.SelectStmt, cat catalog.Catalog) targetCost {
	entries := make([]Expr, 0, len(s.Targets)+len(s.OrderBy))
	for _, t := range s.Targets {
		var e Expr
		switch t.Expr.(type) {
		case *parser.StarExpr, *parser.IndirectionStar:
		default:
			if r, err := resolveExpr(t.Expr, ctx); err == nil {
				e = r
				if hasParserSublink(t.Expr) {
					if ctx.resolved == nil {
						ctx.resolved = map[parser.Expr]Expr{}
					}
					ctx.resolved[t.Expr] = e
				}
			}
		}
		entries = append(entries, e)
	}
	for _, o := range s.OrderBy {
		e := resolveOrderBySubstitution(o.Expr, s.Targets)
		if hasParserSublink(e) || targetNumber(e, s.Targets) >= 0 {
			continue
		}
		if r, err := resolveExpr(e, ctx); err == nil {
			entries = append(entries, r)
		}
	}
	now, late := sortInputTarget(s, entries, ctx.tupleFraction > 0, cat, targetExprOps)
	ctx.lateTarget = late
	return now
}

// sortInputTarget divides the cost of the select list, and of the sort keys that
// entries has after it, as make_sort_input_target (planner.c) does the list: with
// ORDER BY volatile columns wait for the sorted rows, and expensive ones if not
// all rows are wanted or others wait anyway. A set-returning function belongs to
// the ProjectSet.
func sortInputTarget(s *parser.SelectStmt, entries []Expr, limited bool, cat catalog.Catalog, ops func(Expr) (float64, float64)) (now, late targetCost) {
	w := &targetPlacer{cat: cat}
	var expensive targetCost
	add := func(t *targetCost, e Expr) {
		s, p := ops(e)
		t.startup += s
		t.perTuple += p
	}
	wait := false
	for i, e := range entries {
		if e == nil || plainTarget(e) && !planColumn(e) {
			continue
		}
		if holdsSet(e, cat) {
			wait = true
			continue
		}
		sorted := len(s.OrderBy) == 0 || s.Distinct || i >= len(s.Targets) ||
			slices.ContainsFunc(s.OrderBy, func(o parser.SortBy) bool {
				return parserExprsSame(resolveOrderBySubstitution(o.Expr, s.Targets), s.Targets[i].Expr)
			})
		switch {
		case sorted:
			add(&now, e)
		case w.volatile(e):
			add(&late, e)
			wait = true
		case w.targetOps(e) > 10:
			add(&expensive, e)
			wait = wait || limited || s.Limit != nil
		default:
			add(&now, e)
		}
	}
	t := &now
	if wait {
		t = &late
	}
	t.startup += expensive.startup
	t.perTuple += expensive.perTuple
	return now, late
}

func planColumn(e Expr) bool {
	_, ok := e.(*ColumnRef)
	return ok
}

// aggOutputOps is targetExprOps above agg, where a column can be a group key,
// which PostgreSQL has as the expression that it is.
func aggOutputOps(agg *Aggregate) func(Expr) (float64, float64) {
	return func(e Expr) (startup, perTuple float64) {
		startup, perTuple = targetExprOps(e)
		if agg == nil {
			return startup, perTuple
		}
		visitColumnRefNodes(e, func(cr *ColumnRef) {
			if cr.Index >= 0 && cr.Index < len(agg.GroupExprs) {
				s, p := targetExprOps(agg.GroupExprs[cr.Index])
				startup += s
				perTuple += p
			}
		}, func() {})
		return startup, perTuple
	}
}

// windowKeysTarget is the cost of the keys of the windows over agg, which its
// target has (make_window_input_target).
func windowKeysTarget(windows []*WindowAgg, agg *Aggregate) (t targetCost) {
	ops := aggOutputOps(agg)
	var seen []Expr
	add := func(e Expr) {
		if slices.ContainsFunc(seen, func(o Expr) bool { return exprEqual(o, e) }) {
			return
		}
		seen = append(seen, e)
		s, p := ops(e)
		t.startup += s
		t.perTuple += p
	}
	for _, w := range windows {
		for _, e := range w.PartitionBy {
			add(e)
		}
		for _, k := range w.OrderBy {
			add(k.Expr)
		}
	}
	return t
}

// chargeUpperTarget charges the target t to the paths of an upper rel and to the
// node that was made of one of them.
func chargeUpperTarget(cp costParams, rel *RelOptInfo, n Node, t targetCost) {
	if t == (targetCost{}) {
		return
	}
	if rel != nil {
		for _, p := range rel.Pathlist {
			p.Cost = t.over(cp, p.Cost, p.Rows)
		}
	}
	chargeNodeTarget(cp, n, t)
}

func hasParserSublink(e parser.Expr) (found bool) {
	walkParserColumnRefs(reflect.ValueOf(e), func(*parser.ColumnRef) {}, func(e parser.Expr) bool {
		switch x := e.(type) {
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			found = true
		case *parser.InExpr:
			found = found || x.Subquery != nil
		}
		return found
	}, 0)
	return found
}

// applyScanJoinTarget is apply_scanjoin_target_to_paths (planner.c) for the
// costs: every path of the topmost rel computes the target, and one that puts
// partitions together has it computed by them. It comes before the paths over
// partial ones are made.
func (s *searchCtx) applyScanJoinTarget(rel *RelOptInfo) {
	if rel == nil || rel.targetApplied || s.queryTopRelids == 0 || rel.Relids != s.queryTopRelids {
		return
	}
	rel.targetApplied = true
	if s.target == (targetCost{}) {
		return
	}
	done := map[*Path]bool{}
	var apply func(p *Path)
	apply = func(p *Path) {
		if p == nil || done[p] {
			return
		}
		done[p] = true
		p.Cost = s.target.over(s.cp, p.Cost, p.Rows)
		leaf := p.node
		if p.Kind == PathPartitionwiseAppend && p.Rel != nil {
			leaf = p.Rel.baseLeaf
		}
		if so, _ := appendRelLeafNode(leaf); so != nil && !appendsPartitions(so) {
			// An Append does not project: a Result does it.
			p.Cost.Total += s.cp.cpuTupleCost * p.Rows
			return
		}
		if p.Kind == PathPrebuilt {
			s.applyMemberTargets(p.node)
		}
		if p.Kind == PathPartitionwiseAppend {
			for _, c := range p.Children {
				apply(c)
			}
		}
	}
	for _, p := range rel.Pathlist {
		apply(p)
	}
	for _, p := range rel.PartialPathlist {
		apply(p)
	}
}

// appendsPartitions says that so puts the partitions of a table together, not
// the children of one or the arms of a UNION ALL.
func appendsPartitions(so *SetOp) bool {
	members := unionAllMembers(so)
	return len(members) > 0 && slices.ContainsFunc(members, func(m Node) bool {
		t := memberTable(m)
		return t != nil && t.PartitionParentOID != 0
	})
}

// applyMemberTargets charges the target to the scans that appendRelSeqScanCost
// has priced.
func (s *searchCtx) applyMemberTargets(leaf Node) {
	so, filter := appendRelLeafNode(leaf)
	if so == nil || filter != nil || !setOpExpandsTableHierarchy(so) {
		return
	}
	for _, m := range unionAllMembers(so) {
		if scan, ok := leafBaseScan(memberScanRoot(m)).(*SeqScan); ok && scan.CostSet && memberLocalFilter(m) == nil {
			chargeNodeTarget(s.cp, scan, s.target)
		}
	}
}

// chargeScanJoinTarget charges the target to a FROM that the search has not
// planned.
func (ctx *resolveContext) chargeScanJoinTarget(n Node) {
	if s, ok := n.(*SubqueryScan); ok && s.ownTarget == (targetCost{}) {
		// The rel that searchedRelOf finds is one of the subquery.
		s.trivial = s.trivial || trivialSubqueryTarget(s, s.Alias, ctx.selectColumns, ctx.neededCols)
		s.ownTarget = ctx.target
		return
	}
	if rel := searchedRelOf(n); ctx.target != (targetCost{}) && (rel == nil || !rel.targetApplied) {
		chargeNodeTarget(ctx.settings.costParams(), n, ctx.target)
	}
}

func chargeNodeTarget(cp costParams, n Node, t targetCost) {
	c, ok := n.(PlanCostCarrier)
	for !ok {
		kids := boundaryWalkChildren(n)
		if len(kids) != 1 {
			return
		}
		n = kids[0]
		c, ok = n.(PlanCostCarrier)
	}
	pc, set := c.PlanCostInfo()
	if !set {
		pc = DeriveLegacyDisplayCost(n, EstimateRows(n))
	}
	total := t.over(cp, Cost{Startup: pc.StartupCost, Total: pc.TotalCost}, pc.PlanRows)
	pc.StartupCost, pc.TotalCost = total.Startup, total.Total
	n.(planCostSetter).setPlanCost(pc)
}

// selectListColumns are the columns that the select list reads, in its order, as
// they are written. The name of a star is "*".
func selectListColumns(s *parser.SelectStmt) (cols []*parser.ColumnRef) {
	for _, t := range s.Targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			cols = append(cols, &parser.ColumnRef{Table: star.Table, Column: "*"})
			continue
		}
		collectParserColumns(t.Expr, func(cr *parser.ColumnRef) { cols = append(cols, cr) })
	}
	return cols
}

// trivialSubqueryTarget is the trivial_pathtarget of set_subquery_pathlist: the
// query reads all columns of the subquery in their order, those of the select
// list first.
func trivialSubqueryTarget(leaf Node, alias string, cols []*parser.ColumnRef, needed map[string]bool) bool {
	scan, ok := leaf.(*SubqueryScan)
	if !ok || scan.resjunk || scan.appendRel != nil {
		return false
	}
	out := scan.Output()
	next := 0
	for _, c := range cols {
		if c.Table != "" && !strings.EqualFold(c.Table, alias) {
			continue
		}
		if c.Column == "*" {
			if next != 0 && next != len(out) {
				return false
			}
			next = len(out)
			continue
		}
		i := slices.IndexFunc(out, func(o SchemaColumn) bool { return strings.EqualFold(o.Name, c.Column) })
		if i > next {
			return false
		}
		if i == next {
			next++
		}
	}
	// The conditions read the rest.
	return next == len(out) || next == len(out)-1 && neededColumnNamedFor(needed, alias, out[next].Name)
}

// distinctTarget is the target that create_agg_path charges for the groups of a
// SELECT DISTINCT: its input's, once more.
func distinctTarget(child Node) (t targetCost) {
	if p, ok := child.(*Project); ok {
		for _, e := range p.Targets {
			t.add(e)
		}
	}
	return t
}

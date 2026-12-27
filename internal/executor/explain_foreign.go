package executor

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// EXPLAIN of groupings that a foreign server computes. The scan's columns have
// no name of their own: PostgreSQL prints the expressions of fdw_scan_tlist.

// foreignGroupingBelow is the foreign grouping that n passes the rows of on.
func foreignGroupingBelow(n optimizer.Node) *optimizer.ForeignScan {
	for {
		switch x := n.(type) {
		case *optimizer.ForeignScan:
			if u, _ := x.Grouping(); u != nil {
				return x
			}
			return nil
		case *optimizer.Sort:
			n = x.Child
		case *optimizer.IncrementalSort:
			n = x.Child
		case *optimizer.Limit:
			n = x.Child
		case *optimizer.Filter:
			n = x.Child
		default:
			return nil
		}
	}
}

// foreignGroupingOutput is the Output line of a foreign grouping, or of a node
// that passes its rows on.
func foreignGroupingOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	fs := foreignGroupingBelow(n)
	if fs == nil {
		return nil, false
	}
	u, agg := fs.Grouping()
	out := make([]string, len(u.Target))
	for i, t := range u.Target {
		whole := u.TargetAt[i] >= 0
		e, ok := groupedExpr(t, agg, reg, qualify, !whole)
		if !ok {
			return nil, false
		}
		out[i] = formatExprQual(e, reg, qualify)
		if whole {
			switch e.(type) {
			case *optimizer.ColumnRef, *optimizer.IntegerConst, *optimizer.NumericConst, *optimizer.StringConst, *optimizer.BooleanConst, *optimizer.NullConst:
			default:
				out[i] = "(" + out[i] + ")"
			}
		}
	}
	return out, true
}

// foreignGroupingExpr is an expression above a foreign grouping in terms of the
// tables. PostgreSQL has parentheses around a computed column in it.
func foreignGroupingExpr(e optimizer.Expr, child optimizer.Node, reg *subPlanReg, qualify bool) (optimizer.Expr, bool) {
	fs := foreignGroupingBelow(child)
	if fs == nil || e == nil {
		return nil, false
	}
	u, agg := fs.Grouping()
	_, single := e.(*optimizer.ColumnRef)
	nested := !single
	return optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.Index < 0 || c.Index >= len(u.Out) {
			return c
		}
		if out, ok := groupedExpr(u.Out[c.Index].Expr, agg, reg, qualify, nested); ok {
			return out
		}
		return c
	})
}

// groupedExpr puts the keys and the aggregates of agg in the place of its output
// columns, those that are computed in parentheses if nested.
func groupedExpr(e optimizer.Expr, agg *optimizer.Aggregate, reg *subPlanReg, qualify, nested bool) (optimizer.Expr, bool) {
	return optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		if out, hit := aggOutputKeyExpr(c, agg, reg, qualify); hit {
			if _, isCol := out.(*optimizer.ColumnRef); nested && !isCol {
				named := *c
				if reg.boundaryKeyName == nil {
					reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
				}
				reg.boundaryKeyName[&named] = "(" + formatExprQual(out, reg, qualify) + ")"
				return &named
			}
			return out
		}
		return c
	})
}

// lockedOutput is the Output line of a node in a plan that LockRows computes
// again. The rows in goopg have all columns of the tables and the marks of the
// rows; optimizer.NodeOutputs knows which of them PostgreSQL would have.
func lockedOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	nm := reg.names()
	if nm == nil {
		return nil, false
	}
	// A Limit passes the rows of LockRows on.
	if lim, ok := n.(*optimizer.Limit); ok {
		if lr, ok := lim.Child.(*optimizer.LockRows); ok {
			n = lr
		}
	}
	for at := n; at != nil; at = nm.parent[nodePtr(at)] {
		if t := treeOf(at); t != nil && at != n {
			if !t.Recheck {
				return nil, false
			}
			return lockRowsOutput(t.Locked(planChildren(at)[0]), n, reg, qualify)
		}
		if lr, ok := at.(*optimizer.LockRows); ok {
			if !lr.Recheck {
				return nil, false
			}
			return lockRowsOutput(lr, n, reg, qualify)
		}
		if fs, ok := at.(*optimizer.ForeignScan); ok && at != n {
			if local, _ := fs.LocalJoin(); local != nil {
				return relOutputNames(fs.LocalJoinOutputs()[n], nm), true
			}
		}
	}
	return nil, false
}

// treeResultOutput is the target list of the Result that PostgreSQL has above
// child, the plan of the UPDATE or DELETE n of an inheritance tree.
func treeResultOutput(n, child optimizer.Node, reg *subPlanReg) ([]string, bool) {
	t := treeOf(n)
	if t == nil || reg.names() == nil {
		return nil, false
	}
	proj, first := t.Result(child)
	if proj == nil {
		return nil, false
	}
	if so, ok := optimizer.PrintedNode(proj).(*optimizer.SetOp); ok {
		reg.noteAppendResult(so)
	}
	if _, ok := reg.targetList(proj, true); ok {
		return reg.listText(reg.targets[proj], first, true), true
	}
	if !t.Recheck {
		return nil, false
	}
	return lockRowsOutput(t.Locked(child), first, reg, true)
}

// treeReturningOutput is the RETURNING list of n, whose target has members: they
// are shown as columns of the first one.
func treeReturningOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	t := treeOf(n)
	if t == nil || len(t.List) == 0 || reg.names() == nil {
		return nil, false
	}
	var list []optimizer.Expr
	switch x := n.(type) {
	case *optimizer.Update:
		list = x.Returning
	case *optimizer.Delete:
		list = x.Returning
	case *optimizer.Merge:
		list = x.Returning
	}
	rel := explainIdent(treeMemberName(t.List[0], reg.names()))
	defer func(old string) { reg.target = old }(reg.target)
	reg.target = rel
	width := len(t.Root().Columns)
	out := make([]string, len(list))
	for i, e := range list {
		named, ok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
			if c.Index >= width && c.Index != t.TableoidColumn {
				return c
			}
			cp := *c
			if reg.boundaryKeyName == nil {
				reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
			}
			name := explainIdent(c.Name)
			if qualify {
				name = rel + "." + name
			}
			reg.boundaryKeyName[&cp] = name
			return &cp
		})
		if !ok {
			named = e
		}
		out[i] = formatExprQual(named, reg, qualify)
	}
	return out, true
}

func lockRowsOutput(lr *optimizer.LockRows, n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	// The nodes above first pass its rows on.
	passing := map[optimizer.Node]bool{lr: true}
	var proj *optimizer.Project
	var keys []optimizer.TargetExpr
	first := lr.Child
	for below := true; below; {
		switch x := first.(type) {
		case *optimizer.Project:
			if proj == nil {
				proj = x
			} else if !x.Placed() && !onlyColumns(x.Targets) {
				return nil, false
			}
			first = x.Child
		case *optimizer.Filter:
			first = x.Child
		case *optimizer.Sort:
			if proj != nil {
				for _, k := range x.Keys {
					keys = append(keys, optimizer.TargetExpr{Expr: k.Expr, Over: optimizer.UnplacedInput(x.Child)})
				}
			}
			passing[x] = true
			first = x.Child
		case *optimizer.IncrementalSort:
			if proj != nil {
				for _, k := range x.Keys {
					keys = append(keys, optimizer.TargetExpr{Expr: k.Expr, Over: optimizer.UnplacedInput(x.Child)})
				}
			}
			passing[x] = true
			first = x.Child
		case *optimizer.Limit:
			passing[x] = true
			first = x.Child
		case *optimizer.Materialize:
			passing[x] = true
			first = x.Child
		default:
			below = false
		}
	}
	if proj == nil {
		return nil, false
	}
	// The sublinks print below the node that computes them.
	defer reg.enter(first)()
	queued := len(reg.pending)
	defer func() {
		if n != first && len(reg.pending) > queued {
			reg.passed = append(reg.passed, reg.pending[queued:]...)
			reg.pending = reg.pending[:queued]
		} else if n == first {
			reg.pending = append(reg.pending, reg.passed...)
			reg.passed = nil
		}
	}()
	targets := lr.PlanTargets(proj, sortKeysNotIn(proj, keys, reg, qualify))
	leaves := optimizer.RecheckLeaves(first)
	atScan := n == first && len(leaves) == 1 && leaves[0] == first
	if n != first && !passing[n] {
		if own, ok := lr.MemberTargets(first, n, targets); ok {
			targets, atScan = own, true
		} else {
			out, ok := lr.NodeOutputs(first, targets)[n]
			leaves := optimizer.RecheckLeaves(n)
			return lockedOutputNames(lr, out, reg.names(), len(leaves) == 1 && leaves[0] == n), ok
		}
	}
	var text []string
	for _, t := range targets {
		if t.Mark != nil {
			m := lockedOutputNames(lr, []optimizer.RelOutput{*t.Mark}, reg.names(), atScan)[0]
			if !qualify && t.Mark.Column != "*" {
				_, m, _ = strings.Cut(m, ".")
			}
			text = append(text, m)
			continue
		}
		s := originText(t, reg, qualify)
		if passing[n] {
			switch t.Expr.(type) {
			case *optimizer.ColumnRef, *optimizer.IntegerConst, *optimizer.NumericConst, *optimizer.StringConst, *optimizer.BooleanConst, *optimizer.NullConst:
			default:
				s = "(" + s + ")"
			}
		}
		text = append(text, s)
	}
	return text, true
}

// sortKeysNotIn leaves out the keys that the select list has.
func sortKeysNotIn(proj *optimizer.Project, keys []optimizer.TargetExpr, reg *subPlanReg, qualify bool) []optimizer.TargetExpr {
	if len(keys) == 0 {
		return nil
	}
	var text []string
	for i, c := range proj.Output() {
		if !c.Resjunk {
			var e optimizer.TargetExpr
			e.Expr, e.Over = optimizer.PlacedTarget(proj, i)
			text = append(text, originText(e, reg, qualify))
		}
	}
	var out []optimizer.TargetExpr
	for _, k := range keys {
		if s := originText(k, reg, qualify); !slices.Contains(text, s) {
			out, text = append(out, k), append(text, s)
		}
	}
	return out
}

// lockedOutputNames is relOutputNames for the plan of lr.
func lockedOutputNames(lr *optimizer.LockRows, list []optimizer.RelOutput, nm *explainNames, atScan bool) []string {
	out := relOutputNames(list, nm)
	for i, c := range list {
		if rel, ok := strings.CutSuffix(out[i], ".*"); ok && c.Column == "*" {
			out[i] = lr.RowText(c, rel, atScan)
		}
	}
	return out
}

// onlyColumns also allows the NULLs that stand for the inner side of a semi join.
func onlyColumns(list []optimizer.Expr) bool {
	return !slices.ContainsFunc(list, func(e optimizer.Expr) bool {
		switch e.(type) {
		case *optimizer.ColumnRef, *optimizer.NullConst:
			return false
		}
		return true
	})
}

func relOutputNames(list []optimizer.RelOutput, nm *explainNames) []string {
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.Column
		rel := nm.bySource[c.RTID]
		if c.Rel != nil {
			rel = nm.nodeLabels[nodePtr(c.Rel)]
			if rel == "" {
				switch x := c.Rel.(type) {
				case *optimizer.Values:
					rel = "*VALUES*"
				case *optimizer.SubqueryScan:
					rel = x.Alias
				default:
					rel, _ = explainRelBaseName(x)
				}
			}
			if rel != "" {
				rel = pgQuoteIdent(rel)
			}
		}
		if rel != "" {
			out[i] = rel + "." + c.Column
		}
	}
	return out
}

// collectLocalJoin gives the scans in the local join of a foreign scan the names
// of the join's relations.
func (nm *explainNames) collectLocalJoin(fs *optimizer.ForeignScan) {
	local, _ := fs.LocalJoin()
	if local == nil {
		return
	}
	nm.parent[nodePtr(local)] = fs
	var walk func(n optimizer.Node)
	walk = func(n optimizer.Node) {
		if id, ok := explainNodeRTID(n); ok {
			if base, _ := explainRelBaseName(n); nm.bySource[id] != "" && nm.bySource[id] != base {
				nm.nodeLabels[nodePtr(n)] = nm.bySource[id]
			}
		}
		for _, k := range planChildren(n) {
			nm.parent[nodePtr(k)] = n
			walk(k)
		}
	}
	walk(local)
}

// originText deparses an expression with the names of the scans that its columns
// come from.
func originText(t optimizer.TargetExpr, reg *subPlanReg, qualify bool) string {
	e := t.Expr
	if !qualify {
		return formatExprQual(e, reg, qualify)
	}
	name := func(c *optimizer.ColumnRef) {
		if o, ok := optimizer.ColumnOrigin(t.Over, c.Index); ok {
			if reg.boundaryKeyName == nil {
				reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
			}
			reg.boundaryKeyName[c] = relOutputNames([]optimizer.RelOutput{o}, reg.names())[0]
		}
	}
	if c, ok := e.(*optimizer.ColumnRef); ok {
		named := *c
		name(&named)
		return formatExprQual(&named, reg, qualify)
	}
	if out, ok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		named := *c
		name(&named)
		return &named
	}); ok && len(optimizer.ExprSubplans(e)) == 0 {
		return formatExprQual(out, reg, qualify)
	}
	return formatExprQual(e, reg, qualify)
}

// explainedChildren is planChildren with the local join of a foreign join.
func explainedChildren(n optimizer.Node) []optimizer.Node {
	if fs, ok := n.(*optimizer.ForeignScan); ok {
		if local, _ := fs.LocalJoin(); local != nil {
			return []optimizer.Node{local}
		}
	}
	return planChildren(n)
}

// markLocalJoinUnused gives the nodes of a scan's local join, which LockRows
// computes without running them, the counters of nodes that never ran.
func markLocalJoinUnused(n optimizer.Node, stats nodeStatsTable) {
	fs, ok := n.(*optimizer.ForeignScan)
	if !ok || stats == nil {
		return
	}
	local, _ := fs.LocalJoin()
	var walk func(n optimizer.Node)
	walk = func(n optimizer.Node) {
		if stats[n] == nil {
			stats[n] = &nodeStats{}
		}
		for _, k := range planChildren(n) {
			walk(k)
		}
	}
	if local != nil {
		walk(local)
	}
}

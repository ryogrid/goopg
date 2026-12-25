package postgresfdw

import (
	"math"
	"slices"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/rexpr"
)

// Port of the parts of postgres_fdw.c that push joins down.

// relName is relation_name: how the relations of a scan were combined. The names
// are filled in by EXPLAIN.
type relName struct {
	joined       bool
	jointype     JoinType
	outer, inner *relName
	aggregate    *relName
}

func (n *relName) text(scan *optimizer.ForeignScan, es *executor.ForeignExplain) string {
	next := 0
	var walk func(n *relName) string
	walk = func(n *relName) string {
		switch {
		case n.aggregate != nil:
			return "Aggregate on (" + walk(n.aggregate) + ")"
		case n.joined:
			return "(" + walk(n.outer) + ") " + JoinTypeName(n.jointype) + " JOIN (" + walk(n.inner) + ")"
		}
		next++
		return es.RelationName(scan.BaseRels()[next-1])
	}
	return walk(n)
}

// rowMark says that a result column is NULL if an outer join put NULLs into the
// output columns cols instead of a row.
type rowMark struct {
	cell int
	cols []int
}

var joinTypes = map[parser.JoinType]JoinType{
	parser.JoinInner: JoinInner, parser.JoinLeft: JoinLeft, parser.JoinFull: JoinFull, parser.JoinSemi: JoinSemi,
}

// GetForeignJoinPaths is postgresGetForeignJoinPaths.
func (Routine) GetForeignJoinPaths(c *optimizer.FdwRelContext) error {
	p := foreignJoinOK(c)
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
	return p.addSortedPaths(c)
}

// foreignJoinOK is foreign_join_ok; nil means no.
func foreignJoinOK(c *optimizer.FdwRelContext) *relPrivate {
	j := c.Join
	outer, _ := j.Outer.Private.(*relPrivate)
	inner, _ := j.Inner.Private.(*relPrivate)
	jointype, ok := joinTypes[j.Type]
	if !ok || outer == nil || inner == nil {
		return nil
	}
	// Local conditions have to be applied before the join.
	if len(outer.localConds) > 0 || len(inner.localConds) > 0 {
		return nil
	}
	p := &relPrivate{scanSettings: outer.scanSettings, ctx: outer.ctx, cat: outer.cat, userID: outer.userID,
		conn: outer.conn, relStartup: -1, relTotal: -1, retrievedRows: -1}
	p.useRemoteEstimate = outer.useRemoteEstimate || inner.useRemoteEstimate
	p.fetchSize = max(outer.fetchSize, inner.fetchSize)
	p.asyncCapable = outer.asyncCapable || inner.asyncCapable
	if !outer.useRemoteEstimate {
		p.conn = inner.conn
	}
	scope := *outer.scope
	scope.Rels = nil
	for _, b := range c.BaseContexts() {
		scope.Rels = append(scope.Rels, p.scopeRel(b, b.Offset))
	}
	p.scope = &scope

	r := &RelInfo{Kind: JoinRel, Server: outer.rel.Server, Outer: outer.rel, Inner: inner.rel, JoinType: jointype,
		RowMarks: map[int]LockStrength{}}
	p.rel = r
	for _, in := range []*RelInfo{outer.rel, inner.rel} {
		for rt, lock := range in.RowMarks {
			r.RowMarks[rt] = lock
		}
	}
	if jointype == JoinSemi && j.Inner.CopiesRows() {
		return nil // semijoin_target_ok: EXISTS returns nothing of the inner side
	}
	shippable := func(e optimizer.Expr) []rexpr.Node {
		nodes, reason := scope.ResolveQual(e)
		if reason != "" || slices.ContainsFunc(nodes, func(n rexpr.Node) bool { return !IsForeignExpr(p.cat, r, n) }) {
			return nil
		}
		if nodes == nil {
			nodes = []rexpr.Node{} // always true
		}
		return nodes
	}
	for _, e := range j.On {
		nodes := shippable(e)
		if nodes == nil {
			return nil
		}
		r.JoinClauses = append(r.JoinClauses, nodes...)
	}
	for _, e := range j.Filters {
		nodes := shippable(e)
		switch {
		case nodes != nil:
			r.RemoteConds = append(r.RemoteConds, nodes...)
		case jointype == JoinSemi:
			// A row that has several partners must not come more than once.
			return nil
		default:
			p.localConds = append(p.localConds, e)
			if unit := c.Env.Settings.CPUOperatorCost; unit > 0 {
				_, cost := c.QualCost([]optimizer.Expr{e})
				p.localOps += cost / unit
			}
		}
	}

	// What is needed of the inputs, should they become subqueries, and of the
	// join has to have a meaning on the server.
	for _, side := range []struct {
		c *optimizer.FdwRelContext
		p *relPrivate
	}{{j.Outer, outer}, {j.Inner, inner}} {
		if side.p.rel.Target != nil {
			continue
		}
		var ok bool
		if side.p.rel.Target, ok = p.targetVars(side.c, side.c.Target(), side.c.Join == nil); !ok {
			return nil
		}
	}
	p.target = c.Target()
	if r.Target, ok = p.targetVars(c, p.target, false); !ok {
		return nil
	}

	p.hidden = slices.Concat(outer.hidden, inner.hidden)
	r.LowerSubqueryRels = slices.Concat(outer.rel.LowerSubqueryRels, inner.rel.LowerSubqueryRels)
	subquery := func(in *RelInfo, flag *bool) {
		if !*flag {
			*flag = true
			r.LowerSubqueryRels = append(r.LowerSubqueryRels, in.Relids()...)
		}
	}
	// Pull the conditions of the inputs up, which avoids building subqueries at
	// every step.
	switch jointype {
	case JoinInner:
		r.RemoteConds = slices.Concat(r.RemoteConds, inner.rel.RemoteConds, outer.rel.RemoteConds)
	case JoinLeft:
		// Nothing can refer to a semi join in a subquery.
		if len(inner.hidden) == 0 {
			r.JoinClauses = append(r.JoinClauses, inner.rel.RemoteConds...)
		}
		if len(outer.hidden) == 0 {
			r.RemoteConds = append(r.RemoteConds, outer.rel.RemoteConds...)
		}
	case JoinSemi:
		r.JoinClauses = slices.Concat(r.JoinClauses, inner.rel.RemoteConds, r.RemoteConds)
		r.RemoteConds = slices.Clone(outer.rel.RemoteConds)
		p.hidden = append(p.hidden, inner.rel.Relids()...)
	case JoinFull:
		if len(outer.rel.RemoteConds) > 0 {
			subquery(outer.rel, &r.MakeOuterSubquery)
		}
		if len(inner.rel.RemoteConds) > 0 {
			subquery(inner.rel, &r.MakeInnerSubquery)
		}
	}
	if jointype == JoinInner {
		// Treating them as join conditions allows a full join above to be
		// deparsed without subqueries.
		r.JoinClauses, r.RemoteConds = r.RemoteConds, nil
	} else if jointype != JoinSemi {
		if len(outer.hidden) > 0 {
			subquery(outer.rel, &r.MakeOuterSubquery)
		}
		if len(inner.hidden) > 0 {
			subquery(inner.rel, &r.MakeInnerSubquery)
		}
	}
	r.RelationIndex = c.RelationIndex()
	p.relName = &relName{joined: true, jointype: jointype, outer: outer.relName, inner: inner.relName}
	return p
}

// targetVars are output columns of a relation as Vars.
func (p *relPrivate) targetVars(c *optimizer.FdwRelContext, cols []int, base bool) ([]rexpr.Node, bool) {
	out := []rexpr.Node{}
	scope := *p.scope
	if base {
		scope.Rels = []rexpr.Rel{p.scopeRel(c, 0)}
	}
	for _, i := range cols {
		if i < 0 {
			out = append(out, wholeRow(-i))
			continue
		}
		n, reason := scope.Resolve(c.OutputRef(i))
		if reason != "" {
			return nil, false
		}
		if v, ok := n.(*rexpr.Var); !ok || v.AttNo < 0 && v.AttNo != ctidAttNo && v.AttNo != tableOidAttNo {
			return nil, false
		}
		out = append(out, n)
	}
	// Whether an outer join below this subquery found a row.
	for _, ref := range c.RowRefs() {
		if slices.Contains(cols, -ref.Rel.Scan.RTIndex) {
			continue
		}
		out = append(out, wholeRow(ref.Rel.Scan.RTIndex))
	}
	return out, true
}

func wholeRow(rtindex int) *rexpr.Var {
	return &rexpr.Var{Base: rexpr.Base{TypeOID: parsefunc.RecordOID, TypeMod: -1}, RTIndex: rtindex}
}

// joinTarget is build_tlist_to_deparse for a join: the columns needed above it,
// then those of the conditions checked here. It sets the output column each one
// goes to, or -n for a copy of the row of the relation with RTIndex n.
func (p *relPrivate) joinTarget(c *optimizer.FdwRelContext) ([]rexpr.TargetEntry, error) {
	p.target = c.Target()
	if len(p.localConds) > 0 {
		local, err := c.ToOutput(p.localConds)
		if err != nil {
			return nil, err
		}
		used := make([]bool, len(c.Needed))
		optimizer.AddColumns(local, used)
		for i := range used {
			if used[i] && !slices.Contains(p.target, i) {
				p.target = append(p.target, i)
			}
		}
	}
	vars, ok := p.targetVars(c, p.target, false)
	if !ok {
		return nil, internalError("a column of a foreign join has no remote form")
	}
	tlist := make([]rexpr.TargetEntry, len(vars))
	for i, v := range vars {
		tlist[i].Expr = v
	}
	p.rowMarks = nil
	next := len(p.target)
	for _, ref := range c.RowRefs() {
		if at := slices.Index(p.target, -ref.Rel.Scan.RTIndex); at >= 0 {
			p.rowMarks = append(p.rowMarks, rowMark{at, ref.Columns})
			continue
		}
		p.rowMarks = append(p.rowMarks, rowMark{next, ref.Columns})
		next++
	}
	return tlist, nil
}

// joinCosts is the part of estimate_path_cost_size for joins without remote
// estimates.
func (p *relPrivate) joinCosts(c *optimizer.FdwRelContext, ps *optimizer.PlannerSettings) {
	outer, inner := c.Join.Outer.Private.(*relPrivate), c.Join.Inner.Private.(*relPrivate)
	nrows := c.Join.Outer.Rel.Rows * c.Join.Inner.Rel.Rows
	p.retrievedRows = math.Min(clampRowEst(c.Rel.Rows/p.localCondsSel), nrows)
	perTuple := func(conds []rexpr.Node) (cost float64) {
		for _, n := range conds {
			cost += qualCost(p.cat, n) * ps.CPUOperatorCost
		}
		return cost
	}
	p.relStartup = outer.relStartup + inner.relStartup
	run := outer.relTotal - outer.relStartup + inner.relTotal - inner.relStartup
	run += nrows * perTuple(p.rel.JoinClauses)
	joinSel := c.Join.OnSel
	if t := c.Join.Inner.Tuples; p.rel.JoinType != JoinInner && c.Join.Inner.Join == nil && len(inner.rel.RemoteConds) > 0 && t > 0 {
		joinSel *= math.Min(1, c.Join.Inner.Rel.Rows/t) // foreign_join_ok added them to the join's
	}
	run += clampRowEst(nrows*joinSel) * perTuple(p.rel.RemoteConds)
	run += p.localOps * ps.CPUOperatorCost * p.retrievedRows
	p.relTotal = p.relStartup + run
}

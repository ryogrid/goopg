package optimizer

import (
	"reflect"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// needCollector collects the references of one query level for a foreignNeed. A
// column counts for the relation that it resolves to, that of a pulled-up subquery
// for the columns it stands for, and one of another level for none. What does not
// resolve here, the name of an output column or of a relation, is
// kept as written: it counts for every relation that has the name.
type needCollector struct {
	ctx *resolveContext
	// left is the scope of the items before a pulled-up LATERAL subquery, which
	// is part of the same level.
	left *resolveContext
}

// relationKey is the qualifier of a resolved reference. No name can be equal.
func relationKey(sourceIdx int16) string { return "\x00" + strconv.Itoa(int(sourceIdx)) }

func (n *ForeignScan) setNeed(need *foreignNeed) {
	n.need, n.needKey = need, ""
	if len(n.schema) > 0 && n.schema[0].SourceTableIdx != 0 {
		n.needKey = relationKey(n.schema[0].SourceTableIdx)
	}
}

func (c *needCollector) collect(r *foreignRefs, v reflect.Value) (sublink bool) {
	if c == nil || c.ctx == nil || c.ctx.cat == nil || len(c.ctx.bindings) == 0 {
		return r.collect(v, false)
	}
	w := &aggWalker{cat: c.ctx.cat, ctx: c.ctx}
	w.enterQuery = func() { sublink = true }
	w.column = func(x *parser.ColumnRef) {
		nested := len(w.scopes) > 0
		if x.Column == "*" {
			if !nested || w.level(x) == len(w.scopes) {
				r.addStar(c.starOf(x.Table))
			}
			return
		}
		if nested {
			if l := w.level(x); l >= 0 && l < len(w.scopes) {
				r.addElsewhere(x)
				return
			}
		}
		c.column(r, x)
	}
	w.field = func(x *parser.FieldSelect) bool {
		// (rel).f is rel.f (eval_const_expressions).
		name, ok := x.Arg.(*parser.ColumnRef)
		if !ok || name.Table != "" || len(w.scopes) > 0 {
			return false
		}
		at := *name
		if _, ok, err := resolveColumnRefAt(&at, c.ctx, 0); ok || err != nil {
			return false
		}
		if _, row, err := resolveWholeRowAt(&at, c.ctx, 0); !row || err != nil {
			return false
		}
		at.Table, at.Column = name.Column, x.Field
		c.column(r, &at)
		return true
	}
	w.bareStar = func() {
		if len(w.scopes) == 0 {
			r.addStar("")
		}
	}
	if w.walk(v) != nil {
		// A misplaced aggregate, reported elsewhere, ended the walk early.
		return r.collect(v, false)
	}
	return sublink
}

// starOf is the qualifier of the row of the relation called name. One in a
// pulled-up subquery can have the same name.
func (c *needCollector) starOf(name string) string {
	hidden := slices.ContainsFunc(c.ctx.bindings, func(b rangeBinding) bool { return b.pulledHidden && markedName(b.alias, b.table) == name })
	if b, ok := findBindingByName(c.ctx.bindings, name); ok && hidden && b.sourceIdx != 0 {
		return relationKey(b.sourceIdx)
	}
	return name
}

// column adds a reference that is not one of a subquery's own.
func (c *needCollector) column(r *foreignRefs, x *parser.ColumnRef) {
	for _, ctx := range []*resolveContext{c.ctx, c.left} {
		if ctx == nil {
			continue
		}
		at := *x
		e, ok, err := resolveColumnRefAt(&at, ctx, 0)
		if err != nil {
			break
		}
		if !ok {
			if _, row, _ := resolveWholeRowAt(&at, ctx, 0); row && x.Table == "" {
				break
			}
			continue
		}
		var cols []*ColumnRef
		known := WalkExprHostScope(e, func(sub Expr) {
			if cr, ok := sub.(*ColumnRef); ok {
				cols = append(cols, cr)
			}
		})
		if !known || len(cols) == 0 || exprHasSublinkPlan(e) {
			break
		}
		for _, cr := range cols {
			if cr.SourceTableIdx == 0 {
				r.add(x.Table, x.Column)
				r.at = append(r.at, foreignRefPos{x.Column, x.Pos()})
				return
			}
		}
		r = r.of(e)
		for _, cr := range cols {
			r.add(relationKey(cr.SourceTableIdx), cr.Name)
			r.at = append(r.at, foreignRefPos{cr.Name, cr.Pos()})
		}
		return
	}
	r.add(x.Table, x.Column)
	r.at = append(r.at, foreignRefPos{x.Column, x.Pos()})
}

// addResolved adds the columns of e.
func (r *foreignRefs) addResolved(e Expr) {
	WalkExprHostScope(e, func(x Expr) {
		if c, ok := x.(*ColumnRef); ok {
			r.add(relationKey(c.SourceTableIdx), c.Name)
			r.at = append(r.at, foreignRefPos{c.Name, c.Pos()})
		}
	})
}

// usingReads are the conditions of the joins with USING in the FROM list. A join
// of which the relation of a column cannot be told is missing.
func (c *needCollector) usingReads() []usingRead {
	if c == nil || c.ctx == nil {
		return nil
	}
	var out []usingRead
	unknown := map[int]bool{}
	for i := range c.ctx.bindings {
		for _, u := range c.ctx.bindings[i].usingReads {
			for _, e := range []Expr{u.left, u.right} {
				walked := WalkExprHostScope(e, func(x Expr) {
					if cr, ok := x.(*ColumnRef); ok && cr.SourceTableIdx == 0 {
						unknown[u.pos] = true
					}
				})
				unknown[u.pos] = unknown[u.pos] || !walked
			}
			out = append(out, u)
		}
	}
	return slices.DeleteFunc(out, func(u usingRead) bool { return unknown[u.pos] })
}

// addElsewhere notes a reference to a column of another level.
func (r *foreignRefs) addElsewhere(x *parser.ColumnRef) {
	r.n++
	r.at = append(r.at, foreignRefPos{x.Column, x.Pos()})
}

func (r *foreignRefs) addStar(table string) {
	if r.whole == nil {
		r.whole = map[string]bool{}
	}
	r.whole[table] = true
	r.seq = append(r.seq, foreignRef{table, foreignRowRef})
	r.at = append(r.at, foreignRefPos{}) // never found again
}

// namesOutput reports whether e is the name of a column of the select list.
func namesOutput(e parser.Expr, targets []parser.ResTarget) bool {
	name, ok := e.(*parser.ColumnRef)
	return ok && name.Table == "" && slices.ContainsFunc(targets, func(t parser.ResTarget) bool {
		if t.Alias != "" {
			return t.Alias == name.Column
		}
		c, ok := t.Expr.(*parser.ColumnRef)
		return ok && c.Column == name.Column
	})
}

// subqueryOutputs are the columns of a subquery in FROM over the scans of its FROM
// list, and the number of the subquery there. Its name is what a reference has that
// is not resolved, as one to the right side of an anti join.
type subqueryOutputs struct {
	sourceIdx int16
	name      string
	names     []string
	exprs     []Expr
	kept      []bool // computed even if the query around does not read them
}

// firstInFrom is the first item of the FROM list, which copies of s share.
func firstInFrom(s *parser.SelectStmt) *parser.RangeVar {
	if len(s.From) == 0 {
		return nil
	}
	return &s.From[0]
}

// markForeignLeavesOf notes for the foreign scans of the simple subquery s, whose
// select list is p, how the query around it names their columns. The scans of
// subqueries below s have their own level: a column of theirs can have the name
// and the number of one of s.
func markForeignLeavesOf(p *Project, s *parser.SelectStmt, sourceIdx int16, name string, schema Schema, cat catalog.Catalog) {
	if from := firstInFrom(s); sourceIdx == 0 || len(schema) != len(p.Targets) || from == nil {
		return
	}
	for _, l := range foreignLeavesOf(p.Child) {
		if l.need != nil && l.need.from == firstInFrom(s) && l.Operation == ForeignSelect {
			l.outputs = &subqueryOutputs{sourceIdx: sourceIdx, name: name, names: outputNames(schema), exprs: p.Targets, kept: volatileOutputs(p, nil, cat)}
		}
	}
}

// volatileOutputs adds to kept the outputs of p that are volatile.
func volatileOutputs(p *Project, kept []bool, cat catalog.Catalog) []bool {
	out := make([]bool, len(p.Targets))
	copy(out, kept)
	for i, t := range p.Targets {
		out[i] = out[i] || targetIsVolatile(t, cat)
	}
	return out
}

// markForeignOutputsOf is markForeignLeavesOf for a subquery that is not pulled up:
// one with ORDER BY or LIMIT, or a simple UNION ALL. n is its plan.
// remove_unused_subquery_outputs leaves other set operations alone. use tells what is not
// read either where the query around is a subquery itself.
func markForeignOutputsOf(n Node, s *parser.SelectStmt, use *subqueryUse, sourceIdx int16, name string, schema Schema, cat catalog.Catalog) {
	if sourceIdx == 0 || s.SetOpOperand != nil || s.SetOp != nil && !subqueryChainIsSimpleUnionAll(s) || !sameNames(n.Output(), schema) {
		return
	}
	branches := []*parser.SelectStmt{s}
	for b := s; b.SetOp != nil; {
		if b.SetOp.Type != parser.SetOpUnion || !b.SetOp.All || b.SetOp.Right == nil || b.SetOp.Right.SetOpOperand != nil {
			return
		}
		b = b.SetOp.Right
		branches = append(branches, b)
	}
	keys := sortGroupKeys(s)
	kept := make([]bool, len(schema))
	for i := range kept {
		kept[i] = isSortGroupKey(keys, i, len(schema), s.Targets)
	}
	// A member that is converted to the common type, or renamed, has a Project above
	// its own, also one that is a UNION ALL itself. exprs are the outputs over the
	// columns of n, nil if they are these columns.
	var walk func(n Node, exprs []Expr, kept []bool)
	walk = func(n Node, exprs []Expr, kept []bool) {
		switch x := n.(type) {
		case *Limit:
			walk(x.Child, exprs, kept)
		case *Sort:
			walk(x.Child, exprs, kept)
		case *DistinctOn:
			walk(x.Child, exprs, kept)
		case *SetOp:
			walk(x.Left, exprs, kept)
			walk(x.Right, exprs, kept)
		case *Project:
			if exprs == nil && len(x.Targets) != len(schema) || derivedSubqueryComputes(x) {
				return
			}
			if exprs == nil {
				exprs = x.Targets
				kept = volatileOutputs(x, kept, cat)
			} else {
				below := make([]Expr, len(exprs))
				kept = slices.Clone(kept)
				for i, e := range exprs {
					var ok bool
					if below[i], ok = substituteProjectTargets(e, x.Targets); !ok {
						return
					}
					kept[i] = kept[i] || targetIsVolatile(below[i], cat)
				}
				exprs = below
			}
			if below := belowSorts(x.Child); below != nil {
				walk(below, exprs, kept)
				return
			}
			if use != nil && !use.readsRow() {
				if u := use.uses(); u.found && !u.all {
					exprs = slices.Clone(exprs)
					for i, c := range schema {
						if !kept[i] && !u.words[c.Name] {
							exprs[i] = &NullConst{pos: x.pos, Type: c.Type}
						}
					}
				}
			}
			for _, l := range foreignLeavesOf(x.Child) {
				if l.need == nil || l.Operation != ForeignSelect || l.outputs != nil {
					continue
				}
				for _, b := range branches {
					if from := firstInFrom(b); from != nil && l.need.from == from && (!b.Distinct || len(b.DistinctOn) > 0) && len(b.Locking) == 0 && !groups(b) {
						l.outputs = &subqueryOutputs{sourceIdx: sourceIdx, name: name, names: outputNames(schema), exprs: exprs, kept: kept}
					}
				}
			}
		}
	}
	walk(n, nil, kept)
}

// belowSorts is the Project or set operation that n is, or takes its rows from in
// their order or another one; nil if there is none.
func belowSorts(n Node) Node {
	for {
		switch x := n.(type) {
		case *Project, *SetOp:
			return n
		case *Limit:
			n = x.Child
		case *Sort:
			n = x.Child
		case *DistinctOn:
			n = x.Child
		default:
			return nil
		}
	}
}

// groups tells that the outputs of s are those of a grouping, not of its scans. The
// plan does not always show it: a partitionwise grouping is an Append.
func groups(s *parser.SelectStmt) bool {
	return len(s.GroupBy) > 0 || s.GroupingSets != nil || s.Having != nil
}

// narrow applies outer, the need of the query around the subquery of n. The search
// of the subquery has planned the scan already when that is known.
func (n *ForeignScan) narrow(outer *foreignNeed) error {
	c := n.ctx
	if n.Planned && (c == nil || c.Join != nil || c.Upper != nil || n.limited || n.path == nil || n.path.RequiredOuter != 0) {
		return nil
	}
	need := n.need.readBy(outer, n)
	n.outputs = nil
	if need == n.need {
		return nil
	}
	if !n.Planned {
		n.need = need
		return nil
	}
	scan := *c.Scan
	scan.need, scan.outputs = need, nil
	again := c.anew(&scan)
	rel := again.Rel
	if err := again.setForeignSize(); err != nil {
		return err
	}
	if err := again.setForeignPathlist(); err != nil {
		return err
	}
	// The plan of the subquery can rely on the order of the first path.
	var path *Path
	for _, p := range rel.Pathlist {
		if p.RequiredOuter == 0 && pathkeysContainedIn(p.Pathkeys, n.path.Pathkeys) && (path == nil || p.Cost.Total < path.Cost.Total) {
			path = p
		}
	}
	if path == nil {
		return nil
	}
	// The conditions checked here are those of the first plan, in the filter above.
	planned, _, err := again.plan(path)
	if err != nil {
		return err
	}
	stampPlanCost(planned, path)
	planned.searchedTree = n.searchedTree
	if planned.searchRel == c.Rel {
		planned.searchRel = rel // the joins above take their estimates from it
	}
	*n = *planned
	return nil
}

// anew is the relation of c with another scan, before it has a size and paths.
func (c *FdwRelContext) anew(scan *ForeignScan) *FdwRelContext {
	rel := newRelOptInfo(c.Rel.Relids, float64(scan.EstRelRows), tupleWidth(scan.schema))
	rel.NCols, rel.baseLeaf, rel.baseOffset = len(scan.schema), c.Rel.baseLeaf, c.Rel.baseOffset
	again := newFdwRelContext(c.Env.Cat, rel, scan, c.Restrict)
	again.search, again.Offset, again.QueryPathkeys, again.joined = c.search, c.Offset, c.QueryPathkeys, c.joined
	again.setNeeded(c.Restrict)
	rel.foreign = again
	return again
}

// readBy is the need of a subquery's scan when outer is that of the query around
// it. A column of the select list that outer does not read is not needed
// (remove_unused_subquery_outputs, or the pull-up of the subquery).
func (n *foreignNeed) readBy(outer *foreignNeed, scan *ForeignScan) *foreignNeed {
	if n.all || n.rows || n.wholeRow || n.rowCopies || len(n.implied) > 0 || n.withoutList == nil ||
		outer.all || outer.rows || outer.wholeRow || outer.rowCopies {
		return n
	}
	o := scan.outputs
	known := true
	reads := func(out *foreignRefs, i int) {
		known = WalkExprHostScope(o.exprs[i], func(e Expr) {
			if c, ok := e.(*ColumnRef); ok {
				key := ""
				if c.SourceTableIdx != 0 {
					key = relationKey(c.SourceTableIdx)
				}
				out.add(key, c.Name)
			}
		}) && known && !exprHasSublinkPlan(o.exprs[i])
	}
	through := func(refs *foreignRefs) (out foreignRefs) {
		for _, r := range refs.seq {
			mine := r.qual == "" || r.qual == o.name || r.qual == relationKey(o.sourceIdx)
			switch {
			case mine && (r.col == "*" || r.col == foreignRowRef):
				known = false
			case !mine:
				out.n++
			case !slices.Contains(o.names, r.col):
				// A name that is not one of the select list can be that of the
				// subquery, whose row is read then.
				known = false
			default:
				for i, name := range o.names {
					if name == r.col {
						reads(&out, i)
					}
				}
			}
		}
		out.n += refs.n - len(refs.seq) // those of other levels
		out.at = refs.at
		return out
	}
	list := through(&outer.refs)
	for i, k := range o.kept {
		if k {
			reads(&list, i)
		}
	}
	conjuncts := slices.Clone(outer.conjuncts)
	for i := range conjuncts {
		c := &conjuncts[i]
		c.refs, c.opaque, c.ambiguous, c.twins = through(&c.refs), false, false, 0
		c.nrefs = c.refs.n
	}
	if !known {
		return n
	}
	need := n.withoutList()
	for name, by := range list.cols {
		for key := range by {
			if need.refs.cols[name] == nil {
				if need.refs.cols == nil {
					need.refs.cols = map[string]map[string]bool{}
				}
				need.refs.cols[name] = map[string]bool{}
			}
			need.refs.cols[name][key] = true
		}
	}
	need.refs.seq = append(list.seq, need.refs.seq...)
	need.refs.n += list.n
	need.refs.at = append(slices.Clone(list.at), need.refs.at...)
	for _, c := range conjuncts {
		need.addConjunct(c)
	}
	return need
}

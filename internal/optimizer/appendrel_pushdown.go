package optimizer

import "slices"

// M0148-0001k — restrictions on an inheritance / partition appendrel are
// pushed into every member scan, as set_append_rel_size does.
//
// planScanRangeVar expands an inherited or partitioned table into a UNION
// ALL chain of member scans (each wrapped in a tableoid Project, plus a
// remap Project when the member's column order differs). A restriction on
// the table is then planned as one Filter over that chain — EXPLAIN printed
// `Append  Filter: (minmaxtest.f1 > 1)` — while PG gives every child rel
// its own copy of the parent's baserestrictinfo with the parent's columns
// replaced by the child's (adjust_appendrel_attrs), so each member scan
// prints `Filter: (f1 > 1)` and the Append has no filter.
//
// The pass runs on the finished plan. For each Filter directly over an
// inheritance / partition appendrel it translates every conjunct through
// each member's Projects down to the member's SeqScan and attaches it there
// as a leaf-local Filter. The conjunct is MOVED, not copied — each row is
// still evaluated once, in its member, as in PG — so a fully pushed Filter
// is left with a TRUE predicate, which EXPLAIN and the executor treat as
// absent (R48). A conjunct with a correlated sublink stays on the Append, as does every conjunct when a member does not have
// the expected shape.

// pushAppendRelRestrictions applies the push throughout the plan, sublink
// bodies included.
func pushAppendRelRestrictions(root Node) {
	if planReadsAppendQuals(root) {
		return
	}
	seen := map[Node]bool{}
	var walk func(Node) Node
	walk = func(n Node) Node {
		if n == nil || seen[n] {
			return n
		}
		seen[n] = true
		if f, ok := n.(*Filter); ok {
			if top, ok := f.Child.(*SetOp); ok && isInheritanceAppendRel(top) {
				pushFilterIntoAppendRelMembers(f, top)
			} else {
				pushFilterToOnlyMember(f)
			}
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
		setPlanChildrenInPlace(n, walk)
		return n
	}
	walk(root)
}

// planReadsAppendQuals reports whether the plan modifies rows, or locks them,
// without computing the plan again (LockRows.Recheck). Their EvalPlanQual
// recheck re-tests the latest row version against the qual it finds ABOVE the
// scan chain, so a qual moved into the members would make the recheck test
// nothing and return a row the concurrent update took out of the result.
func planReadsAppendQuals(root Node) bool {
	return planHasNode(root, func(n Node) bool {
		lr, ok := n.(*LockRows)
		return ok && !lr.Recheck || planModifies(n) && !readsOwnQuals(n)
	})
}

// readsOwnQuals says that the rows of n are not tested against quals above its
// scans: a wrapper changes them, or the plan is computed again.
func readsOwnQuals(n Node) bool {
	switch x := n.(type) {
	case *Update:
		return x.Foreign != nil || x.Tree != nil && x.Tree.recheckable()
	case *Delete:
		return x.Foreign != nil || x.Tree != nil && x.Tree.recheckable()
	case *Merge:
		return x.Tree != nil // it tests ON itself
	}
	return false
}

// planTakesRowMarksOrModifies reports whether the plan locks or modifies
// rows (FOR UPDATE/SHARE, UPDATE, DELETE, MERGE).
func planTakesRowMarksOrModifies(root Node) bool {
	return planHasNode(root, func(n Node) bool {
		_, ok := n.(*LockRows)
		return ok || planModifies(n)
	})
}

func planModifies(n Node) bool {
	switch n.(type) {
	case *Update, *Delete, *Merge:
		return true
	}
	return false
}

func planHasNode(root Node, is func(Node) bool) bool {
	found := false
	seen := map[Node]bool{}
	var walk func(Node) Node
	walk = func(n Node) Node {
		if n == nil || found || seen[n] {
			return n
		}
		seen[n] = true
		if is(n) {
			found = true
			return n
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
		setPlanChildrenInPlace(n, walk)
		return n
	}
	walk(root)
	return found
}

// pushFilterToOnlyMember moves f to the foreign table that its child returns the
// rows of, with the columns in another order: the one partition that pruning has
// left.
func pushFilterToOnlyMember(f *Filter) {
	m, ok := appendRelMemberOf(f.Child)
	if !ok || f.Predicate == nil {
		return
	}
	if fs, foreign := m.scan.(*ForeignScan); !foreign || fs.Planned {
		return
	}
	for _, p := range m.path {
		for _, t := range p.Targets {
			_, column := t.(*ColumnRef)
			_, null := t.(*NullConst)
			_, tableoid := t.(*TableOidExpr)
			if _, constant := t.(*IntegerConst); !column && !null && !tableoid && !constant {
				return
			}
		}
	}
	pushFilterIntoMembers(f, f.Child.Output(), []appendRelMember{m})
}

// isInheritanceAppendRel reports whether s is the top of an inheritance or
// partition expansion: a UNION ALL that carries the parent RTE (RTID and
// AppendRelName, set by planScanRangeVar) and is not a FROM-clause UNION
// ALL appendrel (whose quals M0146-0094 pushes on the AST).
func isInheritanceAppendRel(s *SetOp) bool {
	return s != nil && s.All && s.RTID > 0 && s.AppendRelName != "" && !s.IsUnionAllAppendRel()
}

// appendRelMember is one member of the chain: the Project whose Child is
// the member's SeqScan or ForeignScan (where the Filter is attached) and the
// Projects the conjunct is translated through, outermost first.
type appendRelMember struct {
	attach *Project
	scan   Node
	path   []*Project
}

// appendRelMembers flattens the left-deep chain below top. ok is false when
// a member is not `Project(tableoid) [→ Project(remap)] → SeqScan`.
func appendRelMembers(top *SetOp) ([]appendRelMember, bool) {
	var out []appendRelMember
	var visit func(Node) bool
	visit = func(n Node) bool {
		if s, ok := n.(*SetOp); ok && (s == top || (s.All && s.RTID == 0 && s.AppendRelName == "")) {
			return visit(s.Left) && visit(s.Right)
		}
		m, ok := appendRelMemberOf(n)
		if !ok {
			return false
		}
		out = append(out, m)
		return true
	}
	if !visit(top) {
		return nil, false
	}
	return out, true
}

// appendRelMemberOf resolves one member root
// `Project(tableoid) [→ Project(remap)] → SeqScan`.
func appendRelMemberOf(n Node) (appendRelMember, bool) {
	var path []*Project
	cur := n
	for len(path) < 2 {
		p, ok := cur.(*Project)
		if !ok {
			break
		}
		path = append(path, p)
		cur = p.Child
	}
	switch cur.(type) {
	case *SeqScan, *ForeignScan:
	default:
		return appendRelMember{}, false
	}
	if len(path) == 0 {
		return appendRelMember{}, false
	}
	return appendRelMember{attach: path[len(path)-1], scan: cur, path: path}, true
}

// pushFilterIntoAppendRelMembers moves every translatable conjunct of f
// into each member of top.
func pushFilterIntoAppendRelMembers(f *Filter, top *SetOp) {
	if f.Predicate == nil {
		return
	}
	members, ok := appendRelMembers(top)
	if !ok || len(members) == 0 {
		return
	}
	pushFilterIntoMembers(f, top.Output(), members)
}

// pushFilterIntoMembers is pushFilterIntoAppendRelMembers over an explicit
// member list whose roots emit out (the appendrel's output layout).
func pushFilterIntoMembers(f *Filter, out Schema, members []appendRelMember) {
	conjuncts := splitAnd(f.Predicate)
	perMember := make([][]Expr, len(members))
	var kept []Expr
	local := true
	for _, m := range members {
		_, foreign := m.scan.(*ForeignScan)
		local = local && !foreign
	}
	for _, c := range conjuncts {
		if !appendRelConjunctMovable(c, out, local) {
			kept = append(kept, c)
			continue
		}
		translated := make([]Expr, len(members))
		ok := true
		for i, m := range members {
			e := c
			for _, p := range m.path {
				var tok bool
				if e, tok = replaceMemberColumns(e, func(c *ColumnRef) (Expr, bool) {
					if c.Index < 0 || c.Index >= len(p.Targets) {
						return nil, false
					}
					t, ok := cloneExprRefs(p.Targets[c.Index], scopeVeto, exprRewriter{})
					return atPositionOf(t, c), ok
				}); !tok {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
			translated[i] = e
		}
		if !ok {
			kept = append(kept, c)
			continue
		}
		for i := range members {
			perMember[i] = append(perMember[i], translated[i])
		}
	}
	if len(kept) == len(conjuncts) {
		return
	}
	for i, m := range members {
		if len(perMember[i]) == 0 {
			continue
		}
		m.attach.Child = &Filter{pos: f.pos, Child: m.scan, Predicate: combineAnd(perMember[i]), LeafLocal: true}
	}
	if len(kept) == 0 {
		f.Predicate = &BooleanConst{Value: true}
	} else {
		f.Predicate = combineAnd(kept)
	}
}

// appendRelConjunctMovable is appendRelConjunctPushable for the finished plan: a
// member can also evaluate references to outer levels, an InitPlan and a sublink
// that gets the row as Args, and the scan of a local table its ctid.
func appendRelConjunctMovable(c Expr, out Schema, local bool) bool {
	movable := true
	known := walkExprRefs(c, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		switch x := n.(type) {
		case *ColumnRef:
			movable = movable && x.Index >= 0 && x.Index < len(out) && (x.Name == "" || out[x.Index].Name == x.Name)
		case *CTIDExpr:
			movable = movable && local
		case *TableOidExpr, *MergeActionExpr, *MergeWholeRowRef, *MultiAssignSubqElem:
			movable = false
		default:
			if plans := ExprSubplans(n); len(plans) > 0 {
				sub, isScalar := n.(*SubqueryExpr)
				array, isArray := n.(*ArraySubqueryExpr)
				if isScalar && sub.IsNonCorrelated || isArray && array.IsNonCorrelated {
					movable = movable && !planHasEscapingOuterRef(plans[0], 1)
					return false
				}
				movable = movable && copiesForMember(n) && !planHasEscapingOuterRef(plans[0], 1)
			}
		}
		return movable
	}})
	return known && movable
}

// copiesForMember reports a SubPlan that each member can have a copy of: it reads
// the row through its Args, if at all. An InitPlan has to stay one.
func copiesForMember(e Expr) bool {
	h := handleFor(e)
	_, any := e.(*InExpr)
	return h != nil && (any || len(h.params()) > 0) && sublinkReadsNoRow(h.plan, h.args(), h.params())
}

// lowerMemberSublinks gives the sublinks in the condition of an appendrel the row
// as Args, which can be translated for each member.
func lowerMemberSublinks(pred Expr, st *planState) Expr {
	if st == nil {
		return pred
	}
	conjuncts := slices.Clone(splitAnd(pred))
	for i, c := range conjuncts {
		if !sublinkReadsRow(c) {
			continue
		}
		cp, ok := cloneExprRefs(c, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr { return n }})
		walked := ok && walkExprRefs(cp, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
			if h := handleFor(n); h != nil && len(h.params()) == 0 {
				ok = ok && lowerSublink(h, &st.params, hostRowArg(h.pad))
			}
			return ok
		}})
		if walked && ok {
			conjuncts[i] = cp
		}
	}
	return combineAnd(conjuncts)
}

// replaceMemberColumns copies e with other expressions for its columns. What has no
// columns is not copied, so that an InitPlan stays one.
func replaceMemberColumns(e Expr, by func(*ColumnRef) (Expr, bool)) (Expr, bool) {
	// The column of the member keeps the place in the statement (foreignNeed).
	with := func(c *ColumnRef) (Expr, bool) {
		out, ok := by(c)
		if m, isCol := out.(*ColumnRef); ok && isCol && c.pos > 0 {
			cp := *m
			cp.pos = c.pos
			return &cp, true
		}
		return out, ok
	}
	columns, sublink := false, false
	if !walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		_, isColumn := n.(*ColumnRef)
		columns = columns || isColumn
		sublink = sublink || len(ExprSubplans(n)) > 0 && !copiesForMember(n)
		return true
	}}) {
		return nil, false
	}
	if !columns {
		return e, true
	}
	switch x := e.(type) {
	case *ColumnRef:
		return with(x)
	case *BinaryOp:
		l, ok1 := replaceMemberColumns(x.Left, by)
		r, ok2 := replaceMemberColumns(x.Right, by)
		cp := *x
		cp.Left, cp.Right = l, r
		return &cp, ok1 && ok2
	case *UnaryOp:
		o, ok := replaceMemberColumns(x.Operand, by)
		cp := *x
		cp.Operand = o
		return &cp, ok
	case *InExpr:
		if x.Plan != nil {
			break
		}
		cp := *x
		o, fits := replaceMemberColumns(x.Operand, by)
		cp.Operand, cp.List = o, make([]Expr, len(x.List))
		for i, item := range x.List {
			var ok bool
			cp.List[i], ok = replaceMemberColumns(item, by)
			fits = fits && ok
		}
		return &cp, fits
	}
	fits := true
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		if c, ok := n.(*ColumnRef); ok {
			if r, ok := with(c); ok {
				return r
			}
			fits = false
		}
		return n
	}})
	return out, ok && fits && !sublink
}

// atPositionOf gives e, a copy, the position of c if it is a column too: by that,
// foreignNeed knows a condition of a member.
func atPositionOf(e Expr, c *ColumnRef) Expr {
	if col, ok := e.(*ColumnRef); ok && c.pos > 0 {
		col.pos = c.pos
	}
	return e
}

// appendRelConjunctPushable: only same-scope column references into the
// appendrel's output, no outer references, no sublinks. A reference must
// also name the output column it indexes: a Filter's references are not
// always local to its child (FROM-cumulative coordinates in a join tree),
// and a mismatch declines the conjunct rather than translate it wrongly.
func appendRelConjunctPushable(c Expr, out Schema) bool {
	if exprHasSublinkPlan(c) {
		return false
	}
	bad := false
	// The generic driver enumerates the children; only the two leaf kinds
	// that decide pushability are classified here.
	walkExprTree(c, func(x Expr) {
		if _, outer := x.(*OuterColumnRef); outer {
			bad = true
			return
		}
		if r, isRef := x.(*ColumnRef); isRef {
			if r.Index < 0 || r.Index >= len(out) ||
				(r.Name != "" && out[r.Index].Name != r.Name) {
				bad = true
			}
		}
	})
	return !bad
}

// substituteProjectTargets rewrites e, an expression over a Project's
// output, into one over the Project's input by replacing each ColumnRef
// with a copy of the target it names (adjust_appendrel_attrs).
func substituteProjectTargets(e Expr, targets []Expr) (Expr, bool) {
	failed := false
	out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{
		Rewrite: func(x Expr) Expr {
			cr, isRef := x.(*ColumnRef)
			if !isRef {
				return x
			}
			if cr.Index < 0 || cr.Index >= len(targets) {
				failed = true
				return x
			}
			t, tok := cloneExprRefs(targets[cr.Index], scopeVeto, exprRewriter{})
			if !tok {
				failed = true
				return x
			}
			return atPositionOf(t, cr)
		},
	})
	if !ok || failed {
		return nil, false
	}
	return out, true
}

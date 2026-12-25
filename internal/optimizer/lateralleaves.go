package optimizer

import "slices"

// lateralScope returns tab, the leaves and links of chain, as the join search takes
// them: a leaf that reads items to its left has their columns as those of the
// statement, one level up, and the joins push nothing. reads has these columns for
// each such leaf. tab is not changed. ok is false if a leaf cannot be moved.
//
// In the chain, a join with Lateral pushes its left row while its right side runs,
// so an outer reference counts the joins that it is on the right side of.
func lateralScope(chain Node, tab *jtScopeTable) (out *jtScopeTable, reads map[Node][]int, ok bool) {
	if tab == nil || tab.poisoned || tab.root != chain {
		return nil, nil, false
	}
	out = &jtScopeTable{leaves: slices.Clone(tab.leaves), links: slices.Clone(tab.links), root: tab.root}
	reads = map[Node][]int{}
	leaf, width := 0, 0
	var walk func(n Node, rows []int) bool
	walk = func(n Node, rows []int) bool { // rows are the first columns of the pushed rows, the innermost first
		if leaf < len(tab.leaves) && tab.leaves[leaf].node == n {
			moved, cols, ok := moveLateralLeaf(n, rows)
			if !ok {
				return false
			}
			out.leaves[leaf].node = moved
			if len(cols) > 0 {
				reads[moved] = cols
			}
			if !tab.leaves[leaf].synthetic {
				width += len(n.Output())
			}
			leaf++
			return true
		}
		j, isJoin := n.(*Join)
		if !isJoin {
			return false
		}
		left := width
		if !walk(j.Left, rows) {
			return false
		}
		if len(rows) > 0 {
			for i := range out.links {
				if out.links[i].jn != j {
					continue
				}
				moved, ok := *j, true
				for _, e := range []*Expr{&moved.Predicate, &moved.LeftKey, &moved.RightKey} {
					if *e != nil {
						*e, ok = moveLateralExpr(*e, len(rows))
						if !ok {
							return false
						}
					}
				}
				out.links[i].jn = &moved
			}
		}
		if j.Lateral {
			rows = append([]int{left}, rows...)
		}
		return walk(j.Right, rows)
	}
	return out, reads, walk(chain, nil) && leaf == len(tab.leaves)
}

// moveLateralLeaf moves the leaf n out of the joins that push rows, but for one
// level if it reads any of them.
func moveLateralLeaf(n Node, rows []int) (Node, []int, bool) {
	if len(rows) == 0 {
		return n, nil, true
	}
	var cols []int
	cteReads := false
	move := func(on func(o *OuterColumnRef, level int) bool) (Node, bool) {
		r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
			o, isOuter := e.(*OuterColumnRef)
			return e, isOuter && o.Level > depth && on(o, o.Level-depth)
		})
		r.leaveCTE = func(cte *CTEScan, _ int) bool {
			// The body belongs to the query of its WITH list, where the items are
			// not visible.
			cteReads = cteReads || planHasOuterRef(cte)
			return true
		}
		out := r.node(n, 0)
		return out, !r.failed && !cteReads
	}
	if _, ok := move(func(o *OuterColumnRef, level int) bool {
		if level <= len(rows) {
			cols = append(cols, rows[level-1]+o.Index)
		}
		return false
	}); !ok {
		return nil, nil, false
	}
	kept := 0
	if len(cols) > 0 {
		kept = 1
	}
	out, ok := move(func(o *OuterColumnRef, level int) bool {
		if level > len(rows) {
			o.Level += kept - len(rows)
		} else {
			o.Level -= level - 1
			o.Index += rows[level-1]
		}
		return true
	})
	return out, cols, ok
}

// moveLateralExpr moves the condition e of a join out of n levels, which it does
// not read.
func moveLateralExpr(e Expr, n int) (Expr, bool) {
	reads := false
	r := newPlanRewriter(func(x Expr, depth int) (Expr, bool) {
		o, isOuter := x.(*OuterColumnRef)
		if !isOuter || o.Level <= depth {
			return x, false
		}
		reads = reads || o.Level <= depth+n
		o.Level -= n
		return o, true
	})
	out := r.expr(e, 0)
	return out, !r.failed && !reads
}

// needsLateral says that a leaf of the join of rel1 and rel2 reads a relation that
// is in neither. PostgreSQL builds such joins, which have parameterised paths only.
func (s *searchCtx) needsLateral(relids RelSet) bool {
	for i := range s.relInfos {
		if s.relInfos[i].lateral&^relids != 0 && relids&(RelSet(1)<<uint(i)) != 0 {
			return true
		}
	}
	return false
}

// lateralBetween says that a leaf of one side reads the other side (the test of
// direct_lateral_relids in have_join_order_restriction).
func (s *searchCtx) lateralBetween(a, b RelSet) bool {
	for i := range s.relInfos {
		bit := RelSet(1) << uint(i)
		if need := s.relInfos[i].lateral; a&bit != 0 && need&b != 0 || b&bit != 0 && need&a != 0 {
			return true
		}
	}
	return false
}

// hasLateralPartner says that rel reads a relation outside it or that one outside
// reads a rel of one relation (lateral_relids and lateral_referencers in
// has_join_restriction).
func (s *searchCtx) hasLateralPartner(relids RelSet) bool {
	if s.needsLateral(relids) {
		return true
	}
	for i := range s.relInfos {
		if relLevel(relids) == 1 && s.relInfos[i].lateral&relids != 0 {
			return true
		}
	}
	return false
}

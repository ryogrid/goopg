package optimizer

import "slices"

// constJoin is a join clause as written that the search does not have, because its
// equivalence class has a constant: each side is compared with that. PostgreSQL enters
// its columns in the target lists before process_equivalence takes the clause
// (distribute_qual_to_rels), so EXPLAIN shows them below the join of its relations.
type constJoin struct {
	columns []ecColKey
	pos     int
}

// constJoinsOf are the equalities of written that are not in used.
func constJoinsOf(written, used []Expr) []constJoin {
	var out []constJoin
	for _, c := range written {
		if _, _, ok := ecEquality(c); !ok || slices.Contains(used, c) {
			continue
		}
		j := constJoin{}
		walkExprTree(c, func(x Expr) {
			r, ok := x.(*ColumnRef)
			if !ok || r.SourceTableIdx == 0 {
				return
			}
			j.columns = append(j.columns, ecColKey{r.SourceTableIdx, r.Name})
			if r.pos > 0 && (j.pos == 0 || r.pos < j.pos) {
				j.pos = r.pos
			}
		})
		out = append(out, j)
	}
	return out
}

// finishSearched gives the tree of a search what only EXPLAIN needs.
func finishSearched(n Node, rel *RelOptInfo) {
	applyECOrientation(n, rel.ecWant)
	noteConstJoins(n, rel.constJoins)
}

// noteConstJoins gives the clauses to each join below n.
func noteConstJoins(n Node, clauses []constJoin) {
	if len(clauses) == 0 {
		return
	}
	forEachPlanNode(n, func(n Node) bool {
		switch x := n.(type) {
		case *Join:
			x.constJoins = clauses
		case *NestedLoopIndexJoin:
			x.constJoins = clauses
		}
		return !isTargetLeaf(n)
	})
}

// constJoinReads adds the columns of the clauses of n, the join of left and right, that
// read both.
func (w *targetWalker) constJoinReads(list []OutputEntry, clauses []constJoin, left, right Node) []OutputEntry {
	for _, c := range clauses {
		var reads []OutputEntry
		var sides [2]bool
		for _, k := range c.columns {
			for i, side := range []Node{left, right} {
				if rel, at := relationColumn(side, k); rel != nil {
					reads, sides[i] = append(reads, w.source(rel, at)), true
				}
			}
		}
		if sides[0] && sides[1] {
			list = addEntries(list, reads...)
		}
	}
	return list
}

// relationColumn finds the relation of the query level, in the tree n of its joins, that
// has the column k, and the column's place.
func relationColumn(n Node, k ecColKey) (Node, int) {
	_, isSetOp := n.(*SetOp)
	if isSetOp || isElided(n) || isTargetLeaf(n) {
		scan, isSubquery := n.(*SubqueryScan)
		if e, ok := n.(interface{ elidedScan() *SubqueryScan }); ok && e.elidedScan() != nil {
			scan, isSubquery = e.elidedScan(), true
		}
		columns := n.Output()
		if isSubquery {
			columns = scan.schema // without a source
		}
		at := slices.IndexFunc(columns, func(c SchemaColumn) bool {
			return c.Name == k.name && (c.SourceTableIdx == k.src || isSubquery && scan.src == k.src)
		})
		if at < 0 {
			return nil, 0
		}
		return n, at
	}
	kids, _ := planChildNodes(n)
	for _, child := range kids {
		if rel, at := relationColumn(child, k); rel != nil {
			return rel, at
		}
	}
	return nil, 0
}

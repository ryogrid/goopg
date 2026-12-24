package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// constantClasses does what generate_base_implied_equalities_const does
// with an equivalence class that has a constant: each of its members is compared
// with the constant, and no two members with each other. The value of an outer
// query's column is a constant too, except in the body of an EXISTS (outerRefs is
// false): copies of it would keep existsToAny from hashing the body.
// inferTransitiveEqualities added some of the
// restrictions, but has kept the join clauses.
func constantClasses(conjuncts []Expr, scans []Node, outerRefs bool) []Expr {
	var foreign []*ForeignScan
	for _, s := range scans {
		foreign = append(foreign, foreignLeavesOf(s)...)
	}
	parent := map[columnIdent]columnIdent{}
	var find func(columnIdent) columnIdent
	find = func(x columnIdent) columnIdent {
		if p, ok := parent[x]; ok && p != x {
			parent[x] = find(p)
			return parent[x]
		}
		parent[x] = x
		return x
	}
	members := map[columnIdent]Expr{} // those equated with another member
	var order []columnIdent           // all, by first use
	use := func(id columnIdent) {
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	for _, c := range conjuncts {
		if l, r, ok := ecEquality(c); ok {
			li, _ := memberKey(l)
			ri, _ := memberKey(r)
			members[li], members[ri] = l, r
			parent[find(li)] = find(ri)
			use(li)
			use(ri)
		} else if m, _, id := memberIsFixed(c, outerRefs); m != nil {
			use(id)
		}
	}
	constants := map[columnIdent]Expr{}
	for _, literal := range []bool{true, false} {
		for _, c := range conjuncts {
			if m, k, id := memberIsFixed(c, outerRefs); m != nil && members[id] != nil && isConstExpr(k) == literal {
				if class := find(id); constants[class] == nil {
					constants[class] = k
				}
			}
		}
	}
	if len(constants) == 0 {
		return conjuncts
	}
	// A restriction as written has its position, by which the need knows it.
	written := map[columnIdent]Expr{}
	classOf := func(c Expr) (columnIdent, bool) {
		if l, _, ok := ecEquality(c); ok {
			id, _ := memberKey(l)
			return find(id), constants[find(id)] != nil
		}
		if m, k, id := memberIsFixed(c, outerRefs); m != nil && members[id] != nil && exprEqual(k, constants[find(id)]) {
			if written[id] == nil {
				written[id] = &BinaryOp{pos: c.Pos(), Op: parser.OpEq, Left: m, Right: k}
			}
			return find(id), true
		}
		return columnIdent{}, false
	}
	for _, c := range conjuncts {
		classOf(c)
	}
	var out, implied []Expr
	stated := map[columnIdent]bool{}
	for _, c := range conjuncts {
		class, ok := classOf(c)
		if !ok {
			out = append(out, c)
			continue
		}
		if _, _, isJoin := ecEquality(c); isJoin {
			implied = append(implied, c)
		}
		if stated[class] {
			continue
		}
		stated[class] = true
		for _, i := range order {
			if find(i) != class {
				continue
			}
			if written[i] != nil {
				out = append(out, written[i])
			} else {
				out = append(out, &BinaryOp{Op: parser.OpEq, Left: members[i], Right: constants[class]})
			}
		}
	}
	done := map[*foreignNeed]bool{}
	for _, s := range foreign {
		if s.need != nil && !done[s.need] {
			done[s.need] = true
			s.need.implied = append(s.need.implied, implied...)
		}
	}
	return out
}

// noteClassColumns tells the foreign scans which of their columns are in an
// equivalence class with another relation. A join can compare any member, so all
// of them are fetched, also those that only a restriction of the scan reads
// (generate_base_implied_equalities_no_const).
func noteClassColumns(conjuncts []Expr, spans []leafSpan, scans []Node, need *foreignNeed) {
	parent, members := map[columnIdent]columnIdent{}, map[columnIdent]Expr{}
	find := func(x columnIdent) columnIdent {
		for parent[x] != x {
			x = parent[x]
		}
		return x
	}
	for _, c := range conjuncts {
		l, r, ok := ecEquality(c)
		if !ok {
			continue
		}
		var ids [2]columnIdent
		for i, e := range []Expr{l, r} {
			ids[i], _ = memberKey(e)
			if members[ids[i]] == nil {
				members[ids[i]], parent[ids[i]] = e, ids[i]
			}
		}
		parent[find(ids[0])] = find(ids[1])
	}
	rels := map[columnIdent]RelSet{}
	for id, e := range members {
		rs, _ := relidsOfExpr(e, spans)
		rels[find(id)] |= rs
	}
	for id, e := range members {
		if relLevel(rels[find(id)]) < 2 {
			continue
		}
		walkForeignExpr(e, func(x Expr) {
			cr, ok := x.(*ColumnRef)
			if !ok {
				return
			}
			for i := range scans {
				if cr.Index < spans[i].lo || cr.Index >= spans[i].hi {
					continue
				}
				name := scans[i].Output()[cr.Index-spans[i].lo].Name
				for _, l := range foreignLeavesOf(scans[i]) {
					if l.need == need || l.target || l.ownNeed != nil {
						l.classColumns = append(l.classColumns, name)
					}
				}
			}
		})
	}
}

// memberKey is ecMemberIdent, but for a column its place alone: a subquery that
// was flattened gives it other names.
func memberKey(e Expr) (columnIdent, bool) {
	if cr, ok := e.(*ColumnRef); ok {
		return columnIdent{schemaIndex: cr.Index}, true
	}
	return ecMemberIdent(e)
}

// memberIsFixed takes an equality of a member of an equivalence class and a value
// apart that does not change while the query runs. A reference to an outer query
// is such a value if outerRefs is set.
func memberIsFixed(e Expr, outerRefs bool) (Expr, Expr, columnIdent) {
	eq, ok := e.(*BinaryOp)
	if !ok || eq.Op != parser.OpEq {
		return nil, nil, columnIdent{}
	}
	for _, side := range [][2]Expr{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
		id, isMember := memberKey(side[0])
		if !isMember {
			continue
		}
		if isConstExpr(side[1]) {
			return side[0], side[1], id
		}
		o, isOuter := side[1].(*OuterColumnRef)
		if cr, isCol := side[0].(*ColumnRef); isCol && isOuter && outerRefs && commonTypeCanonical(cr.Type.Name) == commonTypeCanonical(o.Type.Name) && cr.Type.IsArray == o.Type.IsArray {
			return cr, o, id
		}
	}
	return nil, nil, columnIdent{}
}

// foreignOrientation adds the order in which the wrapper's paths first wrote
// equalities of equivalence classes (FdwRelContext.derive).
func foreignOrientation(searched Node, want ecOrientation) ecOrientation {
	for _, scan := range foreignLeavesOf(searched) {
		if scan.ctx == nil || scan.ctx.search == nil {
			continue
		}
		out := ecOrientation{}
		for k, v := range want {
			out[k] = v
		}
		for ri, first := range scan.ctx.search.fdwDerived {
			l, okL := eqOperandKey(ri.leftKey)
			r, okR := eqOperandKey(ri.rightKey)
			if !okL || !okR || l == r {
				continue
			}
			if ri.leftRelids == first {
				out[ecPairOf(l, r)] = l
			} else {
				out[ecPairOf(l, r)] = r
			}
		}
		return out
	}
	return want
}

// impliedIn are the implied conditions on columns of the given scans only. For
// one with another relation the column is needed above, as upstream adds it to
// the target list before it makes the equivalence class.
func (n *foreignNeed) impliedIn(scans ...*ForeignScan) []Expr {
	return slices.DeleteFunc(slices.Clone(n.implied), func(e Expr) bool {
		outside := false
		walkForeignExpr(e, func(x Expr) {
			c, ok := x.(*ColumnRef)
			outside = outside || ok && !slices.ContainsFunc(scans, func(s *ForeignScan) bool {
				return len(s.schema) > 0 && s.schema[0].SourceTableIdx == c.SourceTableIdx
			})
		})
		return outside
	})
}

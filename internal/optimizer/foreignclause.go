package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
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
	noteImplied(scans, implied)
	return out
}

// noteImplied tells the foreign scans that restrictions stand for the conditions implied.
func noteImplied(scans []Node, implied []Expr) {
	if len(implied) == 0 {
		return
	}
	done := map[*foreignNeed]bool{}
	for _, n := range scans {
		for _, s := range foreignLeavesOf(n) {
			if s.need != nil && !done[s.need] {
				done[s.need] = true
				s.need.implied = append(s.need.implied, implied...)
			}
		}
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
		if of := exprType(side[0]); isParamOf(side[1], of) || isInitPlanValue(side[1]) && sameTypeName(exprType(side[1]), of) {
			return side[0], side[1], id
		}
		o, isOuter := side[1].(*OuterColumnRef)
		if cr, isCol := side[0].(*ColumnRef); isCol && isOuter && outerRefs && commonTypeCanonical(cr.Type.Name) == commonTypeCanonical(o.Type.Name) && cr.Type.IsArray == o.Type.IsArray {
			return cr, o, id
		}
	}
	return nil, nil, columnIdent{}
}

// isParamOf reports a parameter of the statement, a cast of one, or a literal with a type, whose comparison with a value of
// type t is one of t's btree operator family.
func isParamOf(e Expr, t catalog.Type) bool {
	of := exprType(e)
	if !isParamOrTypedLiteral(e) || of.IsArray || t.IsArray {
		return false
	}
	return sameTypeName(of, t) || isIntegerTypeName(of.Name) && isIntegerTypeName(t.Name)
}

// isParamOrTypedLiteral reports a parameter, a cast of one, or '...'::type, which is
// also what a custom plan has for the values of most types.
func isParamOrTypedLiteral(e Expr) bool {
	_, isCast := e.(*CastExpr)
	for cast, ok := e.(*CastExpr); ok; cast, ok = e.(*CastExpr) {
		e = cast.Operand
	}
	if lit, ok := e.(*StringConst); ok {
		return isCast && lit.IsUntyped()
	}
	_, isParam := e.(*ParamRef)
	return isParam
}

func sameTypeName(a, b catalog.Type) bool {
	return a.Name != "" && a.IsArray == b.IsArray && commonTypeCanonical(a.Name) == commonTypeCanonical(b.Name)
}

func isIntegerTypeName(name string) bool {
	switch commonTypeCanonical(name) {
	case "int2", "int4", "int8":
		return true
	}
	return false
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

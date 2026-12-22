package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The corrections in this file hold for all queries, but plans without foreign
// tables are left as they are for now.

// hasForeignTable reports whether one of the tables is a foreign table.
func hasForeignTable(tables map[string]*catalog.Table) bool {
	for _, t := range tables {
		if t != nil && t.ForeignServerName != "" {
			return true
		}
	}
	return false
}

// keepWrittenSides returns a function that gives the first join of item its
// sides back after RIGHT was turned into LEFT, unless it became an antijoin. The
// relations are numbered in the order written, in the plan and in the special
// joins made of the chain.
func keepWrittenSides(item *parser.FromExpr, right parser.RangeVar) func() {
	return func() {
		first := &item.Joins[0]
		if rangeVarPrimaryName(first.Right) == rangeVarPrimaryName(right) || first.Type == parser.JoinAnti {
			return
		}
		item.Base, first.Right = first.Right, item.Base
		if first.Type == parser.JoinLeft {
			first.Type = parser.JoinRight
		}
	}
}

// foreignClausePlaces makes each clause apply at one join only, as upstream. A
// remote join does not return the columns of the clauses it checked, so they
// cannot be checked once more above it (nullableSideFilters).
//
// A condition of an outer join on its preserved side belongs to the join that
// adds the nullable side (required_relids). With the whole syntactic scope as
// relids it went to a later join if the search changed the order.
func (l *restrictInfoList) foreignClausePlaces(sjis []*SpecialJoinInfo, spans []leafSpan) {
	l.foreign = true
	for _, ri := range l.all {
		if !ri.ojHeld {
			continue
		}
		own, ok := relidsOfExpr(ri.clause, spans)
		if !ok {
			continue
		}
		for _, sj := range sjis {
			if (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinAnti) && sj.SynLefthand|sj.SynRighthand == ri.relids {
				ri.relids = own | sj.MinLefthand | sj.MinRighthand
				break
			}
		}
	}
}

// semiAcrossOuterJoin reports a semijoin whose condition reads the nullable side
// of an outer join. If its right side is made unique and joined first, the
// condition is left for the outer join. There it has to be a filter, but is
// taken for one of the ON conditions.
func (s *searchCtx) semiAcrossOuterJoin(semi *SpecialJoinInfo) bool {
	if s.clauses == nil || !s.clauses.foreign {
		return false
	}
	for _, sj := range s.joinInfoList {
		if (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinFull) && relsOverlap(sj.SynRighthand, semi.SynLefthand|semi.MinLefthand) {
			return true
		}
	}
	return false
}

// foreignConstantClasses does what generate_base_implied_equalities_const does
// with an equivalence class that has a constant: each of its columns is compared
// with the constant, and no two columns with each other. The value of an outer
// query's column is a constant too. inferTransitiveEqualities added some of the
// restrictions, but has kept the join clauses.
func foreignConstantClasses(conjuncts []Expr, scans []Node) []Expr {
	var foreign []*ForeignScan
	for _, s := range scans {
		foreign = append(foreign, foreignLeavesOf(s)...)
	}
	if len(foreign) == 0 {
		return conjuncts
	}
	parent := map[int]int{}
	var find func(int) int
	find = func(x int) int {
		if p, ok := parent[x]; ok && p != x {
			parent[x] = find(p)
			return parent[x]
		}
		parent[x] = x
		return x
	}
	columns := map[int]*ColumnRef{} // those equated with another column
	var order []int                 // all, by first use
	for _, c := range conjuncts {
		l, r, ok := isColumnRefEquality(c)
		if ok {
			columns[l.Index], columns[r.Index] = l, r
			parent[find(l.Index)] = find(r.Index)
		} else if l, _ = columnIsFixed(c); l == nil {
			continue
		}
		for _, cr := range []*ColumnRef{l, r} {
			if cr != nil && !slices.Contains(order, cr.Index) {
				order = append(order, cr.Index)
			}
		}
	}
	constants := map[int]Expr{}
	for _, literal := range []bool{true, false} {
		for _, c := range conjuncts {
			if cr, k := columnIsFixed(c); cr != nil && columns[cr.Index] != nil && isConstExpr(k) == literal {
				if class := find(cr.Index); constants[class] == nil {
					constants[class] = k
				}
			}
		}
	}
	if len(constants) == 0 {
		return conjuncts
	}
	// A restriction as written has its position, by which the need knows it.
	written := map[int]Expr{}
	classOf := func(c Expr) (int, bool) {
		if l, _, ok := isColumnRefEquality(c); ok {
			return find(l.Index), constants[find(l.Index)] != nil
		}
		if cr, k := columnIsFixed(c); cr != nil && columns[cr.Index] != nil && exprEqual(k, constants[find(cr.Index)]) {
			if written[cr.Index] == nil {
				written[cr.Index] = &BinaryOp{pos: c.Pos(), Op: parser.OpEq, Left: cr, Right: k}
			}
			return find(cr.Index), true
		}
		return 0, false
	}
	for _, c := range conjuncts {
		classOf(c)
	}
	var out, implied []Expr
	stated := map[int]bool{}
	for _, c := range conjuncts {
		class, ok := classOf(c)
		if !ok {
			out = append(out, c)
			continue
		}
		if _, _, isJoin := isColumnRefEquality(c); isJoin {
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
				out = append(out, &BinaryOp{Op: parser.OpEq, Left: columns[i], Right: constants[class]})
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

// columnIsFixed takes an equality of a column and a value apart that does not
// change while the query runs.
func columnIsFixed(e Expr) (*ColumnRef, Expr) {
	if cr, k, ok := isColumnRefConstEquality(e); ok {
		return cr, k
	}
	eq, ok := e.(*BinaryOp)
	if !ok || eq.Op != parser.OpEq {
		return nil, nil
	}
	for _, side := range [][2]Expr{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
		cr, isCol := side[0].(*ColumnRef)
		o, isOuter := side[1].(*OuterColumnRef)
		if isCol && isOuter && cr.Type.Name == o.Type.Name && cr.Type.IsArray == o.Type.IsArray {
			return cr, o
		}
	}
	return nil, nil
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

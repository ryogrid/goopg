package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// M0146-0127 — a semijoin's equalities join the equivalence classes.
//
// PG's distribute_qual_to_rels (initsplan.c) treats a SEMI join's
// mergejoinable qual like a WHERE clause: a semijoin has no nullable side, so
// the qual is "pushed down", maybe_equivalence holds and process_equivalence
// merges it into an EquivalenceClass. With `ss_item_sk = i_item_sk` in WHERE
// and `ss_item_sk IN (SELECT ss_item_sk FROM cross_items)`, the class
// {store_sales.ss_item_sk, item.i_item_sk, cross_items.ss_item_sk} lets
// generate_join_implied_equalities derive `item.i_item_sk =
// cross_items.ss_item_sk`, and join_is_legal's unique-ification arm then
// joins the unique-ified RHS to `item` first — TPC-DS Q14's
// `HashAggregate(cross_items) -> Index Scan using item_pkey -> Index Scan
// using store_sales_pkey` spine. goopg's seam closed only the WHERE
// conjuncts, before the semijoin quals joined the list, so `{cross_items} |
// {item}` was declined with no join clause and PG's order was never built.
//
// goopg's semi and anti joins emit their preserved side only (Join.Output),
// where PG's emit any RHS column an equivalence class still needs above
// them. A derived clause that reads an RHS column is therefore applied only
// where the RHS's columns exist:
//
//   - as a join clause, only at a join one of whose inputs IS the RHS or
//     has joined its unique rows before all of the semijoin's left side was
//     there (restrictInfo.keepsRHS, clausesFor) — the unique-ified inner
//     join PG builds, or the semijoin itself. Anywhere else the derived
//     equality is implied by the semijoin qual and the WHERE chain it was
//     derived through, both of which are still applied;
//   - as a parameterised probe's key, only under an outer path that keeps
//     the RHS's columns (pathKeepsRels) — not one that already semi-joined
//     the RHS away.

// semiRHSImpliedEqualities returns, in closure order, the equalities PG's
// equivalence classes would derive between a single-relation SEMI join RHS
// and the relations outside it, plus a map from each to its RHS-side operand
// (the operand whose relids the clause must find as a whole join input).
// inner holds the conjuncts the seam's closure already ran over (WHERE
// equalities, no outer ON quals); tail holds what joined the list after it —
// the semijoin quals among them. An equality between the RHSs of two semijoins is
// not returned (deferral ledger M0146-0127). One between two members inside the RHS
// is a restriction of it, one between two members that no semijoin or outer join
// drops or makes NULL is an ordinary condition; both have no entry in the map.
func semiRHSImpliedEqualities(inner, tail []Expr, spans []leafSpan, joinInfo []*SpecialJoinInfo, nullable RelSet) ([]Expr, map[Expr]Expr) {
	var rhsSets []RelSet
	special := nullable
	for _, sj := range joinInfo {
		if sj.dropsInner() {
			special |= sj.SynRighthand
		}
		if sj != nil && sj.Jointype == parser.JoinSemi && relLevel(sj.SynRighthand) == 1 {
			rhsSets = append(rhsSets, sj.SynRighthand)
		}
	}
	if len(rhsSets) == 0 {
		return nil, nil
	}
	// rhsOf reports the SEMI RHS a column operand belongs to, or 0.
	rhsOf := func(e Expr) RelSet {
		rs, ok := relidsOfExpr(e, spans)
		if !ok {
			return 0
		}
		for _, r := range rhsSets {
			if rs == r {
				return r
			}
		}
		return 0
	}
	// split classifies an equality between two single-relation column
	// operands into its RHS-side and outside operands.
	split := func(c Expr) (rhsSide, other Expr, r RelSet, ok bool) {
		bin, isBin := c.(*BinaryOp)
		if !isBin || bin.Op != parser.OpEq {
			return nil, nil, 0, false
		}
		if _, col := bin.Left.(*ColumnRef); !col {
			return nil, nil, 0, false
		}
		if _, col := bin.Right.(*ColumnRef); !col {
			return nil, nil, 0, false
		}
		lr, lok := relidsOfExpr(bin.Left, spans)
		rr, rok := relidsOfExpr(bin.Right, spans)
		if !lok || !rok || relLevel(lr) != 1 || relLevel(rr) != 1 || lr == rr {
			return nil, nil, 0, false
		}
		if r := rhsOf(bin.Left); r != 0 && !relsOverlap(rr, r) && !relsOverlap(rr, nullable) {
			return bin.Left, bin.Right, r, true
		}
		if r := rhsOf(bin.Right); r != 0 && !relsOverlap(lr, r) && !relsOverlap(lr, nullable) {
			return bin.Right, bin.Left, r, true
		}
		return nil, nil, 0, false
	}
	var semiEqs []Expr
	for _, c := range tail {
		if _, _, _, ok := split(c); ok {
			semiEqs = append(semiEqs, c)
		}
	}
	if len(semiEqs) == 0 {
		return nil, nil
	}
	closureIn := make([]Expr, 0, len(inner)+len(semiEqs))
	closureIn = append(closureIn, inner...)
	closureIn = append(closureIn, semiEqs...)
	var derived []Expr
	out := map[Expr]Expr{}
	for _, d := range inferTransitiveEqualities(closureIn) {
		// Two columns of the RHS that are equal are so in its scan already
		// (generate_base_implied_equalities_no_const). The joins check only one of
		// the clauses of a class.
		if b, isBin := d.(*BinaryOp); isBin && b.Op == parser.OpEq {
			l, r := rhsOf(b.Left), rhsOf(b.Right)
			rs, ok := relidsOfExpr(d, spans)
			if l != 0 && l == r || ok && !relsOverlap(rs, special) {
				derived = append(derived, d)
				continue
			}
		}
		// Between two semijoin RHSs neither column is left once its semijoin is
		// done, and each is equal to a column of the preserved side.
		if rhsSide, other, _, ok := split(d); ok && rhsOf(other) == 0 {
			derived = append(derived, d)
			out[d] = rhsSide
		}
	}
	if len(derived) == 0 {
		return nil, nil
	}
	return derived, out
}

// semiConstantClasses runs constantClasses again, now with semi, the conditions
// of semijoins. Those of ANTI joins, and what an outer join can make NULL,
// belong to no class. inner holds the conjuncts that were taken the first time.
// It returns all three lists as they are afterwards.
func semiConstantClasses(conjuncts, inner, semi []Expr, spans []leafSpan, joinInfo []*SpecialJoinInfo, nullable RelSet, scans []Node, outerRefs bool) (all, newInner, newSemi []Expr) {
	outside := outsideClasses(joinInfo, nullable)
	list := slices.Clone(inner)
	for _, c := range semi {
		if rs, ok := relidsOfExpr(c, spans); ok && !relsOverlap(rs, outside) {
			list = append(list, c)
		} else {
			newSemi = append(newSemi, c)
		}
	}
	if len(list) == len(inner) || !slices.ContainsFunc(list, func(c Expr) bool { m, _, _ := memberIsFixed(c, outerRefs); return m != nil }) {
		return conjuncts, inner, semi
	}
	for _, c := range constantClasses(list, scans, outerRefs) {
		all = append(all, c)
		if slices.Contains(inner, c) {
			newInner = append(newInner, c)
		} else {
			newSemi = append(newSemi, c)
		}
	}
	for _, c := range conjuncts {
		if !slices.Contains(list, c) {
			all = append(all, c)
		}
	}
	return all, newInner, newSemi
}

// semiClassEqualities are the conditions that the equalities of semijoins give for
// relations on the same side of them, or for one relation: in
// `x.i + 1 IN (SELECT a FROM k WHERE a = x.j)` the scan of x checks x.i + 1 = x.j, in
// `x.b IN (SELECT a FROM k WHERE a = y.c)` x and y are joined by x.b = y.c.
// The arguments are as for semiConstantClasses.
func semiClassEqualities(inner, semi []Expr, spans []leafSpan, joinInfo []*SpecialJoinInfo, nullable RelSet) []Expr {
	outside := outsideClasses(joinInfo, nullable)
	order := memberOrder{}
	stated := map[[2]columnIdent]bool{}
	exprs := map[columnIdent]Expr{}
	rels := map[columnIdent]int{}
	var semiMembers []columnIdent
	for i, c := range slices.Concat(inner, semi) {
		l, r, ok := ecEquality(c)
		rs, known := relidsOfExpr(c, spans)
		if !ok || !known || relsOverlap(rs, outside) {
			continue
		}
		li, _ := memberKey(l)
		ri, _ := memberKey(r)
		if li == ri {
			continue
		}
		order.equate(li, ri)
		stated[orderedPair(li, ri)] = true
		for id, e := range map[columnIdent]Expr{li: l, ri: r} {
			if rs, _ := relidsOfExpr(e, spans); relLevel(rs) == 1 {
				rels[id] = int(rs)
			}
			exprs[id] = e
		}
		if i >= len(inner) {
			semiMembers = append(semiMembers, li)
		}
	}
	sameSide := func(l, r int) bool {
		return l != 0 && r != 0 && !slices.ContainsFunc(joinInfo, func(sj *SpecialJoinInfo) bool {
			return relsOverlap(RelSet(l), sj.SynRighthand) != relsOverlap(RelSet(r), sj.SynRighthand)
		})
	}
	var out []Expr
	done := map[*orderedClass]bool{}
	for _, m := range semiMembers {
		if class := order[m]; !done[class] {
			done[class] = true
			out = append(out, scanEqualities(class.members, func(id columnIdent) int { return rels[id] }, stated, exprs)...)
			for i, l := range class.members {
				for _, r := range class.members[i+1:] {
					if p := orderedPair(l, r); !stated[p] && rels[l] != rels[r] && sameSide(rels[l], rels[r]) {
						stated[p] = true
						out = append(out, &BinaryOp{Op: parser.OpEq, Left: exprs[l], Right: exprs[r]})
					}
				}
			}
		}
	}
	return out
}

// outsideClasses are the relations whose conditions make nothing equal.
func outsideClasses(joinInfo []*SpecialJoinInfo, nullable RelSet) RelSet {
	outside := nullable
	for _, sj := range joinInfo {
		switch sj.Jointype {
		case parser.JoinSemi:
		case parser.JoinFull:
			outside |= sj.SynLefthand | sj.SynRighthand
		default:
			outside |= sj.SynRighthand
		}
	}
	return outside
}

// reducedPulledEqualities are the equalities, also with constants, that the
// equivalence classes give for relations of pulled-up sublinks that
// reduce_unique_semijoins made inner joins of. They are relations as those in
// FROM, but their conditions come after the closure over WHERE. pulled are the
// relations of all sublinks; the other arguments are as for
// semiRHSImpliedEqualities.
func reducedPulledEqualities(inner, tail []Expr, spans []leafSpan, pulled RelSet, joinInfo []*SpecialJoinInfo, nullable RelSet) []Expr {
	special := nullable
	for _, sj := range joinInfo {
		if sj.dropsInner() {
			special |= sj.SynRighthand
		}
	}
	reduced := pulled &^ special
	if reduced == 0 {
		return nil
	}
	plain := func(c Expr) bool {
		rs, ok := relidsOfExpr(c, spans)
		return ok && relsOverlap(rs, reduced) && !relsOverlap(rs, special)
	}
	all := slices.Clone(inner)
	for _, c := range tail {
		if plain(c) {
			all = append(all, c)
		}
	}
	if len(all) == len(inner) {
		return nil
	}
	return slices.DeleteFunc(inferTransitiveEqualities(all), func(c Expr) bool { return !plain(c) })
}

// pathKeepsRels reports whether p's output still carries the columns of rels:
// false when p contains a semi or anti join whose non-emitted side overlaps
// them (goopg's semi/anti joins emit the preserved side only, Join.Output).
// A join whose sides cannot be attributed answers false.
func pathKeepsRels(p *Path, rels RelSet) bool {
	if p == nil || rels == 0 {
		return true
	}
	switch p.Jointype {
	case parser.JoinSemi, parser.JoinAnti, parser.JoinRightSemi, parser.JoinRightAnti:
		if len(p.Children) == 2 && !p.noMatch() {
			lost := 1
			if p.Jointype == parser.JoinRightSemi || p.Jointype == parser.JoinRightAnti {
				lost = 0
			}
			c := p.Children[lost]
			if c == nil || c.Rel == nil {
				return false
			}
			if relsOverlap(c.Rel.Relids, rels) {
				return false
			}
		}
	}
	for _, c := range p.Children {
		if !pathKeepsRels(c, rels) {
			return false
		}
	}
	return true
}

// paramOuterKeepsRHS is the outer-path half of the guard above: a
// parameterised inner whose required outer includes a SEMI RHS that a
// derived clause reads may sit only under an outer path that kept that RHS's
// columns.
func (s *searchCtx) paramOuterKeepsRHS(outer *Path, innerReq RelSet) bool {
	if s == nil || s.semiDerivedRHS == 0 {
		return true
	}
	need := innerReq & s.semiDerivedRHS
	return need == 0 || pathKeepsRels(outer, need)
}

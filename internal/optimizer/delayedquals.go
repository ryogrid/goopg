package optimizer

// Conditions above an outer join that read its nullable side.
// distribute_qual_to_rels (initsplan.c) gives such a condition the outer join
// in its required_relids, so the search applies it at the first join that
// contains the outer join, after the rows have been null-extended.

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// delayedQual is such a condition. relids are the leaves that must be joined
// before it is applied, left and right the same for the operands of a comparison.
type delayedQual struct {
	clause              Expr
	relids, left, right RelSet
}

func newDelayedQual(c delayedCondition, links []outerChainLink, sjis []*SpecialJoinInfo, spans []leafSpan) delayedQual {
	reads, _ := relidsWithSublinks(c.clause, spans)
	q := delayedQual{clause: c.clause, relids: completedJoins(reads, c.scope, links, sjis)}
	if b, ok := c.clause.(*BinaryOp); ok {
		l, _ := relidsWithSublinks(b.Left, spans)
		r, _ := relidsWithSublinks(b.Right, spans)
		q.left, q.right = completedJoins(l, c.scope, links, sjis), completedJoins(r, c.scope, links, sjis)
	}
	return q
}

// completedJoins adds to rels both sides of the outer joins that make a
// relation of rels NULL. Only the joins inside scope count.
func completedJoins(rels, scope RelSet, links []outerChainLink, sjis []*SpecialJoinInfo) RelSet {
	for {
		before := rels
		for _, lk := range links {
			if !relsOverlap(rels, lk.nulls()) || !relsSubset(lk.preserved|lk.nullable, scope) {
				continue
			}
			if sj := outerLinkSJInfo(lk, sjis); sj != nil {
				rels |= sj.MinLefthand | sj.MinRighthand
			} else {
				rels |= lk.preserved | lk.nullable
			}
		}
		if rels == before {
			return rels
		}
	}
}

// semiQualScope reports whether the condition c of a pulled-up subquery reads a
// relation of nullable, and the relations whose joins are below it. The
// condition of an antijoin does not wait: it is applied at that join alone, which
// has the outer join in its min_lefthand.
func semiQualScope(c Expr, nullable RelSet, sjis []*SpecialJoinInfo, spans []leafSpan) (RelSet, bool) {
	rels, ok := relidsWithSublinks(c, spans)
	if !ok || !relsOverlap(rels, nullable) || sublinkReadsRow(c) {
		return 0, false
	}
	var of *SpecialJoinInfo
	for _, sj := range sjis {
		if (sj.Jointype == parser.JoinSemi || sj.Jointype == parser.JoinAnti) && relsOverlap(rels, sj.SynLefthand) &&
			relsOverlap(rels, sj.SynRighthand) && (of == nil || relsSubset(sj.SynRighthand, of.SynRighthand)) {
			of = sj
		}
	}
	if of == nil {
		return leafRangeRelSet(0, len(spans)), true
	}
	return of.SynLefthand | of.SynRighthand, of.Jointype == parser.JoinSemi
}

// delayedCondition is a condition written above the joins inside scope.
type delayedCondition struct {
	clause Expr
	scope  RelSet
}

// reconsiderFullJoins is reconsider_full_join_clause (equivclass.c): COALESCE(l,
// r) = const above l FULL JOIN r ON l = r means l = const and r = const below the
// join, and then neither it nor the join condition has to be checked. It
// returns the conditions that are left, those below the joins, and the join
// conditions that are done.
func reconsiderFullJoins(conds []delayedCondition, links []outerChainLink, spans []leafSpan) (left []delayedCondition, below []Expr, done map[Expr]bool) {
	done = map[Expr]bool{}
	work := conds
	for len(work) > 0 {
		c := work[0]
		work = work[1:]
		lk, on, l, r := mergedByFullJoin(c, links, done)
		if on == nil {
			left = append(left, c)
			continue
		}
		done[on] = true
		eq := c.clause.(*BinaryOp)
		for _, side := range []struct {
			e    Expr
			rels RelSet
		}{{l, lk.preserved}, {r, lk.nullable}} {
			d := &BinaryOp{pos: eq.pos, Op: parser.OpEq, Left: side.e, Right: eq.Right}
			if _, value, _ := coalesceIsFixed(eq); value != nil {
				d.Right = value
			}
			rs, _ := relidsOfExpr(d, spans)
			if completedJoins(rs, side.rels, links, nil) == rs && conjunctIsLocalEligible(d) && tableForCol(d, spans) >= 0 {
				below = append(below, d)
			} else {
				work = append(work, delayedCondition{d, side.rels})
			}
		}
	}
	return left, below, done
}

func constOperand(e Expr) bool {
	for {
		c, ok := e.(*CastExpr)
		if !ok {
			return isConstExpr(e)
		}
		e = c.Operand
	}
}

// coalesceIsFixed splits COALESCE(l, r) = value with a constant or a parameter.
func coalesceIsFixed(eq *BinaryOp) (*FuncCall, Expr, bool) {
	for _, side := range [][2]Expr{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
		call, ok := side[0].(*FuncCall)
		if !ok || !strings.EqualFold(call.Name, "coalesce") || len(call.Args) != 2 {
			continue
		}
		if constOperand(side[1]) || isParamOf(side[1], exprType(call.Args[0])) && isParamOf(side[1], exprType(call.Args[1])) {
			return call, side[1], true
		}
	}
	return nil, nil, false
}

// mergedByFullJoin finds the FULL JOIN whose condition l = r belongs to c, which
// is COALESCE(l, r) = const.
func mergedByFullJoin(c delayedCondition, links []outerChainLink, done map[Expr]bool) (lk outerChainLink, on, l, r Expr) {
	eq, ok := c.clause.(*BinaryOp)
	if !ok || eq.Op != parser.OpEq {
		return lk, nil, nil, nil
	}
	call, _, ok := coalesceIsFixed(eq)
	if !ok {
		return lk, nil, nil, nil
	}
	for _, lk := range links {
		if lk.jointype != parser.JoinFull || !relsSubset(lk.preserved|lk.nullable, c.scope) {
			continue
		}
		for _, on := range splitAnd(lk.pred) {
			b, isEq := on.(*BinaryOp)
			if isEq && b.Op == parser.OpEq && !done[on] && exprEqual(b.Left, call.Args[0]) && exprEqual(b.Right, call.Args[1]) {
				return lk, on, b.Left, b.Right
			}
		}
	}
	return lk, nil, nil, nil
}

// appendDelayed adds the conditions that this problem is to apply: those whose
// relations are in more than one of its items.
func (l *restrictInfoList) appendDelayed(quals []delayedQual, items []joinlistRel, spans []leafSpan) {
	inItems := func(rels RelSet) RelSet {
		var out RelSet
		for i, it := range items {
			if r := leafRangeRelSet(it.lo, it.hi); relsOverlap(rels, r) {
				out |= RelSet(1) << uint(i)
				rels &^= r
			}
		}
		if rels != 0 {
			return 0 // the enclosing problem applies it
		}
		return out
	}
	for _, q := range quals {
		relids := inItems(q.relids)
		if relLevel(relids) < 2 {
			continue
		}
		own := buildRestrictInfos([]Expr{q.clause}, 0, spans)
		ri := &restrictInfo{clause: q.clause}
		for _, o := range own.all {
			if o.clause == q.clause {
				ri = o
			}
		}
		ri.reads, _ = relidsOfExpr(q.clause, spans)
		ri.relids, ri.ecID, ri.delayed = relids, noEquivClass, true
		if ri.isEquijoin {
			ri.leftRelids, ri.rightRelids = inItems(q.left), inItems(q.right)
			if relsOverlap(ri.leftRelids, ri.rightRelids) {
				ri.isEquijoin = false
			}
		}
		l.all = append(l.all, ri)
	}
}

func delayedClauses(quals []delayedQual) []Expr {
	out := make([]Expr, len(quals))
	for i, q := range quals {
		out[i] = q.clause
	}
	return out
}

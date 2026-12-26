package optimizer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// Sublinks in the ON clause of an outer join that read only the side that can
// become NULL (pull_up_sublinks_jointree_recurse, JOIN_LEFT and JOIN_RIGHT):
// `a LEFT JOIN b ON p AND EXISTS (c)` is `a LEFT JOIN (b SEMI JOIN c) ON p`.
//
// The clause stays in the plan as written, which is what is left if the search
// fails. The search leaves out what jtPullup.onPulled names.

// onSublink is such a condition.
type onSublink struct {
	cond Expr // in the columns of the statement
	ctx  *resolveContext
	side RelSet // the relations of the join that the semi join goes to
}

// nullableOnSublinks finds them in n, whose columns start at at. nullable says that
// an outer join above can make n NULL; the inner joins in it count too then.
// Those of all other inner joins are takeInnerOnSublinks'.
func nullableOnSublinks(n Node, at int, nullable bool, ctx *resolveContext) (out []onSublink) {
	add := func(pred Expr, lo, hi int) {
		for _, c := range splitAnd(pred) {
			if sublinkBodyOf(c) == nil {
				continue
			}
			cond, ok := shiftScopeColumns(c, at)
			if !ok || !readsOnlyColumns(cond, lo, hi) {
				continue
			}
			scope := *ctx
			scope.bindings = nil
			s := onSublink{cond: cond, ctx: &scope}
			for i, b := range ctx.bindings {
				if b.offset >= lo && b.offset < hi {
					scope.bindings = append(scope.bindings, b.inChain())
					s.side |= leafRangeRelSet(i, i+1)
				}
			}
			out = append(out, s)
		}
	}
	end := at + len(n.Output())
	switch n := n.(type) {
	case *Filter:
		if nullable && n.onQual {
			add(n.Predicate, at, end)
		}
	case *Join:
		mid := at + len(n.Left.Output())
		leftNull, rightNull := nullable, nullable
		lo, hi := at, end
		switch n.Type {
		case JoinTypeInner, JoinTypeCross:
		case JoinTypeLeft:
			rightNull, lo = true, mid
		case JoinTypeRight:
			leftNull, hi = true, mid
		case JoinTypeFull:
			leftNull, rightNull = true, true
		default:
			return nil
		}
		out = nullableOnSublinks(n.Left, at, leftNull, ctx)
		if n.Lateral {
			return out
		}
		out = append(out, nullableOnSublinks(n.Right, mid, rightNull, ctx)...)
		if n.Predicate != nil && n.Type != JoinTypeFull && (nullable || lo != at || hi != end) {
			add(n.Predicate, lo, hi)
		}
	}
	return out
}

// sublinkBodyOf is the subquery of a condition that the pull-up can make a join of.
func sublinkBodyOf(c Expr) *parser.SelectStmt {
	if in, ok := anyPullupConjunct(c); ok {
		return in.Subquery
	}
	if ex, _, ok := existsPullupConjunct(c); ok {
		return ex.Subquery
	}
	return nil
}

// queryOfSublink is the innermost of the pulled up subqueries that has the sublink c,
// nil if it is the statement's own.
func queryOfSublink(c Expr, pulled []*pulledDerivedRel) *parser.SelectStmt {
	for _, r := range pulled {
		if q := queryOfSublink(c, r.inner); q != nil {
			return q
		}
		if parserExprHasNode(reflect.ValueOf(r.body), 0, func(x any) bool {
			switch x := x.(type) {
			case *parser.ExistsExpr:
				return x.Pos() == c.Pos()
			case *parser.InExpr:
				return x.Subquery != nil && x.Pos() == c.Pos()
			}
			return false
		}) {
			return r.body
		}
	}
	return nil
}

// readsOnlyColumns reports whether the columns of its own scope that e reads, also
// in sublinks, are in [lo, hi).
func readsOnlyColumns(e Expr, lo, hi int) bool {
	good := true
	newPlanRewriter(func(n Expr, depth int) (Expr, bool) {
		if x, ok := n.(*ColumnRef); ok {
			good = good && (depth > 0 || x.Index >= lo && x.Index < hi)
		}
		if x, ok := n.(*OuterColumnRef); ok {
			good = good && (depth == 0 || x.Level != depth || x.Index >= lo && x.Index < hi)
		}
		return n, false
	}).expr(e, 0)
	return good
}

// withoutOnPulled is pred without the conjuncts that the pull-up took.
func (pu *jtPullup) withoutOnPulled(pred Expr) Expr {
	if pu == nil || len(pu.onPulled) == 0 || pred == nil {
		return pred
	}
	all := splitAnd(pred)
	keep := slices.DeleteFunc(slices.Clone(all), func(c Expr) bool { return pu.onPulled[sublinkBodyOf(c)] })
	if len(keep) == len(all) {
		return pred
	}
	return combineAnd(keep)
}

// onSide puts the leaves of the pulled bodies of ON clauses into the list that has
// the side they belong to.
func (jl joinlist) onSide(side RelSet, leaves joinlist) joinlist {
	for i, it := range jl {
		if it.isLeaf() {
			continue
		}
		if it.jointype == parser.JoinFull {
			// Each side is a problem of its own.
			for k, s := range it.sub {
				own := joinlist{s}
				if !s.isLeaf() && s.jointype != parser.JoinFull {
					own = s.sub
				}
				if relsSubset(side, joinlistRelSet(own)) {
					out := slices.Clone(jl)
					out[i].sub = slices.Clone(it.sub)
					out[i].sub[k] = subItem(own.onSide(side, leaves))
					return out
				}
			}
		} else if relsSubset(side, joinlistRelSet(it.sub)) {
			out := slices.Clone(jl)
			out[i].sub = it.sub.onSide(side, leaves)
			return out
		}
	}
	return append(slices.Clone(jl), leaves...)
}

// growSides adds rels, a semi or anti join with rels pulled up into side, to the
// sides of the outer joins that have side. The joins of infos are copied. need are
// the relations of side that the join needs.
func growSides(links []outerChainLink, infos []*SpecialJoinInfo, side, need, rels RelSet) []*SpecialJoinInfo {
	for i := range links {
		if relsSubset(side, links[i].nullable) {
			links[i].nullable |= rels
		} else if relsSubset(side, links[i].preserved) {
			links[i].preserved |= rels
		}
	}
	infos = slices.Clone(infos)
	for i, sj := range infos {
		if sj == nil {
			continue
		}
		cp := *sj
		switch {
		case relsSubset(side, sj.SynRighthand):
			// make_outerjoininfo: "Lower OJ is in our RHS", which has to come first
			// if it is a semi or anti join.
			cp.SynRighthand |= rels
			cp.MinRighthand |= side | rels
		case relsSubset(side, sj.SynLefthand):
			cp.SynLefthand |= rels
			if relsOverlap(sj.MinLefthand, side) {
				cp.MinLefthand |= need | rels
			}
		default:
			continue
		}
		if cp.grownFrom == nil {
			cp.grownFrom = sj
		}
		infos[i] = &cp
	}
	return infos
}

// nulledInside reports whether an outer join inside scope can make one of rels NULL.
func nulledInside(rels, scope RelSet, links []outerChainLink) bool {
	return slices.ContainsFunc(links, func(lk outerChainLink) bool {
		return relsOverlap(rels, lk.nulls()) && relsSubset(lk.preserved|lk.nullable, scope)
	})
}

// scopeOf is the entry of c in scopes.
func (pu *jtPullup) scopeOf(c Expr) RelSet {
	if pu == nil {
		return 0
	}
	return pu.scopes[c]
}

// withoutOnBodies is pu without the bodies of ON clauses.
func (pu *jtPullup) withoutOnBodies() *jtPullup {
	if pu == nil || len(pu.onPulled) == 0 {
		return pu
	}
	cp := *pu
	cp.onPulled, cp.nLeaves = nil, 0
	cp.bodies = slices.DeleteFunc(slices.Clone(pu.bodies), func(b *jtPulledBody) bool { return b.side != 0 })
	for _, b := range cp.bodies {
		cp.nLeaves += len(b.leafScans)
	}
	return &cp
}

// inChain is b under the name that the ON clauses of its chain use.
func (b rangeBinding) inChain() rangeBinding {
	if b.chainName != "" {
		b.alias, b.pulledHidden = b.chainName, false
	}
	return b
}

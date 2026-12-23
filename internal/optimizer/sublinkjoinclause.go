package optimizer

import "strings"

// sublinkjoinclause.go — M0146-0012a slice A: a correlated scalar sublink's
// clause is a JOIN clause.
//
// PG makes a correlated SubPlan's outer references PARAM_EXEC Params whose
// `args` are this scope's Vars, so pull_varnos counts them toward the clause's
// relids (distribute_qual_to_rels, initsplan.c). TPC-H Q17's
// `l_quantity < (SELECT 0.2 * avg(l_quantity) FROM lineitem WHERE
// l_partkey = p_partkey)` therefore has relids {lineitem, part}: a join
// clause, evaluated as the Hash Join's Join Filter. goopg's relidsOfExpr does
// not see into the sublink, so the clause read {lineitem} only, could not be
// placed at the join, and was applied above the finished join tree.
//
// The rewrite below is the pre-lowering M0146-0015c slice 2 built for pulled
// bodies (rebaseQualKeptSubplans), run with no pulled body: every outer
// reference naming this scope becomes an ExecParamRef sentinel and an Arg
// ColumnRef in problem space. Args are same-scope children of the sublink, so
// relidsOfExpr counts them and translateToLayout re-bases them onto whichever
// join row the search places the clause at; lowerSubPlanParams renumbers the
// sentinels after planning.
//
// Scope of the slice: scalar sublinks only. An EXISTS or IN keeps its
// correlation in its body for the post-planning unnest and EXISTS→ANY passes,
// which read it there (a pre-lowered body has no OuterColumnRef left to read).

// preLowerSpanningScalarSublinks replaces, in place, each conjunct holding a
// correlated scalar sublink whose pre-lowered form references two or more
// relations with that pre-lowered form. A conjunct the rewrite cannot carry,
// or that stays on one relation, is left exactly as it was.
func preLowerSpanningScalarSublinks(conjuncts []Expr, spans []leafSpan, ctx *resolveContext) {
	if ctx == nil || len(spans) < 2 {
		return
	}
	// Problem space is the scope's own FROM layout only when nothing was
	// pulled up into it. A pulled-up FROM subquery's columns are no longer
	// where the sublink's outer reference recorded them (regress join's
	// `ss.y`, a placeholder for 42, would read t2.q2), and a pulled sublink
	// body widens the space; the pulled-body rebase (rebasePulledQual)
	// maps those, this pass does not.
	if len(ctx.pulledDerived) > 0 || (ctx.jtPullup != nil && ctx.jtPullup.nLeaves > 0) {
		return
	}
	for i, c := range conjuncts {
		if out, ok := preLowerSpanningScalarSublink(c, spans, ctx); ok {
			conjuncts[i] = out
		}
	}
}

func preLowerSpanningScalarSublink(c Expr, spans []leafSpan, ctx *resolveContext) (Expr, bool) {
	if !conjunctHasOnlyCorrelatedScalarSublinks(c) || anySublinkPullupCandidate(c) {
		return nil, false
	}
	cl, ok := cloneExprRefs(c, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr { return n }})
	if !ok || cl == nil {
		return nil, false
	}
	if !rebaseQualKeptSubplans(cl, nil, nil, len(ctx.schema), ctx, nil, nil) {
		return nil, false
	}
	relids, ok := relidsOfExpr(cl, spans)
	if !ok || relLevel(relids) < 2 || !sublinkArgsNameBaseRelations(cl, ctx) {
		return nil, false
	}
	return cl, true
}

// sublinkArgsNameBaseRelations reports whether every pre-lowered Arg in e
// reads a base relation of this scope. A FROM subquery or CTE binding's
// slots are the synthesized relation's (regress join's `ss.y`, a
// placeholder for 42), while its leaf may by now be the flattened body's
// scan (`t2`), so a slot there is not the column the Arg names.
func sublinkArgsNameBaseRelations(e Expr, ctx *resolveContext) bool {
	good := true
	walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			x, isSub := n.(*SubqueryExpr)
			if !isSub {
				return good
			}
			for _, a := range x.Args {
				cr, isCol := a.(*ColumnRef)
				if !isCol {
					good = false
					break
				}
				b, found := emittingBindingAt(ctx, cr.Index)
				if !found || b.rtid == 0 || b.cteRef {
					good = false
					break
				}
			}
			return good
		},
	})
	return good
}

// conjunctHasOnlyCorrelatedScalarSublinks reports whether c carries at least
// one correlated, not-yet-lowered scalar sublink and no other sublink kind.
// Like PG, goopg never decorrelates a scalar sublink (the GOOPG_SCALAR_UNNEST
// decorrelation was retired by M0147-0013), so every such sublink stays a
// SubPlan.
func conjunctHasOnlyCorrelatedScalarSublinks(c Expr) bool {
	scalar, other := false, false
	ok := walkExprRefs(c, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if x, isSub := n.(*SubqueryExpr); isSub {
				if x.Plan == nil || len(x.Args) > 0 || len(x.ParParam) > 0 || !planHasOuterRef(x.Plan) {
					other = true
				} else {
					scalar = true
				}
			} else if len(ExprSubplans(n)) > 0 {
				other = true
			}
			return !other
		},
		OnUnknown: func(Expr) { other = true },
	})
	return ok && scalar && !other
}

// exprCarriesSublink reports whether e holds a sublink at this scope. Such a
// clause is a hash key only when paramExecScalarSublinksOnly admits it, and
// never a merge key (restrictInfo.subplanKey).
func exprCarriesSublink(e Expr) bool {
	found := false
	walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if len(ExprSubplans(n)) > 0 {
				found = true
			}
			return !found
		},
	})
	return found
}

// paramExecScalarSublinksOnly reports whether every sublink e holds is a
// scalar SubPlan already lowered to PARAM_EXEC form: its outer references are
// same-scope Args (one per ParParam), and its body reads nothing from outside
// beyond those parameters. Such a SubPlan is an expression of its Args alone,
// so an equality over it can key a hash join on the side its Args come from,
// as PG hashes on `(SubPlan 1) = ps_supplycost` in TPC-H Q2 (M0146-0207).
// The executor evaluates a key against the merged row of its side, which is
// where the Args point.
func paramExecScalarSublinksOnly(e Expr) bool {
	found, ok := false, true
	walked := walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if !ok || len(ExprSubplans(n)) == 0 {
				return ok
			}
			x, isSub := n.(*SubqueryExpr)
			if !isSub || x.Plan == nil || len(x.Args) == 0 || len(x.Args) != len(x.ParParam) ||
				planHasOuterRef(x.Plan) {
				ok = false
				return false
			}
			found = true
			return true
		},
		OnUnknown: func(Expr) { ok = false },
	})
	return walked && ok && found
}

// sublinkReadsRow reports whether a sublink of e reads this scope's row through
// an OuterColumnRef. Its position is that of the statement's row and no search
// step translates it, so such a clause may only be evaluated above the searched
// tree, or with those references as Args.
func sublinkReadsRow(e Expr) bool {
	raw := false
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		for _, p := range ExprSubplans(n) {
			if !raw && planHasOuterRef(p) {
				walkPlanExprsDeep(p, 1, func(x Expr, depth int) {
					if o, ok := x.(*OuterColumnRef); ok && o.Level == depth {
						raw = true
					}
				})
			}
		}
		return !raw
	}})
	return raw
}

// lowerOuterJoinSublinks gives the sublinks in the ON conditions of outer joins
// their references to this scope as Args: such a condition has to be evaluated at
// its join, whose row has the columns in another order, or not all of them. A
// condition that cannot be rewritten stays, and the search declines it.
func lowerOuterJoinSublinks(links []outerChainLink, scans []Node, spans []leafSpan, ctx *resolveContext) {
	if len(ctx.pulledDerived) > 0 || (ctx.jtPullup != nil && ctx.jtPullup.nLeaves > 0) {
		return // see preLowerSpanningScalarSublinks
	}
	for i := range links {
		conjuncts, changed := splitAnd(links[i].pred), false
		for j, c := range conjuncts {
			if !sublinkReadsRow(c) {
				continue
			}
			cl, ok := cloneExprRefs(c, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr { return n }})
			if !ok || cl == nil || !rebaseQualKeptSubplans(cl, nil, nil, len(ctx.schema), ctx, nil, nil) ||
				sublinkReadsRow(cl) || !sublinkArgsMatchLeaves(cl, scans, spans, ctx) {
				continue
			}
			conjuncts[j], changed = cl, true
		}
		if changed {
			links[i].pred = combineAnd(conjuncts)
		}
	}
}

// sublinkArgsMatchLeaves reports whether every column that a sublink of e has as
// an Arg is the column of that position in the leaf.
func sublinkArgsMatchLeaves(e Expr, scans []Node, spans []leafSpan, ctx *resolveContext) bool {
	good := true
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		var args []Expr
		if x, ok := n.(*SubqueryExpr); ok {
			args = x.Args
		} else if x, ok := n.(*ExistsExpr); ok {
			args = x.Args
		} else if x, ok := n.(*InExpr); ok {
			args = x.Args
		}
		for _, a := range args {
			cr, isCol := a.(*ColumnRef)
			good = good && isCol
			if !good {
				break
			}
			leaf := tableForCol(cr, spans)
			good = leaf >= 0 && leaf < len(scans) && leaf < len(ctx.bindings) && ctx.bindings[leaf].offset == spans[leaf].lo
			if good {
				out, at := scans[leaf].Output(), cr.Index-spans[leaf].lo
				good = at < len(out) && strings.EqualFold(out[at].Name, cr.Name)
			}
		}
		return good
	}})
	return good
}

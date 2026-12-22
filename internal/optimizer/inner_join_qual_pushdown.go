package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// pushSingleSideQualsIntoInnerJoinInputs is the binary-join sibling of
// pushSingleSourceFiltersAfterRemap (mhj_input_rewrite.go) and the
// inner-join sibling of pushOuterQualsIntoLaterals (pushdown.go): when a
// residual `*Filter` sits directly above an INNER `*Join` and one of its
// conjuncts references columns from exactly ONE of the join's two inputs,
// a copy of that conjunct is attached to that input.
//
// This exists because goopg was evaluating a side-mixed join residual
// BEFORE the single-relation restrictions above the join had excluded the
// rows it could not cope with. TPC-DS Q75 is the witness: its final block
// self-joins the `all_sales` CTE with
//
//	AND curr_yr.d_year=2002 AND prev_yr.d_year=2002-1
//	AND CAST(curr_yr.sales_cnt AS DECIMAL(17,2))
//	    /CAST(prev_yr.sales_cnt AS DECIMAL(17,2))<0.9
//
// The CTE carries no year filter, so a `d_year = 2003` group with
// `sales_cnt = 0` reaches the hash join; goopg ran the division as the
// join residual on every matched pair and raised `division by zero`,
// while PostgreSQL never sees the zero because the two `d_year` quals are
// already applied at scan level.
//
// That is PG's architecture, not an accident of its evaluator. A qual
// referencing exactly one relation is a *restriction* clause:
// distribute_restrictinfo_to_rels
// (postgres/src/backend/optimizer/plan/initsplan.c) attaches it to that
// relation's baserestrictinfo, where it is applied by the scan; only
// clauses spanning two relations become join quals. Matching PG's qual
// PLACEMENT is therefore the fix — not a special case for division.
//
// Four load-bearing properties (docs/design/0125-0004-...md D1/D2):
//
//  1. It runs AFTER remapWithBindings, in the MHJ-output coordinate
//     space, and validates every ColumnRef POSITIONALLY BY NAME,
//     declining on any mismatch. This is RC-1b's whole lesson: the same
//     shape of pass running before the remap attributed conjuncts by
//     FROM-cumulative indices against OID-sorted offsets and pushed a
//     date_dim predicate onto `store` (TPC-DS Q47/Q50 wrong answers).
//     A path where the remap did not run degrades to post-join
//     evaluation — slower, never wrong.
//
//  2. By default it DUPLICATES rather than moves. The conjunct stays in
//     the residual Filter as well, so the transformation is idempotent
//     on the result SET (a filter applied twice selects the same rows)
//     and only the ERROR behaviour changes, intentionally, to match PG.
//     It also guarantees the chosen join ORDER cannot move as a side
//     effect. C-02c/d MOVES the conjunct (drops the residual) when the
//     copy lands with the full-path delay proof, side containment, and
//     no sibling derivation — the placed evaluation then filters exactly
//     what the residual would, once instead of twice.
//
//  3. It places the Filter on the join's INPUT node, never inside a CTE
//     body. `all_sales` is referenced twice under different restrictions;
//     rewriting the body would apply one branch's filter to both. Wrapping
//     the *CTEScan — which is a labelling wrapper the executor unwraps —
//     leaves the shared body untouched.
//
//  4. PRESERVED sides only. For an outer join, a restriction on the
//     NULLABLE side changes which rows are null-extended, and PG 18.3
//     expresses that safety through a clause's nulling-relids and
//     is_pushed_down (the old check_outerjoin_delay guard went away in
//     the nullingrels rework). goopg has no nullingrels model, so the
//     nullable side is declined outright — but the PRESERVED side needs
//     no such model, because every preserved row reaches the output
//     either matched or null-extended. M0125-0035 arm (a) widened the
//     pass from "INNER only" to that rule; joinRestrictionSides is the
//     single place it is decided.
//
// Scoping (D2) started deliberately narrow — the target input had to be
// a CTE reference and had to be the join's IMMEDIATE child — and both
// halves have since been retired against evidence:
//
//   - base-relation leaves became legal targets in M0125-0035's binary
//     arm (see innerJoinPushLeafScan for why the SmallDimension risk it
//     borrowed from Slice A does not transfer to a pass that runs last
//     and duplicates);
//   - the immediate-child restriction went in arm (a): a restriction is
//     now carried down the join spine to the deepest node that can hold
//     it (pushConjunctIntoSubtree), which is where PG files it.
func pushSingleSideQualsIntoInnerJoinInputs(n Node) Node {
	if n == nil {
		return nil
	}
	// M0145-0005 slice 5: a searched subtree is opaque to this pass, on
	// the same contract pushOneConjunct and
	// rewriteScanInputsWithSingleTablePredicates already keep (P5.9-b).
	// The search's own clause distribution placed every restriction it
	// admitted; a conjunct still above the searched root is one it
	// deliberately held there (the nullable-side and unattributable
	// guards), and planting it inside would either duplicate work the
	// costed tree already does or re-place a qual below the node whose
	// null-extension the hold exists to stay above.
	if isSearchedTree(n) {
		return n
	}
	switch x := n.(type) {
	case *Filter:
		newChild, dropSelf := pushInnerJoinInputQuals(x)
		if dropSelf {
			// C-02c: every conjunct moved below — the Filter is
			// vacuous; splice it out and keep walking the survivor.
			return pushSingleSideQualsIntoInnerJoinInputs(newChild)
		}
		x.Child = newChild
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *Join:
		x.Left = pushSingleSideQualsIntoInnerJoinInputs(x.Left)
		x.Right = pushSingleSideQualsIntoInnerJoinInputs(x.Right)
		return x
	case *NestedLoopIndexJoin:
		x.Outer = pushSingleSideQualsIntoInnerJoinInputs(x.Outer)
		x.Inner = pushSingleSideQualsIntoInnerJoinInputs(x.Inner)
		return x
	case *CTEScan:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *Project:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *Sort:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *Limit:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *Aggregate:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	case *WindowAgg:
		x.Child = pushSingleSideQualsIntoInnerJoinInputs(x.Child)
		return x
	}
	return n
}

// pushInnerJoinInputQuals applies the transformation described on
// pushSingleSideQualsIntoInnerJoinInputs to one Filter-over-Join pair.
// It is a no-op unless f.Child is a non-lateral Join of a pushable
// type (see joinRestrictionSides).
//
// The Filter-over-Join ENTRY shape is deliberate even though
// pushConjunctIntoSubtree can attach below any node: a Filter sitting
// directly on a CTE reference or a leaf already applies the conjunct
// exactly where PG would, so descending there would only stack a
// second, redundant Filter and churn the plan text.
// pushInnerJoinInputQuals applies the transformation described on
// pushSingleSideQualsIntoInnerJoinInputs to one Filter-over-Join pair,
// returning the replacement child and whether the Filter itself is
// vacuous afterwards (every conjunct moved below — C-02c).
func pushInnerJoinInputQuals(f *Filter) (Node, bool) {
	if f == nil {
		return nil, false
	}
	if f.Predicate == nil {
		return f.Child, false
	}
	switch child := f.Child.(type) {
	case *Join:
		if _, _, pushable := joinRestrictionSides(child); !pushable {
			return f.Child, false
		}
		// M0145-0005 slice 5: do not push INTO a searched subtree. Every
		// conjunct in f.Predicate above a searched root is one the seam
		// deliberately held there (the nullable-side or unattributable
		// guard) — the searched tree's own clause distribution already
		// placed what it admitted. The residual keeps all of them.
		if isSearchedTree(child) {
			return f.Child, false
		}
		var kept []Expr
		for _, c := range splitAnd(f.Predicate) {
			repl, ok, tr := pushConjunctIntoSubtreeTracedNoSearched(child, c, true)
			if !ok {
				kept = append(kept, c)
				continue
			}
			f.Child = repl
			if tr.proven && !tr.planted {
				// C-02c/d MOVE: the copy landed with the full-path delay
				// proof and no sibling derivation was seeded — drop the
				// original from the residual (no notePushedBelow: nothing
				// is duplicated, and the descendant prices the placed
				// conjunct exactly once by construction). C-02d admits
				// descents that crossed a preserved-side outer link; see
				// pushTrace for why that needs no separate veto.
				continue
			}
			// Legacy COPY (property 2): the conjunct is DUPLICATED —
			// the residual keeps it, so only the error behaviour
			// changes. Record the duplication so `filterSelectivity`
			// charges it once.
			kept = append(kept, c)
			f.notePushedBelow(c)
		}
		if len(kept) == 0 {
			return f.Child, true
		}
		if len(kept) != len(splitAnd(f.Predicate)) {
			f.Predicate = combineAnd(kept)
		}
		return f.Child, false
	}
	return f.Child, false
}

// notePushedBelow records that conjunct `c` of f.Predicate has been
// duplicated onto a descendant, so the descendant's own estimate already
// charges it. Idempotent: both pushdown passes are re-walk safe
// (pushConjunctIntoSubtree's exprEqual guard), so a second walk must not
// grow the list.
func (f *Filter) notePushedBelow(c Expr) {
	for _, seen := range f.PushedBelow {
		if seen == c || exprEqual(seen, c) {
			return
		}
	}
	f.PushedBelow = append(f.PushedBelow, c)
}

// pricedBelow reports whether conjunct c is one this Filter has already
// charged at a descendant. Matched by `exprEqual` rather than pointer
// identity because a later rewriter may clone the predicate wholesale
// (cloneExprForShift and the posMap passes both do); identity alone would
// silently go stale and restore the double-charge.
func (f *Filter) pricedBelow(c Expr) bool {
	for _, seen := range f.PushedBelow {
		if seen == c || exprEqual(seen, c) {
			return true
		}
	}
	return false
}

// `pushResidualQualsIntoMHJTables` and `mhjResidualConjunctTable` were the
// `*MultiHashJoin` arm of `pushInnerJoinInputQuals` (M0125-0046), deleted with
// the node by M0127-P6.2. They handled the conjunct that fell between two
// stools when packing replaced a join chain: `pushOneConjunct` had never AND'd
// it onto a join predicate, so the packer's `extras` capture (join-predicate
// conjuncts only) missed it and it stayed above the packed node, leaving TPC-DS
// Q47's `ca_state IN ('IL','TX','ME')` un-pushed and customer_address scanned
// whole. The binary `*Join` arm above is the surviving path and keeps both
// load-bearing properties: the conjunct is DUPLICATED, not moved, and it is
// attributed to a unique input by validating each ColumnRef positionally
// against that input's schema by name.

// joinRestrictionSides reports which of a join's inputs may receive a
// copy of a restriction clause that sits ABOVE the join, and whether
// this join kind participates at all.
//
// This is property 4 of pushSingleSideQualsIntoInnerJoinInputs, refined
// by M0125-0035 arm (a) from "INNER only" to "every side PG would call
// preserved":
//
//   - INNER / CROSS — both inputs. A CROSS join is an inner join whose
//     predicate is absent (or was demoted to a residual Filter, which is
//     precisely the M0125-0034 C1 shape), so a single-side restriction is
//     as safe there as on any inner join, and it is worth far more: it
//     shrinks an input of a Cartesian product.
//   - LEFT — the LEFT (preserved) input only. Every preserved-side row
//     reaches the join output at least once, either matched or
//     null-extended, and the restriction does not mention the nullable
//     side, so removing a preserved row before the join removes exactly
//     the output rows the Filter above would have removed. This needs no
//     nullingrels model, which is why it is safe here while the nullable
//     side is not: a restriction on the NULLABLE side would delete rows
//     that the join would otherwise have null-extended and kept. (PG
//     reaches the same place from the other direction — a strict WHERE
//     qual on the nullable side lets reduce_outer_joins turn the join
//     into an inner join first; goopg has no strictness model either, so
//     it declines.)
//   - RIGHT — mirror image: the RIGHT input only.
//   - FULL — neither input is preserved.
//   - SEMI / ANTI — declined for a second, independent reason: their
//     Output() is Left's layout alone (see Join.Output), so the
//     leftWidth/totalWidth coordinate arithmetic below does not describe
//     the space the Filter's ColumnRefs live in.
//
// A LATERAL join is declined whatever its type: its right side is
// re-opened per outer row and is owned by pushOuterQualsIntoLaterals,
// which has its own outer-side contract.
func joinRestrictionSides(j *Join) (left, right, pushable bool) {
	if j == nil || j.Lateral {
		return false, false, false
	}
	switch j.Type {
	case JoinTypeInner, JoinTypeCross:
		return true, true, true
	case JoinTypeLeft:
		return true, false, true
	case JoinTypeRight:
		return false, true, true
	}
	return false, false, false
}

// pushConjunctIntoSubtree attaches a copy of conjunct c — expressed in
// n's OWN coordinate space — to the deepest node of n's subtree that a
// PG restriction clause would reach, and returns the replacement for n.
//
// PG's analogue is distribute_restrictinfo_to_rels
// (postgres/src/backend/optimizer/plan/initsplan.c), which files a
// single-relation restriction directly on that relation's
// baserestrictinfo no matter how deep the join tree above it is. The
// original M0125-0004 pass stopped at the join's immediate input, so a
// restriction only ever reached a leaf that happened to be a direct
// child of the join carrying the residual Filter. Descending is what
// lets a conjunct cross the join spine that TPC-DS builds above a
// dimension table.
//
// The recursion is coordinate-correct by construction: a Filter does not
// change its child's Output(), and shiftConjunctForInput re-bases the
// copy into the chosen input's space before the next level sees it.
// pushTrace carries the C-02c/d move proof across one copy descent:
// proven = every crossed OJ link passed the delay test with complete
// attribution throughout; planted = deriveConst seeded a sibling copy
// during this descent (vetoes the move — the derivation's soundness
// proof assumes the residual masks match→null-extension flips).
//
// C-02d: there is deliberately no "crossed an outer link" veto. A descent
// can only ENTER a preserved side — `joinRestrictionSides` answers
// left-only for LEFT and right-only for RIGHT (and refuses FULL, SEMI,
// ANTI and LATERAL outright) — and `proven` additionally requires the
// conjunct not to reach that link's nullable side. The two together mean
// a crossed outer link is always a preserved-side descent by a qual that
// reads only preserved-side columns, which is exactly the case where
// placing below and filtering above select the same rows: a preserved
// row rejected below produces no join row at all (matched or
// null-extended), and every join row it would have produced is one the
// residual above would have rejected on the same, un-extended values.
// That is PG filing a single-relation restriction into the relation's
// `baserestrictinfo` (postgres/src/backend/optimizer/plan/initsplan.c
// distribute_restrictinfo_to_rels).
type pushTrace struct {
	proven  bool
	planted bool
	// noSearched marks the descent as statement-level: a searched
	// subtree is then an opaque boundary the conjunct may not cross
	// (M0145-0005 slice 5 — see pushConjunctTraced's entry check). The
	// zero value keeps the CTE-inline caller permissive, because its
	// pushes originate OUTSIDE the body's scope and deliberately cross
	// the searched boundary (R42: the boundary Project arm).
	noSearched bool
	// cteMove marks a descent that started at a single-reference CTE's
	// residual Filter (pushFilterQualsThroughCTEScan). There every
	// ColumnRef is named from the schemas it was remapped through, so the
	// *Project arm's name checks run on both hops and it may keep the
	// proof when the conjunct has no unnamed ref (M0146-0007b). The join
	// pass never sets it and stays placement-only across a projection.
	cteMove bool
}

func pushConjunctIntoSubtree(n Node, c Expr) (Node, bool) {
	repl, ok, _ := pushConjunctIntoSubtreeTraced(n, c)
	return repl, ok
}

func pushConjunctIntoSubtreeNoSearched(n Node, c Expr, noSearched bool) (Node, bool) {
	repl, ok, _ := pushConjunctIntoSubtreeTracedNoSearched(n, c, noSearched)
	return repl, ok
}

// pushConjunctIntoSubtreeTraced is pushConjunctIntoSubtree with the C-02c
// move proof reported. Copy mechanics are byte-identical to legacy in
// every case (declines, derivations, placements); only the report is new.
func pushConjunctIntoSubtreeTraced(n Node, c Expr) (Node, bool, pushTrace) {
	return pushConjunctIntoSubtreeTracedNoSearched(n, c, false)
}

func pushConjunctIntoSubtreeTracedNoSearched(n Node, c Expr, noSearched bool) (Node, bool, pushTrace) {
	st := &pushTrace{proven: true, noSearched: noSearched}
	repl, ok := pushConjunctTraced(n, c, st)
	return repl, ok, *st
}

// pushConjunctIntoNLI places a conjunct below a NestedLoopIndexJoin, the
// parameterised-nest-loop analogue of the *Join arm. A conjunct reading
// only OUTER columns descends into Outer — the preserved side for every
// NLI join type (INNER, LEFT, SEMI, ANTI). One reading only INNER columns
// of an INNER join joins the probe's own residual (IndexScan /
// IndexOnlyScan.Cond, the `Filter:` PG prints on the inner Index Scan),
// in the scan's output coordinates; the probe is mutated in place, so
// InnerMemo.Child, which aliases it, stays consistent. SEMI/ANTI emit the
// outer schema only, so an inner reference cannot occur there. The move
// proof follows the *Join arm's containment rule: every identity the
// conjunct reads must lie inside the side it enters. M0146-0007c.
func pushConjunctIntoNLI(x *NestedLoopIndexJoin, c Expr, st *pushTrace) (Node, bool) {
	if x.Outer == nil || x.Inner == nil {
		return x, false
	}
	joinOut := x.Output()
	outW := len(x.Outer.Output())
	inner, outer, bad := false, false, false
	okWalk := walkExprRefs(c, scopeVeto, exprVisitor{
		Visit: func(e Expr) bool {
			if bad {
				return false
			}
			// Built on walkExprRefs; the per-node checks are plain
			// assertions, not a hand-written Expr switch (RC-1a inventory).
			if _, isOuter := e.(*OuterColumnRef); isOuter {
				bad = true
				return false
			}
			if _, isFunc := e.(*FuncCall); isFunc {
				bad = true
				return false
			}
			r, isCol := e.(*ColumnRef)
			if !isCol {
				return true
			}
			if r.Index < 0 || r.Index >= len(joinOut) ||
				(r.Name != "" && !strings.EqualFold(joinOut[r.Index].Name, r.Name)) {
				bad = true
				return false
			}
			if r.Index < outW {
				outer = true
			} else {
				inner = true
			}
			return true
		},
	})
	if !okWalk || bad || inner == outer {
		return x, false
	}
	target, delta := x.Outer, 0
	if inner {
		if x.Type != JoinTypeInner || len(joinOut) != outW+len(x.Inner.Output()) {
			return x, false
		}
		target, delta = x.Inner, -outW
	}
	qrel, okQ := qualSrcRelSet(c)
	side, okS := outputRelSet(target.Output())
	if !okQ || !okS || qrel == 0 || qrel&^side != 0 {
		st.proven = false
	}
	local, ok := shiftConjunctForInput(c, delta)
	if !ok {
		return x, false
	}
	if outer {
		repl, ok := pushConjunctTraced(x.Outer, local, st)
		if !ok {
			return x, false
		}
		x.Outer = repl
		return x, true
	}
	add := func(cond *Expr) {
		for _, have := range splitAnd(*cond) {
			if exprEqual(have, local) {
				// A pre-existing equal copy's proof is unknown here.
				st.proven = false
				return
			}
		}
		if *cond == nil {
			*cond = local
			return
		}
		*cond = combineAnd([]Expr{*cond, local})
	}
	switch p := x.Inner.(type) {
	case *IndexScan:
		add(&p.Cond)
	case *IndexOnlyScan:
		add(&p.Cond)
	default:
		return x, false
	}
	return x, true
}

// conjunctRefsAllNamed reports whether every ColumnRef in c carries a
// name, i.e. whether remapConjunctThroughProjection's positional name
// check ran for all of them.
func conjunctRefsAllNamed(c Expr) bool {
	named := true
	walkExprTree(c, func(e Expr) {
		if cr, ok := e.(*ColumnRef); ok && cr.Name == "" {
			named = false
		}
	})
	return named
}

func pushConjunctTraced(n Node, c Expr, st *pushTrace) (Node, bool) {
	// M0145-0005 slice 5: a statement-level descent stops at a searched
	// subtree — the search's own clause distribution already placed
	// every qual it admitted inside, and a conjunct it held above is
	// held for a reason (the nullable-side or unattributable guard) that
	// planting it below would silently violate. The CTE-inline path
	// calls with noSearched=false because its conjunct arrives from
	// OUTSIDE the body's scope — the body's search never saw it — so
	// crossing the boundary is the qual pushdown PG performs at parse
	// level (R42's measured witness).
	if st.noSearched && isSearchedTree(n) {
		return n, false
	}
	switch x := n.(type) {
	case *Filter:
		// Descend past a Filter only when its child is a Join. If the
		// child is a terminal target, ANDing into THIS Filter is both
		// the shorter plan and the idempotence guard below; recursing
		// would wrap the leaf a second time on every re-walk.
		if _, isJoin := x.Child.(*Join); isJoin {
			repl, ok := pushConjunctTraced(x.Child, c, st)
			if ok {
				x.Child = repl
			}
			return x, ok
		}
		if !innerJoinPushEligibleInput(x.Child) {
			return n, false
		}
		// A Filter's LeafLocal describes the coordinate convention of
		// its whole predicate, so a conjunct may only join one whose
		// convention already matches what this pass would have set.
		// Fail-closed: a mismatch declines instead of mixing two
		// coordinate spaces inside one AND-chain.
		if x.LeafLocal != innerJoinPushLeafScan(x.Child) {
			return n, false
		}
		// IDEMPOTENCE. A planned subtree is walked again when an
		// enclosing scope's planSelect reaches this pass with the
		// subtree already embedded, so without this guard the same
		// conjunct ANDs in once per enclosing scope — TPC-DS Q69
		// printed `d_year = 2002 AND d_moy >= 1 AND d_moy <= 3` TWICE
		// on each date_dim scan. Harmless for the result set (a filter
		// applied twice selects the same rows) but it costs a
		// re-evaluation per row and diverges from PG's plan text.
		// exprEqual is FAIL-CLOSED, so an undecidable conjunct degrades
		// to the old duplicate, never to a dropped qual.
		for _, have := range splitAnd(x.Predicate) {
			if exprEqual(have, c) {
				// C-02c: a pre-existing equal copy's proof is unknown to
				// this descent (it may be a legacy unproven copy) — keep
				// the residual rather than dropping it on unknown proof.
				st.proven = false
				return n, true
			}
		}
		x.Predicate = combineAnd([]Expr{x.Predicate, c})
		return x, true

	case *Project:
		// R42/K76: the descent must be able to cross a projection, because
		// the PG-shaped search's boundary republishes binding order through
		// one. Before R41 every CTE body carrying this shape DECLINED the
		// search, so the legacy tree it fell back to had no `Project`
		// between a join and its scan and this arm was unreachable — the
		// gap is old, not new. Measured when it became reachable: TPC-DS
		// Q78's three `date_dim` scans lost `Filter: (d_year = 1998)`
		// (rows 149 -> 73049), a qual-placement divergence from PG, whose
		// own plan carries that restriction.
		//
		// Fail closed on the two shapes `remapConjunctThroughProjection`
		// cannot judge, BEFORE calling it:
		//
		//   - IsolatedScope: these wrap an isolated subquery scope whose
		//     targets are inner-indexed then outer-relabeled (plan.go), so
		//     they must not be remapped against outer coordinates.
		//     `upper_narrow_chain.go` refuses them verbatim for the same
		//     reason. Today they are contained only by ACCIDENT — a
		//     view-rename Project declines because the view and body column
		//     names differ, which stops working the moment they match.
		//   - a Targets/Output length disagreement, which would let the
		//     remap's index checks pass against the wrong layout. The
		//     sibling `*Aggregate` arm (cte_inline_pushdown.go) and
		//     `upper_narrow_chain.go` both assert this.
		if x.IsolatedScope || x.Child == nil || len(x.Output()) != len(x.Targets) {
			return n, false
		}
		mapped, ok := remapConjunctThroughProjection(c, x.Output(), x.Targets, x.Child.Output())
		if !ok {
			return n, false
		}
		// R42 is PLACEMENT-ONLY, and this line is what makes it so.
		//
		// `st.proven` has exactly one consumer — `if tr.proven &&
		// !tr.planted { continue }` in pushSingleSideQualsIntoInnerJoinInputs
		// — which DELETES the conjunct from the residual Filter. Leaving
		// `st` untouched here would be logically defensible (a projection
		// crosses no outer join, so it cannot invalidate a delay proof) and
		// operationally backwards: today this shape returns false and the
		// qual is unconditionally KEPT, so an arm that returns true with
		// `proven` intact would newly enable a residual-dropping MOVE on a
		// whole class of trees.
		//
		// That move's soundness would rest entirely on the remap being
		// exact, and the remap has two fail-OPEN seams: it skips the
		// self-side name check for an UNNAMED ref (and unnamed refs do
		// occur — innerJoinPushTarget records the same), and its index
		// checks assume the layout the length guard above now enforces.
		// The length seam is closed; the unnamed-ref seam is why the move
		// stays off. Enabling it is a separate round with its own proof.
		if !st.cteMove || !conjunctRefsAllNamed(c) {
			st.proven = false
		}
		repl, ok := pushConjunctTraced(x.Child, mapped, st)
		if !ok {
			return n, false
		}
		// In-place, exactly as the *Join arm below assigns x.Left/x.Right:
		// "copies by default" in this pass means the CONJUNCT is duplicated
		// (kept above AND planted below), never that nodes are copied. The
		// real prerequisite is expression freshness, and
		// remapConjunctThroughProjection supplies it by ending in
		// cloneExprRefs — so what is planted below never aliases the
		// residual's `c`. Passing `c` through unchanged would have aliased
		// the caller's own expression on the CTE entry path, whose entry
		// node is a *Filter rather than a *Join.
		x.Child = repl
		return x, true

	case *Gather:
		// O15 (M0137-0016): a Gather is a single-child pass-through — its
		// Output() is exactly Child.Output() (NewGather), unlike *Join, so
		// no coordinate shift and no side/preservation gate apply, and
		// unlike *Project there is no remap to fail closed on. Without
		// this arm the descent fell through to the terminal-target check
		// below and declined at any Gather boundary, silently keeping a
		// PG-placeable restriction as a post-parallel residual — the same
		// defect class as R56's Q78 loss (three `Filter:` lines dropped
		// with sweep checksums still green): a values-only gate cannot see
		// a qual-placement divergence from PG.
		//
		// M0146-0005aq: only a parallel-safe conjunct crosses. Below the
		// Gather it runs inside every worker, which PG never allows for a
		// restricted or unsafe qual (consider_parallel), and a SubPlan over
		// its own Gather would nest parallel plans inside workers.
		if !gatherPushableConjunct(c) {
			return n, false
		}
		repl, ok := pushConjunctTraced(x.Child, c, st)
		if !ok {
			return n, false
		}
		x.Child = repl
		return x, true

	case *NestedLoopIndexJoin:
		// M0146-0007c: CTE-path descents only — the join pass keeps its
		// existing NLI decline (a separate round, ledgered).
		if !st.cteMove {
			return n, false
		}
		return pushConjunctIntoNLI(x, c, st)

	case *Join:
		leftOK, rightOK, pushable := joinRestrictionSides(x)
		if !pushable {
			return n, false
		}
		leftWidth := len(x.Left.Output())
		side, ok := innerJoinPushTarget(c, x, leftWidth)
		if !ok {
			return n, false
		}
		target, delta := x.Left, 0
		if side == sideRight {
			if !rightOK {
				return n, false
			}
			target, delta = x.Right, -leftWidth
		} else if !leftOK {
			return n, false
		}
		// M0125-0035 EC arm: while c descends into its own side, a
		// `col = const` conjunct also seeds the OTHER side through this
		// join's own equality clauses (see deriveConstAcrossJoinEquality
		// for why that is safe even on a nullable side this function
		// would otherwise refuse to touch).
		if deriveConstAcrossJoinEquality(x, c, side, leftWidth, st.noSearched) {
			st.planted = true
		}
		// C-02c/d: record the per-link move proof (conjunctive over the
		// descent). Incomplete attribution cannot prove — keep the
		// residual (copy). No early return: copy mechanics stay
		// byte-identical to legacy whatever the proof says.
		//
		// Two requirements, deliberately both:
		//
		//  1. NEGATIVE — the conjunct must not reach this link's nullable
		//     side (`delayedAboveOJ`), which is the null-extension test.
		//  2. POSITIVE — every identity the conjunct reads must lie
		//     INSIDE the side being descended into. Requirement 1 alone
		//     leaves two holes, because the side was chosen from
		//     `ColumnRef.Index` while the proof speaks `SourceTableIdx`:
		//     at an INNER/CROSS link `delayedAboveOJ` returns false
		//     without inspecting the qual at all, and
		//     `innerJoinPushTarget` skips its positional name check for
		//     an unnamed ref. Containment makes the design's sentence
		//     ("a qual reading only the columns of the side it descends
		//     into") literally true rather than true by the conjunction
		//     of two different notions of identity, and it fails closed
		//     on a SourceTableIdx pointing outside this join tree.
		//
		// A conjunct that reads NO relation (`qrel == 0`, a bare
		// constant) is unprovable rather than vacuously proven:
		// `innerJoinPushTarget` refuses column-free conjuncts today, so
		// this is unreachable, but the ledgered `pseudoconstant` work
		// would make it reachable and a vacuous proof would then be a
		// silent move. Fail closed instead of relying on that coupling.
		if qsj, ok := planJoinDelaySJI(x); ok {
			qrel, okQ := qualSrcRelSet(c)
			side, okS := outputRelSet(target.Output())
			switch {
			case !okQ || !okS || qrel == 0:
				st.proven = false
			case qrel&^side != 0:
				st.proven = false
			default:
				st.proven = st.proven && !delayedAboveOJ(qrel, qsj)
			}
		} else {
			st.proven = false
		}
		local, ok := shiftConjunctForInput(c, delta)
		if !ok {
			return n, false
		}
		repl, ok := pushConjunctTraced(target, local, st)
		if !ok {
			return n, false
		}
		if side == sideRight {
			x.Right = repl
		} else {
			x.Left = repl
		}
		return x, true
	}

	// D2 scoping: a CTE reference or a base-relation leaf is a legal
	// terminal target (see innerJoinPushEligibleInput for why the leaf
	// arm is safe here but not in Slice A).
	if !innerJoinPushEligibleInput(n) {
		return n, false
	}
	// LeafLocal follows the target: above a base-relation leaf the
	// shifted conjunct is in leaf coordinates (M0077-0001), which is
	// exactly what the flag asserts. A CTE reference keeps the
	// M0125-0004 behaviour (flag clear).
	return &Filter{
		pos:       c.Pos(),
		Child:     n,
		Predicate: c,
		LeafLocal: innerJoinPushLeafScan(n),
	}, true
}

// innerJoinPushEligibleInput reports whether a Join input may be wrapped
// in a pushed Filter. See D2 on pushSingleSideQualsIntoInnerJoinInputs:
// a base-relation leaf must NOT be a target, because it is a candidate
// member of a MultiHashJoin subset whose plans are snapshot-pinned and
// whose filter placement is governed by the SmallDimension gate.
func innerJoinPushEligibleInput(n Node) bool {
	switch n.(type) {
	case *CTEScan, *MaterializedCTEScan:
		return true
	}
	return innerJoinPushLeafScan(n)
}

// innerJoinPushLeafScan reports whether `n` is a base-relation leaf —
// a node whose Output() is exactly one relation's columns.
//
// D2 originally admitted CTE references ONLY, reasoning that "pushing
// filters toward base-relation leaves is exactly what
// shouldAttachLocalFiltersBeforeSearch withholds behind its SmallDimension guard".
// M0125-0035 retired that half of the scoping, because the two passes do
// not do the same thing:
//
//   - Slice A (shouldAttachLocalFiltersBeforeSearch → partitionConjunctsForJoinPlanning)
//     MOVES a conjunct out of the DP's input BEFORE enumeration, so it
//     changes the join ORDER as well as the qual placement. That is what
//     "Slice A regresses Q8 / Q21 from PASS to CANCEL" recorded, and why
//     its rollout stays gated and snapshot-pinned.
//   - This pass runs LAST (planner.go, after remapWithBindings and
//     pushSingleSourceFiltersAfterRemap) and copies by default
//     (property 2; C-02c/d moves on proven paths). The join order is
//     already fixed when it runs, so admitting a leaf changes what a
//     scan EMITS, never which join is built first.
//
// A Filter wrapping such a leaf carries LEAF-LOCAL ColumnRefs by the
// M0077-0001 convention — attachRelationLocalFilters sets the same flag
// on the same shape — and shiftConjunctForInput has already put the
// duplicated conjunct in the input's own coordinate space, so the two
// agree.
func innerJoinPushLeafScan(n Node) bool {
	switch n.(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan, *ForeignScan:
		return true
	}
	return false
}

// innerJoinPushTarget reports which single Join input covers every
// ColumnRef in c, validating each reference positionally by name against
// that input's output schema. The second result is false when the
// conjunct is not pushable at all — refs spanning both inputs, refs out
// of the join's width, a name that does not match the position it
// claims, an outer-scope reference, a sublink, a function call
// (see below), or an expression kind exprChildSlots does not enumerate.
//
// Function calls are declined because goopg's planner has no volatility
// model (there is no provolatile lookup in this package). Property 2
// duplicates the conjunct, so a volatile function would be evaluated
// once per input row AND once per matched pair; `random() < 0.5` applied
// twice does not select the same rows. Deferred with a ledger row —
// pushing an IMMUTABLE call is sound and is what PG does.
func innerJoinPushTarget(c Expr, j *Join, leftWidth int) (joinSide, bool) {
	leftOut := j.Left.Output()
	rightOut := j.Right.Output()
	totalWidth := leftWidth + len(rightOut)
	target := sideUnknown
	bad := false
	// scopeVeto aborts on any inner-plan child (SubqueryExpr,
	// ExistsExpr, MultiAssignSubq*), matching walkColumnRefsImpl's
	// onOuter contract; an unenumerated Expr kind aborts too, because
	// walkExprRefs is fail-closed. *OuterColumnRef is a childless leaf
	// in exprChildSlots, so it is NOT covered by the veto and must be
	// rejected here by hand.
	okWalk := walkExprRefs(c, scopeVeto, exprVisitor{
		Visit: func(e Expr) bool {
			if bad {
				return false
			}
			switch x := e.(type) {
			case *OuterColumnRef, *FuncCall:
				_ = x
				bad = true
				return false
			case *ColumnRef:
				idx := x.Index
				if idx < 0 || idx >= totalWidth {
					bad = true
					return false
				}
				s := sideLeft
				out, local := leftOut, idx
				if idx >= leftWidth {
					s, out, local = sideRight, rightOut, idx-leftWidth
				}
				// Positional name validation (property 1).
				if x.Name != "" && !strings.EqualFold(out[local].Name, x.Name) {
					bad = true
					return false
				}
				if target == sideUnknown {
					target = s
				} else if target != s {
					bad = true
					return false
				}
			}
			return true
		},
	})
	if !okWalk || bad || target == sideUnknown {
		return sideUnknown, false
	}
	return target, true
}

// deriveConstAcrossJoinEquality is goopg's bounded analogue of PG's
// equivalence-class constant propagation (postgres/src/backend/
// optimizer/path/equivclass.c, generate_implied_equalities_for_column):
// when a `col = const` restriction descends through a join whose own
// predicate contains an equality `col = col'` linking it to a column of
// the OTHER input, the matched pairs of this join provably satisfy
// `col' = const` too, so a derived copy is seeded into that other input.
//
// TPC-DS Q78 is the witness and the reason the CTE-body pass alone
// could not meet the item's acceptance: `ss_sold_year = 1998` descends
// the preserved spine to the `ss` reference (and from there into the
// body, down to `date_dim`), but the `ws` and `cs` channels hang off
// the NULLABLE sides of two `LEFT JOIN ... ON ws_sold_year =
// ss_sold_year AND ...`, which joinRestrictionSides rightly refuses for
// the ORIGINAL conjunct. PG still filters all three channels by
// `d_year = 1998`, and this derivation is how: `ws_sold_year = 1998`
// holds for every ws row that can MATCH (matching requires
// ws_sold_year = ss_sold_year, and c holds on the preserved side), so
// pre-filtering the nullable input removes only rows that were headed
// for no-match — the preserved rows they would not have matched are
// null-extended exactly as before. This is the one shape where seeding
// a nullable side needs no nullingrels model.
//
// Soundness at depth: c may have descended several joins below the
// residual Filter that owns it. Property 2 (duplicate-never-move)
// keeps the original conjunct in that residual, so any pair this join
// emits whose preserved half violates c is discarded above regardless
// of whether the derived filter changed a match into a null-extension
// on the way.
//
// Fail-closed bounds: the conjunct must be a bare `ColumnRef = const`
// (isConstantPlanExpr excludes ColumnRefs, sublinks and FuncCalls, so
// no volatility or scope question arises); the join equality must be
// between two bare ColumnRefs validated positionally by name (property
// 1); and the two columns must agree on type name — goopg has no
// opfamily model, and cross-type equality transitivity is exactly what
// PG makes the opfamily prove.
//
// Reports whether any derived copy was planted (C-02c: a planted
// derivation vetoes dropping the original — the derivation's soundness
// proof assumes the residual masks match→null-extension flips).
func deriveConstAcrossJoinEquality(j *Join, c Expr, side joinSide, leftWidth int, noSearched bool) (planted bool) {
	if j.Predicate == nil {
		return false
	}
	eq, ok := c.(*BinaryOp)
	if !ok || eq.Op != parser.OpEq {
		return false
	}
	colRef, okc := eq.Left.(*ColumnRef)
	constOperand := eq.Right
	if !okc {
		colRef, okc = eq.Right.(*ColumnRef)
		constOperand = eq.Left
	}
	if !okc || !isConstantPlanExpr(constOperand) {
		return false
	}
	leftOut, rightOut := j.Left.Output(), j.Right.Output()
	validRef := func(cr *ColumnRef) bool {
		out, local := leftOut, cr.Index
		if cr.Index >= leftWidth {
			out, local = rightOut, cr.Index-leftWidth
		}
		if local < 0 || local >= len(out) {
			return false
		}
		return cr.Name == "" || strings.EqualFold(out[local].Name, cr.Name)
	}
	for _, jc := range splitAnd(j.Predicate) {
		peq, ok := jc.(*BinaryOp)
		if !ok || peq.Op != parser.OpEq {
			continue
		}
		a, aok := peq.Left.(*ColumnRef)
		b, bok := peq.Right.(*ColumnRef)
		if !aok || !bok {
			continue
		}
		var match, other *ColumnRef
		switch colRef.Index {
		case a.Index:
			match, other = a, b
		case b.Index:
			match, other = b, a
		default:
			continue
		}
		matchOnLeft := match.Index < leftWidth
		otherOnLeft := other.Index < leftWidth
		// The pair must span the two inputs, with the matched column on
		// c's own side.
		if matchOnLeft == otherOnLeft || (side == sideLeft) != matchOnLeft {
			continue
		}
		if !validRef(match) || !validRef(other) {
			continue
		}
		if !strings.EqualFold(match.Type.Name, other.Type.Name) {
			continue
		}
		// Re-point c's single ColumnRef at the other side's column; the
		// clone keeps the comparison node (and its ResultType) intact.
		// The name is taken from the SCHEMA position, not the predicate's
		// ref, so the deeper descent's positional-name validation checks
		// something real even when the predicate ref carried no name.
		var otherName string
		if otherOnLeft {
			otherName = leftOut[other.Index].Name
		} else {
			otherName = rightOut[other.Index-leftWidth].Name
		}
		derived, ok := cloneExprRefs(c, scopeVeto, exprRewriter{
			Rewrite: func(e Expr) Expr {
				if cr, isCR := e.(*ColumnRef); isCR {
					cr.Index = other.Index
					cr.Name = otherName
					cr.Type = other.Type
					cr.SourceTableIdx = other.SourceTableIdx
				}
				return e
			},
		})
		if !ok {
			continue
		}
		target, delta := j.Left, 0
		if !otherOnLeft {
			target, delta = j.Right, -leftWidth
		}
		local, ok := shiftConjunctForInput(derived, delta)
		if !ok {
			continue
		}
		if repl, ok := pushConjunctIntoSubtreeNoSearched(target, local, noSearched); ok {
			if otherOnLeft {
				j.Left = repl
			} else {
				j.Right = repl
			}
			planted = true
		}
	}
	return planted
}

// shiftConjunctForInput returns a deep copy of c with every
// ColumnRef.Index shifted by delta, so the copy reads in the target
// input's own coordinate space. The copy is essential: c stays in the
// residual Filter on copy paths (property 2; C-02c drops it on proven
// moves), and planner expression nodes are shared far more often than
// they look.
func shiftConjunctForInput(c Expr, delta int) (Expr, bool) {
	if delta == 0 {
		return cloneExprRefs(c, scopeVeto, exprRewriter{})
	}
	return cloneExprRefs(c, scopeVeto, exprRewriter{
		Rewrite: func(e Expr) Expr {
			if cr, ok := e.(*ColumnRef); ok {
				cr.Index += delta
			}
			return e
		},
	})
}

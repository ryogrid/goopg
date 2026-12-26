package optimizer

import (

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// pulledsublink.go: a sublink that stays a SubPlan inside a pulled-up qual.
//
// PG's pull_up_sublinks_qual_recurse converts the OUTER sublink first and
// leaves a nested sublink it cannot (or must not) convert as a SubPlan inside
// the pulled-up qual — `a … EXISTS (b … EXISTS (c WHERE c.x = a.y AND
// c.z = b.w))` plans as `Hash Semi Join` with the inner EXISTS in the Join
// Filter (see docs/design/0100-0149/m0146-0015c-nested-exists-scopes.md and
// analysis/m0146/m0146-0015c/pg-oracle.txt). The correlation then comes from the
// join row: lowerSublink makes the escaping references of the kept plan
// parameters whose Args are columns of the join problem, so the clause's relset
// has them and translateToLayout moves them with the clause. The conjunct the
// declined-search fallback runs keeps its own plan.

// keptRebase carries the problem-space context the kept-plan rewrite shares
// with rebasePulledQual: the pulled body's own leaf spans, the ancestor
// chain's spans, and the emitting scope's width.
type keptRebase struct {
	pb            *jtPulledBody
	pullSpans     []leafSpan
	emittingTotal int
	ctx           *resolveContext
	allSpans      []leafSpan
	bodyBase      func(*jtPulledBody) (int, bool)
	why           string
}

// escapeArg turns one escaping OuterColumnRef into the problem-space
// expression the join row will deliver. hops counts scopes above the pulled
// body: 0 is the body itself, hops through the parent chain are ancestor
// bodies, one hop past the topmost body is the emitting scope, and any further
// one a level outside it.
func (rc *keptRebase) escapeArg(r *OuterColumnRef, hops int) (Expr, bool) {
	anc := rc.pb
	walked := 0
	for walked < hops && anc != nil {
		anc = anc.parent
		walked++
	}
	if anc != nil {
		base, okBase := rc.bodyBase(anc)
		leaf, local, found := bodyLeafOf(anc, r.Index)
		if !okBase || !found {
			rc.why = "kept-ancestor-column"
			return nil, false
		}
		src := r.SourceTableIdx
		if src != 0 {
			src += anc.srcOffset
		}
		return &ColumnRef{
			pos: r.pos, Index: rc.allSpans[base+leaf].lo + local,
			Name: r.Name, Type: r.Type, SourceTableIdx: src,
		}, true
	}
	// Past the topmost body the emitting scope is exactly `walked` hops
	// above pb. Anything deeper is an outer row of the emitting statement
	// and stays a reference to it.
	if hops > walked {
		out := *r
		out.Level = hops - walked
		return &out, true
	}
	if r.Index < 0 || r.Index >= rc.emittingTotal {
		rc.why = "kept-outer-index"
		return nil, false
	}
	if b, okB := emittingBindingAt(rc.ctx, r.Index); !okB ||
		(b.sourceIdx != 0 && r.SourceTableIdx != 0 && b.sourceIdx != r.SourceTableIdx) {
		rc.why = "kept-outer-binding"
		return nil, false
	}
	return &ColumnRef{
		pos: r.pos, Index: r.Index, Name: r.Name, Type: r.Type,
		SourceTableIdx: r.SourceTableIdx,
	}, true
}

// rebaseQualKeptSubplans is the post-pass rebasePulledQual runs over its
// rebased qual: every sublink-carrying expr either gets its plan cloned and
// re-based (lowerable kinds) or is verified correlation-free (excluded kinds,
// which cannot be re-based and therefore still refuse the shape they refused
// under OnScope's planHasOuterRef check).
func rebaseQualKeptSubplans(q Expr, pb *jtPulledBody, pullSpans []leafSpan, emittingTotal int, ctx *resolveContext, allSpans []leafSpan, bodyBase func(*jtPulledBody) (int, bool)) bool {
	rc := &keptRebase{
		pb: pb, pullSpans: pullSpans, emittingTotal: emittingTotal,
		ctx: ctx, allSpans: allSpans, bodyBase: bodyBase,
	}
	st := planStateOf(ctx.cat)
	failed := false
	ok := walkExprRefs(q, scopeIgnore, exprVisitor{
		// Visit's false return PRUNES, it does not abort — walkExprRefs
		// still reports ok. Failure has to travel on `failed`, the same
		// flag-and-prune shape rebasePulledQual's rewriter uses.
		Visit: func(x Expr) bool {
			if failed {
				return false
			}
			plans := ExprSubplans(x)
			if len(plans) == 0 {
				return true
			}
			h := handleFor(x)
			if h == nil {
				// Excluded eval-site kind: same refusal the old OnScope
				// check gave — a correlated excluded subplan cannot be
				// re-based into problem space.
				for _, p := range plans {
					if planHasOuterRef(p) {
						rc.why = "subplan-correlated"
						failed = true
						return false
					}
				}
				return true
			}
			if len(h.params()) == 0 && (st == nil || !lowerSublink(h, &st.params, rc.escapeArg)) {
				if rc.why == "" {
					rc.why = "kept-subplan-unmodelled"
				}
				failed = true
				return false
			}
			return true
		},
		OnUnknown: func(x Expr) {
			rc.why = "unknown-" + exprTypeName(x)
		},
	})
	if !ok || failed {
		if rc.why == "" {
			rc.why = "kept-subplan-walk"
		}
		noteRebaseFail(rc.why)
		return false
	}
	return true
}

// keptSubplanAdmissible is bodyQualsAdmitSublinkList's per-sublink gate for a
// lowerable kind: its plan must lower, and must not evaluate volatile functions
// at a different rate than the subplan path would have.
func keptSubplanAdmissible(e Expr, cat catalog.Catalog) (string, bool) {
	h := handleFor(e)
	if h == nil {
		return "", true
	}
	if planHasVolatileExpr(h.plan, cat) {
		return "nested-sublink-volatile", false
	}
	try := *h
	try.setPlan, try.setParams, try.setNC, try.hashed = func(Node) {}, func([]int, []Expr) {}, func(bool) {}, nil
	if !lowerSublink(&try, &paramAlloc{}, hostRowArg(0)) {
		return "nested-sublink-unmodelled", false
	}
	return "", true
}

// ---------------------------------------------------------------------------
// M0146-0015c slice 3 — convert_EXISTS_to_ANY for kept sublinks
//
// PG's convert_EXISTS_to_ANY (subselect.c:1731, reached from make_subplan at
// :263) turns an EXISTS whose correlation clauses are hash-equalities into an
// ANY sublink over the correlated columns: the inner side of every
// `outervar = innervar` pair becomes a target of the (now decorrelated) body
// and the outer side becomes the parent's testexpr — a hashed SubPlan at
// execution. goopg's kept-subplan form arrives here already lowered: the
// escaping OuterColumnRefs were rewritten to ExecParamRefs
// and the outer expressions sit in Args. The conversion therefore maps each
// parameter pair to one projected column plus one operand element instead of
// minting Params; the produced InExpr is non-correlated, carries no ParParam
// binding at all, and gets UnknownEqFalse — subplan->unknownEqFalse — because
// its source was a two-valued EXISTS in a qual position, which is what lets
// the executor's tuple probe answer FALSE where a parser-written IN would
// owe NULL (no partial-match table needed).
//
// Every check runs BEFORE the first mutation, exactly as in existsToAny:
// a decline leaves the (correct, pre-lowered) EXISTS form untouched.

// keptExistsToAnyQual runs the conversion over a rebased pulled qual, for the EXISTS
// that read more than one scope: planHashedExists plans the others, and
// chooseSubPlans decides by the costs. It is
// deliberately fail-OPEN: a traversal bail or an unconvertible EXISTS leaves
// the slice-2 form in place (a missed rendering improvement, never a wrong
// answer), so a partial rewrite is still a coherent qual.
func keptExistsToAnyQual(q Expr, cat catalog.Catalog) Expr {
	out, ok := cloneExprRefs(q, scopeIgnore, exprRewriter{Rewrite: func(e Expr) Expr {
		if x, isExists := e.(*ExistsExpr); isExists && x.hashed == nil && x.Subquery != nil {
			if _, simple := simplifyExistsQuery(x.Subquery, cat); !simple {
				return e
			}
			if in := keptExistsToAny(x); in != nil {
				return in
			}
		}
		return e
	}})
	if !ok {
		return q
	}
	return out
}

// keptExistsToAny returns the ANY-sublink form of a kept, pre-lowered
// EXISTS, or nil when the shape does not qualify. Mirrors
// convert_EXISTS_to_ANY's checks against the lowered representation:
//
//   - every escaping ref (an ExecParamRef of the block) must sit in a
//     top-level `innercol = parameter` conjunct of the body's own qual
//     holder — the pair extraction PG does over the WHERE clause;
//   - the inner side must be a plain ColumnRef resolvable by index AND
//     name in the holder's output (complex inner exprs keep the EXISTS
//     form — same bound existsToAny applies);
//   - no parameter of the block may remain once the equality
//     conjuncts are removed — PG's `contain_vars_of_level(newWhere,1)`
//     and `contain_vars_of_level(rightargs,1)` refusals.
//
// Volatility needs no re-check: keptSubplanAdmissible already required
// planHasVolatileExpr == false on this exact body.
func keptExistsToAny(ex *ExistsExpr) *InExpr {
	if ex == nil || ex.Plan == nil || ex.IsNonCorrelated ||
		len(ex.ParParam) == 0 || len(ex.Args) != len(ex.ParParam) {
		return nil
	}
	argOf := make(map[int]int, len(ex.ParParam))
	for i, p := range ex.ParParam {
		argOf[p] = i
	}
	if !existsBodySpineSimple(ex.Plan) {
		return nil
	}
	holder, pred := existsBodyQualHolder(ex.Plan)
	if holder == nil {
		return nil
	}
	holderSchema := holder.Output()

	type pair struct {
		arg  int
		col  *ColumnRef
		ref  *ExecParamRef
	}
	var pairs []pair
	var residual []Expr
	for _, c := range splitAnd(pred) {
		bin, ok := c.(*BinaryOp)
		if !ok || bin.Op != parser.OpEq {
			residual = append(residual, c)
			continue
		}
		var pr *ExecParamRef
		var col *ColumnRef
		if l, isRef := bin.Right.(*ExecParamRef); isRef {
			pr = l
			col, _ = bin.Left.(*ColumnRef)
		} else if r, isRef := bin.Left.(*ExecParamRef); isRef {
			pr = r
			col, _ = bin.Right.(*ColumnRef)
		}
		if pr == nil || col == nil {
			residual = append(residual, c)
			continue
		}
		argIdx, mine := argOf[pr.ID]
		if !mine {
			residual = append(residual, c)
			continue
		}
		if col.Index < 0 || col.Index >= len(holderSchema) ||
			holderSchema[col.Index].Name != col.Name {
			// An inner side that cannot be named in holder-output
			// coordinates cannot become a projected column.
			return nil
		}
		pairs = append(pairs, pair{arg: argIdx, col: col, ref: pr})
	}
	if len(pairs) == 0 {
		return nil
	}

	// No parameter of the block may survive outside the extracted conjuncts
	// (contain_vars_of_level over newWhere/rightargs), also not in a nested
	// sublink. Pointer-identity is exact: the occurrences the walk finds are the
	// same objects the conjuncts hold.
	extracted := make(map[*ExecParamRef]bool, len(pairs))
	for _, p := range pairs {
		extracted[p.ref] = true
	}
	stray := false
	walkPlanExprsDeep(ex.Plan, 0, func(e Expr, _ int) {
		if pr, isRef := e.(*ExecParamRef); isRef && !extracted[pr] {
			if _, mine := argOf[pr.ID]; mine {
				stray = true
			}
		}
	})
	if stray {
		return nil
	}

	// Every decline is behind us.

	newPred := combineAnd(residual)
	if newPred == nil {
		newPred = &BooleanConst{pos: ex.Pos(), Value: true}
	}
	switch h := holder.(type) {
	case *Filter:
		cp := *h
		cp.Predicate = newPred
		holder = &cp
	case *Join:
		cp := *h
		cp.Predicate = newPred
		holder = &cp
	}

	targets := make([]Expr, len(pairs))
	schema := make(Schema, len(pairs))
	elems := make([]Expr, len(pairs))
	types := make([]catalog.Type, len(pairs))
	for i, p := range pairs {
		targets[i] = &ColumnRef{
			pos: p.col.Pos(), Index: p.col.Index, Name: p.col.Name,
			Type: p.col.Type, SourceTableIdx: p.col.SourceTableIdx,
		}
		schema[i] = holderSchema[p.col.Index]
		elems[i] = ex.Args[p.arg]
		if cr, isCol := ex.Args[p.arg].(*ColumnRef); isCol {
			types[i] = cr.Type
		}
	}
	projected := &Project{
		pos: ex.Pos(), Child: holder, Targets: targets, schema: schema,
	}
	var operand Expr = &RowExpr{pos: ex.Pos(), Elems: elems, Types: types, Constructor: true}
	if len(elems) == 1 {
		operand = elems[0]
	}

	// Subquery stays nil for the reason existsToAny records: this is a
	// rewrite, not a copy — the parser body no longer describes the plan.
	// Negated survives as the link's own flag: `NOT EXISTS` is PG's
	// `NOT (SubPlan)` in the qual, which converts identically — and
	// under unknownEqFalse a negated ANY can never owe NULL either.
	return &InExpr{
		pos: ex.Pos(), Operand: operand, Negated: ex.Negated, Plan: projected,
		IsNonCorrelated: true, UnknownEqFalse: true,
	}
}

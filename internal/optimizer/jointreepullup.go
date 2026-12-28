package optimizer

import (
	"slices"
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// jointreepullup.go — M0145-0003: sublink pull-up into the jointree
// problem. It is the only conversion of EXISTS and IN.
//
// This is `pull_up_sublinks` (postgres/src/backend/optimizer/plan/
// subselect.c), not `pull_up_subqueries`: a WHERE-clause sublink whose
// body is a flat inner/cross jointree of base relations has its OWN
// relations appended to the parent's join-search leaf table and its
// quals pooled into the parent's conjunct stream, with a
// `SpecialJoinInfo` recording the SEMI/ANTI ordering restriction. The
// join search then sees every pulled relation as an ordinary citizen
// of one problem — the leaf entries exist by CONSTRUCTION (bindings +
// scans appended by the same pass that numbers them), not by
// decomposing a finished plan tree whose leaf/spans relationship can
// disagree with the walk.
//
// What this file produces is coordinate-agnostic bound material
// (`jtPullup`): body leaf scans, body-local bound quals, and the
// sublink's join type, plus the leaf items the pull-up itself numbers
// into ctx.joinlist (M0145-0005 slice 2 — the pulled leaves are real
// joinlist members, not synthetic appended slots). Inside
// tryPGShapedJoinSearch, `splicePulledLeaves` splices the scans into
// the leaf table at those positions and `classifyPulledQuals` rebases
// the quals into the problem's column space, classifies them into the
// conjunct pools, and appends each body's SpecialJoinInfo to
// ctx.joinInfoList — so the entire problem tail (qual
// pooling, nullable-side delay proofs, leaf-local filter attachment,
// relInfo estimation, `planJoinlistSearch`) runs unchanged.
//
// Decline posture: every check here fails CLOSED. A sublink that is
// not pulled keeps its already-planned body and stays a SubPlan — a decline can only cost an optimisation,
// never change a result.

// jtPullup records the WHERE-clause sublinks the jointree pipeline
// converted to semi/anti join members before join-order search began.
// It lives on the resolveContext so tryPGShapedJoinSearch — the one
// place the emitting prefix's real leaf count is known — can fold the
// pulled bodies into the problem it builds.
type jtPullup struct {
	// bodies are the pulled sublinks in conjunct order.
	bodies []*jtPulledBody
	// outerQuals are pulled-body conjuncts that read only emitting
	// rels — legal to hoist under a SEMI join (`EXISTS(... WHERE
	// outer.x = 5)` filters the outer rows the semijoin would keep
	// either way), so they join the parent's own conjunct stream at
	// the same point the link predicates do. Under ANTI they cannot
	// be hoisted — `NOT EXISTS(... WHERE outer.x = 5)` must keep the
	// outer.x != 5 rows — so classifyPulledQuals declines instead
	// of ever populating this for one.
	outerQuals []Expr
	// pulled marks the bound WHERE conjuncts the pull-up consumed —
	// the bound *ExistsExpr node itself. tryPGShapedJoinSearch
	// excludes marked conjuncts from the WHERE conjunct pool: their
	// semantics now live in the semi/anti links, so feeding them to
	// the residual Filter would evaluate the sublink a second time on
	// top of the join. On a declined search the marks are inert: the
	// conjuncts stay in the predicate and the legacy tail handles
	// them exactly as before.
	pulled map[Expr]bool
	// onPulled has the bodies of the sublinks in ON clauses of outer joins.
	onPulled map[*parser.SelectStmt]bool
	// scopes are the relations below the outer join for the conditions of these.
	scopes map[Expr]RelSet
	// places gets the place of the conditions of the bodies.
	places qualPlaces
	// base is the leaf-item index of the first pulled leaf — the
	// joinlist's relation count at pull-up time, when the bodies'
	// leaf items were appended to ctx.joinlist (M0145-0005 slice 2).
	// The seam's own nReal must agree with it; a mismatch is a
	// numbering desync, not a shape to plan around.
	base int
	// nLeaves is the total number of pulled leaf items appended —
	// sum of len(bodies[i].leafScans). Pulled leaves occupy the
	// problem positions [base, base+nLeaves), in body order.
	nLeaves int
	// refused is the body classifyPulledQuals could not place, nil if it
	// placed all or failed for another reason.
	refused *jtPulledBody
}

// pullupMode is how pullUpSublinksIntoJointree treats one sublink. The search
// starts with pullupFlat and goes down when it cannot place a body.
type pullupMode uint8

const (
	pullupFlat    pullupMode = iota // the body's relations become leaves
	pullupDerived                   // the body becomes one leaf
	pullupKeep                      // the sublink stays a SubPlan
)

// jtPulledBody is one pulled sublink's bound material in BODY-LOCAL
// coordinates. The leaf scans are the nodes planFromItem produced for
// the body's own FROM items — real plan nodes with real catalog
// identity — and the quals are the body's bound conjuncts, in which a
// `*ColumnRef` indexes the body's own leaf-concat space and an
// `*OuterColumnRef{Level:1}` indexes the PARENT statement's emitting
// space. rebasePulledQual performs the coordinate rebase inside
// classifyPulledQuals; until then nothing in this record names a
// parent-space position.
type jtPulledBody struct {
	// expr is the bound *ExistsExpr the pull-up consumed — the key in
	// jtPullup.pulled.
	expr Expr
	// jointype is parser.JoinSemi for EXISTS, parser.JoinAnti for
	// NOT EXISTS.
	jointype parser.JoinType
	// leafScans are the body's leaf nodes in body-binding order —
	// bare *SeqScan leaves only (the flatLeaf arm of the problem tail
	// requires them).
	leafScans []Node
	// leafWidths is len(leaf.Output()) per leaf, in the same order.
	leafWidths []int
	// bodyBindings are the body's own bindings, body-local offsets,
	// parallel to leafScans. Carried so integration can hand the
	// search real rangeBinding records (table, alias, sourceIdx)
	// rather than synthesising opaque ones.
	bodyBindings []rangeBinding
	// quals are the body's bound conjuncts — its WHERE plus the ON
	// quals of its own inner joins, in body-local + OuterColumnRef
	// space. WHERE conjuncts may carry Level-1 outer refs (the
	// correlation); ON conjuncts may not (PG's
	// `contain_vars_of_level(subselect,1)` check on the rest of the
	// subselect).
	quals []Expr
	// children are nested sublinks pulled out of THIS body's own quals —
	// PG's `pull_up_sublinks_qual_recurse` re-run on the pulled-up quals
	// (postgres/src/backend/optimizer/prep/prepjointree.c:682-693, :736-747,
	// NOT arm :836-845). Each child's conjunct has been REMOVED from
	// `quals`: its semantics now live in the child's own semi/anti link.
	children []*jtPulledBody
	// largChildren are nested sublinks pulled out of THIS body's quals
	// through PG's OTHER insertion point — `&j->larg` under
	// `available_rels1`, the scope THIS body converted into
	// (prepjointree.c:749-754 recurses the moved quals with both links).
	// A nested body whose correlation names only enclosing-scope rels
	// binds Level-1 there — e.g. `EXISTS (... c ... AND NOT EXISTS
	// (... a ...))` where `a` belongs to the scope the outer sublink
	// sat in — and converts as an anti/semi join stacked below this
	// body's own join. flattenPulledBodies emits them before their
	// parent carrying the parent's OWN `parent` link (their Level-1
	// refs name the scope the parent converted into, not the parent's
	// columns), and classifyPulledQuals widens the parent's sjLeft by
	// their leaf range.
	largChildren []*jtPulledBody
	// srcOffset is added to every SourceTableIdx the body's leaves and
	// rebased refs carry (M0145-0030). The body's scope numbers its tables
	// from 1 like the outer query does, so without it a self-correlated
	// EXISTS put two SourceTableIdx=1 tables in one plan and EXPLAIN
	// (explain_names.go, first-wins per SourceTableIdx) printed
	// `t1.a = t1.a`.
	srcOffset int16
	// parent is the body this one was pulled out of, nil for a top-level
	// body. It gives a nested body's Level-1 outer references a coordinate
	// path: they point at the PARENT BODY's columns, not at the emitting
	// rels. Set by `flattenPulledBodies`.
	parent *jtPulledBody
	// subtreeLeaves is this body's own leaf count PLUS every descendant's.
	// It is the body's `syn_righthand`, and the distinction matters: PG
	// splices a nested conversion into the parent's `j->rarg`, so the
	// parent's right-hand side contains the nested body's rels too
	// (`j->rarg = pull_up_sublinks_jointree_recurse(...)` returning
	// `child_rels`, prepjointree.c:682-693). Without that, the search may
	// complete the parent semijoin FIRST — discarding the parent body's
	// columns, since a semijoin projects only its left side — and then try
	// to evaluate the nested link qual above it, which has nowhere to read
	// the parent column from. `TestJointreePullupDeclineParity/nested-exists`
	// is the witness for exactly that plan.
	subtreeLeaves int
	// derived marks a body pulled as ONE opaque leaf — the whole body's
	// plan, PG's un-flattened subquery RTE (M0145-0008aa) — rather than as
	// its own base-relation leaves. The seam admits that leaf without a
	// catalog table and prices it from its plan (`seamLeafBinding`).
	derived bool
	// distinct records, for a derived body, PG's `query_is_distinct_for`
	// on its one output column (M0145-0008ab): the leaf's unique-ified path
	// is then the leaf itself (create_unique_path's UNIQUE_PATH_NOOP).
	distinct bool
	// uniqueOutput is PG's `isunique` for the body's one output column
	// (`subqueryOutputIsUnique`), which the join selectivity reads through
	// baseRelInfo.subqueryUniqueOutput (M0145-0008ab).
	uniqueOutput bool
	// lateral marks a derived body that reads columns of this statement. Its
	// leaf is joined only as the inner side of a nested loop whose outer side
	// has them (PG's LATERAL subquery RTE).
	lateral bool
	// scope is the FROM list of the pulled up subquery whose WHERE clause has the
	// sublink, 0 for that of the statement.
	scope RelSet
	// query is that subquery.
	query *parser.SelectStmt
	// side is the side of an outer join whose ON clause has the sublink, 0 if there
	// is none.
	side RelSet
	// opaque marks the leaves that are no scan of a relation, by leaf.
	opaque []bool
	// subquery is the sublink's body, the key of resolveContext.pullupModes.
	subquery *parser.SelectStmt
}

func (pb *jtPulledBody) leafIsOpaque(k int) bool {
	return pb.derived || k < len(pb.opaque) && pb.opaque[k]
}

// maxPulledSublinkDepth bounds the nested pull-up recursion. PG has no
// explicit limit, but goopg appends leaves to ONE problem whose relation count
// is capped (`maxSearchRels`), so an unbounded nest builds a problem the seam
// then declines wholesale.
const maxPulledSublinkDepth = 3

// takeInnerOnSublinks takes the conjuncts that the pull-up can turn into joins out
// of the ON clauses of inner joins that no outer join can null-extend: they are
// conditions of WHERE (pull_up_sublinks_jointree_recurse, JOIN_INNER). Each keeps
// the tables that its ON clause sees.
func takeInnerOnSublinks(n Node, at int, ctx *resolveContext) []Expr {
	j, ok := n.(*Join)
	if !ok {
		return nil
	}
	var out []Expr
	right := at + len(j.Left.Output())
	switch j.Type {
	case JoinTypeCross, JoinTypeInner:
		out = takeInnerOnSublinks(j.Left, at, ctx)
		if !j.Lateral {
			out = append(out, takeInnerOnSublinks(j.Right, right, ctx)...)
		}
	case JoinTypeLeft, JoinTypeSemi, JoinTypeAnti:
		return takeInnerOnSublinks(j.Left, at, ctx)
	case JoinTypeRight:
		if j.Lateral {
			return nil
		}
		return takeInnerOnSublinks(j.Right, right, ctx)
	default:
		return nil
	}
	if j.Predicate == nil {
		return out
	}
	var keep []Expr
	for _, c := range splitAnd(j.Predicate) {
		moved, ok := c, false
		if in, isAny := anyPullupConjunct(c); isAny {
			ok = in.Subquery != nil
		} else if ex, _, isExists := existsPullupConjunct(c); isExists {
			ok = ex.Subquery != nil
		}
		if ok {
			moved, ok = shiftScopeColumns(c, at)
		}
		if !ok {
			keep = append(keep, c)
			continue
		}
		scope := *ctx
		scope.bindings = nil
		for _, b := range ctx.bindings {
			if b.offset >= at && b.offset < at+len(j.Output()) {
				scope.bindings = append(scope.bindings, b.inChain())
			}
		}
		if ctx.pulledQualCtx == nil {
			ctx.pulledQualCtx = map[Expr]*resolveContext{}
		}
		ctx.pulledQualCtx[moved] = &scope
		out = append(out, moved)
	}
	if len(keep) < len(splitAnd(j.Predicate)) {
		j.Predicate = combineAnd(keep)
	}
	return out
}

// shiftScopeColumns adds by to the positions of the columns that e reads of its own
// scope, also from inside sublinks.
func shiftScopeColumns(e Expr, by int) (Expr, bool) {
	if by == 0 {
		return e, true
	}
	var r *planRewriter
	r = newPlanRewriter(func(n Expr, depth int) (Expr, bool) {
		switch x := n.(type) {
		case *ColumnRef:
			if depth == 0 {
				x.Index += by
				return x, true
			}
		case *OuterColumnRef:
			if depth > 0 && x.Level == depth {
				if x.Index == CTIDIndex {
					r.failed = true // it is no column of a joined row
					return n, false
				}
				x.Index += by
				return x, true
			}
		}
		return n, false
	})
	out := r.expr(e, 0)
	return out, !r.failed
}

// pullUpSublinksIntoJointree implements the EXISTS/NOT-EXISTS arm of
// pull_up_sublinks for the jointree pipeline. It walks the top-level
// conjuncts of the bound WHERE predicate — the same level PG's
// pull_up_sublinks_jointree_recurse processes — and for every
// *ExistsExpr carrying a retained `.Subquery` parse tree, tries to
// bind and classify the body for the splice.
//
// The predicate is NOT modified: pulled conjuncts are recorded in
// `pulled` and consumed later, inside the search, where a decline can
// still return the predicate untouched. A sublink that fails any gate
// keeps its already-planned body and flows to the same downstream
// machinery it always has.
func pullUpSublinksIntoJointree(pred Expr, ctx *resolveContext, cat catalog.Catalog, ps PlannerSettings) *jtPullup {
	if ctx == nil || cat == nil || pred == nil && len(ctx.onSublinks) == 0 {
		return nil
	}
	var pu *jtPullup
	for _, s := range ctx.onSublinks {
		s.ctx.pullupModes = ctx.pullupModes
		var body *jtPulledBody
		var reason string
		var ok bool
		if in, isAny := anyPullupConjunct(s.cond); isAny {
			body, reason, ok = pullUpAnyBody(in, s.ctx, cat, ps, 0)
		} else if ex, negated, isExists := existsPullupConjunct(s.cond); isExists {
			body, reason, ok = pullUpExistsBody(ex, negated, s.ctx, cat, ps, 0)
		}
		notePullupDecline(reason)
		if !ok {
			continue
		}
		if pu == nil {
			pu = &jtPullup{pulled: make(map[Expr]bool), onPulled: map[*parser.SelectStmt]bool{}, scopes: map[Expr]RelSet{}}
		}
		body.scope, body.side, body.query = s.side, s.side, queryOfSublink(s.cond, ctx.pulledDerived)
		pu.bodies = append(pu.bodies, body)
		pu.onPulled[sublinkBodyOf(s.cond)] = true
	}
	for _, c := range splitAnd(pred) {
		checkInterrupts(ps.ctx)
		// M0146-0028f: a conjunct of a pulled-up FROM subquery's WHERE binds
		// its sublinks against the body's context, whose relations the
		// statement's own lookup hides (pull_up_simple_subquery runs
		// pull_up_sublinks on the subquery first). Same coordinates: the
		// body context is built over this scope's schema.
		bindCtx := ctx
		if bc, ok := ctx.pulledQualCtx[c]; ok {
			bindCtx = bc
			bindCtx.pullupModes = ctx.pullupModes
		}
		// M0145-0003 ANY arm: `x IN (SELECT y FROM …)` is the other half
		// of PG's pull-up scope (`pull_up_sublinks_qual_recurse` converts
		// ANY_SUBLINK at prepjointree.c:665 and EXISTS_SUBLINK at :731).
		// The decline census measured it as 34 of the 45 unpulled sublink
		// conjuncts on TPC-DS SF0.25 — the dominant miss.
		if in, okIn := anyPullupConjunct(c); okIn {
			body, reason, okBody := pullUpAnyBody(in, bindCtx, cat, ps, 0)
			if !okBody {
				notePullupDecline(reason)
				continue
			}
			notePullupDecline("")
			if pu == nil {
				pu = &jtPullup{pulled: make(map[Expr]bool)}
			}
			body.scope, body.query = scopeOfBindings(bindCtx, ctx)
			pu.bodies = append(pu.bodies, body)
			pu.pulled[c] = true
			continue
		}
		ex, negated, ok := existsPullupConjunct(c)
		if !ok || ex.Subquery == nil {
			// M0145-0003 census: a conjunct this arm does not even
			// recognise. Only sublink-bearing conjuncts are reported —
			// an ordinary `a = 1` is not a missed pull-up.
			// M0145-0015: report the sublink kind AND the clause position.
			// The remedy is decided by the position — PG recurses through
			// AND and NOT but stops at every other clause type, OR args
			// included — so `ExistsExpr@or` is a correct decline and
			// `ExistsExpr@top` would be a real miss.
			if site := sublinkConjunctSite(c); site != "" {
				notePullupDecline(site)
			}
			continue
		}
		body, reason, ok := pullUpExistsBody(ex, negated, bindCtx, cat, ps, 0)
		if !ok {
			notePullupDecline(reason)
			continue
		}
		notePullupDecline("")
		if pu == nil {
			pu = &jtPullup{pulled: make(map[Expr]bool)}
		}
		body.scope, body.query = scopeOfBindings(bindCtx, ctx)
		pu.bodies = append(pu.bodies, body)
		pu.pulled[c] = true
	}
	if pu == nil {
		return nil
	}
	// M0145-0005 slice 2: the pulled bodies' leaves are REAL joinlist
	// members — leaf items numbered in binding order, appended after
	// the emitting items exactly as pull_up_subqueries appends the
	// subquery's RTEs to the parent's range table
	// (initsplan.c: convert_EXISTS_sublink_to_join's list_concat).
	// The seam then sees one uniform leaf table — every pulled leaf a
	// searched item with a real binding — instead of real items plus
	// synthetic appended slots. Non-emitting, so they are never bound
	// for name resolution: ctx.bindings is untouched, and the problem
	// bindings are built from each body's own scope at the seam.
	// M0145-0014: flatten the pull-up TREE into the flat body list the seam
	// walks. Depth-first, parent immediately before its children, because
	// every downstream consumer assumes body order IS leaf order.
	pu.bodies = flattenPulledBodies(pu.bodies, nil)
	if bad := assignPulledSourceOffsets(pu.bodies, ctx); bad != nil {
		if !ctx.demotePullup(bad) {
			return nil
		}
		return pullUpSublinksIntoJointree(pred, ctx, cat, ps)
	}
	written := ctx.joinlist
	pu.base = written.nrels()
	pos := pu.base
	// M0146-0227 slice 2: pull_up_sublinks nests each converted sublink's
	// JoinExpr over the previous one (j->larg = *jtlink; *jtlink = j), and
	// deconstruct_recurse folds every such (larg, rarg) pair the way it folds an
	// explicit JOIN: concatenated while both sides fit join_collapse_limit,
	// otherwise two members of the enclosing problem. TPC-DS Q69's third sublink
	// meets 7 + 2 relations, over the limit of 8, so PG plans the first seven as
	// a sub-problem and joins catalog_sales last; goopg searched all nine flat
	// and anti-joined catalog_sales before web_sales. Nested pull-ups (a body's
	// own sublinks) keep the flat append: their JoinExprs sit inside the parent
	// body's rarg, which this fold does not model.
	ctx.joinlist, pos = foldPulledBodyLeaves(ctx.joinlist, pos, pu.bodies, collapseLimitsOf(ctx.settings).joinCollapseLimit)
	pu.nLeaves = pos - pu.base
	if _, _, ok := ctx.joinlist.leafRange(); !ok && len(pu.onPulled) > 0 {
		// The leaves of a part of the list have to follow each other. Those of
		// sublinks come last, so only the last part can have some.
		ctx.joinlist, ctx.onSublinks = written, nil
		return pullUpSublinksIntoJointree(pred, ctx, cat, ps)
	}
	return pu
}

// assignPulledSourceOffsets gives every pulled body a SourceTableIdx range of
// its own, past everything the emitting scope and the earlier bodies use, and
// shifts the body's leaf scans (schemas and embedded refs, via
// remapSourceTableIdx) and binding
// records into it. rebasePulledQual adds the same offset to the refs it
// rebases, so a body's scans and the quals naming them keep agreeing. Returns
// the body with a leaf that cannot be remapped, if any.
func assignPulledSourceOffsets(bodies []*jtPulledBody, ctx *resolveContext) *jtPulledBody {
	next := int16(0)
	for _, c := range ctx.schema {
		if c.SourceTableIdx > next {
			next = c.SourceTableIdx
		}
	}
	for _, b := range ctx.bindings {
		if b.sourceIdx > next {
			next = b.sourceIdx
		}
	}
	for _, pb := range bodies {
		bodyMax := int16(0)
		for _, b := range pb.bodyBindings {
			if b.sourceIdx > bodyMax {
				bodyMax = b.sourceIdx
			}
		}
		for _, leaf := range pb.leafScans {
			for _, c := range leaf.Output() {
				if c.SourceTableIdx > bodyMax {
					bodyMax = c.SourceTableIdx
				}
			}
		}
		pb.srcOffset = next
		if pb.derived {
			// M0145-0008aa: a derived leaf is a whole planned body, and
			// remapSourceTableIdx does not cover every node kind (no
			// Distinct, no set operations). The shift is
			// EXPLAIN-naming hygiene, not a value dependency — the leaf is its
			// own scope and the link qual reads it by position — so a body
			// the remap cannot walk keeps its own numbering (offset 0).
			if shifted, err := remapSourceTableIdx(pb.leafScans[0], next); err == nil && shifted != nil {
				pb.leafScans[0] = shifted
			} else {
				pb.srcOffset = 0
				continue
			}
		} else {
			for i, leaf := range pb.leafScans {
				shifted, err := remapSourceTableIdx(leaf, next)
				if err != nil || shifted == nil {
					return pb
				}
				pb.leafScans[i] = shifted
			}
		}
		for i := range pb.bodyBindings {
			if pb.bodyBindings[i].sourceIdx != 0 {
				pb.bodyBindings[i].sourceIdx += next
			}
		}
		next += bodyMax
	}
	return nil
}

// scopeOfBindings has the leaves of the pulled up subquery with the context body in
// the statement's FROM list, and the subquery; nothing if body is the statement's.
func scopeOfBindings(body, stmt *resolveContext) (RelSet, *parser.SelectStmt) {
	if body == stmt || len(body.bindings) == 0 {
		return 0, nil
	}
	var find func(rels []*pulledDerivedRel) *parser.SelectStmt
	find = func(rels []*pulledDerivedRel) *parser.SelectStmt {
		for _, r := range rels {
			if r.scope == body {
				return r.body
			}
			if q := find(r.inner); q != nil {
				return q
			}
		}
		return nil
	}
	for i, b := range stmt.bindings {
		if b.offset == body.bindings[0].offset {
			return leafRangeRelSet(i, i+len(body.bindings)), find(stmt.pulledDerived)
		}
	}
	return 0, nil
}

// flattenPulledBodies linearises the pull-up tree depth-first, stamping each
// body's `parent` on the way down and clearing `children` so there is exactly
// ONE representation downstream.
func flattenPulledBodies(bodies []*jtPulledBody, parent *jtPulledBody) []*jtPulledBody {
	out := make([]*jtPulledBody, 0, len(bodies))
	for _, pb := range bodies {
		pb.parent = parent
		kids := pb.children
		pb.children = nil
		// A body's larg children splice BELOW it against the scope the
		// body converted into — their Level-1 refs name the parent's own
		// parent (the enclosing problem for a top-level body), so they
		// flatten with THIS `parent` link and emit before `pb`. They
		// are left on `pb.largChildren` afterwards: classifyPulledQuals
		// needs the list to widen the parent's sjLeft.
		for _, lc := range pb.largChildren {
			lc.scope, lc.query, lc.side = pb.scope, pb.query, pb.side
		}
		out = append(out, flattenPulledBodies(pb.largChildren, parent)...)
		out = append(out, pb)
		for _, k := range kids {
			k.side = pb.side
		}
		sub := flattenPulledBodies(kids, pb)
		pb.subtreeLeaves = len(pb.leafScans)
		for _, k := range sub {
			pb.subtreeLeaves += len(k.leafScans)
		}
		out = append(out, sub...)
	}
	return out
}

// existsPullupConjunct recognises the two conjunct shapes pull_up_sublinks
// converts: a bare `*ExistsExpr` (EXISTS, or the Negated flag the parser
// can set directly on it) and a `UnaryOp(OpNot, *ExistsExpr)` — the
// parser's canonical spelling of `NOT EXISTS`. The
// effective negation flips once across the NOT wrapper. Anything
// else — an EXISTS under an OR, a doubly-wrapped NOT — is not a
// top-level sublink conjunct and stays untouched, exactly as PG's
// jointree-level recursion leaves it.
func existsPullupConjunct(c Expr) (*ExistsExpr, bool, bool) {
	if ex, ok := c.(*ExistsExpr); ok {
		return ex, ex.Negated, true
	}
	if u, ok := c.(*UnaryOp); ok && u.Op == parser.OpNot {
		if ex, isEx := u.Operand.(*ExistsExpr); isEx {
			return ex, !ex.Negated, true
		}
	}
	return nil, false, false
}

// pullUpExistsBody binds one EXISTS/NOT-EXISTS body in a provisional
// scope and decides whether it may be spliced into the parent problem.
// The admissibility list mirrors convert_EXISTS_sublink_to_join
// (subselect.c:1447-1515):
//
//   - the body must pass `sublinkBodyIsSimple` — no WITH, set-ops,
//     aggregates, GROUP BY/HAVING, DISTINCT, LIMIT/OFFSET, FOR UPDATE,
//     VALUES, and (goopg's own narrowing) a flat jointree of bare
//     table references;
//   - its bound WHERE must reference the parent query
//     (`contain_vars_of_level(whereClause, 1)` — an uncorrelated
//     EXISTS is not a join, and upstream leaves it a subplan);
//   - no part of the body OUTSIDE the WHERE may reference the parent —
//     here that means the body's own inner-join ON quals must carry no
//     Level-1 outer refs;
//   - no bound qual may contain a sublink plan (`exprHasSublinkPlan`)
//     — a nested sublink's Level-1 refs bind only while the body
//     evaluates as one unit;
//   - the bound WHERE must be non-volatile
//     (`contain_volatile_functions(whereClause)`, subselect.c:1508):
//     once spliced, a qual's evaluation count is the search's, not the
//     subplan's once-per-outer-row — a volatile qual would produce
//     different answers under the two shapes.
//
// The middle return value is the DECLINE REASON, for M0145-0003's pull-up
// census (nlicensus.go): every `return nil, …, false` names the gate it fell
// at, so a corpus run says which arm to build next instead of which arm looks
// biggest. It is "" on success.
func pullUpExistsBody(ex *ExistsExpr, negated bool, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	mode := parent.pullupModes[pullupKeyOf(ex.Subquery, cat)]
	if mode == pullupKeep {
		return nil, "exists-kept", false
	}
	// convert_EXISTS_sublink_to_join: a WITH clause would have to move too.
	if ex.Subquery.With != nil {
		return nil, "exists-with", false
	}
	sub, ok := simplifyExistsQuery(ex.Subquery, cat)
	if !ok {
		return nil, "body-not-simple", false
	}
	jointype := parser.JoinSemi
	if negated {
		jointype = parser.JoinAnti
	}
	sub = reduceBodyJoins(sub, false, cat)
	why := "body-not-flat"
	if mode == pullupFlat && sublinkBodyIsSimpleIn(sub, cat) {
		var pb *jtPulledBody
		if pb, why, ok = pullUpFlatExistsBody(sub, negated, parent, cat, ps, depth); ok {
			pb.expr, pb.jointype, pb.subquery = ex, jointype, ex.Subquery
			return pb, "", true
		}
		// These hold for the body as one leaf, too.
		if why == "volatile-qual" || why == "no-level1-correlation" || why == "nested-spans-scopes" {
			return nil, why, false
		}
	}
	pb, _, why2, ok := pullUpDerivedLinks(sub, nil, parent, cat, ps, depth)
	if !ok {
		return nil, why + "/" + why2, false
	}
	pb.expr, pb.jointype, pb.subquery = ex, jointype, ex.Subquery
	return pb, "", true
}

// simplifyExistsQuery is simplify_EXISTS_query (subselect.c): what cannot change
// whether the body has a row is dropped. false if the body has a clause that can.
// The callers have no use for a body without FROM or with VALUES.
func simplifyExistsQuery(s *parser.SelectStmt, cat catalog.Catalog) (*parser.SelectStmt, bool) {
	if s.SetOp != nil || s.SetOpOperand != nil || s.GroupingSets != nil || s.Having != nil || s.Offset != nil ||
		s.WithTies || len(s.Locking) > 0 || len(s.ValuesRows) > 0 || len(s.From) == 0 && len(s.FromExprs) == 0 {
		return nil, false
	}
	exprs := append([]parser.Expr(nil), s.GroupBy...)
	exprs = append(exprs, s.DistinctOn...)
	for _, t := range s.Targets {
		exprs = append(exprs, t.Expr)
	}
	for _, o := range s.OrderBy {
		exprs = append(exprs, o.Expr)
	}
	for _, e := range exprs {
		if exprHasAggregate(e) || exprHasUserAggregate(e, cat) || parserExprHasWindowFunc(e) || analyzer.ExprHasSRF(e, cat) {
			return nil, false
		}
	}
	if s.Limit != nil {
		lim := s.Limit
		for {
			c, isCast := lim.(*parser.CastExpr)
			if !isCast {
				break
			}
			lim = c.Operand
		}
		switch l := lim.(type) {
		case *parser.NullConst:
		case *parser.IntegerConst:
			if l.Value <= 0 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	out := *s
	out.Targets = []parser.ResTarget{{Expr: parser.NewIntegerConst(s.Pos(), 1)}}
	out.GroupBy, out.OrderBy, out.Distinct, out.DistinctOn, out.Limit = nil, nil, false, nil, nil
	return &out, true
}

// pullUpFlatExistsBody makes the relations of a simplified EXISTS body leaves of
// the search.
func pullUpFlatExistsBody(sub *parser.SelectStmt, negated bool, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	sub = pushBodyQuals(sub, parent, cat)
	bodyCtx, leafScans, leafWidths, onQuals, why, ok := bindPulledBodyScope(sub, parent, cat, ps)
	if !ok {
		return nil, "exists-" + why, false
	}
	for _, q := range onQuals {
		// The rest of the subselect must not refer to the parent
		// (subselect.c:1502). Level >= 2 is fine — it refers above the
		// parent and decrements into place at integration.
		if exprReadsLevel(q, 1) {
			return nil, "on-qual-parent-ref", false
		}
	}
	var where Expr
	if sub.Where != nil {
		var err error
		where, err = resolveExpr(reduceInBodies(sub.Where, cat), bodyCtx)
		if err != nil {
			return nil, "where-not-resolvable", false
		}
		// M0146-0042: the body WHERE gets the constant folding the
		// statement's own WHERE gets (planSelect) — PG runs
		// eval_const_expressions over the sublink before pull-up — so a
		// `d_moy BETWEEN 3 AND 3+3` bound costs one operator in
		// order_qual_clauses' sort, as PG's `(d_moy <= 6)` does.
		if where, err = expandVirtualBody(where, sub, bodyCtx.bindings, cat); err != nil {
			return nil, "where-not-resolvable", false
		}
		if where, err = foldWhere(where, cat); err != nil {
			return nil, "where-not-resolvable", false
		}
	}
	// `contain_vars_of_level(whereClause, 1)` — the correlation must
	// live in the WHERE, and it must exist (subselect.c:1509).
	if where == nil || !exprListReadsLevel(splitAnd(where), 1) {
		return nil, "no-level1-correlation", false
	}
	quals := append(splitAnd(where), onQuals...)
	if nestedBodySpansScopes(quals, depth) {
		return nil, "nested-spans-scopes", false
	}
	quals, children, largChildren := extractNestedPullups(quals, !negated, bodyCtx, cat, ps, depth)
	if why, ok := bodyQualsAdmitSublinkList(quals, depth, cat); !ok {
		return nil, why, false
	}
	if exprListHasVolatileBuiltin(quals, cat) {
		return nil, "volatile-qual", false
	}
	return &jtPulledBody{
		leafScans:    leafScans,
		leafWidths:   leafWidths,
		opaque:       opaqueLeaves(leafScans),
		bodyBindings: bodyCtx.bindings,
		quals:        quals,
		children:     children,
		largChildren: largChildren,
	}, "", true
}

// reduceBodyJoins makes inner joins of the outer joins in the FROM clause of a sublink's
// body whose rows without a partner its WHERE clause refuses. With equals each of its
// outputs is compared by = where it is used, and a NULL is equal to nothing.
func reduceBodyJoins(sub *parser.SelectStmt, equals bool, cat catalog.Catalog) *parser.SelectStmt {
	conds := splitParserConjuncts(sub.Where, nil)
	if equals && isStrictOp(parser.OpEq, nil, nil, nil, cat) {
		for _, t := range sub.Targets {
			if t.Expr != nil {
				conds = append(slices.Clip(conds), parser.NewIsNullExpr(t.Expr.Pos(), t.Expr, true))
			}
		}
	}
	from, changed := reduceFromJoins(sub.FromExprs, conds, cat)
	if !changed {
		return sub
	}
	if st := planStateOf(cat); st != nil && len(from) > 0 {
		if st.reducedFrom == nil {
			st.reducedFrom = map[*parser.FromExpr]*parser.FromExpr{}
		}
		st.reducedFrom[&from[0]] = &sub.FromExprs[0]
	}
	out := *sub
	out.FromExprs = from
	return &out
}

// reduceInBodies is reduceBodyJoins for each `x IN (SELECT ...)` that has to be true for
// the condition e to be. The body is planned by itself first, where a FULL JOIN could be
// one that cannot be executed.
func reduceInBodies(e parser.Expr, cat catalog.Catalog) parser.Expr {
	conds, changed := splitParserConjuncts(e, nil), false
	for i, c := range conds {
		in, ok := c.(*parser.InExpr)
		if !ok || !equalsBody(in) || !sublinkBodyIsPlain(in.Subquery, cat) {
			continue
		}
		if sub := reduceBodyJoins(in.Subquery, true, cat); sub != in.Subquery {
			cp := *in
			cp.Subquery = sub
			conds[i], changed = &cp, true
		}
	}
	if !changed {
		return e
	}
	return andParserConjuncts(conds)
}

// reduceFromJoins is reduceOuterJoins for a FROM clause below conds, and for its
// simple subqueries, which PostgreSQL has pulled up before.
func reduceFromJoins(items []parser.FromExpr, conds []parser.Expr, cat catalog.Catalog) ([]parser.FromExpr, bool) {
	from, changed := slices.Clone(items), false
	for i := range from {
		item := &from[i]
		if len(item.Joins) > 0 && len(conds) > 0 {
			// An anti join needs its IS NULL test no more; the plan of the body sees to that.
			if r, anti := reduceOuterJoins(*item, andParserConjuncts(conds), cat); len(anti) == 0 && joinTypesDiffer(*item, r) {
				*item, changed = r, true
			}
		}
		item.Joins = slices.Clone(item.Joins)
		joins := make([]*parser.JoinExpr, len(item.Joins))
		for k := range item.Joins {
			joins[k] = &item.Joins[k]
		}
		for pos := range len(joins) + 1 {
			rv := &item.Base
			if pos > 0 {
				rv = &joins[pos-1].Right
			}
			if rv.Subquery == nil {
				continue
			}
			// The conditions that a row of the operand has to fulfil to be seen above:
			// up to the join that can replace it by NULLs, that one's included.
			nulls := nullingJoin(joins, pos)
			var above []parser.Expr
			if nulls == len(joins) {
				above = slices.Clip(conds)
			}
			for k := max(pos-1, 0); k < len(joins) && k <= nulls; k++ {
				if joins[k].Type == parser.JoinInner || k == nulls && joins[k].Type != parser.JoinFull {
					above = splitParserConjuncts(joins[k].On, above)
				}
			}
			var in []parser.FromExpr
			var ok bool
			if group, grouped := rv.GroupedJoin(); grouped {
				in, ok = reduceFromJoins([]parser.FromExpr{group}, above, cat)
			} else {
				in, ok = reduceSubqueryJoins(*rv, above, cat)
			}
			if ok {
				own := *rv.Subquery
				own.FromExprs = in
				rv.Subquery, changed = &own, true
			}
		}
	}
	return from, changed
}

// reduceSubqueryJoins is reduceFromJoins for the FROM clause of the subquery rv below the
// conditions above on its outputs.
func reduceSubqueryJoins(rv parser.RangeVar, above []parser.Expr, cat catalog.Catalog) ([]parser.FromExpr, bool) {
	body, ok := simpleDerivedPullupBody(parser.FromExpr{Base: rv}, cat)
	if !ok {
		// One of its operands is not simple.
		if body = rv.Subquery; !sublinkBodyIsPlain(body, cat) {
			return nil, false
		}
	}
	conds := splitParserConjuncts(body.Where, nil)
	if rel, ok := bodyRel(rv.Alias, rv.Columns, body); ok {
		for _, c := range conditionsOn(above, []chainRel{rel}) {
			conds = append(slices.Clip(conds), c.in)
		}
	}
	return reduceFromJoins(body.FromExprs, conds, cat)
}

// joinTypesDiffer compares an item with what reduceOuterJoins made of it.
func joinTypesDiffer(a, b parser.FromExpr) bool {
	for i, j := range a.Joins {
		if j.Type != b.Joins[i].Type || j.NoMatch != b.Joins[i].NoMatch {
			return true
		}
		if in, ok := j.Right.GroupedJoin(); ok {
			if out, _ := b.Joins[i].Right.GroupedJoin(); joinTypesDiffer(in, out) {
				return true
			}
		}
	}
	return false
}

// pullUpDerivedLinks makes a sublink's body, a simple SELECT, one leaf: the subquery
// of its FROM clause and of the conditions that do not read the parent, with the
// columns that the others and targets need. The conditions that read it become the join
// clauses; the targets are returned over the columns of the leaf. PostgreSQL has the
// FROM clause itself in the join; a body with an outer join, a merged column or a
// LATERAL item has no flat list of relations here.
func pullUpDerivedLinks(sub *parser.SelectStmt, targets []parser.ResTarget, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, []Expr, string, bool) {
	fail := func(why string) (*jtPulledBody, []Expr, string, bool) { return nil, nil, why, false }
	if sub.Where == nil {
		return fail("no-level1-correlation")
	}
	if parent.rtScope != nil {
		parent.rtScope.ctidPulled = true
	}
	// Without the WHERE, so that no outer join is reduced by a clause that is
	// placed elsewhere.
	from := *sub
	from.Where = nil
	node, bodyCtx, err := planPulledFrom(&from, false, parent, cat, ps)
	if err != nil {
		return fail("from-clause-not-plannable")
	}
	if refs := escapingRefs(node); !refs.ok || refs.own || refs.above {
		return fail("from-clause-parent-ref")
	}
	var local, link []parser.Expr
	var quals []Expr
	leaf := *sub
	leaf.Targets, leaf.Where = nil, nil
	at := map[int]int{}
	// overLeaf writes e over the columns of the leaf, which gets those that e reads.
	overLeaf := func(e Expr, pos0 int) (Expr, bool) {
		bad := false
		out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{Rewrite: func(x Expr) Expr {
			switch r := x.(type) {
			case *ColumnRef:
				pos, seen := at[r.Index]
				if !seen {
					b, okB := bindingOfColumn(bodyCtx.bindings, r.Index)
					if !okB || r.Index-b.offset >= len(b.table.Columns) {
						bad = true
						return x
					}
					name := b.alias
					if name == "" {
						name = b.table.Name
					}
					col := []string{b.table.Columns[r.Index-b.offset].Name}
					if name != "" {
						col = append([]string{name}, col...)
					}
					pos = len(leaf.Targets)
					at[r.Index] = pos
					leaf.Targets = append(leaf.Targets, parser.ResTarget{Expr: parser.NewColumnRef(pos0, col), Alias: col[len(col)-1]})
				}
				cp := *r
				cp.Index, cp.SourceTableIdx = pos, 0
				return &cp
			case *CTIDExpr, *TableOidExpr, *RowExpr:
				bad = true
			}
			return x
		}})
		return out, ok && !bad
	}
	for _, c := range splitParserAnd(sub.Where) {
		q, err := resolveExpr(c, bodyCtx)
		if err != nil {
			return fail("where-not-resolvable")
		}
		if exprListHasVolatileBuiltin([]Expr{q}, cat) {
			return fail("volatile-qual")
		}
		if !exprReadsLevel(q, 1) {
			local = append(local, c)
			continue
		}
		link = append(link, c)
		if exprHasSublinkPlan(q) {
			return fail("derived-link-sublink")
		}
		q, ok := overLeaf(q, c.Pos())
		if !ok {
			return fail("derived-link-shape")
		}
		quals = append(quals, q)
	}
	if len(link) == 0 {
		return fail("no-level1-correlation")
	}
	outs := make([]Expr, len(targets))
	for i, t := range targets {
		if t.Expr == nil {
			return fail("derived-target")
		}
		e, err := resolveExpr(t.Expr, bodyCtx)
		if err != nil || exprListHasVolatileBuiltin([]Expr{e}, cat) || exprHasSublinkPlan(e) || exprReadsLevel(e, 1) {
			return fail("derived-target")
		}
		var ok bool
		if outs[i], ok = overLeaf(e, t.Expr.Pos()); !ok {
			return fail("derived-target")
		}
	}
	if len(leaf.Targets) == 0 {
		leaf.Targets = []parser.ResTarget{{Expr: parser.NewIntegerConst(sub.Pos(), 1)}}
	}
	for _, c := range local {
		if leaf.Where == nil {
			leaf.Where = c
		} else {
			leaf.Where = parser.NewBinaryOp(c.Pos(), parser.OpAnd, leaf.Where, c)
		}
	}
	pb, why, ok := planDerivedBody(&leaf, "", parent, cat, ps, depth)
	if !ok {
		return fail(why)
	}
	if pb.lateral || len(pb.leafScans[0].Output()) != len(leaf.Targets) {
		return fail("derived-leaf-shape")
	}
	// The columns of the leaf are known now.
	out := pb.leafScans[0].Output()
	for _, list := range [][]Expr{quals, outs} {
		for i, q := range list {
			list[i], _ = cloneExprRefs(q, scopeVeto, exprRewriter{Rewrite: func(x Expr) Expr {
				if r, isCol := x.(*ColumnRef); isCol {
					r.SourceTableIdx = out[r.Index].SourceTableIdx
				}
				return x
			}})
		}
	}
	pb.quals = quals
	return pb, outs, "", true
}

// planPulledFrom plans the FROM clause of a sublink's body with the parent's
// columns visible at level 1. pull allows the subqueries in it to be pulled up.
func planPulledFrom(sub *parser.SelectStmt, pull bool, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings) (Node, *resolveContext, error) {
	st := mustPlanState(cat)
	defer func(prev *resolveContext, lock lockScope, pulled bool) {
		st.parent, st.lock, st.prune.pulled = prev, lock, pulled
	}(st.parent, st.lock, st.prune.pulled)
	st.prune.pulled = true
	// The locking clauses of the query do not cover the tables of a sublink.
	st.parent, st.lock = parent, lockScope{marks: len(st.lock.clauses) > 0 || st.lock.marks}
	var node Node
	var bodyCtx *resolveContext
	var err error
	if pull || len(sub.FromExprs) == 0 {
		node, bodyCtx, err = planFromClause(sub, cat, ps, parent.rtScope)
	} else {
		node, bodyCtx, _, err = planFromClauseItems(sub, sub.FromExprs, &fromPullups{}, cat, ps, parent.rtScope)
	}
	if err == nil && bodyCtx == nil {
		err = errNotPulled
	}
	if err != nil {
		return nil, nil, err
	}
	bodyCtx.cat, bodyCtx.parent, bodyCtx.settings, bodyCtx.pullupModes = cat, parent, ps, parent.pullupModes
	annotateForeignLeaves(node, sub, bodyCtx, cat)
	if bodyCtx.rtable == nil {
		numberRelations(node, nil, sub, bodyCtx, rtableScopeFrom(bodyCtx), cat)
	}
	return node, bodyCtx, nil
}

var errNotPulled = errors.New("no scope for the FROM clause")

func bindingOfColumn(bs []rangeBinding, idx int) (rangeBinding, bool) {
	for _, b := range bs {
		if b.table != nil && idx >= b.offset && idx < b.offset+len(b.table.Columns) {
			return b, true
		}
	}
	return rangeBinding{}, false
}

func opaqueLeaves(leaves []Node) []bool {
	out := make([]bool, len(leaves))
	for i, l := range leaves {
		switch x := l.(type) {
		case *SeqScan, *ForeignScan, *CTEScan, *MaterializedCTEScan:
		case *SetOp:
			out[i] = !setOpExpandsTableHierarchy(x)
		default:
			out[i] = true
		}
	}
	return out
}

// leafRefs tells what a leaf reads outside itself: a column of the scope it was
// planned in (own), one of a scope above (above). ok is false if it holds an
// expression that cannot be searched.
type leafRefs struct{ own, above, ok bool }

func escapingRefs(n Node) leafRefs {
	var refs leafRefs
	r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		if o, isOuter := e.(*OuterColumnRef); isOuter {
			refs.own = refs.own || o.Level == depth+1
			refs.above = refs.above || o.Level > depth+1
		}
		return e, false
	})
	r.node(n, 0)
	refs.ok = !r.failed
	return refs
}

// lowerOuterRefs moves n out of a level it does not read.
func lowerOuterRefs(n Node) (Node, bool) {
	r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		if o, isOuter := e.(*OuterColumnRef); isOuter && o.Level > depth+1 {
			o.Level--
			return o, true
		}
		return e, false
	})
	n = r.node(n, 0)
	return n, !r.failed
}

// exprReadsLevel is contain_vars_of_level: whether e, or a sublink in it, reads
// the query level hops further out.
func exprReadsLevel(e Expr, level int) bool {
	found := false
	r := newPlanRewriter(func(x Expr, depth int) (Expr, bool) {
		if o, isOuter := x.(*OuterColumnRef); isOuter && o.Level == depth+level {
			found = true
		}
		return x, false
	})
	r.expr(e, 0)
	return found || r.failed
}

// pullupKey identifies the body of a sublink. planExistsExpr hands out a new copy
// of the statement at each planning, which has the FROM list of the original.
// reduceBodyJoins makes a new list, planState.reducedFrom has the original.
type pullupKey struct {
	exprs *parser.FromExpr
	vars  *parser.RangeVar
}

func pullupKeyOf(s *parser.SelectStmt, cat catalog.Catalog) (k pullupKey) {
	if s != nil && len(s.FromExprs) > 0 {
		k.exprs = &s.FromExprs[0]
		if st := planStateOf(cat); st != nil {
			for from := st.reducedFrom[k.exprs]; from != nil; from = st.reducedFrom[from] {
				k.exprs = from
			}
		}
	} else if s != nil && len(s.From) > 0 {
		k.vars = &s.From[0]
	}
	return k
}

// demotePullup makes the next pull-up treat the sublink of pb in the next
// simpler way. false if there is none.
func (ctx *resolveContext) demotePullup(pb *jtPulledBody) bool {
	if pb == nil {
		return false
	}
	key := pullupKeyOf(pb.subquery, ctx.cat)
	if key == (pullupKey{}) || ctx.pullupModes[key] == pullupKeep {
		return false
	}
	if ctx.pullupModes == nil {
		ctx.pullupModes = map[pullupKey]pullupMode{}
	}
	if pb.derived || ctx.pullupModes[key] == pullupDerived {
		ctx.pullupModes[key] = pullupKeep
	} else {
		ctx.pullupModes[key] = pullupDerived
	}
	return true
}

// pushBodyQuals moves conditions of a body that is pulled up into the views and
// subqueries of its FROM clause, as planSelect does for a body that is not.
func pushBodyQuals(sub *parser.SelectStmt, parent *resolveContext, cat catalog.Catalog) *parser.SelectStmt {
	return pushWhereQualsIntoSubqueries(pushWhereQualsIntoUnionAllItems(sub, cat, parent.rtScope), cat, parent.settings, parent.rtScope)
}

// bindPulledBodyScope builds the provisional resolve scope for a pulled
// body: the same planFromClause the body's own planSelect would run,
// chained to the parent context so correlation resolves through
// `ctx.parent` exactly as it did when the body's plan was built. The
// body's jointree must come back as a flat inner/cross chain of bare
// scans — one leaf per binding — or the body is not splicable.
// The trailing string is the sub-reason the body failed on, for the pull-up
// census: "which arm next" was answered by counting, and the answer landed
// here, so the next question ("why does a body fail to bind") has to be
// countable too rather than re-derived by reading the code.
func bindPulledBodyScope(sub *parser.SelectStmt, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings) (*resolveContext, []Node, []int, []Expr, string, bool) {
	if parent.rtScope != nil {
		parent.rtScope.ctidPulled = true // M0146-0238: spliced into a join
	}
	node, bodyCtx, err := planPulledFrom(sub, true, parent, cat, ps)
	if err != nil {
		return nil, nil, nil, nil, "from-clause-not-plannable", false
	}
	leafScans, onQuals, why, ok := flattenPulledBodyTree(node, len(bodyCtx.bindings))
	if !ok {
		return nil, nil, nil, nil, why, false
	}
	// M0146-0057: the body's FROM walk may itself pull a subquery up — a
	// reference to an inlinable CTE reads as a plain relation name to
	// sublinkBodyIsSimple, and planFromClause then splices its body in
	// (M0146-0007e). That body's WHERE comes back in pulledQuals, which
	// planSelect would AND into the scope's WHERE; this splice bypasses
	// planSelect, so the conjuncts travel with the ON quals or the pulled
	// body's rows go unfiltered. A pulled qual that is correlated or holds a
	// sublink was resolved against a scope this splice does not rebuild, so
	// such a body stays a SubPlan.
	for _, q := range bodyCtx.pulledQuals {
		if exprHasOuterRef(q) || exprHasSublinkPlan(q) {
			return nil, nil, nil, nil, "pulled-from-item-qual", false
		}
		onQuals = append(onQuals, q)
	}
	widths := make([]int, len(leafScans))
	for i, l := range leafScans {
		widths[i] = len(l.Output())
	}
	return bodyCtx, leafScans, widths, onQuals, "", true
}

// flattenPulledBodyTree decomposes the body's provisional jointree into
// its leaf scans plus the conjuncts of its inner-join ON clauses. Any
// non-inner link, any leaf that is not a bare *SeqScan (a demoted outer
// join, a derived item, an already-rewritten access path), or a leaf
// count that disagrees with the binding count fails the whole body —
// the flat splice has no leaf to stand in for any of those.
func flattenPulledBodyTree(node Node, wantLeaves int) ([]Node, []Expr, string, bool) {
	var leaves []Node
	var quals []Expr
	why := ""
	var walk func(n Node, at int) bool
	walk = func(n Node, at int) bool {
		j, isJoin := n.(*Join)
		if !isJoin {
			leaves = append(leaves, n)
			return true
		}
		if j.Type != JoinTypeInner && j.Type != JoinTypeCross || j.Lateral {
			why = "body-outer-join"
			return false
		}
		if !walk(j.Left, at) || !walk(j.Right, at+len(j.Left.Output())) {
			return false
		}
		if j.Predicate == nil {
			return true
		}
		// Its columns count from the join's own first one.
		p, ok := shiftScopeColumns(j.Predicate, at)
		if !ok {
			why = "body-on-qual-shape"
			return false
		}
		quals = append(quals, splitAnd(p)...)
		return true
	}
	if !walk(node, 0) {
		return nil, nil, why, false
	}
	if len(leaves) != wantLeaves {
		return nil, nil, "body-leaf-count-mismatch", false
	}
	for _, l := range leaves {
		if scan, isScan := l.(*SeqScan); isScan && scan.TableSample == nil {
			continue
		}
		if _, isForeign := l.(*ForeignScan); isForeign {
			continue
		}
		// A `*CTEScan` is a base rel of the pulled jointree, as PG's CTE
		// RTE is: `seamLeafBinding` admits it and prices it from its body
		// (M0145-0013). M0145-0011 scope (c) measured it behind a default-off
		// knob; M0145-0008ac promoted it once the parameterised inner it
		// needs through a join existed (M0146-0049d).
		_, isCTE := l.(*CTEScan)
		if _, dml := l.(*MaterializedCTEScan); isCTE || dml {
			continue
		}
		// Any other item is one leaf as it is (jtPulledBody.opaque), unless it
		// reads the parent.
		if refs := escapingRefs(l); !refs.ok || refs.own || refs.above {
			return nil, nil, "body-leaf-" + nliProbeIndexName(l), false
		}
	}
	return leaves, quals, "", true
}

// splicePulledLeaves inserts the pulled bodies' leaf scans at their
// leaf-item positions — [pu.base, pu.base+pu.nLeaves), the slots the
// pull-up already numbered into ctx.joinlist — directly after the
// real (emitting) leaves and BEFORE any synthetic leaves the chain
// walk extracted, and shifts every extracted leaf index at-or-above
// pu.base up by pu.nLeaves so the extracted set keeps the problem
// tail.
//
// It is called after `extractSearchLeaves`, before the synthetic-leaf
// accounting, so the spliced leaves participate in every check the
// walk-derived leaves do (tail ordering, offset agreement, leaf-count
// arithmetic) under exactly the same rules.
//
// It performs no qual work: the pulled leaves are real leaf items
// now, so there is no link record to build — classifyPulledQuals runs
// once the problem spans exist.
func splicePulledLeaves(pu *jtPullup, nReal int, nprefix int, ctx *resolveContext, scans *[]Node, widths *[]int, semiAnti *[]semiAntiChainLink, outer *[]outerChainLink, onQuals *[]chainOnQual) bool {
	if pu == nil || pu.nLeaves == 0 {
		return true
	}
	if pu.base != nprefix-pu.nLeaves {
		// The pull-up numbered the pulled leaf items against the
		// joinlist's relation count at pull-up time; the pulled band is
		// always the problem's LAST leaves (deferred chain semi/anti
		// items sit below it, M0145-0005 slice 6) — a mismatch is a
		// numbering desync, not a shape to plan around.
		return false
	}
	pos := pu.base
	if pos < nReal || pos > len(*scans) {
		return false
	}
	// realTotal is the walk-order base of the first non-real leaf:
	// every position before it is a real prefix leaf. The pulled
	// arm's qual rebase assumes the emitting space is exactly
	// [0, len(ctx.schema)) — a real leaf that does not emit (a
	// demoted-ANTI right side mid-chain is the production shape)
	// would leave a hole the pulled refs could land in.
	realTotal := 0
	for i := 0; i < nReal && i < len(*widths); i++ {
		realTotal += (*widths)[i]
	}
	if realTotal != len(ctx.schema) {
		return false
	}
	// A pulled leaf at index >= maxSearchRels has no RelSet bit — the
	// seam's own overflow check catches it one step later anyway, but
	// declining here keeps every shift below well-formed.
	if len(*scans)+pu.nLeaves > maxSearchRels {
		return false
	}
	var pulledScans []Node
	var pulledWidths []int
	for _, pb := range pu.bodies {
		pulledScans = append(pulledScans, pb.leafScans...)
		pulledWidths = append(pulledWidths, pb.leafWidths...)
	}
	merged := make([]Node, 0, len(*scans)+pu.nLeaves)
	merged = append(merged, (*scans)[:pos]...)
	merged = append(merged, pulledScans...)
	merged = append(merged, (*scans)[pos:]...)
	*scans = merged
	mw := make([]int, 0, len(*widths)+pu.nLeaves)
	mw = append(mw, (*widths)[:pos]...)
	mw = append(mw, pulledWidths...)
	mw = append(mw, (*widths)[pos:]...)
	*widths = mw
	// Every chain-extracted leaf index at-or-above the splice point moves
	// up by nLeaves: the extracted links' hands, their SpecialJoinInfo
	// fields (renumbered to real leaf bits during the walk), the
	// outer links' sides, and the inner ON quals' belowNullable.
	// Deferred chain semi/anti items (realLeaf links) sit BELOW pos —
	// their indices are unaffected.
	shift := func(rs RelSet) RelSet { return shiftRelSetAbove(rs, pos, pu.nLeaves) }
	for i := range *semiAnti {
		lk := &(*semiAnti)[i]
		lk.lhs, lk.rhs = shift(lk.lhs), shift(lk.rhs)
		if lk.sjinfo != nil {
			lk.sjinfo.SynLefthand = shift(lk.sjinfo.SynLefthand)
			lk.sjinfo.SynRighthand = shift(lk.sjinfo.SynRighthand)
			lk.sjinfo.MinLefthand = shift(lk.sjinfo.MinLefthand)
			lk.sjinfo.MinRighthand = shift(lk.sjinfo.MinRighthand)
		}
	}
	for i := range *outer {
		(*outer)[i].preserved = shift((*outer)[i].preserved)
		(*outer)[i].nullable = shift((*outer)[i].nullable)
	}
	for i := range *onQuals {
		(*onQuals)[i].belowNullable = shift((*onQuals)[i].belowNullable)
		(*onQuals)[i].scope = shift((*onQuals)[i].scope)
	}
	return true
}

// shiftRelSetAbove moves every leaf-index bit at-or-above base up by
// delta, leaving lower bits in place — the pulled leaves splice in
// ahead of the extracted (synthetic) ones, so an extracted leaf index
// ≥ base lands at base+delta.
func shiftRelSetAbove(rs RelSet, base, delta int) RelSet {
	if rs == 0 || delta == 0 {
		return rs
	}
	below := rs & leafRangeRelSet(0, base)
	above := rs &^ leafRangeRelSet(0, base)
	return below | (above << uint(delta))
}

// classifyPulledQuals rebases each pulled body's bound quals into
// problem space and classifies them — the work that used to
// build a link record, now feeding the plain conjunct pools
// directly since the pulled leaves are real searched items:
// correlation (cross-side) conjuncts and body-local conjuncts both
// join the caller's `searchQuals` pool — the partition lands the
// former on the semijoin's join clause and the latter inside the RHS,
// exactly distribute_qual_to_rels's placement — and outer-local
// conjuncts (SEMI only) hoist to pu.outerQuals. An outer-local
// restriction under an ANTI join cannot be hoisted:
// `NOT EXISTS(... WHERE outer.x = 5)` must keep the rows where
// outer.x != 5, so it declines instead. Each body's SpecialJoinInfo
// is appended to ctx.joinInfoList — the leaf items it constrains are
// real joinlist members, so no link record survives.
//
// spans is the problem's own leaf-span table — pulled leaves sit at
// [pu.base, pu.base+nLeaves) in it, the positions splicePulledLeaves
// assigned and the joinlist items name.
func classifyPulledQuals(pu *jtPullup, nReal int, spans []leafSpan, ctx *resolveContext, searchQuals *[]Expr, held *[]ojHeldQual, lateral map[int]RelSet, links []outerChainLink) bool {
	if pu == nil || pu.nLeaves == 0 {
		return true
	}
	emittingBits := leafRangeRelSet(0, nReal)
	emittingTotal := len(ctx.schema)
	// M0145-0014: a NESTED body's left-hand side is the emitting rels PLUS
	// every ancestor body's leaves, because the link predicate the nested
	// pull-up synthesised reads a column of its PARENT body. Both maps fill
	// as the walk goes, which is sound because `flattenPulledBodies` emits a
	// parent before its children.
	bodyBase := map[*jtPulledBody]int{}
	bodyN := map[*jtPulledBody]int{}
	baseOf := func(b *jtPulledBody) (int, bool) {
		v, ok := bodyBase[b]
		return v, ok
	}
	// The pulled band starts at pu.base — after the deferred chain
	// semi/anti items, not at nReal (M0145-0005 slice 6). A pulled qual
	// whose relids touch that band falls through the switch's default arm
	// (`qual-spans-neither`) — the band's rels are non-emitting and cannot
	// be named from a sublink body, so the decline is defensive.
	pos := pu.base
	type onSide struct{ side, rhs RelSet }
	var onSides []onSide // of the bodies so far that are sublinks of ON clauses
	for _, pb := range pu.bodies {
		n := len(pb.leafScans)
		rhs := leafRangeRelSet(pos, pos+n)
		pullSpans := spans[pos : pos+n]
		bodyBase[pb] = pos
		bodyN[pb] = n
		outer := emittingBits
		if pb.side != 0 {
			// The joins of sublinks deeper in that side belong to it.
			outer = pb.side
			for i := range onSides {
				if side := onSides[i].side; side != pb.side && relsSubset(side, pb.side) {
					outer |= onSides[i].rhs
				}
			}
		}
		leftBits := outer
		for anc := pb.parent; anc != nil; anc = anc.parent {
			ab, okA := bodyBase[anc]
			an, okN := bodyN[anc]
			if !okA || !okN {
				notePullupClassify("ancestor-not-numbered")
				return false
			}
			leftBits |= leafRangeRelSet(ab, ab+an)
		}
		// A larg child splices below this body in ITS larg subtree — its
		// leaves join this body's syn_lefthand (prepjointree.c:749-754:
		// the jtlink1 insert takes the current spine as its own larg,
		// so the new join's syn left scope includes everything already
		// stacked there). Larg children emit before their parent in flat
		// order, so their slots are already numbered; subtreeLeaves
		// covers their own descendants the way sjRhs does.
		for _, lc := range pb.largChildren {
			lb, okA := bodyBase[lc]
			if !okA {
				notePullupClassify("larg-child-not-numbered")
				return false
			}
			leftBits |= leafRangeRelSet(lb, lb+lc.subtreeLeaves)
		}
		// Until the body is placed, it is what stands in the way.
		pu.refused = pb
		var spanning, outerOnly []Expr
		for _, q := range pb.quals {
			rebased, ok := rebasePulledQual(q, pb, pullSpans, emittingTotal, ctx, spans, baseOf)
			if !ok {
				notePullupClassify("rebase-failed")
				return false
			}
			rs, attributable := relidsOfExpr(rebased, spans)
			if !attributable || rs == 0 {
				notePullupClassify("unattributable")
				return false
			}
			pu.places.add(rebased, pb.scope)
			if pb.side != 0 {
				if sublinkReadsRow(rebased) {
					notePullupClassify("on-qual-reads-row")
					return false
				}
				pu.scopes[rebased] = leftBits | rhs
			}
			switch {
			case relsOverlap(rs, leftBits) && relsOverlap(rs, rhs):
				spanning = append(spanning, rebased)
			case relsSubset(rs, rhs):
				// A qual confined to the pulled body's own rels is placed by
				// one of TWO mechanisms downstream, and the choice is decided
				// by how many rels it touches:
				//
				//   - two or more: it is a JOIN clause, and
				//     `buildRestrictInfos` files it as a restrictInfo — which
				//     is exactly what `searchConsumes` tests for;
				//   - exactly one: it is a BASE restriction, and
				//     `partitionConjunctsForJoinPlanning` (which runs on this
				//     very conjunct pool, right after this function returns)
				//     routes it to `locals.byBinding[leaf]`, where the seam's
				//     pulled-leaf loop wraps the leaf in a LeafLocal `*Filter`
				//     and prices it through `estimateBaseRelInfo`.
				//
				// Requiring `searchConsumes` for BOTH was the M0145-0003
				// defect root-caused on 2026-09-21: `buildRestrictInfos`'
				// `add` drops every clause with `relLevel < 2` by design, so a
				// single-rel body qual could never satisfy it and the whole
				// body was refused. Since `pulled` has already suppressed the
				// legacy pre-DP route by then, the statement lost its semijoin
				// from both routes — TPC-H Q4's `l_commitdate < l_receiptdate`
				// cost it a 10x regression on the jointree arm.
				//
				// PG has no equivalent step: `distribute_qual_to_rels`
				// (initsplan.c) puts a single-rel qual on that rel's
				// `baserestrictinfo` and the pull-up proceeds.
				if relLevel(rs) >= 2 && !searchConsumes(rebased, spans) {
					notePullupClassify("body-join-qual-not-consumable")
					return false
				}
				*searchQuals = append(*searchQuals, rebased)
			case relsSubset(rs, leftBits):
				if pb.jointype == parser.JoinAnti && sublinkReadsRow(rebased) {
					notePullupClassify("anti-outer-local-qual")
					return false
				}
				outerOnly = append(outerOnly, rebased)
			default:
				notePullupClassify("qual-spans-neither")
				return false
			}
		}
		for _, c := range spanning {
			if !searchConsumes(c, spans) {
				return false
			}
		}
		*searchQuals = append(*searchQuals, spanning...)
		// syn_righthand is the body's whole SUBTREE, not just its own
		// leaves — see jtPulledBody.subtreeLeaves.
		sjRhs := leafRangeRelSet(pos, pos+pb.subtreeLeaves)
		sjLeft := leftBits
		if pb.parent != nil {
			// PG splices a nested conversion into the PARENT's `j->rarg` and
			// recurses the quals with `available_rels = child_rels`
			// (prepjointree.c:682-693), so the child semijoin is ordered
			// INSIDE the parent's right-hand side.
			sjLeft = leftBits &^ outer
		}
		// M0145-0008ae: `reduce_unique_semijoins` — a semijoin to a single
		// rel that is unique for the join clauses gets no SpecialJoinInfo,
		// so the search plans it as the inner join it is.
		// Under real grouping sets PG's pull-up wraps the RHS outputs in
		// PlaceHolderVars (ctx.groupingSetsWrapAll), so neither proof sees a
		// plain Var: the semijoin stays, and unique-ifying its RHS is paid.
		var need RelSet
		if pb.lateral {
			for _, idx := range lateralColumns(pb.leafScans[0]) {
				rs, ok := relidsOfExpr(&ColumnRef{Index: idx}, spans)
				if !ok || !relsSubset(rs, outer) {
					notePullupClassify("lateral-column")
					return false
				}
				need |= rs
			}
			lateral[pos] = need
		}
		lower := ctx.joinInfoList
		if pb.side != 0 {
			lower = slices.DeleteFunc(slices.Clone(lower), func(o *SpecialJoinInfo) bool {
				return o != nil && !relsSubset((o.SynLefthand|o.SynRighthand)&emittingBits, leftBits)
			})
		}
		sj := pulledSemiJoinInfo(pb.jointype, sjRhs, sjLeft, spanning, outerOnly, need, spans, lower)
		if pb.side != 0 {
			ctx.joinInfoList = growSides(links, ctx.joinInfoList, pb.side, sj.MinLefthand, sjRhs)
			onSides = append(onSides, onSide{pb.side, sjRhs})
		}
		if pb.jointype == parser.JoinAnti {
			// A condition on the left side of an anti join is one of the join:
			// rows that fail it are kept.
			for _, q := range outerOnly {
				*held = append(*held, ojHeldQual{clause: q, scopeCols: linkScopeCols(sj.MinLefthand|sj.MinRighthand, spans)})
			}
		} else {
			pu.outerQuals = append(pu.outerQuals, outerOnly...)
		}
		if !pb.lateral && !ctx.groupingSetsWrapAll && pulledSemiRhsIsUnique(pb, sjRhs, spanning, *searchQuals, spans, ctx.cat) {
			notePullupClassify("semijoin-reduced-to-inner")
			pos += n
			continue
		}
		if !joinInfoListHas(ctx.joinInfoList, sj) {
			// M0145-0008ab: a derived ANY_subquery proven distinct on its
			// output unique-ifies for free — see SpecialJoinInfo.SemiRhsDistinct.
			sj.SemiRhsDistinct = pb.derived && pb.distinct && pb.subtreeLeaves == 1 && !ctx.groupingSetsWrapAll
			at := len(ctx.joinInfoList)
			if pb.side != 0 {
				// The lower join comes first.
				at = slices.IndexFunc(ctx.joinInfoList, func(o *SpecialJoinInfo) bool {
					return o != nil && relsSubset(sjRhs, o.SynLefthand|o.SynRighthand)
				})
				if at < 0 {
					return false
				}
			}
			ctx.joinInfoList = slices.Insert(slices.Clip(ctx.joinInfoList), at, sj)
		}
		pos += n
	}
	pu.refused = nil
	// links have the leaves of all sublinks inside them now, so scopes need them too.
	for c, scope := range pu.scopes {
		for _, s := range onSides {
			if relsSubset(s.side, scope) {
				pu.scopes[c] |= s.rhs
			}
		}
	}
	return true
}

// lateralColumns are the columns of the statement that a lateral leaf reads.
func lateralColumns(n Node) []int {
	var out []int
	newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		if o, isOuter := e.(*OuterColumnRef); isOuter && o.Level == depth+1 {
			out = append(out, o.Index)
		}
		return e, false
	}).node(n, 0)
	return out
}

// pulledSemiJoinInfo builds the SpecialJoinInfo for a pulled semi/anti
// link — make_outerjoininfo's SEMI arm (initsplan.c:1774-1806) plus
// compute_semijoin_info's unique-ification fields (initsplan.c:2040+):
//
//	syn_lefthand  = every emitting rel (the syntactic left scope)
//	syn_righthand = the body's leaves
//	min_lefthand  = (clause relids and what the RHS reads laterally) ∩ left,
//	                all of left if that is empty, with the lower outer joins
//	                that have to come first
//	min_righthand = the whole body — its own leaves are inner-joined,
//	                so PG's inner_join_rels union covers them all
//	lhs_strict    = a spanning clause exists
//	semi_rhs_exprs / can_btree / can_hash = from the AND'ed equality
//	clauses.
func pulledSemiJoinInfo(jointype parser.JoinType, rhs, emittingBits RelSet, spanning, outerOnly []Expr, need RelSet, allSpans []leafSpan, lower []*SpecialJoinInfo) *SpecialJoinInfo {
	sj := &SpecialJoinInfo{
		Jointype:     jointype,
		SynLefthand:  emittingBits,
		SynRighthand: rhs,
		MinRighthand: rhs,
		LhsStrict:    len(spanning) > 0,
	}
	for _, q := range append(append([]Expr(nil), spanning...), outerOnly...) {
		if rs, ok := relidsOfExpr(q, allSpans); ok {
			sj.MinLefthand |= rs & emittingBits
		}
	}
	sj.MinLefthand |= need & emittingBits
	if sj.MinLefthand == 0 {
		sj.MinLefthand = emittingBits
	}
	// A lower outer join whose nullable side the clauses read has to come first
	// (make_outerjoininfo, "Lower OJ is in our LHS"); a FULL join always.
	for _, other := range lower {
		both := other.SynLefthand | other.SynRighthand
		switch other.Jointype {
		case parser.JoinLeft:
			if relsOverlap(sj.MinLefthand, other.SynRighthand) {
				sj.MinLefthand |= both & emittingBits
			}
		case parser.JoinFull:
			if relsOverlap(emittingBits, both) {
				sj.MinLefthand |= both & emittingBits
			}
		}
	}
	// A leaf with a parameter has no unique-ified path.
	if jointype != parser.JoinSemi || need != 0 {
		return sj
	}
	// compute_semijoin_info: AND'ed equality clauses with RHS vars on
	// exactly one side feed the unique-ification lists; anything else
	// leaves the semijoin un-unique-ifiable (the flags stay false —
	// PG's `return` arm, not a failure).
	rhsExprs := make([]Expr, 0, len(spanning))
	allEq := len(spanning) > 0
	for _, q := range spanning {
		b, isBin := q.(*BinaryOp)
		if !isBin || b.Op != parser.OpEq {
			allEq = false
			continue
		}
		leftRs, lok := relidsOfExpr(b.Left, allSpans)
		rightRs, rok := relidsOfExpr(b.Right, allSpans)
		switch {
		case rok && relsSubset(rightRs, rhs) && (!lok || !relsOverlap(leftRs, rhs)):
			rhsExprs = append(rhsExprs, uniqueOperand(b.Right))
		case lok && relsSubset(leftRs, rhs) && (!rok || !relsOverlap(rightRs, rhs)):
			rhsExprs = append(rhsExprs, uniqueOperand(b.Left))
		default:
			allEq = false
		}
	}
	if allEq {
		sj.SemiCanBtree = true
		sj.SemiCanHash = true
		sj.SemiRhsExprs = rhsExprs
		// The spanning quals are rebased into problem space, so the RHS
		// operands are problem-space column refs, not positions in the RHS
		// leaf's own output.
		sj.SemiRhsProblemSpace = true
	}
	return sj
}

// uniqueOperand is e without a cast that keeps different values different.
func uniqueOperand(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok && c.IsOperandCast() && (c.SourceType == "int2" || c.SourceType == "int4" || c.SourceType == "float4") {
		return c.Operand
	}
	return e
}

// rebasePulledQual moves one bound body conjunct into problem space:
// `*ColumnRef` indexes shift from the body's own leaf-concat
// coordinates to the pulled leaves' positions (the body's local
// cumulative offsets, read off bodyBindings, map onto pullSpans), and
// `*OuterColumnRef{Level:1}` — a reference into the parent's emitting
// space — becomes a plain `*ColumnRef` at the same flat position,
// while deeper outer refs decrement one level (PG's
// `IncrementVarSublevelsUp(.., -1, 1)`).
//
// The Level-1 index must land inside the emitting space
// (`emittingTotal`) — the parent has no other columns at this stage —
// and, when both sides carry a source identity, the parent binding at
// that position must agree (the self-join disambiguation
// M0071-0009 introduced).
func rebasePulledQual(q Expr, pb *jtPulledBody, pullSpans []leafSpan, emittingTotal int, ctx *resolveContext, allSpans []leafSpan, bodyBase func(*jtPulledBody) (int, bool)) (Expr, bool) {
	failed := false
	// scopeSignal, not scopeVeto (M0145-0014): a body qual may legitimately
	// carry a SubPlan — PG's `pull_up_sublinks_qual_recurse` converts the
	// OUTER sublink first and leaves a non-convertible nested one as a
	// SubPlan inside the pulled-up qual. Under `scopeVeto` `cloneExprRefs`
	// ABORTS the moment it meets an inner-plan slot, which made every such
	// qual fail with `rebase-failed` one step after `bodyQualsAdmitSublinks`
	// let it through — a decline that merely moved.
	//
	// `scopeSignal` reports the crossing and does not descend. The subplan's
	// own refs are not body-local coordinates — this rewrite does not
	// re-stamp them — but a kept sublink CORRELATED to the body (or beyond)
	// does point at coordinates moving underneath it, and M0146-0015c's
	// post-pass (`rebaseQualKeptSubplans`, below) re-bases exactly those:
	// the kept plan is cloned and its escaping refs become pre-lowered
	// PARAM_EXEC args in problem space. An excluded eval-site sublink still
	// cannot ride — that refusal moved into the post-pass, which checks it
	// per sublink instead of declining on the first plan boundary crossed.
	out, ok := cloneExprRefs(q, scopeSignal, exprRewriter{
		OnUnknown: func(x Expr) {
			// M0145-0014: name the node the rewrite aborted on. Without it
			// `rebase-failed` is one string for three different causes and
			// the next loop re-derives which one fired.
			noteRebaseFail("unknown-" + exprTypeName(x))
		},
		Rewrite: func(x Expr) Expr {
			switch r := x.(type) {
			case *ColumnRef:
				leaf, local, found := bodyLeafOf(pb, r.Index)
				if !found {
					noteRebaseFail("body-column-not-in-leaf")
					failed = true
					return x
				}
				r.Index = pullSpans[leaf].lo + local
				if r.SourceTableIdx != 0 {
					r.SourceTableIdx += pb.srcOffset
				}
				return x
			case *OuterColumnRef:
				// M0145-0014: walk `r.Level` steps up the pulled-body chain.
				// Landing on a body means the reference points at a PARENT
				// BODY's columns; running off the top means it points at the
				// emitting scope, which is what Level 1 always meant for a
				// top-level body.
				anc := pb
				hops := 0
				for hops < r.Level && anc != nil {
					anc = anc.parent
					hops++
				}
				if anc != nil {
					base, okBase := bodyBase(anc)
					leaf, local, found := bodyLeafOf(anc, r.Index)
					if !okBase || !found {
						noteRebaseFail("ancestor-column-not-in-leaf")
						failed = true
						return x
					}
					src := r.SourceTableIdx
					if src != 0 {
						src += anc.srcOffset
					}
					return &ColumnRef{
						pos: r.pos, Index: allSpans[base+leaf].lo + local,
						Name: r.Name, Type: r.Type, SourceTableIdx: src,
					}
				}
				// Off the top after `hops` steps: the emitting scope sits
				// one hop above the topmost body, i.e. `hops` hops from pb
				// (M0146-0015a). Whatever remains points above the
				// emitting statement and stays an outer reference, re-
				// levelled relative to it. Decrementing by ONE, as this
				// did, is right only for a top-level body (hops == 1): a
				// nested body's grandparent reference (Level 2 from a
				// depth-1 body) stayed `OuterColumnRef{Level:1}` instead of
				// becoming an emitting-scope column — invisible while the
				// qual stayed in the join residual (the statement fell back
				// to SubPlans), an "out of range (depth=0)" execution error
				// once it reached a leaf.
				if rem := r.Level - hops; rem > 0 {
					r.Level = rem
					return x
				}
				// A NESTED body (hops > 1) reading the emitting scope makes
				// the qual a join clause between an emitting rel and a rel
				// inside the parent body's semi/anti RHS. PG plans that (the
				// clause joins across the nested semi join), but goopg's
				// search cannot place it — createPlan panics re-basing it
				// ("join clause references binding column … not among the
				// output columns"). Decline, so the statement keeps the
				// SubPlans it always got for this shape (ledgered as
				// M0146-0015c).
				if hops > 1 {
					noteRebaseFail("nested-body-emitting-ref")
					failed = true
					return x
				}
				if r.Index < 0 || r.Index >= emittingTotal {
					noteRebaseFail("outer-index-out-of-range")
					failed = true
					return x
				}
				if b, okB := emittingBindingAt(ctx, r.Index); !okB ||
					(b.sourceIdx != 0 && r.SourceTableIdx != 0 && b.sourceIdx != r.SourceTableIdx) {
					noteRebaseFail("outer-binding-mismatch")
					failed = true
					return x
				}
				return &ColumnRef{pos: r.pos, Index: r.Index, Name: r.Name, Type: r.Type, SourceTableIdx: r.SourceTableIdx, DomainTypeOID: r.DomainTypeOID, DomainElemOID: r.DomainElemOID}
			}
			return x
		},
	})
	if !ok || failed {
		if !ok && !failed {
			noteRebaseFail("clone-aborted")
		}
		return nil, false
	}
	// M0146-0015c slice 2: re-base every kept sublink's plan the clone
	// carries. An escaping OuterColumnRef inside it points at coordinates
	// this qual just vacated; the post-pass turns each into a pre-lowered
	// PARAM_EXEC arg in problem space (renumbered by lowerSubPlanParams),
	// or declines — leaving the statement the SubPlans it always had.
	if !rebaseQualKeptSubplans(out, pb, pullSpans, emittingTotal, ctx, allSpans, bodyBase) {
		return nil, false
	}
	// M0146-0015c slice 3: PG's convert_EXISTS_to_ANY — a kept EXISTS
	// whose escaping refs all pair as `innercol = sentinel` conjuncts
	// becomes a hashed ANY over the inner columns (its ParParam/Args
	// binding dissolves into the operand). Fail-open: an unconvertible
	// EXISTS keeps the pre-lowered SubPlan form.
	out = keptExistsToAnyQual(out, ctx.cat)
	return out, true
}

// bodyLeafOf maps a body-local flat column index to its leaf and the
// intra-leaf offset, reading the cumulative offsets off the body's own
// bindings.
func bodyLeafOf(pb *jtPulledBody, idx int) (leaf int, local int, found bool) {
	for i, b := range pb.bodyBindings {
		if idx >= b.offset && idx < b.offset+pb.leafWidths[i] {
			return i, idx - b.offset, true
		}
	}
	return 0, 0, false
}

// emittingBindingAt returns the parent binding covering flat emitting
// position idx, reading widths off the contiguous binding offsets
// (the pulled arm is only reachable when the emitting space is
// contiguous — splicePulledLeaves checks realTotal ==
// emittingTotal first).
func emittingBindingAt(ctx *resolveContext, idx int) (rangeBinding, bool) {
	for i, b := range ctx.bindings {
		hi := len(ctx.schema)
		if i+1 < len(ctx.bindings) {
			hi = ctx.bindings[i+1].offset
		}
		if idx >= b.offset && idx < hi {
			return b, true
		}
	}
	return rangeBinding{}, false
}

// nestedBodySpansScopes is convert_EXISTS_sublink_to_join's
// `bms_is_subset(upper_varnos, available_rels)` test (subselect.c) for a
// NESTED sublink (depth > 0): pull_up_sublinks_qual_recurse offers the
// sublink either the rels above its parent body (available_rels1) or the
// parent body's own rels (child_rels), never both. A body whose quals read
// the parent body (Level 1) AND a scope above it (Level >= 2) fits neither,
// so PG keeps it as a SubPlan — `a … EXISTS (b … EXISTS (c WHERE c.x = a.y
// AND c.z = b.w))` plans as a semi join a ⋈ b with the inner EXISTS in its
// Join Filter. M0146-0015c.
func nestedBodySpansScopes(quals []Expr, depth int) bool {
	if depth == 0 || !exprListReadsLevel(quals, 1) {
		return false
	}
	for level := 2; level <= maxPulledSublinkDepth+1; level++ {
		if exprListReadsLevel(quals, level) {
			return true
		}
	}
	return false
}

func exprListReadsLevel(es []Expr, level int) bool {
	for _, e := range es {
		if exprReadsLevel(e, level) {
			return true
		}
	}
	return false
}

// bodyQualsAdmitSublinks decides whether a pulled body's own quals may carry a
// sublink, and names the refusal when they may not.
//
// It replaces a blanket `exprHasSublinkPlan` refusal at BOTH pull-up arms —
// the EXISTS arm and the ANY arm, which held the identical gate. That refusal
// was over-broad against the oracle. PG converts the OUTER sublink first and
// only then looks at what the body's quals contain:
// `pull_up_sublinks_qual_recurse` calls `convert_ANY_sublink_to_join` /
// `convert_EXISTS_sublink_to_join`, whose gates are about correlation and
// volatility (`postgres/src/backend/optimizer/plan/subselect.c:1345-1386`) and
// say nothing about the body's quals, and THEN recurses on the pulled-up quals
// (`prepjointree.c:682-693`, `:736-747`, NOT arm `:836-845`). A nested sublink
// that is not itself convertible simply stays a SubPlan inside the pulled-up
// qual; it never blocks the outer conversion.
//
// So the population splits by what the sublink needs:
//
//   - a NON-convertible sublink (a scalar/EXPR subquery) rides along as an
//     ordinary body-local qual, exactly as it does in PG. TPC-DS Q58's
//     `d_date IN (SELECT d_date … WHERE d_week_seq = (SELECT …))` is this
//     shape: a one-leaf body whose single qual holds an uncorrelated scalar
//     subplan.
//   - a CONVERTIBLE nested ANY/EXISTS that failed its own conversion is
//     admitted the same way since M0146-0015c slice 2: kept as a SubPlan in
//     the pulled qual — what PG does — with its escaping correlation
//     re-based into the qual's problem space (see the list form below for
//     the per-sublink gates). Converting it outright is the recursion
//     M0145-0014 is named for: that needs the nested body's leaves spliced
//     and its link predicate rebased against the OUTER body's leaves rather
//     than against the emitting rels. TPC-DS Q83's
//     `d_date IN (SELECT d_date … WHERE d_week_seq IN (SELECT …))` is this
//     shape — extractNestedPullups declines it first, and the kept-subplan
//     path then carries it.
func bodyQualsAdmitSublinks(where Expr, onQuals []Expr, depth int, cat catalog.Catalog) (string, bool) {
	return bodyQualsAdmitSublinkList(append(splitAnd(where), onQuals...), depth, cat)
}

// bodyQualsAdmitSublinkList is the split-conjunct form, which is what both
// arms hold once `extractNestedPullups` has rewritten the list.
//
// M0146-0015c slice 2 widened what may ride: a kept SubPlan inside a pulled
// qual is PG's shape (`pull_up_sublinks_qual_recurse` converts the OUTER
// sublink first and leaves an un-convertible nested one in the pulled-up
// qual — the `Hash Semi Join … Join Filter: EXISTS` plan the oracle emits
// for `a … EXISTS (b … EXISTS (c WHERE c.x = a.y AND c.z = b.w))`). What is
// new is that the kept plan's correlation can be re-based now: the qual-level
// rebase clones the kept plan and rewrites its escaping OuterColumnRefs to
// pre-lowered PARAM_EXEC slots whose Args are problem-space exprs
// (pulledsublink.go). Admission is therefore per sublink, not per qual:
//
//   - a LOWERABLE sublink must pass keptSubplanAdmissible;
//   - a multi-assignment cannot be re-based at all — it rides only while
//     uncorrelated (the rebase's excluded check refuses it otherwise).
func bodyQualsAdmitSublinkList(quals []Expr, depth int, cat catalog.Catalog) (string, bool) {
	for _, q := range quals {
		if !exprHasSublinkPlan(q) {
			continue
		}
		why := ""
		walkExprRefs(q, scopeIgnore, exprVisitor{
			Visit: func(x Expr) bool {
				if len(ExprSubplans(x)) == 0 {
					return true
				}
				if handleFor(x) == nil {
					return true // excluded kind — the rebase decides
				}
				if w, ok := keptSubplanAdmissible(x, cat); !ok {
					why = w
					return false
				}
				return true
			},
		})
		if why != "" {
			return why, false
		}
	}
	return "", true
}

// extractNestedPullups is `pull_up_sublinks_qual_recurse` re-run on the
// pulled-up quals: for each of the body's own conjuncts that is itself a
// convertible ANY/EXISTS sublink, pull its body up too and REMOVE the conjunct
// from the parent's qual list, because its semantics now live in the child's
// own semi/anti link. PG does this at prepjointree.c:682-693 (ANY), :736-747
// (EXISTS) and :836-845 (the NOT arm).
func extractNestedPullups(quals []Expr, allowLarg bool, bodyCtx *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) ([]Expr, []*jtPulledBody, []*jtPulledBody) {
	if depth+1 >= maxPulledSublinkDepth {
		return quals, nil, nil
	}
	var kept []Expr
	var children []*jtPulledBody
	var largChildren []*jtPulledBody
	// PG's recursion on a converted EXISTS's quals tries jtlink1 —
	// `&j->larg` under `available_rels1`, the scope THIS body converted
	// into — before jtlink2 — `&j->rarg` under `child_rels`, this
	// body's own rels (prepjointree.c:749-754). Binding the nested body
	// against `bodyCtx.parent` is for bodies that do not read this one; a
	// reference to the enclosing scope lands as a Level-1
	// correlation — exactly the semi/anti link the j->larg insert
	// needs. Bounded to depth-1 children: deeper larg bindings name a
	// pulled body's own scope rather than the emitting problem, and
	// stay declined (M0146-0015b ledger). Below NOT EXISTS allowLarg is false: a
	// row that the nested sublink removed would have to be kept.
	largCtx := bodyCtx.parent
	allowLarg = allowLarg && depth == 0 && largCtx != nil
	for _, q := range quals {
		if in, okIn := anyPullupConjunct(q); okIn {
			// No larg arm for ANY: the operand was bound against THIS
			// body's scope before the pull runs, and outerOperandAsLevel1
			// re-expresses its ColumnRefs as name-based Level-1 refs —
			// under the enclosing scope a same-named binding of a
			// different RTE can steal the name (TPC-DS Q83's
			// `d_week_seq IN ...` rebound onto the outer query's own
			// date_dim leaf and panicked in translateToLayout). PG's
			// IncrementVarSublevelsUp re-levels by varno and cannot
			// misresolve; an EXISTS has no operand, so only its arm is
			// safe to bind against largCtx.
			if child, _, ok := pullUpAnyBody(in, bodyCtx, cat, ps, depth+1); ok {
				children = append(children, child)
				continue
			}
			kept = append(kept, q)
			continue
		}
		if ex, negated, okEx := existsPullupConjunct(q); okEx && ex.Subquery != nil {
			// The names of a body that reads this one could be found in the
			// enclosing scope, too, and mean another table there.
			if allowLarg && !exprReadsLevel(ex, 0) {
				if child, _, ok := pullUpExistsBody(ex, negated, largCtx, cat, ps, depth+1); ok {
					largChildren = append(largChildren, child)
					continue
				}
			}
			if child, _, ok := pullUpExistsBody(ex, negated, bodyCtx, cat, ps, depth+1); ok {
				children = append(children, child)
				continue
			}
		}
		kept = append(kept, q)
	}
	return kept, children, largChildren
}

// exprHasConvertibleSublink reports whether e carries a sublink of a kind
// `pull_up_sublinks_qual_recurse` would convert into a jointree entry — an ANY
// (`*InExpr`) or an EXISTS (`*ExistsExpr`). Every other sublink kind stays a
// SubPlan in PG as well, which is what makes it safe to carry.
func exprHasConvertibleSublink(e Expr) bool {
	found := false
	walkExprTree(e, func(x Expr) {
		if found || len(ExprSubplans(x)) == 0 {
			return
		}
		switch x.(type) {
		case *InExpr, *ExistsExpr:
			found = true
		}
	})
	return found
}

// exprListHasSublinkPlan is exprHasSublinkPlan over a slice.
func exprListHasSublinkPlan(es []Expr) bool {
	for _, e := range es {
		if exprHasSublinkPlan(e) {
			return true
		}
	}
	return false
}

// exprListHasVolatileBuiltin reports whether any expression in es calls
// a volatile builtin (any name PG 18.3's
// pg_proc.dat marks provolatile 'v' — catalog.FuncNameIsVolatile,
// M0146-0007h) or a volatile registered routine — the planner-side
// half of `contain_volatile_functions` for the pull-up gate. Registry
// volatility uses the same fields subPlanExprVolatile reads
// (Volatile == "v", or "" which PG treats as VOLATILE); a catalog
// lookup miss is non-volatile, mirroring that predicate's miss arm.
func exprListHasVolatileBuiltin(es []Expr, cat catalog.Catalog) bool {
	for _, e := range es {
		volatile := false
		walkExprTree(e, func(x Expr) {
			f, isCall := x.(*FuncCall)
			if !isCall {
				return
			}
			name := strings.ToLower(f.Name)
			if catalog.FuncNameIsVolatile(name) {
				volatile = true
				return
			}
			// Unmarked is the registry's default, VOLATILE.
			if r := f.Routine(cat); r != nil && (r.Volatile == "v" || r.Volatile == "") {
				volatile = true
			}
		})
		if volatile {
			return true
		}
	}
	return false
}

// splitAndExcludingPulled is splitAnd(pred) minus the conjuncts the
// pull-up consumed. tryPGShapedJoinSearch builds its WHERE conjunct
// pool from this list so a pulled sublink is never fed to the residual
// Filter beside the semi/anti join that replaced it.
func splitAndExcludingPulled(pred Expr, pu *jtPullup) []Expr {
	conjuncts := splitAnd(pred)
	if pu == nil || len(pu.pulled) == 0 {
		return conjuncts
	}
	out := conjuncts[:0]
	for _, c := range conjuncts {
		if pu.pulled[c] {
			continue
		}
		out = append(out, c)
	}
	return out
}

// anyPullupConjunct recognises the conjunct shape the ANY arm converts: a
// bare `*InExpr` over a retained subquery body, in its PLAIN EQUALITY form.
//
// Two refusals are the point:
//
//   - `NOT IN` (`Negated`) is NOT converted, and this is PG's rule, not a
//     goopg limitation. `NOT IN` is `<> ALL`, an ALL_SUBLink, and
//     `pull_up_sublinks_qual_recurse` converts ANY and EXISTS only — the
//     three-valued NULL semantics of `<> ALL` are not those of an anti-join
//     (a single NULL on the inner side makes the whole predicate NULL, where
//     an anti-join would emit the row). goopg's LEGACY unnest does convert
//     `NOT IN`; that divergence is pre-existing and ledgered, and this arm
//     does not extend it to the new pipeline.
//   - `ALL`, for the same reason.
//
// `x op ANY (SELECT y ...)` is converted for every operator, as in PG; the link
// predicate is `x op y`.
func anyPullupConjunct(c Expr) (*InExpr, bool) {
	in, ok := c.(*InExpr)
	if !ok || in.Subquery == nil || in.Operand == nil {
		return nil, false
	}
	if in.Negated || in.AllOp || !readsOwnLevel(in.Operand) {
		return nil, false
	}
	return in, true
}

// readsOwnLevel reports whether the left side of `x IN (SELECT ...)` has a Var
// of its query. Without one there is nothing to join on, and
// convert_ANY_sublink_to_join (subselect.c) leaves the SubPlan.
func readsOwnLevel(operand Expr) bool {
	found := exprContainsColumnRef(operand)
	walkExprTree(operand, func(x Expr) {
		_, ctid := x.(*CTIDExpr)
		_, tableoid := x.(*TableOidExpr)
		found = found || ctid || tableoid
	})
	return found
}

// pullUpAnyBody is `convert_ANY_sublink_to_join` (subselect.c:1333) at
// goopg's seam granularity: the body becomes semi/anti leaf entries exactly
// as an EXISTS body does, and the SubLink's testexpr becomes the join clause.
//
// # Why the join clause is synthesised rather than lifted
//
// An EXISTS body carries its correlation in its own WHERE, so the pull-up
// hands those conjuncts through unchanged and the seam finds the spanning
// one. An ANY body need not be correlated at all: `x IN (SELECT y FROM t)`
// has no cross-scope reference anywhere in the body — the correlation IS the
// testexpr, which lives in the OUTER qual. So this arm builds the missing
// conjunct, `outerOperand = bodyTarget`, in the same space the EXISTS body
// quals use: body-local columns as plain `*ColumnRef`, outer columns as
// `*OuterColumnRef{Level: 1}`. `rebasePulledQual` then rebases both halves,
// `classifyPulledQuals` sees a qual spanning the emitting rels and the body's
// rels, and files it as the link predicate — the same path the EXISTS arm's
// correlation conjunct takes. Nothing downstream learns that one of its
// inputs was synthesised.
//
// # The gates
//
// PG's own list (subselect.c:1345-1386): the sub-select may not reference
// parent rels outside `available_rels`, the testexpr must reference the
// parent (else the conversion is pointless), and the testexpr must be
// non-volatile. goopg's seam adds the body-shape gate every pulled body
// passes (`sublinkBodyIsSimple`) and one of its own: the body's target list
// must be a single non-star expression, because the synthesised equality
// needs exactly one body column to bind to.
func pullUpAnyBody(in *InExpr, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	mode := parent.pullupModes[pullupKeyOf(in.Subquery, cat)]
	if mode == pullupKeep {
		return nil, "any-kept", false
	}
	// `contain_volatile_functions(sublink->testexpr)` (subselect.c:1385):
	// once the testexpr becomes a join clause its evaluation count is the
	// join's, not once per outer row.
	if exprListHasVolatileBuiltin([]Expr{in.Operand}, cat) {
		return nil, "any-volatile-testexpr", false
	}
	// A sublink inside the operand would have to be planned in a scope this
	// arm is about to move; refuse rather than reason about it.
	if exprHasSublinkPlan(in.Operand) {
		return nil, "any-nested-sublink-operand", false
	}
	// M0145-0008aa: PG does not ask whether the body is simple here —
	// convert_ANY_sublink_to_join makes ANY sub-select a subquery RTE, and
	// only pull_up_subqueries later decides whether to flatten it. A body
	// goopg cannot flatten therefore enters the search as that subquery RTE:
	// one derived leaf.
	sub := in.Subquery // see reduceInBodies
	if mode == pullupFlat && sublinkBodyIsSimpleIn(sub, cat) {
		if pb, _, ok := pullUpFlatAnyBody(in, sub, parent, cat, ps, depth); ok {
			return pb, "", true
		}
	}
	if sublinkBodyIsPlain(sub, cat) {
		if pb, targets, _, ok := pullUpDerivedLinks(sub, sub.Targets, parent, cat, ps, depth); ok {
			if links, _, ok := anyLinkQuals(in, targets); ok {
				pb.expr, pb.subquery, pb.jointype, pb.quals = in, in.Subquery, parser.JoinSemi, append(pb.quals, links...)
				return pb, "", true
			}
		}
	}
	return pullUpAnyDerivedBody(in, parent, cat, ps, depth)
}

func pullUpFlatAnyBody(in *InExpr, sub *parser.SelectStmt, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	sub = pushBodyQuals(sub, parent, cat)
	bodyCtx, leafScans, leafWidths, onQuals, why, ok := bindPulledBodyScope(sub, parent, cat, ps)
	if !ok {
		return nil, "any-" + why, false
	}
	for _, q := range onQuals {
		if exprReadsLevel(q, 1) {
			return nil, "any-on-qual-parent-ref", false
		}
	}
	var where Expr
	if sub.Where != nil {
		var err error
		where, err = resolveExpr(reduceInBodies(sub.Where, cat), bodyCtx)
		if err != nil {
			return nil, "any-where-not-resolvable", false
		}
		// M0146-0042: constant folding, as the EXISTS arm above.
		if where, err = expandVirtualBody(where, sub, bodyCtx.bindings, cat); err != nil {
			return nil, "any-where-not-resolvable", false
		}
		if where, err = foldWhere(where, cat); err != nil {
			return nil, "any-where-not-resolvable", false
		}
	}
	quals := append(splitAnd(where), onQuals...)
	if depth > 0 && exprListReadsLevel(quals, 2) {
		// The operand is of the parent body, so both would be read.
		return nil, "nested-spans-scopes", false
	}
	quals, children, largChildren := extractNestedPullups(quals, true, bodyCtx, cat, ps, depth)
	if why, ok := bodyQualsAdmitSublinkList(quals, depth, cat); !ok {
		return nil, "any-" + why, false
	}
	// The body target, in body-local coordinates.
	var targets []Expr
	for _, t := range sub.Targets {
		if t.Expr == nil {
			return nil, "any-target-not-single", false
		}
		target, err := resolveExpr(t.Expr, bodyCtx)
		if err != nil {
			return nil, "any-target-not-resolvable", false
		}
		targets = append(targets, target)
	}
	// A volatile clause has to be evaluated once per row of the body, so it stays
	// with it in one leaf; a volatile target makes the body non-simple in PG.
	if exprListHasVolatileBuiltin(quals, cat) || exprListHasVolatileBuiltin(targets, cat) || exprListHasSublinkPlan(targets) {
		return nil, "any-volatile-qual", false
	}
	links, why, ok := anyLinkQuals(in, targets)
	if !ok {
		return nil, why, false
	}
	return &jtPulledBody{
		expr:         in,
		subquery:     in.Subquery,
		jointype:     parser.JoinSemi,
		leafScans:    leafScans,
		leafWidths:   leafWidths,
		opaque:       opaqueLeaves(leafScans),
		bodyBindings: bodyCtx.bindings,
		quals:        append(quals, links...),
		children:     children,
		largChildren: largChildren,
	}, "", true
}

// anyLinkQuals is the testexpr of an ANY sublink over the columns of its body.
func anyLinkQuals(in *InExpr, targets []Expr) ([]Expr, string, bool) {
	op := in.AnyOp
	switch {
	case in.NotEqualAny:
		op = parser.OpNe
	case op == parser.OpUnknown:
		op = parser.OpEq
	}
	operands := []Expr{in.Operand}
	if row, isRow := in.Operand.(*RowExpr); isRow {
		operands = row.Elems
		// The columns of a row comparison other than = are no separate clauses.
		if op != parser.OpEq && len(operands) != 1 {
			return nil, "any-row-operator", false
		}
	}
	if len(operands) != len(targets) {
		return nil, "any-target-not-single", false
	}
	links := make([]Expr, len(operands))
	for i, o := range operands {
		outer, ok := outerOperandAsLevel1(o)
		if !ok {
			return nil, "any-operand-not-outer-columns", false
		}
		l, r := coerceMixedOperands(outer, targets[i])
		links[i] = &BinaryOp{Op: op, Left: l, Right: r}
	}
	return links, "", true
}

// anyDerivedAlias is the range-table alias PG gives the subquery RTE it
// builds for a pulled-up ANY sublink (`makeAlias("ANY_subquery", NIL)`,
// postgres/src/backend/optimizer/plan/subselect.c:1395).
const anyDerivedAlias = "ANY_subquery"

// pullUpAnyDerivedBody is the half of `convert_ANY_sublink_to_join` that
// `pullUpAnyBody`'s flat splice cannot express: a body that is not simple
// (grouped, HAVING, DISTINCT, set operations, LIMIT, its own WITH) becomes
// ONE semi-side leaf carrying the body's whole plan — the subquery RTE PG
// appends to the parent's range table
// (postgres/src/backend/optimizer/plan/subselect.c:1390-1401), which
// `pull_up_subqueries` then leaves in place because `is_simple_subquery`
// refuses it (postgres/src/backend/optimizer/prep/prepjointree.c:1143).
//
// The body is planned exactly as a FROM-clause subquery is — goopg's
// subquery RTE — through `planFromClause` over a one-item FROM list
// `(<body>) AS ANY_subquery`. The testexpr becomes `operand =
// ANY_subquery.col0`, synthesised the same way the flat arm does, so the
// seam files it as the link predicate and the search may unique-ify the
// leaf into an inner join (`create_unique_path`).
//
// A body that reads this statement's columns is PG's LATERAL subquery RTE
// (`use_lateral`, subselect.c:1357), see jtPulledBody.lateral.
func pullUpAnyDerivedBody(in *InExpr, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	pb, why, ok := planDerivedBody(in.Subquery, anyDerivedAlias, parent, cat, ps, depth)
	if !ok {
		return nil, why, false
	}
	var targets []Expr
	for i, c := range pb.leafScans[0].Output() {
		targets = append(targets, &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	links, why, ok := anyLinkQuals(in, targets)
	if !ok {
		return nil, why, false
	}
	if sq, ok := pb.leafScans[0].(*SubqueryScan); ok {
		sq.anyLink = true
	}
	pb.expr, pb.subquery, pb.jointype, pb.quals = in, in.Subquery, parser.JoinSemi, links
	if len(links) == 1 {
		pb.distinct = queryIsDistinctForFirstColumn(in.Subquery, cat)
		pb.uniqueOutput = subqueryOutputIsUnique(in.Subquery)
	}
	return pb, "", true
}

// planDerivedBody plans body as a subquery in FROM and makes it the one leaf of a
// pulled body.
func planDerivedBody(body *parser.SelectStmt, alias string, parent *resolveContext, cat catalog.Catalog, ps PlannerSettings, depth int) (*jtPulledBody, string, bool) {
	wrap := &parser.SelectStmt{FromExprs: []parser.FromExpr{{Base: parser.RangeVar{Subquery: body, Alias: alias}}},
		// The join reads all columns of the body.
		Targets: []parser.ResTarget{{Expr: parser.NewStarExpr(body.Pos(), "", "")}}}
	// M0146-0058: the wrap is planned WITHOUT the FROM-subquery pull-up.
	// The leaf must be the body's whole plan — PG's subquery RTE. Through
	// planFromClause, M0146-0028's pull-up flattened a body
	// simpleDerivedPullupBody admits (`SELECT upper(a) FROM t WHERE a <> 'x'`
	// is non-simple only to sublinkBodyIsSimple), leaving the body's bare
	// scan as the leaf: its WHERE and target were lost and the link bound the
	// raw column, a wrong answer.
	node, bodyCtx, err := planPulledFrom(wrap, false, parent, cat, ps)
	if err != nil || len(bodyCtx.bindings) != 1 {
		return nil, "any-derived-not-plannable", false
	}
	if _, isJoin := node.(*Join); isJoin {
		return nil, "any-derived-not-one-leaf", false
	}
	refs := escapingRefs(node)
	if !refs.ok || depth > 0 && (refs.own || refs.above) {
		return nil, "any-derived-body-correlated", false
	}
	if refs.above && !refs.own {
		// The leaf runs in the parent's own scope, not below it.
		var ok bool
		if node, ok = lowerOuterRefs(node); !ok {
			return nil, "any-derived-body-correlated", false
		}
	}
	return &jtPulledBody{
		leafScans:    []Node{node},
		leafWidths:   []int{len(node.Output())},
		bodyBindings: bodyCtx.bindings,
		derived:      true,
		lateral:      refs.own,
	}, "", true
}

// outerOperandAsLevel1 re-expresses an outer-scope operand in the body's
// reference space: every `*ColumnRef` becomes `*OuterColumnRef{Level: 1}`,
// which is what a correlated body WHERE would have contained if the user had
// written the equality inside the subquery. `rebasePulledQual` validates each
// one against the emitting bindings and converts it back, so a wrong index
// fails closed there rather than reading the wrong column here.
//
// It refuses an operand that already carries an `*OuterColumnRef`: that is a
// reference to a scope ABOVE this statement, and shifting its level is a
// different rebase than the one `rebasePulledQual` performs on the way out.
func outerOperandAsLevel1(operand Expr) (Expr, bool) {
	refused := false
	saw := false
	out, ok := cloneExprRefs(operand, scopeVeto, exprRewriter{
		Rewrite: func(x Expr) Expr {
			switch r := x.(type) {
			case *ColumnRef:
				saw = true
				return &OuterColumnRef{
					pos: r.pos, Level: 1, Index: r.Index,
					Name: r.Name, Type: r.Type, SourceTableIdx: r.SourceTableIdx,
				}
			case *OuterColumnRef:
				refused = true
				return x
			}
			return x
		},
	})
	if !ok || refused || !saw {
		return nil, false
	}
	return out, true
}

// foldPulledBodyLeaves appends each pulled body's leaves, numbered from pos,
// to jl the way deconstruct_recurse folds the JoinExpr pull_up_sublinks built
// for it (see the call site): combineJoinlists under join_collapse_limit, in
// conjunct order. A nested pull-up keeps the flat append. Returns the new
// joinlist and the next leaf position.
func foldPulledBodyLeaves(jl joinlist, pos int, bodies []*jtPulledBody, joinLimit int) (joinlist, int) {
	nested := false
	for _, pb := range bodies {
		if pb.parent != nil || len(pb.largChildren) > 0 {
			nested = true
			break
		}
	}
	for _, pb := range bodies {
		right := make(joinlist, 0, len(pb.leafScans))
		for range pb.leafScans {
			right = append(right, leafItem(pos))
			pos++
		}
		if pb.side != 0 {
			jl = jl.onSide(pb.side, right)
			continue
		}
		if nested {
			jl = append(jl, right...)
			continue
		}
		jl = combineJoinlists(pb.jointype, false, jl, right, joinLimit)
	}
	return jl, pos
}

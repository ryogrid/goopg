package optimizer

// M0127-P5.5-e-i — the coordinate carrier every join arm needs, and the first
// join arm: `create_hashjoin_plan` (createplan.c:4633).
//
// PG oracle: `create_hashjoin_plan` (createplan.c:4633) over `create_join_plan`
// (createplan.c:1073), and — the part that matters far more here —
// `set_join_references` (setrefs.c:2557), the pass that rewrites a join's quals
// from *query-wide* Var coordinates into the join's own OUTER_VAR/INNER_VAR
// coordinates. Design: leftdeep-joins 03 §5.1, §5.4, §10.
//
// # The problem this file exists to solve
//
// The scan and sort arms (P5.5-c/-d) could re-emit their nodes without ever
// asking where a column IS: a scan's schema is its leaf's, and a sort neither
// adds nor moves a column. A join is the first arm that MERGES two schemas, and
// with that the coordinate question becomes unavoidable:
//
//   - Every `restrictInfo.clause` the search reasons about is written in
//     PRE-SEARCH ("binding") coordinates — the concatenation of every FROM
//     item's schema in syntactic order. That is not incidental: `relidsOfExpr`
//     (joinrestrict.go:357) DECIDES a clause's relset by bucketing each
//     `ColumnRef.Index` against exactly those offsets, so the coordinate space
//     and the clause's own notion of which relations it touches are the same
//     fact.
//   - The tree `createPlan` emits is a cost-chosen reordering. A join's output
//     is `outer ++ inner`, and which subset is outer was decided by cost, not by
//     syntax.
//
// So a join arm that copied `ri.clause` across unchanged would key on whichever
// column happened to land at that index in the new layout — a wrong answer that
// still runs, which is this project's most expensive failure mode. The
// translation is therefore performed here, per node, and it is performed against
// a layout the recursion CARRIES rather than one re-derived per clause.
//
// # `outputLayout` — what the recursion carries
//
// `outputLayout[i]` is the binding coordinate of the emitted node's output
// column `i`. It is the inverse of the map 03 §10 asks for, and it is built the
// only way that cannot drift from the tree: a base rel's layout is the range
// `RelOptInfo.baseOffset` recorded (joinsearch.go), a sort passes its child's
// through unchanged, and a join concatenates its two children's — the same
// concatenation that produced the schema, in the same statement.
//
// This is deliberately NOT yet 03 §10's canonical relid-order layout. That
// choice ("every joinrel's output columns are in relid order of its relset")
// governs what the SEARCH ROOT publishes to the enclosing tree, and it is
// P5.5-f's to make: whichever way it goes — rewriting the enclosing expressions
// or emitting one reordering `Project` at the root — the input it needs is the
// root's `outputLayout`, which is what this recursion now produces. Nothing here
// pre-empts that decision; it supplies the map it will be composed from.
//
// # What this slice does NOT do
//
// The merge and nested-loop arms are P5.5-e-ii. They reuse every mechanism here
// (the recursion, the layout, `translateToLayout`) and add their own: the merge
// arm's sorted-child handling and ORDERED key list, and the nested-loop arms'
// parameter-binding contract with a parameterised inner index path (the
// P5.4b-ii-b-2 Memoize/binding contract). Splitting there keeps the coordinate
// machinery reviewable on its own, on the one arm that exercises it most
// simply.
//
// M0127-P5.5-e-ii-a added `createMergeJoinPlan` below. It reuses this file's
// prologue whole — the recursion, the concatenated layout, the key orientation —
// which is why that prologue was lifted into `joinInputsFor` / `keyPairs` in the
// same commit rather than copied: two join arms that build the merged row by two
// separate pieces of code drift, and the drift is a wrong-column join that still
// runs.
//
// Live since M0127-P5.9 (2026-08-06): `GOOPG_PGSHAPED_DP` defaults ON and
// `planSelect` calls the search, so this arm builds production join trees and
// a wrong-column join here returns wrong rows. `createplanjoin_test.go` is no
// longer its only observer.

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// outputLayout maps an emitted node's output columns back to the pre-search
// binding coordinates the search's clauses are written in: `layout[i]` is the
// binding index of output column `i`.
//
// A nil layout means "these coordinates are not known", which is a real and
// legitimate state, not an error: the C0 bridge (`createPlanFromDPChoice`)
// wraps an already-built DP subtree in a `PathPrebuilt` over an empty
// `RelOptInfo`, and that subtree's columns were placed by the integer DP's own
// layout machinery, which this map has no relationship to. It is only a fault
// when a JOIN arm meets it, because a join is the first thing that must
// translate a clause — hence the panic there rather than here.
type outputLayout []int

// bindingIndex inverts the layout: binding coordinate -> output column. Built
// per node rather than cached on it, because it is consumed once (by the arm
// that just built the layout) and a join problem's node count is small.
//
// A duplicated binding coordinate would make the inverse ambiguous and is a
// producer bug — it means the same base relation reached this join through both
// children, which the enumerator's disjointness rule (`joinsearchlevel.go`)
// exists to prevent.
func (l outputLayout) bindingIndex() map[int]int {
	m := make(map[int]int, len(l))
	for out, bind := range l {
		if prev, dup := m[bind]; dup {
			panic(fmt.Sprintf("createPlan: output columns %d and %d both claim binding coordinate %d; a base relation reached one join through both children",
				prev, out, bind))
		}
		m[bind] = out
	}
	return m
}

// baseRelLayout is a level-1 rel's layout: the contiguous binding range its leaf
// occupied, `[baseOffset, baseOffset+width)`.
//
// `width` is taken from the EMITTED node, not from the recorded leaf, because
// the two arms that rebuild a leaf may legitimately emit a different node class
// for it (an `*IndexScan` demoted to a `*SeqScan`, or the reverse) and the
// layout must describe what was actually built. They keep the leaf's schema, so
// in practice the widths agree — and when they do not, the disagreement means a
// synthesised schema slipped in and every clause over this rel is about to be
// mistranslated, which is why it is checked rather than assumed.
func baseRelLayout(rel *RelOptInfo, n Node) outputLayout {
	if rel == nil || rel.baseLeaf == nil {
		// Not a level-1 rel of a real search: no recorded offset, so no
		// coordinates. See outputLayout's doc for why this is not an error.
		return nil
	}
	out := n.Output()
	leaf := rel.baseLeaf.Output()
	width := len(out)
	if width == len(leaf) && sameColumnNames(out, leaf) {
		// The common case: the rebuilt leaf emits its table's whole column
		// list, so output position i IS binding position i. An index-only
		// scan covering every column emits them in INDEX order (regress
		// create_index's onek_with_null on (unique2, unique1)), so equal
		// width alone is not the identity (M0146-0019a).
		lay := make(outputLayout, width)
		for i := range lay {
			lay[i] = rel.baseOffset + i
		}
		return lay
	}
	// An index-only scan emits only the columns its index covers, in index
	// order, so it is NARROWER than the recorded leaf or permuted, and the
	// identity above does not hold.
	// Positions are recovered by NAME against the leaf's schema — the leaf is
	// the coordinate space every clause over this rel was written in, so this
	// is the whole of the translation. Everything above is re-based by
	// `translateToLayout` exactly as for a full-width leaf, and a clause
	// naming a column this scan does not emit lands on that function's
	// existing refusal panic at PLAN time rather than reading the wrong
	// column at run time. (M0134-0187, DESIGN §15/§21.)
	if width > len(leaf) {
		panic(fmt.Sprintf("createPlan: rebuilt leaf for relset %#08x is %d columns wide but the recorded leaf is only %d; the schema was synthesised, not carried",
			uint32(rel.Relids), width, len(leaf)))
	}
	lay := make(outputLayout, width)
	for i, col := range out {
		at := -1
		for j := range leaf {
			if leaf[j].Name == col.Name {
				at = j
				break
			}
		}
		if at < 0 {
			panic(fmt.Sprintf("createPlan: narrowed leaf for relset %#08x emits column %q, which the recorded leaf does not have; the schema was synthesised, not narrowed",
				uint32(rel.Relids), col.Name))
		}
		lay[i] = rel.baseOffset + at
	}
	return lay
}

// sameColumnNames reports whether a and b name the same columns position by
// position.
func sameColumnNames(a, b Schema) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name {
			return false
		}
	}
	return true
}

// translateToLayout returns a NEW expression with every `ColumnRef.Index`
// rewritten from the binding coordinate it was written in into the position that
// column occupies in `lay`. The original is left untouched — the search still
// holds these clauses, and several passes match planner expressions by POINTER
// identity, so rewriting in place would corrupt state the caller still owns.
//
// This is `set_join_references` (setrefs.c:2557) at goopg's fidelity: PG
// rewrites a join qual's Vars into OUTER_VAR/INNER_VAR pairs because its
// executor addresses the two input slots separately; goopg's executor evaluates
// a join predicate against ONE merged `outer ++ inner` row, so the same job is a
// single renumbering into merged coordinates.
//
// Two boundaries are drawn deliberately:
//
//   - Inner plans are stepped over (`scopeIgnore`), NOT descended into. A
//     subquery's ColumnRefs live in that subquery's own coordinate space and
//     renumbering them here would be nonsense. This matches `relidsOfExpr`
//     exactly, and it has to: that function decided this clause's relset under
//     the same policy, so a translation with a different notion of "a reference
//     belonging to this scope" would be translating a different clause than the
//     one that was placed (rule #2 — sibling paths must agree).
//   - A `*CTIDExpr` at this level is refused. It is injected by the SCAN into
//     its own row's slot (`MaterializedSlot.hasCTID`), so hoisting it onto the
//     join re-points it at whichever side the merged row starts with. An
//     `*OuterColumnRef` is NOT refused: it is a correlation bound through the
//     enclosing scope chain, not a positional column, so it needs no
//     renumbering — it rides the clause exactly as it already does in leaf
//     filters and project targets inside correlated SubPlans (PG likewise
//     leaves the outer Var in the join qual of a correlated subplan). The
//     resolver can only produce an OuterColumnRef below a parent scope, so
//     any that reaches createPlan is inside a subquery plan by construction;
//     `lowerSubPlanParams` then binds it into a PARAM_EXEC. The hoisting
//     boundary is different and stays refused: `cloneExprShiftIdx`
//     (nl_index_join.go) MOVES a conjunct one scope level outward, where the
//     same Level 1 would silently name a different scope.
//
// `what` names the thing being translated ("join clause", "sort key") purely so
// a panic says which producer to look at; every caller is a `createPlan` arm.
func translateToLayout(what string, e Expr, lay outputLayout, index map[int]int) Expr {
	if e == nil {
		return nil
	}
	var refused Expr
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{
		Rewrite: func(n Expr) Expr {
			switch x := n.(type) {
			case *ColumnRef:
				local, found := index[x.Index]
				if !found {
					// The clause references a column that is not in this
					// node's output. Either the qual was placed at a join
					// that cannot evaluate it, or the coordinates it was
					// written in are not the ones recorded — both produce a
					// plan that reads the wrong column rather than failing.
					if refused == nil {
						refused = x
					}
					return n
				}
				x.Index = local
			case *CTIDExpr:
				if refused == nil {
					refused = n
				}
			}
			return n
		},
	})
	if !ok {
		panic(fmt.Sprintf("createPlan: %s %T contains an expression the walker does not enumerate; teach exprChildSlots about it", what, e))
	}
	if refused != nil {
		if cr, isCol := refused.(*ColumnRef); isCol {
			panic(fmt.Sprintf("createPlan: %s references binding column %d (%s), which is not among the %d output columns it is being re-based onto",
				what, cr.Index, cr.Name, len(lay)))
		}
		panic(fmt.Sprintf("createPlan: %s carries a %T, which is not positional and cannot be re-based", what, refused))
	}
	return out
}

// joinInputs is the result of the prologue every join arm runs: both children
// emitted, their schemas and layouts concatenated, and the inverse index the
// clause translation needs.
//
// It exists as one function rather than as a paragraph repeated per arm because
// the merged row is built ONCE here, schema and layout in the same statement.
// Two arms each concatenating their own would be two chances to concatenate them
// in different orders, and the resulting plan runs — reading the wrong columns.
type joinInputs struct {
	outer, inner Node
	// outerRelids / innerRelids are the CHILD PATHS' relsets, used to orient
	// each key clause; they come from the paths as the arm received them (a
	// `PathSort` carries its subpath's rel, so absorbing one is relid-neutral).
	outerRelids, innerRelids RelSet
	merged                   Schema
	lay                      outputLayout
	index                    map[int]int
	// outerCols is len(outer.Output()) — where the merged row's inner half
	// begins, and therefore the width of the left-only publication a SEMI or
	// ANTI join makes. C-03c.
	outerCols int
	// outerLay / innerLay are each child's own layout — the halves `lay`
	// concatenates. The merge arm translates a side's sort keys onto them
	// (restoreMergeSort).
	outerLay, innerLay outputLayout
}

// publishedSchema / publishedLayout are what the join NODE exposes upward, as
// opposed to the merged row it evaluates its own quals against. They differ for
// exactly two join types.
//
// A SEMI or ANTI join emits its OUTER row alone — "its inner is consumed only
// for matching, never projected" (nl_index_join.go:768) — while its predicate
// is still evaluated over `outer ++ inner` through the executor's `virtualOut`
// (operators_nljoin.go:133-141). So the merged schema stays the quals'
// coordinate space and only the PUBLICATION narrows.
//
// Both halves are needed, and this is the sibling-agreement point C-03c exists
// to get right. The schema is what `nl_index_join.go:684-691` already does for
// the unnesting producer, and `NestedLoopIndexJoin.Output` returns the field
// RAW (plan.go:942) — a merged schema there is a wrong answer, not a cosmetic
// one, and the executor's own width check (operators_nljoin.go:175-181) raises
// XX000 on it. The LAYOUT is the half a `Join`'s narrowing `Output` does NOT
// cover: `Join.Output` derives left-only from `Left` (plan.go:1189-1195), but
// `createPlanNode` returns the layout separately and every parent translates
// its quals through it, so a merged layout beside a left-only schema is the
// misalignment the design names.
func (in joinInputs) publishedSchema(jt JoinType) Schema {
	if jt == JoinTypeSemi || jt == JoinTypeAnti {
		return append(Schema(nil), in.merged[:in.outerCols]...)
	}
	// M0146-0005dj: a right semi/anti join publishes its INNER (the hashed
	// LHS) alone — the tail of the merged row.
	if jt.IsRightSemiAnti() {
		return append(Schema(nil), in.merged[in.outerCols:]...)
	}
	return in.merged
}

func (in joinInputs) publishedLayout(jt JoinType) outputLayout {
	if jt == JoinTypeSemi || jt == JoinTypeAnti {
		return in.lay[:in.outerCols:in.outerCols]
	}
	if jt.IsRightSemiAnti() {
		return append(outputLayout(nil), in.lay[in.outerCols:]...)
	}
	return in.lay
}

// planJoinTypeFor maps a path's `parser.JoinType` onto the executor's
// `JoinType` — C-03c. `kind` names the arm, for the refusal message.
//
// PG has no such mapping because it has one JoinType enum; goopg has two, and
// this is the single place they meet, so a jointype that reaches a plan through
// one route and not another is impossible by construction.
//
// A noMatch path becomes a LEFT or RIGHT join with Join.NoMatch.
//
// The refusal is a producer bug in createplan.go's sense:
//
//   - CROSS never reaches a path: `joinIsLegal` builds no SpecialJoinInfo for
//     it and the search treats a clauseless pair as an inner join.
//
// An unwinnable path is an untested path (three separate C-19-era bugs), so
// this is a function with its own test rather than an inline switch.
func planJoinTypeFor(p *Path, kind string) JoinType {
	jt := parser.JoinInner
	if p != nil {
		jt = p.Jointype
	}
	switch jt {
	case parser.JoinInner:
		return JoinTypeInner
	case parser.JoinLeft:
		return JoinTypeLeft
	case parser.JoinRight:
		return JoinTypeRight
	case parser.JoinFull:
		return JoinTypeFull
	case parser.JoinSemi:
		return JoinTypeSemi
	case parser.JoinAnti:
		if p.noMatch() {
			return JoinTypeLeft
		}
		return JoinTypeAnti
	case parser.JoinRightSemi:
		return JoinTypeRightSemi
	case parser.JoinRightAnti:
		if p.noMatch() {
			return JoinTypeRight
		}
		return JoinTypeRightAnti
	default:
		var relids uint32
		if p != nil && p.Rel != nil {
			relids = uint32(p.Rel.Relids)
		}
		panic(fmt.Sprintf("createPlan: %s over relset %#08x carries jointype %s, which the search must not have generated a path for",
			kind, relids, joinTypeName(jt)))
	}
}

// joinInputsFor runs that prologue. `outerPath` / `innerPath` are passed
// explicitly rather than read from `p.Children` because the merge arm absorbs a
// child `PathSort` before recursing (see `absorbMergeSort`), and the arm that
// decides what its children ARE is the one that must hand them over.
//
// Every refusal is a producer bug, per createplan.go's contract, and each names
// the wrong answer it prevents: a child that built no node cannot be joined, and
// a child whose coordinates are unknown cannot have this join's quals re-based
// onto it — the case `outputLayout`'s doc calls legitimate everywhere except
// here.
func joinInputsFor(p *Path, kind string, outerPath, innerPath *Path) joinInputs {
	outerNode, outerLay := createPlanNode(outerPath)
	innerNode, innerLay := createPlanNode(innerPath)
	// Take2 P4-01 rev 10 step 3 (default ON since step 5): narrow the build-side
	// pair where BOTH halves are still in hand — after this point the schema
	// check (:289), `merged` (:293) and the concatenated layout (:299) all see
	// a consistent pair.
	// The PathHashJoin-only restriction is enforced inside narrowBuildInput
	// (only a hash join has a resident build side) — see narrowoutput.go.
	innerNode, innerLay = narrowBuildInput(kind, innerNode, innerLay, innerPath)
	if kind == "PathMergeJoin" {
		// B-01a (P4-01 deferred slice (a)): narrow BOTH merge inputs. The
		// merge arm absorbs its PathSort children before calling, so
		// outerPath/innerPath are the post-absorb children the nodes were
		// built from — the contract narrowMergeInput requires. Sort-key
		// preservation is proved and gated there; nested-loop inputs stay
		// declined (the NL policy in narrowoutput.go).
		outerNode, outerLay = narrowMergeInput(outerNode, outerLay, outerPath, p)
		innerNode, innerLay = narrowMergeInput(innerNode, innerLay, innerPath, p)
	}
	// M0139-S1/S2: the attachment point neither narrowBuildInput nor
	// narrowMergeInput reaches — a hash join's outer/probe side, both sides
	// of a nested loop (plain and NLI), or either side above when the
	// narrowing above declined. Reuses the same keep-set derivation those
	// two arms use (see joinleghook.go), so it is safe to call
	// unconditionally here, after whatever narrowing above already ran, for
	// every join kind — EXCEPT an NLI inner (both the `*IndexScan` shape
	// and its `*BitmapHeapScan` sibling, "PathNestLoop(NLI)" and
	// "PathNestLoop(NLI-bitmap)"), which `nliInner` excludes: those two
	// inner slots are typed concretely, and wrapping either in a `*Project`
	// is a plan-time panic, not a narrower plan (joinleghook.go).
	outerNode, outerLay = narrowJoinLeg(outerNode, outerLay, outerPath, false)
	innerNode, innerLay = narrowJoinLeg(innerNode, innerLay, innerPath,
		kind == "PathNestLoop(NLI)" || kind == "PathNestLoop(NLI-bitmap)" || kind == "PathNestLoop(param-append)" || kind == "PathNestLoop(foreign)")
	if outerNode == nil || innerNode == nil {
		panic(fmt.Sprintf("createPlan: %s over a child path that built no node", kind))
	}
	if outerLay == nil || innerLay == nil {
		panic(fmt.Sprintf("createPlan: %s over a child whose column coordinates are unknown; its quals cannot be re-based (outer known: %t, inner known: %t)",
			kind, outerLay != nil, innerLay != nil))
	}

	outerSchema, innerSchema := outerNode.Output(), innerNode.Output()
	if len(outerLay) != len(outerSchema) || len(innerLay) != len(innerSchema) {
		panic(fmt.Sprintf("createPlan: %s child layouts (%d, %d) disagree with child schemas (%d, %d)",
			kind, len(outerLay), len(innerLay), len(outerSchema), len(innerSchema)))
	}
	merged := make(Schema, len(outerSchema)+len(innerSchema))
	copy(merged, outerSchema)
	copy(merged[len(outerSchema):], innerSchema)
	// The layout is concatenated in the SAME statement as the schema, from the
	// same two children in the same order — the invariant "layout[i] describes
	// merged[i]" is structural here rather than asserted later.
	lay := make(outputLayout, 0, len(merged))
	lay = append(lay, outerLay...)
	lay = append(lay, innerLay...)

	outerRelids := childRelids(outerPath)
	innerRelids := childRelids(innerPath)
	if want := outerRelids | innerRelids; p.Rel != nil && p.Rel.Relids != want {
		panic(fmt.Sprintf("createPlan: %s over relset %#08x whose children span %#08x", kind, uint32(p.Rel.Relids), uint32(want)))
	}

	return joinInputs{
		outer:       outerNode,
		outerCols:   len(outerSchema),
		inner:       innerNode,
		outerRelids: outerRelids,
		innerRelids: innerRelids,
		merged:      merged,
		lay:         lay,
		index:       lay.bindingIndex(),
		outerLay:    outerLay,
		innerLay:    innerLay,
	}
}

// keyPairs orients each key clause outer-on-the-left and translates both
// operands onto the merged row, preserving the order it was given.
//
// The order is load-bearing for the MERGE arm and merely conventional for the
// hash arm: goopg's merge executor sorts both sides by the key TUPLE in
// `HashKeys` order (`mergeSideKeyExprs`, join_merge_key.go), so this list IS
// `outersortkeys`/`innersortkeys`. `sortInnerAndOuter` builds its clause list by
// concatenating the key groups in the chosen pathkey order for exactly that
// reason, and this function must not re-sort it.
//
// Orientation is recomputed here rather than read off the clause because a
// `restrictInfo` records `left`/`right` as the expression writer wrote them, and
// which side is the outer was decided by COST at this pair — the same reason
// `mergeKeyGroups` recomputes it (joinpathsmerge.go).
//
//   - a key clause that is not an equijoin has no two-sided operand split, so
//     there is nothing to key on and the "key" would be a whole predicate;
//   - a key whose operands do not land one per side is
//     `clause_sides_match_join`'s (joinpath.c:2205) refusal: keying on it would
//     compare two columns of the same input.
func (in joinInputs) keyPairs(kind string, keys []*restrictInfo) []JoinKeyPair {
	pairs := make([]JoinKeyPair, 0, len(keys))
	for i, ri := range keys {
		if ri == nil || !ri.isEquijoin {
			panic(fmt.Sprintf("createPlan: %s key %d is not an equijoin; it has no two-sided operand split to key on", kind, i))
		}
		outerKey, innerKey := ri.leftKey, ri.rightKey
		switch {
		case relsSubset(ri.leftRelids, in.outerRelids) && relsSubset(ri.rightRelids, in.innerRelids):
			// Already oriented outer-on-the-left.
		case relsSubset(ri.rightRelids, in.outerRelids) && relsSubset(ri.leftRelids, in.innerRelids):
			outerKey, innerKey = ri.rightKey, ri.leftKey
		default:
			panic(fmt.Sprintf("createPlan: %s key %d splits %#08x/%#08x, which does not match the join's %#08x/%#08x sides",
				kind, i, uint32(ri.leftRelids), uint32(ri.rightRelids), uint32(in.outerRelids), uint32(in.innerRelids)))
		}
		pairs = append(pairs, JoinKeyPair{
			Left:  translateToLayout("join clause", outerKey, in.lay, in.index),
			Right: translateToLayout("join clause", innerKey, in.lay, in.index),
		})
	}
	return pairs
}

// joinPredicate folds every key equality and every residual clause into the one
// `Join.Predicate` goopg's executor evaluates.
//
// Folding the KEYS in is not redundancy. goopg's hash executor hashes on one
// pair and re-checks `Predicate` per matched pair, so a key omitted from the
// predicate is a key enforced only by the hash — the multi-equality wrong-answer
// case (Q9) that `buildJoinFromDP` (bushy.go:1417) was fixed for. It is also
// what keeps the published key list stable: `fillJoinHashKeys` REBUILDS
// `Join.HashKeys` from `Predicate` at the tail of `Plan()`
// (join_hash_keys.go:193), in conjunct order, so a key that is not a conjunct
// would be dropped from the list this arm just published — and for a merge join
// that list is the sort order itself.
func (in joinInputs) joinPredicate(kind string, pairs []JoinKeyPair, residual []*restrictInfo, ecLast bool) Expr {
	conjuncts := make([]Expr, 0, len(pairs)+len(residual))
	for _, kp := range pairs {
		conjuncts = append(conjuncts, &BinaryOp{pos: kp.Left.Pos(), Op: parser.OpEq, Left: kp.Left, Right: kp.Right})
	}
	for i, ri := range residual {
		if ri == nil || ri.clause == nil {
			panic(fmt.Sprintf("createPlan: %s residual %d has no clause", kind, i))
		}
	}
	// M0146-0013: every create_*join_plan runs order_qual_clauses over its
	// join quals, so a cheap comparison is evaluated before a SubPlan or an
	// OR the list happens to carry first.
	// M0146-0042b: build_joinrel_restrictlist (relnode.c) lists an inner
	// join's joininfo clauses first and generate_join_implied_equalities'
	// equivalence-class equalities after them; the stable cost sort keeps
	// that order among equal-cost quals.
	// M0146-0224: a pushed-down restriction is priced at this join but is
	// not one of its join quals — the Filter above the searched tree applies
	// it after the outer join's null-extension, as PG's otherquals.
	residual = joinQualsOnly(residual)
	if ecLast {
		residual = ecJoinClausesLast(residual)
	}
	for _, ri := range orderQualRestrictInfos(residual) {
		conjuncts = append(conjuncts, translateToLayout("join clause", ri.clause, in.lay, in.index))
	}
	return combineAnd(conjuncts)
}

// ecClausesLast reports whether this join's equivalence-class equalities
// follow its other quals, as build_joinrel_restrictlist orders them: an inner
// or cross join. An outer join's ON clause is never an EC member in PG
// (distribute_qual_to_rels keeps it out), so its written order stands; semi
// and anti joins keep theirs too.
func (p *Path) ecClausesLast() bool {
	return p != nil && (p.Jointype == parser.JoinInner || p.Jointype == parser.JoinCross)
}

// ecJoinClausesLast moves the equivalence-class equalities after the other
// quals, each group in its own order (M0146-0042b; the scan-qual sibling is
// equivalenceClausesLast).
func ecJoinClausesLast(ris []*restrictInfo) []*restrictInfo {
	if len(ris) < 2 {
		return ris
	}
	rest := make([]*restrictInfo, 0, len(ris))
	var ec []*restrictInfo
	for _, ri := range ris {
		if ri != nil && ri.isEquijoin && ri.ecID != noEquivClass {
			ec = append(ec, ri)
		} else {
			rest = append(rest, ri)
		}
	}
	return append(rest, ec...)
}

// createHashJoinPlan is `create_hashjoin_plan` (createplan.c:4633): recurse into
// both children, merge their schemas, and translate this join's keys and
// residual quals onto the merged row.
//
// Child order is the path model's, not the executor's: `Children[0]` is the
// OUTER (probe) side and `Children[1]` the INNER (build) side, the one
// convention all three join arms share (`joinpathsmerge.go:374-378`). goopg's
// `*Join` builds on the RIGHT input by default, so `Left`/`Right` take outer/
// inner respectively and `BuildLeft` is never set — and that is not a
// simplification. `generateHashJoinPaths` (pathgen.go:130) adds BOTH
// orientations as two separate paths and lets `add_path` keep the cheaper, so
// the build-side decision was already made, by cost, in the child order this arm
// receives. Setting `BuildLeft` here would be a second, later, uncosted opinion
// about the same question — precisely the "name-tag" rule (`IsSmallDimensionSide`
// pinning, bushy.go:1396-1402) that 06 §2.1 retires.
//
// The predicate carries EVERY key equality as well as the residual, matching the
// existing DP constructor (`buildJoinFromDP`, bushy.go:1417 plus
// `attachExtraEdgesLocal`): goopg's executor hashes on one pair and evaluates
// `Predicate` on each matched pair, so a key omitted from the predicate is a
// key enforced only by the hash — which is exactly the multi-equality
// wrong-answer case (Q9) that constructor was fixed for.
//
// Preconditions panic, per createplan.go's contract, each naming the wrong
// answer it prevents:
//
//   - a hash join with no key hashes nothing: `chooseInnerJoinAlgo`'s caller
//     would have to fall back to a nested loop, and building this as a `*Join`
//     with `JoinAlgoHash` and a nil `LeftKey` produces a node the executor
//     cannot open;
//   - a parameterised hash path is undischargeable — a hash join propagates a
//     child's `RequiredOuter` rather than binding it
//     (`calcNonNestloopRequiredOuter`, pathparam.go:78) — and no producer builds
//     one today (both children come from `CheapestTotal`, which `setCheapest`
//     takes from the unparameterised paths); reaching it means a producer
//     learned to parameterise a hash join without teaching this arm the binding
//     contract.
//
// The two key-shape refusals are `keyPairs`'.
func createHashJoinPlan(p *Path) (Node, outputLayout) {
	if len(p.Children) != 2 {
		panic(fmt.Sprintf("createPlan: PathHashJoin with %d children, want exactly 2", len(p.Children)))
	}
	if len(p.HashKeys) == 0 {
		panic("createPlan: PathHashJoin with no hash keys; a hash join keys on nothing only as a nested loop")
	}
	if p.RequiredOuter != 0 && p.paramSink == nil {
		// Under a binding nested loop (createNestLoopParamJoinPlan) the sink
		// is set and the loop binds the probes below; anywhere else nothing
		// would.
		panic(fmt.Sprintf("createPlan: parameterised PathHashJoin over relset %#08x; a hash join propagates a parameter rather than binding it",
			uint32(p.Rel.Relids)))
	}

	in := joinInputsFor(p, "PathHashJoin", p.Children[0], p.Children[1])
	pairs := in.keyPairs("PathHashJoin", p.HashKeys)

	// C-03c: the join the PATH says it performs, not a constant.
	jt := planJoinTypeFor(p, "PathHashJoin")
	j := &Join{
		pos:  in.outer.Pos(),
		Type: jt,
		Algo: JoinAlgoHash,
		// Outer drives the probe, inner is hashed — see the doc comment for
		// why BuildLeft stays false rather than being re-decided here.
		Left:        in.outer,
		Right:       in.inner,
		Predicate:   in.joinPredicate("PathHashJoin", pairs, p.Residual, p.ecClausesLast()),
		InnerUnique: p.InnerUnique,
		NoMatch:     p.noMatch(),
		// M0146-0002: the build side is partial and built cooperatively.
		ParallelHash: p.ParallelHash,
		// `HashKeys[0] IS (LeftKey, RightKey), by pointer` (plan.go:840) — the
		// single-pair view and the list view must not be able to disagree, so
		// the pair is shared rather than rebuilt.
		LeftKey:  pairs[0].Left,
		RightKey: pairs[0].Right,
		HashKeys: pairs,
		schema:   in.publishedSchema(jt),
		// AvgVarBytes from the build-side column stats, summed over the
		// columns `in.inner` actually EMITS — `joinInputsFor` has already
		// narrowed it — not over the relation's full column list; zero when
		// no statistics exist or every retained column is fixed-width
		// (M0128-P3.1, re-summed per entrywidth.go).
		AvgVarBytes: buildAvgVarBytes(p.Children[1], in.inner.Output()),
		// Thread the search's filtered row estimates so the executor's hash
		// sizing reads the same post-qual counts the planner costed (one scan,
		// one estimate — M0128-P3.2 / 09 §3.23).
		OuterRows: p.Children[0].Rows,
		InnerRows: p.Children[1].Rows,
		SJInfo:    p.SJInfo,
	}
	// R7 (plan-parity-fix-take2): the flag is read ONCE, here, for both of
	// its purposes — the fail-closed assertion below and the node's own
	// record of it, which is what lets EXPLAIN print PG's "Parallel "
	// prefix. Before this the fact died at plan construction.
	j.ParallelAware = p.ParallelAware
	assertParallelAwareJoinIsRunnable(p, j)
	if len(p.ParamFilter) > 0 {
		// M0146-0135: the ppi clauses read the required-outer rel, which
		// only the binding nested loop supplies; it calls bind with its
		// outer layout (createNestLoopParamJoinPlan).
		if p.paramSink == nil {
			panic("createPlan: PathHashJoin with ParamFilter clauses outside a binding nested loop")
		}
		filters := p.ParamFilter
		*p.paramSink = append(*p.paramSink, paramProbeNode{node: j, path: p,
			bind: func(outerLay outputLayout, outerIndex map[int]int) {
				conj := []Expr{j.Predicate}
				for _, c := range filters {
					conj = append(conj, &BinaryOp{pos: j.pos, Op: parser.OpEq,
						Left:  outerParamKey("param-join filter", c.reqKey, outerLay, outerIndex),
						Right: translateToLayout("param-join filter", c.local, in.lay, in.index)})
				}
				j.Predicate = combineAnd(conj)
			}})
	}
	return j, in.publishedLayout(jt)
}

// assertParallelAwareJoinIsRunnable is C-19f's `parallel_aware` flag's route to
// createPlan. The flag carries no executor field — `HasShareableHashJoin` and
// `attachParallelScan` derive the parallel behaviour by walking the BUILT tree
// — so what it buys is this fail-closed check at the boundary: the planner
// refuses to build a node it has just declared parallel-aware when the
// executor's OWN predicate would decline to run it that way.
//
// The two can only disagree if a producer changes. `addPartialHashJoinPath`
// files {INNER, LEFT, SEMI, ANTI} via `partialHashJoinTypeOK`
// (parallel.go), the set where PG's parallel block and this file's own
// `hashJoinIsPartialCapable` coincide.
//
// CORRECTED R9 (plan-parity-fix-take2): this comment previously claimed the
// producer "files only INNER hash joins today … and declines outright for
// SEMI/ANTI". That described a filter which DID NOT EXIST — the producer took
// the jointype and never compared it to anything — and the claim is what made
// the defect invisible to reading. The panic below was therefore reachable,
// not unreachable, and fired on TPC-DS Q5 under GOOPG_GATHER_PATHS=all with a
// RIGHT hash join (K17). The filter now exists, and no outer link reaches the
// search at all (03 §4.4 / C-03 DESIGN §3) — so the panic is unreachable from
// the live search — which is precisely why it is a separate,
// directly testable function rather than an inline `if`: an unwinnable path is
// an untested path. The moment `join_is_legal` inference relaxes the pin and a
// RIGHT or FULL join reaches here, this fires at plan-build time instead of
// returning a silently partial join, which is the same contract
// `createGatherPlan` enforces with `drivingScan` (createplangather.go).
func assertParallelAwareJoinIsRunnable(p *Path, j *Join) {
	if p == nil || !p.ParallelAware || hashJoinIsPartialCapable(j) {
		return
	}
	var relids uint32
	if p.Rel != nil {
		relids = uint32(p.Rel.Relids)
	}
	panic(fmt.Sprintf(
		"createPlan: parallel-aware PathHashJoin over relset %#08x built a %v/%v join the executor will not run with a partial probe; the workers' verdicts are not row-local, so the join would silently drop or duplicate rows",
		relids, j.Type, j.Algo))
}

// createMergeJoinPlan is `create_mergejoin_plan` (createplan.c:4444)
// (M0127-P5.5-e-ii-a): the second join arm, and the one place where goopg's
// executor and PG's disagree about what a merge join IS.
//
// # The ordered key list
//
// Everything about a merge join is the ORDER of `p.HashKeys`. `sortInnerAndOuter`
// (joinpathsmerge.go) builds that list by concatenating the merge key GROUPS in
// the pathkey order it chose for this candidate, and goopg's merge executor sorts
// each side by the key tuple in exactly that order (`mergeSideKeyExprs`,
// join_merge_key.go, feeding `mergeSortedSource.less`). So the list this arm
// publishes is `outersortkeys`/`innersortkeys`, not merely a set of clauses that
// happen to be equalities — which is why `keyPairs` preserves the order it is
// given and why the keys must also become `Predicate` conjuncts in that same
// order (`fillJoinHashKeys` rebuilds the published list from `Predicate`, so a
// re-ordering there re-orders the SORT).
//
// A group serving several clauses contributes several pairs with EC-equivalent
// outer operands (`a.x = c.x AND b.x = c.x` at outer `{a,b}` is one pathkey and
// two clauses), so the emitted tuple can be longer than `outersortkeys`. That is
// PG's shape too — `find_mergeclauses_for_outer_pathkeys` (pathkeys.c:1670) is
// explicit that one outer pathkey may carry clauses with different inner ECs —
// and sorting by `(a.x, b.x)` when `a.x = b.x` already holds inside the outer is
// the same order as sorting by `a.x`.
//
// # The sort children are built through, then re-emitted
//
// PG's `MergePath` carries `outersortkeys`/`innersortkeys` and this arm
// MATERIALISES a `Sort` node over each side that needs one. goopg's path model
// makes those sorts explicit `PathSort` children (`sortPathFor`) so that
// `addPath` can compare a candidate that needs a sort against one that does
// not, and `tryMergeJoinPath` prices exactly one sort per side.
//
// The arm builds each side THROUGH its `PathSort` (`absorbMergeSort`), so the
// key pairs and the merge-input narrowing see the side's own node, and then
// puts the Sort back on top of the narrowed node (`restoreMergeSort`,
// M0146-0099) — PG's plan shape, with the Sort as the CP_SMALL_TLIST consumer
// that keeps a subquery's `Subquery Scan` below it. Until M0146-0099 the Sort
// was dropped there, so every merge input that needed a sort printed without
// one (TPC-DS Q44's `Merge Join` directly over two WindowAggs).
//
// The operator reads both inputs row by row in the order they have (Join.InputsSorted).
// Inputs with text keys, and NULL keys that an outer join has to emit in their place,
// are still read to the end and sorted by `mergeSortedSource`.
//
// Preconditions, each naming the wrong answer it prevents:
//
//   - a merge join with no merge clause has nothing to merge ON, except for a
//     FULL JOIN on a constant (generate_mergejoin_paths);
//   - a parameterised merge path is undischargeable for the same reason the hash
//     one is — `calc_non_nestloop_required_outer` (:1071) propagates rather than
//     binds — unless a nested loop above binds it (createNestLoopParamJoinPlan);
//   - a result ordering the operator does not emit is a LIE about the node.
//     goopg's merge comparator takes each key's direction from the path
//     (`Path.MergeDesc`, M0148-0001c3a3 slice 4) but files NULL-keyed rows
//     after every real key (`mergeSortedSource.less`), so a NULLS FIRST
//     result is refused for a join that emits NULL-keyed outer rows — a merge
//     one level up would skip a sort it still needs.
func createMergeJoinPlan(p *Path) (Node, outputLayout) {
	if len(p.Children) != 2 {
		panic(fmt.Sprintf("createPlan: PathMergeJoin with %d children, want exactly 2", len(p.Children)))
	}
	if len(p.HashKeys) == 0 && p.Jointype != parser.JoinFull {
		panic("createPlan: PathMergeJoin with no merge clauses; a merge join has no ordering to merge on")
	}
	if p.RequiredOuter != 0 && p.paramSink == nil { // as for a hash join
		panic(fmt.Sprintf("createPlan: parameterised PathMergeJoin over relset %#08x; a merge join propagates a parameter rather than binding it",
			uint32(p.Rel.Relids)))
	}
	if len(p.MergeDesc) > len(p.HashKeys) {
		panic(fmt.Sprintf("createPlan: PathMergeJoin carries %d merge directions for %d merge clauses", len(p.MergeDesc), len(p.HashKeys)))
	}
	for i, pk := range p.Pathkeys {
		// M0148-0001c3a3 slice 4: the merge compares each key in its path
		// direction (MergeDesc), so a descending result is delivered; what
		// it cannot deliver is NULLS FIRST when NULL-keyed outer rows are
		// emitted — it files them after every real key.
		if pk.NullsFirst && !mergeNullsFirstDeliverable(p.Jointype) {
			panic(fmt.Sprintf("createPlan: PathMergeJoin result pathkey %d is %s; goopg's merge operator emits NULL-keyed outer rows last, so this ordering would not be delivered",
				i, describePathKeyOrder(pk)))
		}
	}

	in := joinInputsFor(p, "PathMergeJoin",
		absorbMergeSort(p.Children[0], "outer"),
		absorbMergeSort(p.Children[1], "inner"))
	pairs, desc := distinctMergeKeys(in.keyPairs("PathMergeJoin", p.HashKeys), p.MergeDesc)
	// M0146-0099: the absorbed sorts go back on as plan nodes, over the
	// narrowed inputs, after the key pairs were translated against them. A
	// Sort publishes its child's schema, so `merged`/`lay` stay valid.
	in.outer = restoreMergeSort(p.Children[0], in.outer, in.outerLay)
	in.inner = restoreMergeSort(p.Children[1], in.inner, in.innerLay)

	jt := planJoinTypeFor(p, "PathMergeJoin")
	j := &Join{
		pos:  in.outer.Pos(),
		Type: jt, // C-03c; see createHashJoinPlan.
		Algo: JoinAlgoMerge,
		// Same child convention as the hash arm: Children[0] is the outer
		// (streaming left) side. A merge join has no build side, so BuildLeft
		// is meaningless here and stays false.
		Left:        in.outer,
		Right:       in.inner,
		Predicate:   in.joinPredicate("PathMergeJoin", pairs, p.Residual, p.ecClausesLast()),
		InnerUnique: p.InnerUnique,
		NoMatch:     p.noMatch(),
		HashKeys:    pairs,
		schema:      in.publishedSchema(jt),
		// The path's mergeclauses — its other equalities are joinqual.
		MergeKeyCount: len(pairs),
		// M0148-0001c3a3 slice 4: their compare directions.
		MergeKeyDesc: desc,
		InputsSorted: true, // by the Sort above or by the pathkeys of the input
	}
	if len(pairs) > 0 { // none for a FULL JOIN on a constant
		j.LeftKey, j.RightKey = pairs[0].Left, pairs[0].Right
	}
	assertPartialMergeJoinIsRunnable(p, j)
	return j, in.publishedLayout(jt)
}

// distinctMergeKeys drops the pairs that are there twice, with their directions.
// fillOneJoinHashKeys does so when it makes the list again from the condition: a
// count with them would take in an equality by which the inputs are not sorted.
func distinctMergeKeys(pairs []JoinKeyPair, desc []bool) (out []JoinKeyPair, outDesc []bool) {
	for i, p := range pairs {
		if slices.ContainsFunc(out, func(q JoinKeyPair) bool { return exprEqual(p.Left, q.Left) && exprEqual(p.Right, q.Right) }) {
			continue
		}
		out = append(out, p)
		if i < len(desc) {
			outDesc = append(outDesc, desc[i])
		}
	}
	return out, outDesc
}

// assertPartialMergeJoinIsRunnable is the merge twin of
// assertParallelAwareJoinIsRunnable (E-20 Cut 3): a partial merge path
// (ParallelWorkers > 0) must build a join the executor's OWN predicate
// (`mergeJoinIsPartialCapable`, walked by `attachParallelScan`) will run
// with a partitioned outer. Serial merges (workers == 0) skip the check
// entirely — it constrains only the shape Cut 3 introduces.
//
// The two can only disagree if a producer changes: `addPartialMergeJoinPath`
// files only INNER joins today (03 §4.4 pins every non-INNER construct
// outside the search), so the panic is unreachable from the live search —
// which is precisely why it is a separate, directly testable function
// rather than an inline `if`: an unwinnable path is an untested path. The
// moment `join_is_legal` inference relaxes the pin and a RIGHT or FULL join
// reaches here, this fires at plan-build time instead of returning a
// silently partial join.
func assertPartialMergeJoinIsRunnable(p *Path, j *Join) {
	if p == nil || p.ParallelWorkers <= 0 || mergeJoinIsPartialCapable(j) {
		return
	}
	var relids uint32
	if p.Rel != nil {
		relids = uint32(p.Rel.Relids)
	}
	panic(fmt.Sprintf(
		"createPlan: partial PathMergeJoin over relset %#08x built a %v/%v join the executor will not run with a partitioned outer; the workers' verdicts are not row-local, so the join would silently drop or duplicate rows",
		relids, j.Type, j.Algo))
}

// absorbMergeSort steps over a merge child's explicit `PathSort`, returning the
// path the side's node is built from; `restoreMergeSort` puts the Sort back on
// once that node is narrowed. See `createMergeJoinPlan`'s doc.
//
// A descending sort key is the merge's own direction: `mergeInnerSortKeys`
// copies it from the outer pathkey and `Path.MergeDesc` makes the operator
// compare that key the same way (M0148-0001c3a3 slice 4), so the restored
// Sort's order is the order the operator merges in.
func absorbMergeSort(child *Path, side string) *Path {
	if child == nil || child.Kind != PathSort {
		return child
	}
	if len(child.Children) != 1 || child.Children[0] == nil {
		panic(fmt.Sprintf("createPlan: PathMergeJoin %s child is a PathSort with %d children, want exactly 1", side, len(child.Children)))
	}
	// M0148-0001c3a3 slice 4: a descending sort key is the merge's own
	// direction (Path.MergeDesc, mergeInnerSortKeys copies it from the
	// outer pathkey), so the sort is consumed, not discarded; the operator
	// still files NULL-keyed rows itself.
	return child.Children[0]
}

// restoreMergeSort re-emits the explicit Sort a merge path chose for one side —
// create_mergejoin_plan's make_sort over outersortkeys / innersortkeys
// (createplan.c:4580-4650) — as a `*Sort` over the node built from the
// absorbed path. PG prints that Sort (`Sort Key: v11.rnk` under TPC-DS Q44's
// Merge Join), and as a CP_SMALL_TLIST consumer it is what keeps a subquery's
// `Subquery Scan` below it.
//
// The node is built after the absorbed child and its narrowing, so the keys
// translate onto the side's final layout; narrowMergeInput's keep set
// already covers every sort-key column (mergeKeepCoversSortKeys), and
// translateToLayout panics on a missing one. The merge operator still sorts
// the side itself; on an input that arrives in its order it skips the sort
// (mergeSortedSource.sortChunk), so the Sort node is the one that does the
// work.
func restoreMergeSort(child *Path, node Node, lay outputLayout) Node {
	if child == nil || child.Kind != PathSort || node == nil {
		return node
	}
	index := lay.bindingIndex()
	keys := make([]SortKey, len(child.Pathkeys))
	for i, pk := range child.Pathkeys {
		if pk.Expr == nil {
			panic(fmt.Sprintf("createPlan: PathMergeJoin sort pathkey %d has no expression", i))
		}
		keys[i] = SortKey{
			Expr:       translateToLayout("merge sort key", pk.Expr, lay, index),
			Desc:       !pk.SortAsc,
			NullsFirst: pk.NullsFirst,
		}
	}
	return &Sort{pos: node.Pos(), Child: node, Keys: keys}
}

// describePathKeyOrder names a pathkey's direction for a panic message.
func describePathKeyOrder(pk PathKey) string {
	dir, nulls := "ascending", "nulls last"
	if !pk.SortAsc {
		dir = "descending"
	}
	if pk.NullsFirst {
		nulls = "nulls first"
	}
	return dir + ", " + nulls
}

// childRelids is a join child's relset. A child path always has a rel — every
// producer sets `Rel` — but the sort arm's child is a `PathSort` over the rel
// rather than the rel's own path, and both carry the same `Rel`, so no
// unwrapping is needed.
func childRelids(p *Path) RelSet {
	if p == nil || p.Rel == nil {
		return 0
	}
	return p.Rel.Relids
}

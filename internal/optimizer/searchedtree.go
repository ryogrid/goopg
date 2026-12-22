package optimizer

// M0127-P5.5-f-ii-a — the searched subtree is OPAQUE to the legacy
// layout-correction family, and the proof that it needs nothing from it.
//
// Design: leftdeep-joins 03 §10, 02 §3. Companion of `createplanroot.go`
// (P5.5-f-i), which built the boundary this file makes the rest of the planner
// respect.
//
// # The collision
//
// goopg has an older answer to the same question the boundary map answers.
// `buildBindingsPosMap` / `applyJoinTreePosMap` (bushy.go) exist because the
// integer DP and the MHJ packer REORDER a join tree in place and then leave
// every expression above and inside it addressing the pre-rewrite column
// positions. The repair walks the finished tree, collects its scan leaves in
// DFS order, derives "FROM-clause offset → actual plan offset", and rewrites
// ColumnRef indices through it. `reconcileNLILayout` is the third member: a
// final bottom-up pass that re-resolves join keys and node schemas by NAME.
//
// The PG-shaped search answers the same question in the opposite direction. Its
// arms never leave a stale coordinate behind — each `createPlan` arm translates
// its own clauses onto its own merged row as it builds it (P5.5-e-i), and the
// boundary republishes the root in pre-search binding order (P5.5-f-i). By the
// time a searched subtree is spliced into the enclosing tree there is nothing
// left to correct.
//
// # What was already covered, and what was not
//
// Half of this was already true and it is worth saying which half, because the
// half that was true is load-bearing and undocumented.
//
// When the boundary emitted its `Project`, the legacy family ALREADY stopped
// there — not for any reason to do with the search, but because M0125-0012 made
// EVERY `*Project` in a join tree an opaque scope boundary on both sides of the
// map: `collect` advances past one without descending, and
// `applyJoinTreePosMap` returns at one without descending. A measured probe
// confirms it: over a boundary Project, `buildBindingsPosMap` returns nil and
// no target index moves. That rule exists for FROM-subqueries and inherited the
// search's case for free.
//
// The hole is the ELIDED root. When the search's order already IS binding order
// the boundary emits no Project (P5.5-f-i), and the root handed to the
// enclosing tree is a bare `*Join` — which both passes walk straight into. The
// numeric half of that is provably harmless (an identity layout yields an
// identity map, because `collect`'s DFS order over a join is its output order).
// The other half is not numeric at all: `applyJoinTreePosMap`'s `*Join` arm
// calls `reresolveJoinByName`, and `reconcileNLILayout` is name resolution end
// to end. Those rebind the searched joins' keys by (Name, SourceTableIdx)
// against child schemas — over quals the `createPlan` arms had just bound by
// coordinate, one node earlier, from the layout.
//
// Two things follow, and they are the two halves of this file:
//
//  1. the searched subtree must be recognisable at its root whether or not a
//     Project was needed, so the opacity is a property of the SEARCH rather
//     than a side effect of a Project rule that could be revised for
//     FROM-subquery reasons tomorrow; and
//  2. "name resolution would have agreed anyway" must be CHECKED rather than
//     assumed, because it is the only remaining evidence that the arms'
//     coordinate arithmetic is right — see
//     `assertSearchedTreeNeedsNoReconcile`.
//
// # Why the tag is a field and not a node
//
// The alternative was a wrapper node. P5.5-f-i already pays for one extra node
// at the boundary and only when the search actually reordered; a second,
// unconditional one would put a per-row copy in the path of every plan the
// search touches, to carry one bit. A bit is what is carried, so a bit is what
// is stored: `searchedTree` is an empty-in-the-common-case embedded struct on
// exactly the node kinds `createPlanAtSearchRoot` can return as a root.
//
// `markSearchedTree` PANICS on any other kind rather than silently declining.
// A future `createPlan` arm that returns a new root kind must be taught about
// the tag, and the failure mode of forgetting is a silently untagged subtree —
// i.e. the double-permutation above, which produces a plan that runs and
// returns wrong rows. That is the class this whole milestone exists to remove
// from the planner, so it fails loudly here.
//
// # Live since M0127-P5.9 (2026-08-06)
//
// `GOOPG_PGSHAPED_DP` defaults ON and `planSelect` calls the search, so
// production trees DO carry the tag and all three skips are reachable on real
// plans — the same correction enclosingtree.go's header already carries.

import (
	"fmt"
	"os"
)

// searchedTree is the tag. It is embedded (not a named field) so that every
// carrier gets the same two methods, and so that `isSearchedTree` can ask for
// them through one interface instead of a type switch that must be kept in sync
// with the carrier list.
type searchedTree struct {
	fromJoinSearch bool
	// searchPathkeys is the ordering the WINNING path of the search claimed,
	// re-expressed in — and validated against — the coordinate space this
	// root PUBLISHES (C-07/P3-06, the seam half). It is empty unless
	// `createPlanAtSearchRootRange` could prove every key names the column it
	// claims at the coordinate it claims, so a hole in the boundary map can
	// never turn into a wrong ordering claim: the validator truncates, it
	// does not translate. See `validatedSearchPathkeys` (upperorderedinput.go)
	// for why a PREFIX is always a sound answer.
	//
	// Carried on the tag rather than threaded through `planJoinlistSearch`'s
	// return because the seam publishes a Node: this is the one field already
	// attached to exactly the node kinds a search root can be, and the
	// alternative — a second return value through every caller between
	// `searchOneProblem` and `createOrderedPaths` — would touch fifteen
	// signatures to carry a list that only one consumer reads.
	searchPathkeys []PathKey

	// searchRel is the `RelOptInfo` the winning path belonged to — the
	// search's own upper rel, carried out instead of dying inside
	// `planJoinlistSearch` (R21 slice 2a, plan-parity-fix-take2, K24).
	//
	// It is here for exactly the reason `searchPathkeys` is here, and the
	// argument above applies verbatim: the seam publishes a Node, and
	// threading a second return value from `searchOneProblem` to the upper
	// stages would touch fifteen signatures across `planner.go` to carry one
	// pointer that two consumers read.
	//
	// The two consumers, both currently blocked on not having it:
	//   - `addPartialAggSplitPath` needs `PartialPathlist` so a partial
	//     aggregate can be built BELOW a Gather, the way
	//     `create_partial_grouping_paths` seeds `partially_grouped_rel` from
	//     `input_rel->partial_pathlist` (planner.c:7351). Today it refuses on
	//     `subtreeHasGather` and the flip loses PG's Partial/Finalize split
	//     (K23).
	//   - the grouping and window stages need `Pathlist`/`Pathkeys` so a path
	//     delivering a required ordering is credited for it and a sorted
	//     aggregate can win the contest PG's wins constantly (K12 slice B).
	//
	// Slice 2a only CARRIES it: no consumer reads it yet, so no plan can
	// move, and that is the slice's gate.
	searchRel *RelOptInfo
}

func (t *searchedTree) markFromJoinSearch()    { t.fromJoinSearch = true }
func (t *searchedTree) isFromJoinSearch() bool { return t.fromJoinSearch }

func (t *searchedTree) setSearchPathkeys(keys []PathKey) { t.searchPathkeys = keys }
func (t *searchedTree) searchedPathkeys() []PathKey      { return t.searchPathkeys }

// setSearchRel / searchedRel carry the search's own upper rel on the tag
// (R21 slice 2a). See searchedTree.searchRel for why it rides here.
func (t *searchedTree) setSearchRel(rel *RelOptInfo) { t.searchRel = rel }
func (t *searchedTree) searchedRel() *RelOptInfo     { return t.searchRel }

// searchRootNode is the carrier interface. Embedding `searchedTree` in a node
// type is the whole of implementing it.
type searchRootNode interface {
	Node
	markFromJoinSearch()
	isFromJoinSearch() bool
	setSearchPathkeys([]PathKey)
	searchedPathkeys() []PathKey
	// R21 slice 2a: the search's own upper rel, for the consumers named on
	// searchedTree.searchRel.
	setSearchRel(*RelOptInfo)
	searchedRel() *RelOptInfo
}

// searchedRelOf returns the search's own upper rel for a node that is a
// searched-tree root, or nil for anything else (R21 slice 2b).
//
// This is the accessor the upper stages use: the aggregate's input IS the
// search root when the statement's FROM went through the search, so
// `searchedRelOf(child)` is how `addPartialAggSplitPath` reaches the
// `PartialPathlist` PG's `create_partial_grouping_paths` seeds from.
func searchedRelOf(n Node) *RelOptInfo {
	// The search root is rarely the node handed to an upper stage: measured,
	// the aggregate's child is a *Project wrapping it. So descend the same
	// pass-through kinds `boundaryWalkChildren` enumerates — its contract is
	// exactly "every kind that can sit between a statement's root and a
	// spliced searched subtree", which is this question — and stop at the
	// first searched root.
	//
	// Bounded: the boundary chain is a handful of unary wrappers, and the
	// depth cap makes a cycle impossible to hang on.
	for depth := 0; n != nil && depth < 32; depth++ {
		if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
			return s.searchedRel()
		}
		kids := boundaryWalkChildren(n)
		if len(kids) != 1 {
			// A join, set-op or unknown kind: not on the boundary chain.
			return nil
		}
		n = kids[0]
	}
	return nil
}

// searchedJoinInputRelOf returns the search's own upper rel for the node that
// is an aggregate's INPUT, or nil when the input is not a row-preserved
// searched tree (R54 fix round, FIX-SEED §0; re-landed per REDESIGN rev 2 as
// the convention-correct totals sourcing).
//
// It answers the narrower question `searchedRelOf` cannot. That accessor
// walks `boundaryWalkChildren` — whose contract is "every kind that can sit
// between a statement's root and a spliced searched subtree" — so it descends
// through Aggregate/WindowAgg/Distinct/Filter/Limit, and an agg-over-agg (or
// a Filter/Limit/Distinct between the aggregate and the search root) would
// seed the outer aggregate with the WRONG scope's rows, which no `sr.Rows >
// 0` check can catch. This walk descends ONLY through single-child
// row-preserving pass-throughs — *Project, *Sort, *Gather, *GatherMerge,
// *Memoize, *OrdinalityWrap, and uncapped *LockRows — and stops (nil) at
// everything else: Aggregate/WindowAgg/Distinct/DistinctOn/Filter/Limit/
// SetOp/multi-child joins/unknown/nil. It fires exactly when search rows ==
// agg input rows; anything else keeps the legacy seed (fail-closed).
//
// Two deliberate scoping notes, both load-bearing for future editors:
//
//   - *Memoize* is listed defensively only: it keys its input on outer join
//     parameters, so "row-preserving" holds per parameter scope, not
//     unconditionally. Its Child is a typed *IndexScan (plan.go:962), hence
//     the nil guard before the descent.
//   - *CTEScan* and *Result* are deliberately UNLISTED, and *ProjectSet*
//     (row-multiplying) plus *Result-with-OneTimeFilter* (row-gating) must
//     NEVER be added: a node that can change the row count between the
//     search rel and the aggregate breaks the "search rows == agg input
//     rows" identity this accessor exists to guarantee. A plain,
//     row-preserving *Result is still excluded — conservative, and the
//     fail-closed direction (legacy seed) for a shape outside the measured
//     Sort(Project(Join)) family.
//
// *LockRows* passes only UNCAPPED (`LimitCount`/`OffsetCount` nil): a Limit
// lifted above it (plan.go:2320-2345) caps the locked rows at LIMIT+OFFSET,
// so the aggregate's input is not the search rel's rows. The capped ×2 stop
// cases in the unit test pin this gate.
func searchedJoinInputRelOf(n Node) *RelOptInfo {
	// Bounded like searchedRelOf: the wrapper chain is a handful of unary
	// nodes, and the depth cap makes a cycle impossible to hang on.
	for depth := 0; n != nil && depth < 32; depth++ {
		if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
			return s.searchedRel()
		}
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Sort:
			n = x.Child
		case *Gather:
			n = x.Child
		case *GatherMerge:
			n = x.Child
		case *Memoize:
			if x.Child == nil {
				return nil
			}
			n = x.Child
		case *Materialize:
			if x.Child == nil {
				return nil
			}
			n = x.Child
		case *OrdinalityWrap:
			n = x.Child
		case *LockRows:
			if x.LimitCount != nil || x.OffsetCount != nil {
				return nil
			}
			n = x.Child
		default:
			return nil
		}
	}
	return nil
}

// markSearchedTree tags n as the root of a subtree the PG-shaped join search
// produced, and returns it for chaining.
//
// The panic is deliberate — see the file header. The carrier set is the set of
// node kinds `createPlanNode` can return at the root: the join arms' `*Join` and
// `*NestedLoopIndexJoin`, the scan arms' `*SeqScan` / `*IndexScan` /
// `*BitmapHeapScan` and the `*Filter` their leaf rewrapper can restore around
// one, `*Sort` from the pathkey arm, and `*Project` from the boundary itself.
func markSearchedTree(n Node) Node {
	if n == nil {
		panic("createPlan: asked to tag a nil search root")
	}
	s, ok := n.(searchRootNode)
	if !ok {
		panic(fmt.Sprintf("createPlan: %T cannot carry the searched-subtree tag; a createPlan arm returns a root kind that the legacy posmap family would still walk into (embed searchedTree in it)", n))
	}
	s.markFromJoinSearch()
	return n
}

// isSearchedTree reports whether n is the root of a searched subtree. Nodes
// that cannot carry the tag answer false, which is the correct answer for every
// tree the search did not build.
func isSearchedTree(n Node) bool {
	s, ok := n.(searchRootNode)
	return ok && s.isFromJoinSearch()
}

// searchedTreePathkeys is the ordering a searched subtree publishes, or nil.
// A node that cannot carry the tag answers nil, which is the correct answer
// for every tree the search did not build — "no ordering is claimed" is always
// sound, because the only consumer (`addOrderedPaths`) responds to nil by
// stacking the Sort it stacked before.
func searchedTreePathkeys(n Node) []PathKey {
	s, ok := n.(searchRootNode)
	if !ok || !s.isFromJoinSearch() {
		return nil
	}
	return s.searchedPathkeys()
}

// searchedTreeWidth is the number of columns a searched subtree publishes. It
// exists so `buildBindingsPosMap`'s collector has one named, documented reason
// to advance its running offset past the subtree without descending into it —
// the same treatment it already gives `*CTEScan`, `*Values` and the FROM-clause
// set-returning functions, and for the same reason: an opaque leaf whose own
// columns need no remap but whose WIDTH every scan to its right depends on.
//
// The searched subtree is stronger than those, though. They are opaque because
// their internals are a different planning scope; this one is opaque because
// its columns are already at the positions the bindings put them, so the map
// the collector would build for them is the identity by construction. Recording
// no scan entry for them is exactly right: `buildBindingsPosMap`'s returned
// closure leaves a binding it has no entry for at its original index.
func searchedTreeWidth(n Node) int { return len(n.Output()) }

// assertSearchedTreeNeedsNoReconcile is P5.5-f-ii's no-op assertion: it runs
// the real `reconcileNLILayout` over a searched subtree and panics if the pass
// MOVED any ColumnRef.
//
// The point is that it is an INDEPENDENT check. `reconcileNLILayout` resolves
// by (Name, SourceTableIdx) against the child schemas; the `createPlan` arms
// bound the same references by coordinate arithmetic over `outputLayout`. Two
// unrelated mechanisms arriving at the same index is evidence the arms'
// arithmetic is right; a disagreement is a bug in one of them, and either way
// it is worth knowing at the boundary rather than in a row count.
//
// # Why it runs below the boundary Project and not on it
//
// The caller applies this to the join tree the arms built, before the boundary
// `Project` goes on top. That is a scoping choice, not a claim that the pass
// would damage the Project: measured, it does not — the targets carry the Name
// of the column they mean, so resolving them by name against the child returns
// the index they already hold. It is scoped below because the Project's target
// list is not a REFERENCE, it is the coordinate map itself, and an assertion
// about references should not be asked about it. What the boundary node relies
// on is the skip, and the skip is unconditional.
//
// # Where it abstains, which is the part to remember
//
// Name resolution is a check that agrees where it can see and says nothing
// where it cannot. It is not a second implementation of 03 §10, and three
// specific blind spots follow from that:
//
//   - an UNNAMED operand. `reresolveJoinByName` returns immediately on a
//     `ColumnRef` with an empty Name, so a clause built from bare positional
//     refs is invisible to the assertion. Production clauses come from the
//     resolved WHERE predicate and carry names; the P5.5-e unit fixtures did
//     not, which is why `searchedtree_test.go` supplies its own named clause
//     helper rather than reusing `equiClauseOn` — reused, every assertion
//     about this function would have passed for the wrong reason.
//   - an AMBIGUOUS name — two columns with the same name and no distinguishing
//     `SourceTableIdx`. Resolution returns -1 and the index is left alone, so a
//     permutation among identically-named columns passes.
//   - anything the pass does not touch at all: it rebinds join keys, join
//     predicates and node schemas, not every expression in the tree.
//
// What it does catch is a swapped or off-by-one coordinate on a named join key
// — which is the mistake the arms' layout arithmetic can plausibly make, and
// the one that produces a plan that runs and joins on the wrong column. The
// structural checks in `boundaryMap` (hole, out-of-range, duplicate) are not
// replaceable by this and remain the primary guard.
//
// The assertion mutates: it lets the real pass run and then compares. That is
// safe precisely because the claim is that it changes nothing; if it changed
// something the tree was already wrong and the process is about to stop.
func assertSearchedTreeNeedsNoReconcile(n Node) {
	refs, before := snapshotColumnRefIndices(n)
	reconcileNLILayoutBody(n)
	for i, cr := range refs {
		if cr.Index != before[i] {
			panic(fmt.Sprintf("createPlan: searched subtree needed reconciliation — name resolution moves %q from column %d to %d; the createPlan arm that bound it and reconcileNLILayout disagree about the layout",
				cr.Name, before[i], cr.Index))
		}
	}
}

// snapshotColumnRefIndices records every same-scope `*ColumnRef` reachable from
// n together with the index it currently holds. The two slices are parallel and
// the pointers are into the live tree, so a later re-read of `refs[i].Index`
// observes whatever a pass in between did to it.
//
// It walks with `walkPlanExprs`, which is broader than the set
// `reconcileNLILayout` rewrites (it descends into sublink operands, which the
// reconcile pass leaves alone). Broader is the right direction for an
// assertion: an extra reference the pass does not touch cannot move, so it
// costs nothing and it catches a pass that reaches somewhere it should not.
func snapshotColumnRefIndices(n Node) ([]*ColumnRef, []int) {
	var refs []*ColumnRef
	var idx []int
	walkPlanExprs(n, func(e Expr) {
		if cr, ok := e.(*ColumnRef); ok {
			refs = append(refs, cr)
			idx = append(idx, cr.Index)
		}
	})
	return refs, idx
}

// searchedCheapestTotalInput rebuilds the searched subtree inside `child`
// over its rel's CheapestTotal path — the `input_rel->cheapest_total_path`
// upstream's upper stages price every input-consuming arm over
// (planner.c:7122, :5047, :5314) — and returns the wrapper chain with the
// rebuilt root spliced back, plus the path it was rebuilt over.
//
// Why. `planJoinlistSearch` collapses the search to `finalPath` — the
// `get_cheapest_fractional_path` pick — because one node is all the seam
// can return. Under a LIMIT the fractional pick is a startup-optimal
// subtree whose total is NOT the rel's cheapest: TPC-DS Q22's `LIMIT 100`
// elects a memoized NLI chain for {inventory,date_dim,item} while the
// rel's cheapest-total path is the costed Gather over the partial
// nested-loop/parallel-hash subtree. PG never makes this choice twice:
// the boundary does not exist there, and `add_paths_to_grouping_rel`
// reads `input_rel->cheapest_total_path` from the live rel regardless of
// which path the final fraction favours. This is the goopg equivalent of
// that read: the subtree the cheapest-total path would have produced had
// the boundary committed to it.
//
// nil whenever the rebuild cannot promise the same row the committed
// subtree publishes:
//
//   - no searched subtree reachable through the *Project/*Sort wrapper
//     chain — the measured shapes above a searched aggregate input. Every
//     other kind (Gather, Memoize, LockRows, joins, set ops) ends the
//     walk: a Gather above the searched root means parallelism was
//     already decided, and a row-shaping wrapper means the spliced
//     subtree is not the input the arms are priced on;
//   - the rel is missing or carries no cheapest-total path, or that path
//     is not strictly cheaper than the committed subtree's own cost —
//     the guard that makes the no-divergence case a no-op rather than a
//     second identical candidate;
//   - the path's emission cannot reproduce the boundary row
//     (searchedBoundaryRebuild).
func searchedCheapestTotalInput(n Node) (Node, *Path) {
	if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
		rel := s.searchedRel()
		if rel == nil || rel.CheapestTotal == nil {
			return nil, nil
		}
		p := rel.CheapestTotal
		if pc := legacyDisplayCostOf(n); !(p.Cost.Total < pc.TotalCost) {
			return nil, nil
		}
		r := searchedBoundaryRebuild(p, s.Output())
		if r == nil {
			return nil, nil
		}
		return r, p
	}
	switch x := n.(type) {
	case *Project:
		if c, p := searchedCheapestTotalInput(x.Child); c != nil {
			cc := *x
			cc.Child = c
			return &cc, p
		}
	case *Sort:
		if c, p := searchedCheapestTotalInput(x.Child); c != nil {
			cc := *x
			cc.Child = c
			return &cc, p
		}
	}
	return nil, nil
}

// searchedCheapestPartialInput is the partial-aggregate split's input:
// upstream's create_partial_grouping_paths builds the partial aggregate on
// `input_rel->cheapest_partial_path` (planner.c:7435-7470), priced at that
// path's own per-worker cost. It returns the searched rel's cheapest partial
// path rebuilt under a Gather through the same boundary as
// searchedCheapestTotalInput (the split producer unwraps that Gather), plus the
// partial path itself; nil when the searched input is unreachable, the search
// built no partial path, or the path cannot be run or rebuilt under a Gather.
func searchedCheapestPartialInput(n Node, cp costParams) (Node, *Path) {
	if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
		rel := s.searchedRel()
		if rel == nil || len(rel.PartialPathlist) == 0 || rel.PartialPathlist[0] == nil {
			return nil, nil
		}
		pp := rel.PartialPathlist[0]
		g := makeGatherPath(rel, pp, cp, false)
		if g == nil {
			return nil, nil
		}
		r := searchedBoundaryRebuild(g, s.Output())
		if r == nil {
			return nil, nil
		}
		return r, pp
	}
	// M0146-0180: a set operation's SETOP rel is the input rel too — PG's
	// UNION ALL input is an appendrel whose cheapest_partial_path is the
	// Parallel Append (add_paths_to_append_rel), priced as cost_append's
	// partial arm. Without this the split seeded from the committed serial
	// winner, a Gather, and divided its run cost: TPC-DS Q76's Parallel
	// Append showed 1000.58..14112 where PG shows 0.58..37614. The set-op
	// node is built straight from the path, so no boundary rebuild applies.
	if c, ok := n.(setOpBranchRelNode); ok {
		rel := c.setOpBranchRel()
		if rel == nil || len(rel.PartialPathlist) == 0 || rel.PartialPathlist[0] == nil {
			return nil, nil
		}
		pp := rel.PartialPathlist[0]
		g := makeGatherPath(rel, pp, cp, false)
		if g == nil {
			return nil, nil
		}
		r, _ := createPlanNode(g)
		if r == nil {
			return nil, nil
		}
		return r, pp
	}
	switch x := n.(type) {
	case *Project:
		if c, p := searchedCheapestPartialInput(x.Child, cp); c != nil {
			cc := *x
			cc.Child = c
			return &cc, p
		}
	case *Sort:
		if c, p := searchedCheapestPartialInput(x.Child, cp); c != nil {
			cc := *x
			cc.Child = c
			return &cc, p
		}
	}
	return nil, nil
}

// searchedCandidateInput is `searchedCheapestTotalInput` parameterized on the
// path: rebuild `p` through the boundary at the searched root, then re-wrap
// the same *Project/*Sort pass-through chain `n` carries above it. It is the
// input-position half of upstream's `foreach(lc, input_rel->pathlist)` — PG's
// upper stages (add_paths_to_grouping_rel, create_ordered_paths) offer every
// surviving input path, not only cheapest_total_path, so an ordered runner-up
// reaches the sorted-aggregate contest. nil on exactly the refusals
// searchedCheapestTotalInput makes, minus the cheapest-total gate (the caller
// chooses the path).
func searchedCandidateInput(n Node, p *Path) Node {
	if p == nil {
		return nil
	}
	if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
		return searchedBoundaryRebuild(p, s.Output())
	}
	switch x := n.(type) {
	case *Project:
		if c := searchedCandidateInput(x.Child, p); c != nil {
			cc := *x
			cc.Child = c
			return &cc
		}
	case *Sort:
		if c := searchedCandidateInput(x.Child, p); c != nil {
			cc := *x
			cc.Child = c
			return &cc
		}
	}
	return nil
}

// searchedBoundaryRebuild builds the node `createPlanAtSearchRootRange`
// would have published for `p` at the statement boundary — the same
// binding-order row `exemplar` (the committed searched root's Output)
// carries — or nil when p's emission cannot reproduce it.
//
// The pre-check is what keeps the call fail-closed rather than loud:
// `boundaryMap` inside the rebuild PANICS on a layout that is not a
// permutation of the window, and two legitimate cases hit it — a
// sub-problem's rel, whose global binding coordinates lie outside
// [0, width), and a path that publishes fewer columns than the boundary
// emitted (a leaf narrowed differently). Both decline here. With coverage
// proven the nil filler is sound: no hole exists for it to license.
//
// The schema compare at the end is belt over the boundary's own
// `assertBoundaryColumnIdentity`, which already proves column identity
// per coordinate against the range table; it costs one row comparison to
// also catch a column that is the right coordinate carrying a different
// type than the committed subtree published.
func searchedBoundaryRebuild(p *Path, exemplar Schema) (r Node) {
	defer func() {
		// The lowering the committed subtree survived can still decline
		// loudly for this path — boundaryMap's hole panic, or
		// assertSearchedTreeNeedsNoReconcile disagreeing with a producer
		// the search never committed to. The committed plan stands on its
		// own, so an unreconstructable alternative input declines rather
		// than turning a plannable query into a crash; the assert's
		// signal is not lost because the same path stays priced and the
		// producer bug it names is still reachable through the search.
		if rec := recover(); rec != nil {
			if dpTraceEnabled() {
				fmt.Fprintf(os.Stderr, "DPPATH boundaryrebuild declined: %v\n", rec)
			}
			r = nil
		}
	}()
	w := len(exemplar)
	if w == 0 {
		return nil
	}
	if p.Rel != nil && p.Rel.foreign != nil && p.Rel.foreign.tookPushed && foreignPathOf(p) == nil {
		return nil // the seam put no filter above the tree this one replaces
	}
	n, lay := createPlanNode(p)
	if n == nil || lay == nil || len(lay) != len(n.Output()) {
		return nil
	}
	// M0146-0027: replay the boundary's own hole-filler. The committed
	// subtree published under this license — a narrowed leaf that dropped a
	// below-only join key gets a padded NULL slot, not a declined rebuild —
	// so a non-winning candidate carrying the same kind of hole must be
	// judged by the same rule. A hole the filler declines (a column the
	// statement does read) still fails closed, here rather than in
	// boundaryMap's panic below.
	var fill func(int) (SchemaColumn, bool)
	if p.Rel != nil {
		fill = p.Rel.BoundaryFill
	}
	seen := make([]bool, w)
	for _, bind := range lay {
		if bind < 0 || bind >= w || seen[bind] {
			return nil
		}
		seen[bind] = true
	}
	for i := range seen {
		if !seen[i] {
			if fill == nil {
				return nil
			}
			if _, ok := fill(i); !ok {
				return nil
			}
		}
	}
	r = createPlanAtSearchRootRange(p, 0, w, fill)
	if r == nil || len(r.Output()) != w || !outputSchemaEqual(r.Output(), exemplar) {
		return nil
	}
	// M0146-0042a: the rebuilt tree's clause copies (an EC-reduced join
	// clause, a parameterised scan's rebased Filter) are made here, after
	// the seam oriented the committed tree; give them the same order.
	if p.Rel != nil {
		applyECOrientation(r, p.Rel.ecWant)
	}
	return r
}

// outputSchemaEqual reports whether two schemas carry the same column at
// every position — Name, Type, SourceTableIdx and Resjunk — the full
// identity a positional consumer reads.
func outputSchemaEqual(a, b Schema) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ac, bc := a[i], b[i]
		if ac.Name != bc.Name || ac.SourceTableIdx != bc.SourceTableIdx || ac.Resjunk != bc.Resjunk ||
			ac.Type.Name != bc.Type.Name || ac.Type.IsArray != bc.Type.IsArray ||
			len(ac.Type.Args) != len(bc.Type.Args) {
			return false
		}
		for j := range ac.Type.Args {
			if ac.Type.Args[j] != bc.Type.Args[j] {
				return false
			}
		}
	}
	return true
}

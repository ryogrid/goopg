package optimizer

// M0127-P5.9-a — `make_rel_from_joinlist`: the joinlist's CONSUMER, and the one
// place a whole search problem is run end to end.
//
// PG oracle: `make_rel_from_joinlist` (allpaths.c:3352-3422). Design:
// leftdeep-joins 03 §6.2 (what a joinlist item means to the search), 03 §1
// (the search protocol), 03 §10 (the boundary this file composes recursively).
// Producer side: `deconstructJointree` (collapse.go, M0127-P5.8).
//
// # What was missing
//
// P5.8 landed the joinlist and P5.1-P5.6 landed everything the search needs to
// run on ONE flat problem, but the two had never met: `resolveContext.joinlist`
// had no reader, and the three-step protocol (`buildInitialRels` ->
// `addBaseRelIndexPaths` -> `joinSearch`) existed only as a sequence each test
// re-assembled by hand. Upstream keeps both facts in one function, and so does
// this file: `makeRelFromJoinlist` walks the joinlist, `searchOneProblem` runs
// the protocol, and the recursion between them is the only thing that decides
// how many searches a statement gets.
//
// # A sub-joinlist is planned, then handed over as ONE relation
//
// PG's recursion returns a `RelOptInfo` whose whole PATHLIST stays available to
// the enclosing problem. goopg's returns a NODE: the sub-problem's cheapest
// tree, republished in binding order by the search boundary
// (`createPlanAtSearchRootRange`), which the enclosing problem then admits as
// one `PathPrebuilt` initial rel — the same door a FROM-subquery leaf comes
// through (03 §2). Two consequences, both deliberate:
//
//   - the enclosing search can no longer pick a DIFFERENTLY-SORTED path for the
//     sub-problem (upstream could take a merge-friendly one), and the
//     sub-problem is priced for "produce all rows" because it does not know
//     which side of the enclosing join it will land on. Ledgered, not papered
//     over: keeping the pathlist alive across the boundary needs the level
//     lists to be indexed by JOINLIST ITEM rather than by base-relid popcount
//     (`addRel`, joinsearch.go:166), which is a representation change, not a
//     wiring one;
//   - the coordinate story stays trivial. A sub-problem covers a CONTIGUOUS run
//     of FROM items (deconstruction never reorders), so its published row is
//     exactly the pre-search concatenation restricted to `[base, base+width)`,
//     and the enclosing problem treats it as a leaf at `baseOffset = base` with
//     nothing to translate. `makeRelFromJoinlist` CHECKS that contiguity per
//     item rather than trusting it, because everything above depends on it.
//
// # Which clauses each problem sees
//
// Each problem builds its own clause list from the statement's conjuncts with
// its OWN `itemSpans` — one entry per joinlist ITEM, not per FROM item
// (`searchOneProblem`). That single substitution does all the placement work,
// because `relidsOfExpr` (joinrestrict.go:334) already answers "which items does
// this expression touch" and declines the expression outright when a column
// falls outside the window:
//
//   - a clause between two leaves INSIDE one item collapses to a single bit,
//     `relLevel < 2`, and is dropped — it was already placed by the sub-problem
//     that owns those leaves;
//   - a clause reaching OUT of a sub-problem's window is declined there and
//     placed by the enclosing problem, where both of its ends are items.
//
// So no clause is placed twice and none is lost, without a placement pass.
//
// # Live since M0127-P5.9 (2026-08-06)
//
// The production seam this header was waiting on landed: P5.9-b wired
// `tryBushyDP` / `runJoinSearchBelowPinned` → `tryPGShapedJoinSearch` →
// `planJoinlistSearch`, and `GOOPG_PGSHAPED_DP` defaults ON. This recursion
// runs on real statements; `relfromjoinlist_test.go` is no longer its only
// observer.

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// joinlistProblem is everything one statement's joinlist recursion reads. It is
// a value the caller assembles once and every level of the recursion shares,
// which is what keeps the FROM-item indices a joinlist leaf carries meaningful
// at any depth: they are subscripts into THESE slices, whatever sub-problem is
// being planned.
type joinlistProblem struct {
	// joinRels is the length of join_rel_list after the searches of the sub-lists.
	joinRels int
	// bindings / scans / relInfos are the three parallel per-FROM-item slices
	// the pre-search pipeline already assembles (bushy.go:184-196) — the same
	// trio `buildInitialRels` takes, in the same order a joinlist leaf's `rel`
	// indexes (03 §6.1's leaf-numbering guarantee).
	bindings []rangeBinding
	scans    []Node
	relInfos []baseRelInfo

	// conjuncts is the statement's join-predicate conjunct list, in binding
	// coordinates. Every problem filters it for itself; see the file header.
	conjuncts []Expr

	// delayedQuals are the conditions above outer joins that read their
	// nullable sides, in binding coordinates.
	delayedQuals []delayedQual

	// ojHeldQuals are outer-join ON conjuncts that reference only the join's
	// preserved side (M0147-0053), each with the outer join's scope. They
	// become restrict infos whose required relids are that scope, so the
	// search applies them at the outer join itself — never as a scan
	// restriction and never in the Filter above the tree.
	ojHeldQuals []ojHeldQual

	// orClauseSelDivisor is PG's consider_new_or_clause compensation: for a
	// join OR clause from which extractRestrictionOrClauses derived redundant
	// base restrictions, the product of their selectivities, by which the
	// clause's own join selectivity is divided (M0146-0005 slice 4).
	orClauseSelDivisor map[Expr]float64

	// holderCols has a column of each relation that a PlaceHolder is computed from.
	holderCols [][]int

	// semiRHSOperand maps each equality the seam derived through a SEMI
	// join's qual (M0146-0127, semiRHSImpliedEqualities) to its RHS-side
	// operand; the clause applies only where that operand's relation is a
	// whole join input.
	semiRHSOperand map[Expr]Expr

	// leafSpans[i] is FROM item i's [lo,hi) binding-coordinate window —
	// the coordinate space `relidsOfExpr` and `baseOffset` are both
	// written in. One entry per FROM item: the leaf's own span, not an
	// inference from the next leaf's lo, so a NON-CONTIGUOUS span space
	// — buildLeafSpans's out-of-band synthetic (Semi/Anti RHS) leaves —
	// keeps each leaf's true window (P0-H11).
	leafSpans []leafSpan

	cp  costParams
	cat catalog.Catalog

	// otherMemberRel: this statement's FROM is one relation that PG pulls up
	// as a UNION ALL appendrel member (resolveContext.appendrelOtherMember);
	// its search prices partial paths without the BASEREL size cutoffs
	// (M0146-0132).
	otherMemberRel bool

	// joinInfoList is root->join_info_list: every SpecialJoinInfo for the
	// statement, in bottom-up order. Carried by the top-level problem so
	// `buildInitialRels` can store it on the search context. nil for
	// inner-join-only FROM clauses. M0128-P1.2.
	joinInfoList []*SpecialJoinInfo
	// leafRanks is the place of each leaf in PostgreSQL's joinlist, nil for the same.
	leafRanks []int

	// tupleFraction is the query's `root->tuple_fraction`, applied to the
	// TOP-level problem only (see makeRelFromJoinlist).
	tupleFraction float64

	// rootCheapestTotal: the top-level search root hands up CheapestTotal
	// rather than the fractional pick (resolveContext.rootCheapestTotal).
	rootCheapestTotal bool

	// neededCols / neededColsKnown carry the statement's needed-column set to
	// `searchCtx` (pathindexonlyneed.go) and to the boundary hole-filler.
	// Every sub-problem of one statement shares it: the set is a property of
	// the STATEMENT, not of a FROM subset.
	neededCols      map[string]bool
	neededColsKnown bool

	// outputCols / outputColsKnown carry the statement's above-tree
	// needed-column set (outputColumnNames) to `searchCtx`. Take2 P4-01
	// Slice 3: the union needed above the scan/join tree from which
	// per-joinrel keep-sets derive.
	outputCols      map[string]bool
	outputColsKnown bool

	// queryPathkeys carries `PlannerInfo.query_pathkeys` (C-07/P3-06,
	// querypathkeys.go) to `searchCtx`. It is a property of the STATEMENT,
	// so every sub-problem of one statement shares it — the same rule
	// neededCols follows.
	queryPathkeys    []PathKey
	queryPathkeysCut bool
	// groupPathkeys / distinctPathkeys carry `root->group_pathkeys` and
	// `distinct_pathkeys` the same way (M0146-0223).
	groupPathkeys    []PathKey
	distinctPathkeys []PathKey
	target           targetCost // of the topmost rel (scanJoinTarget)
	selectColumns    []*parser.ColumnRef

	// spineAbove reports that a pinned outer spine sits above this
	// problem's tree: the spine's ON quals read the searched subtree's
	// output from above, so parent-aware narrowing is declined here (the
	// Slice-2 arms still run). Set by the seam, which owns the spine.
	spineAbove bool

	// pinAbove reports that a pinned semi/anti spine sits above this
	// problem's tree (runJoinSearchBelowPinned): same decline, same
	// reason. Carried on the resolve context the seam reads.
	pinAbove bool

	// corrAbove reports that this problem's statement reads an outer query
	// level (a current-scope OuterColumnRef in its WHERE or searched ON
	// quals). Parent-aware narrowing is declined here, see exprHasOuterRef
	// (the Slice-2 arms still run). Set by the seam, which owns the
	// resolved predicate; subquery interiors are stepped over, so only the
	// body's own correlation declines it. Take2 P4-01 Slice 3.
	corrAbove bool
}

// joinlistRel is what a joinlist item resolves to: goopg's stand-in for the
// `RelOptInfo *` upstream's recursion returns.
//
// It carries the `rangeBinding` and `baseRelInfo` the enclosing problem must
// hand `buildInitialRels` for this item, so that a leaf item and a searched
// sub-problem are interchangeable at the call site — the property that makes the
// recursion one code path instead of two.
type joinlistRel struct {
	// node is the plan tree for this item: the pre-search leaf for a leaf item,
	// the searched sub-tree (in binding order) for a sub-joinlist.
	node Node
	// binding is what the enclosing `buildInitialRels` reads — its `offset`,
	// which becomes the rel's `baseOffset`.
	binding rangeBinding
	// info is the item's `baseRelInfo`. A searched sub-problem's has a nil
	// `table`, which is what makes every base-relation-only producer
	// (`addParameterizedIndexPaths`, the sizer's uniqueness proofs) decline it.
	info baseRelInfo
	// rel is the `RelOptInfo` the search built for this item, carried out
	// rather than discarded (R21 slice 1, plan-parity-fix-take2, K24).
	//
	// It is the object the UPPER stages need and cannot currently see:
	// `PartialPathlist` (so partial aggregation can be built BELOW a Gather,
	// as `create_partial_grouping_paths` does from
	// `input_rel->partial_pathlist`, planner.c:7351 — K23) and `Pathkeys` (so
	// a path delivering a required ordering is credited for it and a sorted
	// aggregate can win the contest PG's wins — K12 slice B).
	//
	// Slice 1 only CARRIES it. Nothing consumes it yet, so no plan can move;
	// that is the slice's gate. nil for a leaf item, which has no searched
	// rel of its own.
	rel *RelOptInfo
	// partition makes the partitioning of rel for the enclosing problem.
	partition func(s *searchCtx, rel *RelOptInfo, i int) *relPartition
	// lo, hi is the half-open range of FROM items this rel covers. Contiguity
	// is an invariant, checked where it is established.
	lo, hi int
}

// planJoinlistSearch is the entry point: plan `jl` — a whole statement's
// joinlist — and return the plan tree for it, in pre-search binding order.
//
// `jl` must cover every FROM item exactly once and in order, which is what
// `deconstructJointree` produces by construction; a joinlist that does not is a
// producer bug and is reported rather than planned around.
// R21 slice 1 (plan-parity-fix-take2, K24): returns the search's own
// `*RelOptInfo` alongside the node. It used to be discarded here, which is
// why every upper stage works on finished Nodes and neither partial
// aggregation (K23) nor the ordering contest (K12 slice B) can see the
// paths PG's upper planner consumes. Nil when the search declined or
// short-circuited to a raw leaf.
func planJoinlistSearch(jl joinlist, prob *joinlistProblem) (Node, *RelOptInfo, error) {
	if err := validateJoinlistProblem(jl, prob); err != nil {
		return nil, nil, err
	}
	r, err := makeRelFromJoinlist(jl, prob, prob.tupleFraction)
	if err != nil {
		return nil, nil, err
	}
	// M0134-0188: a ONE-leaf problem short-circuits inside makeRelFromJoinlist
	// ("single joinlist node, so we're done") and comes back as the RAW leaf —
	// correct for a nested sub-list unwrap, where the ENCLOSING problem owns
	// the leaf's paths (including its parameterised ones), but wrong at the
	// problem's own entry: this is the whole search for the statement, no
	// enclosing problem exists, and returning the raw leaf silently skips
	// base-rel path generation — the seam then reports a searched prefix whose
	// access method nobody ever examined. TPC-H Q13's `customer LEFT JOIN
	// orders` peels to exactly this: a one-leaf prefix whose covering
	// `customer_pk` scan can only be chosen by `addBaseRelIndexPaths` +
	// `add_path`. Run the one-relation search protocol here, at the entry
	// only: `joinSearch` with nrels=1 enumerates nothing and `finalPath`
	// returns the base rel's cheapest — seq, index, or index-only, on cost.
	// Gated on `scanLeafFor` — the same consumer-side rebuildability test
	// every path producer applies — because the boundary must tag whatever
	// `createPlan` returns and `markSearchedTree` accepts only the kinds that
	// embed the tag. TPC-DS Q77's prefix leaf is a `*CTEScan`: rebuildable by
	// nobody, taggable by nothing, and running the one-relation protocol on it
	// panicked at plan time. Declining leaves it exactly as the short-circuit
	// always left it.
	// M0148-0001c3a10: an appendrel is searched too —
	// set_append_rel_pathlist plans its members as child rels, and the
	// Append over their cheapest paths (index and bitmap included) must be
	// able to win. SetOp embeds the searched-tree tag.
	_, _, rebuildable := scanLeafFor(r.node)
	if !rebuildable {
		if so, _ := appendRelLeafNode(r.node); so != nil && (so.partScheme != nil || isInheritanceAppendRel(so) || r.info.appendrel) {
			rebuildable = true
		}
	}
	if rebuildable && r.info.table != nil && jl.nrels() == 1 {
		r, err = prob.searchOneProblem([]joinlistRel{r}, prob.tupleFraction)
		if err != nil {
			return nil, nil, err
		}
	}
	return r.node, r.rel, nil
}

// validateJoinlistProblem checks the caller's inputs against each other. Every
// condition here is a precondition of the coordinate arithmetic below, and each
// one produces, if violated, a plan that runs and returns the wrong columns —
// the class this milestone exists to remove from the planner.
func validateJoinlistProblem(jl joinlist, prob *joinlistProblem) error {
	if prob == nil {
		return fmt.Errorf("join search: no joinlist problem")
	}
	n := len(prob.bindings)
	if n == 0 {
		return fmt.Errorf("join search: empty FROM list")
	}
	if len(prob.scans) != n || len(prob.relInfos) != n {
		return fmt.Errorf("join search: %d bindings but %d scans and %d rel infos",
			n, len(prob.scans), len(prob.relInfos))
	}
	if len(prob.leafSpans) != n {
		return fmt.Errorf("join search: %d FROM items need %d leaf spans, got %d",
			n, n, len(prob.leafSpans))
	}
	for i, sp := range prob.leafSpans {
		if sp.lo < 0 || sp.hi <= sp.lo {
			return fmt.Errorf("join search: leaf %d has invalid binding-coordinate span [%d,%d)",
				i, sp.lo, sp.hi)
		}
	}
	// The joinlist must be a partition of the FROM items into contiguous runs,
	// in order. `leafRange` checks each item; this checks the whole.
	lo, hi, ok := jl.leafRange()
	if !ok || lo != 0 || hi != n {
		return fmt.Errorf("join search: joinlist leaves %v do not cover FROM items [0,%d)",
			jl.leaves(nil), n)
	}
	return nil
}

// leafRange is the half-open FROM-item range a joinlist covers, and whether its
// leaves are exactly that range in ascending order.
//
// Contiguity is not decoration: a sub-problem publishes ONE row slice at ONE
// `baseOffset`, so an item whose leaves interleave with another's could not be
// described to the enclosing problem at all. `deconstructJointree` cannot
// produce such an item (it walks the FROM clause once, in order, and only ever
// wraps adjacent members), so this is a guard on the producer, not a case to
// handle.
func (jl joinlist) leafRange() (lo, hi int, ok bool) {
	leaves := jl.leaves(nil)
	if len(leaves) == 0 {
		return 0, 0, false
	}
	lo = leaves[0]
	for i, rel := range leaves {
		if rel != lo+i {
			return 0, 0, false
		}
	}
	return lo, lo + len(leaves), true
}

// makeRelFromJoinlist is `make_rel_from_joinlist` (allpaths.c:3352): resolve
// every item to a rel — recursing on sub-joinlists — and then, unless there is
// only one, search the orders in which they can be joined.
//
// `tupleFraction` is the query's `root->tuple_fraction`, the same at every
// level: PG sets `rel->consider_startup = (root->tuple_fraction > 0)` on every
// rel it builds (relnode.c), sub-joinlists' included. goopg once passed 0 into
// recursive calls, because the boundary committed the enclosing search to one
// sub-problem path. Since M0146-0148 the enclosing search sees the
// sub-problem's whole pathlist (baseRelInfo.subproblemAlts), so that premise is
// gone. Pricing sub-problems without startup made add_path keep a
// cheaper-total, later-starting path that PG rejects as COSTS_DIFFERENT
// (TPC-DS Q72's warehouse probe, M0146-0222).
func makeRelFromJoinlist(jl joinlist, prob *joinlistProblem, tupleFraction float64) (joinlistRel, error) {
	if len(jl) == 0 {
		return joinlistRel{}, fmt.Errorf("join search: empty joinlist")
	}
	items := make([]joinlistRel, len(jl))
	for i, it := range jl {
		var (
			r   joinlistRel
			err error
		)
		switch {
		case it.isLeaf():
			r, err = prob.leafRel(it.rel)
		default:
			// C-04b, and it closes a hole C-04a opened: a pinned LEFT/RIGHT
			// item — a link over a FULL pin; before take3 C-06 retired
			// `GOOPG_PGSHAPED_COLLAPSE`, also its `=0` regime — is now
			// handed to the search as a two-item
			// problem, and the search knows it is an OUTER join only through
			// `root->join_info_list`. The seam checks that list for the
			// links it flattens (`outerLinksHaveSJInfos`); this is the same
			// check for the links it did not, and it is FAIL-CLOSED for the
			// same reason: with the SpecialJoinInfo missing, every pairing
			// looks inner and the plan drops the unmatched rows. The
			// production producer attaches the pointer it also accumulates
			// (`deconstructFromItemScoped`), so this can fire only on a
			// joinlist built by hand.
			if it.pinnedOuter() && !joinInfoListHas(prob.joinInfoList, it.sjinfo) {
				return joinlistRel{}, fmt.Errorf(
					"join search: joinlist item %d is a pinned %s join with no SpecialJoinInfo in root->join_info_list; searched, it would be planned as an inner join",
					i, joinTypeName(it.jointype))
			}
			r, err = makeRelFromJoinlist(it.sub, prob, tupleFraction)
		}
		if err != nil {
			return joinlistRel{}, err
		}
		if i > 0 && r.lo != items[i-1].hi {
			return joinlistRel{}, fmt.Errorf(
				"join search: joinlist item %d covers FROM items [%d,%d), which does not follow [%d,%d)",
				i, r.lo, r.hi, items[i-1].lo, items[i-1].hi)
		}
		items[i] = r
	}
	if len(items) == 1 {
		// "Single joinlist node, so we're done" (allpaths.c:3399-3404). This is
		// also why the pinned shape `[[l, r]]` costs nothing: the enclosing
		// FromExpr's one-item joinlist unwraps to its subproblem's rel.
		return items[0], nil
	}
	return prob.searchOneProblem(items, tupleFraction)
}

// leafRel resolves a joinlist leaf to the rel the pre-search pipeline already
// built for that FROM item.
func (prob *joinlistProblem) leafRel(rel int) (joinlistRel, error) {
	if rel < 0 || rel >= len(prob.bindings) {
		return joinlistRel{}, fmt.Errorf("join search: joinlist leaf %d is not a FROM item of this statement", rel)
	}
	if prob.scans[rel] == nil {
		return joinlistRel{}, fmt.Errorf("join search: FROM item %d has no leaf node", rel)
	}
	return joinlistRel{
		node:    prob.scans[rel],
		binding: prob.bindings[rel],
		info:    prob.relInfos[rel],
		lo:      rel,
		hi:      rel + 1,
	}, nil
}

// joinInfoListHas reports whether `sj` is a member of `list` by identity — the
// accumulation and the pinned item carry the SAME pointer
// (`deconstructFromItemScoped`), which is what
// TestJoinInfoListProvenanceMatchesJoinlistWalk pins.
func joinInfoListHas(list []*SpecialJoinInfo, sj *SpecialJoinInfo) bool {
	if sj == nil {
		return false
	}
	for _, x := range list {
		if x == sj || x != nil && x.grownFrom == sj {
			return true
		}
	}
	return false
}

// sjInfosInItemSpace rewrites every SpecialJoinInfo hand from statement-leaf
// coordinates into the coordinates of ONE search problem — PG has no such step
// because its joinrels are always base-relid sets, so a sub-joinlist's rel
// simply carries the union of its leaves; goopg's search numbers a problem's
// ITEMS `1<<i` and a sub-problem is one opaque item, so a leaf-space hand has
// to be re-expressed before `joinIsLegal`, `joinOrderRestricted`,
// `hasJoinRestriction`, `sizeJoinRel` and `paramSourceRelsForProblem` read it.
//
// The rule, per hand: item i is a member iff the hand overlaps the leaf range
// `[items[i].lo, items[i].hi)`. For a single-leaf run starting at leaf 0 this
// is the identity, which is why every C-03/C-04a fixture passed without it.
// A hand that touches an item only partially (an outer join's `MinLefthand`
// narrowed by C-01 to one leaf of an 8-leaf sub-problem) maps to the whole
// item, which is a STRICTER constraint than the statement's — the item is
// planned as a unit, so "must contain leaf 0" and "must contain the item
// holding leaf 0" admit the same item-space joinrels.
//
// Leaves OUTSIDE this problem's window — the spine above a peeled prefix,
// or the enclosing problem's other items when this is a sub-problem — are
// kept, as one bit just above the window (`1<<len(items)`), rather than
// dropped. A joinrel of this problem never contains that bit, so every
// overlap/subset test answers exactly as it did when the outside leaves were
// bits at or above `nprefix` in the un-remapped list: an SJI whose nullable
// side lies wholly outside is skipped by `joinIsLegal`'s first test, and the
// FULL arm of `paramSourceRelsForProblem` still sees a non-empty RHS it does
// not overlap. Zeroing them instead would turn `relsSubset(0, x)` true in
// three consumers and change verdicts this fix has no business changing.
//
// Fail-closed: a hand cannot need the outside bit when the problem already
// uses all 32 bits (32 single-leaf items cover every statement leaf), so
// that combination is reported rather than silently truncated.
func sjInfosInItemSpace(list []*SpecialJoinInfo, items []joinlistRel) ([]*SpecialJoinInfo, error) {
	if len(list) == 0 {
		return nil, nil
	}
	var window RelSet
	ranges := make([]RelSet, len(items))
	for i, it := range items {
		ranges[i] = leafRangeRelSet(it.lo, it.hi)
		window |= ranges[i]
	}
	outside := RelSet(1) << uint(len(items))
	remap := func(hand RelSet) (RelSet, error) {
		var out RelSet
		for i := range items {
			if relsOverlap(hand, ranges[i]) {
				out |= RelSet(1) << uint(i)
			}
		}
		if hand&^window != 0 {
			if len(items) >= maxSearchRels {
				return 0, fmt.Errorf("join search: SpecialJoinInfo hand %#08x reaches outside a %d-item problem that has no spare bit",
					uint32(hand), len(items))
			}
			out |= outside
		}
		return out, nil
	}
	out := make([]*SpecialJoinInfo, 0, len(list))
	for _, sj := range list {
		if sj == nil {
			continue
		}
		c := *sj
		var err error
		if c.MinLefthand, err = remap(sj.MinLefthand); err != nil {
			return nil, err
		}
		if c.MinRighthand, err = remap(sj.MinRighthand); err != nil {
			return nil, err
		}
		if c.SynLefthand, err = remap(sj.SynLefthand); err != nil {
			return nil, err
		}
		if c.SynRighthand, err = remap(sj.SynRighthand); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, nil
}

// searchOneProblem runs the three-step search protocol over a list of items and
// returns the chosen tree as one rel.
//
// The protocol order is upstream's and is not interchangeable: the clause list
// must exist before `addBaseRelIndexPaths`, because that is the list an index
// path is parameterised BY (`create_index_paths` after `deconstruct_jointree`,
// allpaths.c:191), and every initial rel must already carry its cheapest slots

// leafSpanWindow returns the single [lo,hi) binding-coordinate window the
// leaf range [lo,hi) covers, and whether that coverage is a contiguous
// TILING — every member span disjoint and the union gap-free. The second
// return is what keeps a mixed real+synthetic range from being misread as
// one window: buildLeafSpans places synthetic (Semi/Anti RHS) leaves
// out-of-band after the total real width, so a range that contains a
// synthetic leaf and omits a real one has a HOLE no single window
// expresses (P0-H11). Callers decline rather than publish a window that
// would swallow a non-member leaf's columns.
func leafSpanWindow(spans []leafSpan, lo, hi int) (leafSpan, bool) {
	if lo < 0 || hi > len(spans) || lo >= hi {
		return leafSpan{}, false
	}
	base := spans[lo].lo
	end := spans[lo].hi
	for i := lo + 1; i < hi; i++ {
		sp := spans[i]
		if sp.lo < base {
			base = sp.lo
		}
		if sp.hi > end {
			end = sp.hi
		}
	}
	covered := 0
	for i := lo; i < hi; i++ {
		covered += spans[i].hi - spans[i].lo
	}
	if covered != end-base {
		return leafSpan{}, false
	}
	return leafSpan{lo: base, hi: end}, true
}

// before `joinSearch` compares anything.
func (prob *joinlistProblem) searchOneProblem(items []joinlistRel, tupleFraction float64) (joinlistRel, error) {
	lo, hi := items[0].lo, items[len(items)-1].hi
	// One entry per ITEM: the coordinate space this problem's clause list is
	// resolved in (file header). A column outside every item's span resolves
	// to no item and its clause is declined here — which is how a clause
	// reaching out of a sub-problem ends up placed by the enclosing one.
	// Each item's window is the tiling of ITS leaves' spans — contiguous for
	// every shape reachable today (a sub-joinlist range covers only real
	// leaves, whose spans are in-band and contiguous; a synthetic Semi/Anti
	// RHS leaf is always a single-leaf item). A mixed real+synthetic
	// multi-leaf item would not tile a single window and declines instead
	// of silently swallowing a neighbour leaf's columns (P0-H11).
	window, okWindow := leafSpanWindow(prob.leafSpans, lo, hi)
	if !okWindow {
		return joinlistRel{}, fmt.Errorf(
			"join search: FROM items [%d,%d) do not tile a contiguous binding-coordinate window",
			lo, hi)
	}
	base, width := window.lo, window.hi-window.lo
	bindings := make([]rangeBinding, len(items))
	scans := make([]Node, len(items))
	infos := make([]baseRelInfo, len(items))
	itemSpans := make([]leafSpan, len(items))
	for i, it := range items {
		bindings[i], scans[i], infos[i] = it.binding, it.node, it.info
		infos[i].trivialTarget = infos[i].localFilter == nil && trivialSubqueryTarget(scans[i], it.binding.alias, prob.selectColumns, prob.neededCols)
		if sub, ok := scans[i].(*SubqueryScan); ok && infos[i].isSemiAntiSyntheticLeaf {
			// Of the subquery of an IN or EXISTS only the join clauses read
			// columns, and not the select list.
			infos[i].trivialTarget = infos[i].localFilter == nil && !sub.resjunk && sub.appendRel == nil && len(sub.Output()) == 1
		}
		if infos[i].trivialTarget {
			scans[i].(*SubqueryScan).trivial = true
		}
		sp, okSp := leafSpanWindow(prob.leafSpans, it.lo, it.hi)
		if !okSp {
			return joinlistRel{}, fmt.Errorf(
				"join search: item covering FROM items [%d,%d) does not tile a contiguous binding-coordinate window",
				it.lo, it.hi)
		}
		itemSpans[i] = sp
	}
	for i := range infos {
		if infos[i].lateral == 0 {
			continue
		}
		var need RelSet
		for k, it := range items {
			if r := leafRangeRelSet(it.lo, it.hi); relsOverlap(infos[i].lateral, r) {
				need |= RelSet(1) << uint(k)
				infos[i].lateral &^= r
			}
		}
		if infos[i].lateral != 0 {
			return joinlistRel{}, errors.New("join search: a LATERAL leaf reads a relation outside its problem")
		}
		infos[i].lateral = need
	}

	// C-04a fix (Q72): `root->join_info_list` is written in STATEMENT-LEAF
	// coordinates, and this problem searches in ITEM coordinates. They are the
	// same space only for the one shape the C-03/C-04a fixtures exercised — a
	// run of single-leaf items starting at leaf 0. The moment
	// `join_collapse_limit` splits a JOIN chain (Q72: nine inner links, so the
	// first eight leaves become ONE sub-problem item and the two LEFT links
	// are items 2 and 3 of a 4-item problem), the SJI's `MinRighthand` names a
	// leaf bit no item-space joinrel ever contains, `joinIsLegal` never finds
	// it relevant, and the LEFT link is searched as an INNER join — the
	// sjinfo==nil arm, 100 → 84 rows. The list is remapped here, once per
	// problem, before anything reads it.
	sjis, err := sjInfosInItemSpace(prob.joinInfoList, items)
	if err != nil {
		return joinlistRel{}, err
	}
	cp := prob.cp
	if prob.otherMemberRel && len(prob.relInfos) == 1 && len(items) == 1 {
		cp.otherMemberRel = true
	}
	s, err := buildInitialRels(bindings, scans, infos, cp, tupleFraction, sjis)
	if err != nil {
		return joinlistRel{}, err
	}
	if prob.leafRanks != nil {
		s.itemRank = make([]int, len(items))
		for i, it := range items {
			s.itemRank[i] = slices.Min(prob.leafRanks[it.lo:it.hi])
		}
	}
	for i, it := range items {
		// The joins above can still be offered to the wrapper of this one.
		if it.rel != nil && it.rel.foreign != nil && it.rel.foreign.Join != nil {
			s.findRel(RelSet(1) << uint(i)).foreign = it.rel.foreign
		}
		s.findRel(RelSet(1) << uint(i)).partItem = it.partition
	}
	s.conjuncts, s.joinRelsBefore = prob.conjuncts, prob.joinRels
	hasForeign, err := s.sizeForeignRels(prob.cat)
	if err != nil {
		return joinlistRel{}, err
	}
	// M0146-0222: the base relations' rows, for the enclosing problem's
	// get_loop_count (baseRelInfo.subproblemBaseRows).
	baseRows := map[int16]float64{}
	baseVars := map[int16]subproblemBaseVar{}
	for i, info := range infos {
		if rel := s.findRel(RelSet(1) << uint(i)); rel != nil && info.sourceIdx >= 0 && info.table != nil {
			baseRows[info.sourceIdx] = rel.Rows
			baseVars[info.sourceIdx] = subproblemBaseVar{table: info.statistics(), tuples: float64(info.baseRows), rows: rel.Rows}
		}
		for k, v := range info.subproblemBaseRows {
			baseRows[k] = v
		}
		for k, v := range info.subproblemBaseVars {
			baseVars[k] = v
		}
	}
	s.rootCheapestTotal = prob.rootCheapestTotal
	// C-08: publish the item run beside the clause list — the
	// param_source_rels derivation remaps statement-global SJI hands
	// through it (see paramSourceRelsForProblem's frame rule).
	s.problemItems = items
	// M0146-0027: the same item-coordinate windows, published for
	// `usefulPathkeysForRelation`'s relidsOfExpr attribution.
	s.itemSpans = itemSpans
	for _, cols := range prob.holderCols {
		if at := relsAt(cols, itemSpans); at != 0 {
			s.holders = append(s.holders, at)
		}
	}
	// `addParameterizedIndexPaths` reads `s.clauses`, and `joinSearch` sets it
	// — so the list is published here, before the producers that consume it,
	// and handed to `joinSearch` as well rather than left implicit.
	// M0146-0200: an ANTI join's qual is never a class member (it is
	// outerjoin-delayed in PG's distribute_qual_to_rels), so its RHS's
	// clauses stay out of the equivalence classes.
	s.clauses = buildRestrictInfosExcluding(prob.conjuncts, 0, itemSpans, antiRighthands(sjis), nullableSides(sjis)...)
	s.clauses.dropVolatileKeys(prob.cat)
	s.outsideKeys = outsideKeysOf(prob.conjuncts, itemSpans, prob.leafSpans)
	s.clauses.appendOJHeld(prob.ojHeldQuals, itemSpans)
	s.clauses.placeHeldClauses(sjis, itemSpans)
	s.clauses.appendDelayed(prob.delayedQuals, items, itemSpans)
	// M0146-0022: one clause per equivalence class at an inner join, only
	// where no special join can null-extend a class member. M0146-0128: a
	// SEMI join null-extends nothing (PG's distribute_qual_to_rels makes its
	// qual an ordinary class member), so a problem whose special joins are
	// all SEMI reduces too. M0146-0200: nor does an ANTI join — its RHS is
	// never visible above it and, with its qual kept out of the classes, is
	// never a class member.
	s.clauses.ecReduce = onlySemiOrAntiJoins(sjis)
	s.orClauseSelDivisor = prob.orClauseSelDivisor
	// M0146-0127: a clause derived through a semijoin's qual reads the RHS's
	// columns, which exist only where the RHS is a whole join input.
	for _, ri := range s.clauses.all {
		if rhs, derived := prob.semiRHSOperand[ri.clause]; derived {
			if r, ok := relidsOfExpr(rhs, itemSpans); ok && r != 0 {
				ri.onlyBesideRel = r
				if li, rid, ok := ecEqualityIdents(ri.clause); ok {
					if s.clauses.besidePairs == nil {
						s.clauses.besidePairs = map[[2]columnIdent]*restrictInfo{}
					}
					s.clauses.besidePairs[orderedPair(li, rid)] = ri
				}
				for _, sj := range sjis {
					if sj.Jointype == parser.JoinSemi && sj.SynRighthand == r {
						ri.semiLeft = sj.MinLefthand
					}
				}
				s.semiDerivedRHS |= r
			}
		}
	}
	// C-07: `root->query_pathkeys`, published beside the clause list because
	// `hasUsefulPathkeys` reads both.
	s.queryPathkeys, s.queryPathkeysCut = prob.queryPathkeys, prob.queryPathkeysCut
	if lo == 0 && hi == len(prob.bindings) {
		s.queryPathkeys = s.pathkeyUsefulnessFor(RelSet(1)<<uint(s.nrels) - 1).dropRedundant(s.queryPathkeys)
	} else {
		s.partOfQuery = true
	}
	s.groupPathkeys, s.distinctPathkeys = prob.groupPathkeys, prob.distinctPathkeys
	// M0146-0005b: set_cte_pathlist's converted pathkeys on the CTE-scan
	// leaves, now that the clause list and query pathkeys it reads exist.
	s.target = prob.target
	s.addCTEScanPathkeys()
	s.neededCols, s.neededColsKnown = prob.neededCols, prob.neededColsKnown
	s.outputCols, s.outputColsKnown = prob.outputCols, prob.outputColsKnown
	// Take2 P4-01 Slice 3: parent-aware narrowing is eligible only for the
	// problem covering its statement's whole prefix (a strict sub-joinlist
	// publishes to an enclosing problem whose quals this derivation cannot
	// see) with no pinned spine above it (outer or semi/anti — both read
	// the searched output from above) and no outer-scope reads (a
	// correlated statement's unnest group/probe keys read body-local
	// columns above the tree that no collector sees). Anything else keeps
	// the zero value on its rels, and the derivation declines there by
	// construction.
	s.outputEligible = lo == 0 && hi == len(prob.bindings) && !prob.spineAbove && !prob.pinAbove && !prob.corrAbove
	// M0146-0214: root->all_query_rels — the problem's final rel is the
	// query's topmost scan/join rel exactly when it spans the whole FROM list
	// with no pinned spine above it. Read by mergeClump / geqoSearch.
	if lo == 0 && hi == len(prob.bindings) && !prob.spineAbove && !prob.pinAbove && s.nrels > 0 {
		s.queryTopRelids = RelSet(1)<<uint(s.nrels) - 1
	}
	// take2 P4-01 rev 10 step 1: publish the set onto the base rels, AFTER the
	// assignment above. buildInitialRels ran eight lines earlier and could not
	// have seen it — that ordering is what made P4-01b's first version silently
	// dormant, so the stamp is deliberately here and not there.
	s.stampNeededColsOnRels()
	s.stampOutputColsOnRels()
	// C-19a / C-19b: `set_rel_consider_parallel` for every base rel, then
	// `create_plain_partial_paths` — in PG's order, the flag inside
	// set_rel_size and the partial seq scan in set_plain_rel_pathlist right
	// after the serial one and before create_index_paths (allpaths.c:768-790).
	// Both steps are AFTER stampNeededColsOnRels because the partial path's
	// Target is computed from NeededCols, like the serial scans' (P4-01).
	s.setBaseRelConsiderParallel(prob.cat)
	// M0146-0231: set_subquery_pathlist's further paths for derived and
	// inlined-CTE leaves, now that their rels' consider_parallel holds.
	s.addSubqueryLeafAltPaths()
	s.addBaseRelPartialPaths()
	// M0145-0004: `add_paths_to_append_rel`'s partial arm — hoist the
	// Parallel Append candidate a marked UNION ALL leaf's nested scope
	// already filed onto the leaf rel (jointreeappendrel.go). Inert on
	// the legacy arm, which never sets the mark.
	s.addAppendRelPartialPaths()
	s.setBaseRelsConsiderStartup()
	s.sizeForeignAppendRels(prob.cat)
	if hasForeign {
		if err := s.addForeignPaths(prob.cat); err != nil {
			return joinlistRel{}, err
		}
	}
	s.addBaseRelIndexPaths(prob.cat)
	// R121 Slice A(i): narrow the COST width triple on every base-rel scan
	// path, in ONE sweep after all of them exist.
	//
	// A sweep rather than five constructor edits, deliberately: it cannot miss
	// a producer (the prebuilt SeqScan above ran before the stamps and could
	// not narrow itself; partial/index/bitmap/parameterised producers each
	// build fresh Paths that set no triple), and it makes the all-or-none
	// PER REL rule hold by construction rather than by five agreeing call
	// sites. Placed before addBaseRelGatherPaths so Gather/GatherMerge inherit
	// an already-narrowed child (Slice A(ii)).
	//
	// No re-costing is needed: costSeqscan is width-independent, so the
	// already-costed prebuilt path's cost and setCheapest verdict do not move.
	s.narrowBaseRelCostWidths()
	// C-19d: `generate_useful_gather_paths` for every BASE rel, which
	// upstream runs at the end of `set_rel_pathlist` (allpaths.c) — after
	// every base path producer, before the rel's set_cheapest — and ONLY when
	// the statement has more than one base rel (`bms_membership(root->
	// all_baserels) != BMS_SINGLETON`), so that a single-relation statement's
	// parallelism is decided by the upper planner (partial aggregation)
	// instead. goopg gets that exclusion for free: a one-item joinlist returns
	// its rel directly (makeRelFromJoinlist) and never reaches this function,
	// which is what keeps TPC-H Q1's `Finalize Agg -> Gather -> Partial Agg`
	// (built by the post-pass) out of this slice's blast radius.
	//
	// It runs before the level-2 search reads `CheapestTotal` (DESIGN.md §5;
	// the GOOPG_GATHER_PATHS `off`/`top` arms were retired at M0147-0046).
	if s.nrels == 1 {
		s.applyScanJoinTarget(s.findRel(1))
	}
	s.addBaseRelGatherPaths()
	// GEQO: when the query has >= geqo_threshold base relations and geqo is
	// enabled, use the genetic query optimizer instead of the DP search.
	builder := newJoinRelBuilder(s, prob.cat)
	p, err := func() (*Path, error) {
		// take2 P2-02c: the per-STATEMENT geqo / geqo_threshold, not the
		// process globals. DefaultPlannerSettings seeds both from the globals,
		// so the GOOPG env defaults and the test hooks still steer a planner
		// that has no session.
		if prob.cp.geqo && len(items) >= prob.cp.geqoThreshold {
			s.builder = builder
			// take2 P3-10: the session's geqo_effort, not a literal 5.
			effort := prob.cp.geqoEffort
			if effort < 1 {
				effort = 5
			}
			p, err := geqoSearch(s, builder, effort)
			prob.joinRels += s.nrels - 1
			return p, err
		}
		if _, err := s.joinSearch(s.clauses, builder); err != nil {
			return nil, err
		}
		prob.joinRels += s.joinRelCount()
		return s.finalPath()
	}()
	if err != nil {
		return joinlistRel{}, err
	}
	// M0146-0227: an item that lies wholly inside a SEMI/ANTI join's syntactic
	// RHS — a join_collapse_limit sub-problem made of pulled sublink leaves, the
	// third NOT EXISTS of TPC-DS Q69 — is the same case as c11's synthetic leaf
	// below: the join never projects its RHS columns, so nothing above the root
	// reads that item's coordinates, even the ones its own inner quals read.
	semiAntiRHSItem := make([]bool, len(items))
	for i := range items {
		bit := RelSet(1) << uint(i)
		for _, sj := range sjis {
			if sj.dropsInner() &&
				sj.SynRighthand&bit != 0 {
				semiAntiRHSItem[i] = true
				break
			}
		}
	}
	fill := func(coord int) (SchemaColumn, bool) {
		for i := range items {
			sp := itemSpans[i]
			if coord < sp.lo || coord >= sp.hi {
				continue
			}
			leafSchema := scans[i].Output()
			pos := coord - sp.lo
			if pos < 0 || pos >= len(leafSchema) {
				return SchemaColumn{}, false
			}
			col := leafSchema[pos]
			if col.Name == "" {
				return SchemaColumn{}, false
			}
			// c11 (design doc §46.4 item 1): a SEMI/ANTI join never
			// projects its RHS columns above itself, so nothing outside
			// the search can ever reference a semiAnti synthetic leaf's
			// own coordinate range — it is always fillable, independent
			// of the statement's needed/output-column sets (which may
			// even be unknown here). Checked before neededColsKnown
			// because that gate exists for the OTHER leaf kinds, where
			// "unknown" must fail closed.
			if infos[i].isSemiAntiSyntheticLeaf || semiAntiRHSItem[i] {
				return col, true
			}
			if !prob.neededColsKnown {
				// Below a star a join of partitions leaves out the tableoid
				// (dropConstants).
				return col, col.Name == "tableoid" && prob.neededCols[neededBareStarOnlyKey] && !neededColumnNamedFor(prob.neededCols, "", "tableoid")
			}
			// M0146-0005bq-b: attributed to this leaf's alias, the same
			// rule the index-only producer used to prune it — another
			// alias of the same table reading the name by qualified
			// reference does not read THIS leaf's column.
			qual := ""
			if id, _, ok := scanLeafFor(scans[i]); ok && id != nil {
				qual = id.alias
				if qual == "" && id.table != nil {
					qual = id.table.Name
				}
			} else if so, _ := appendRelLeafNode(scans[i]); so != nil && setOpExpandsTableHierarchy(so) {
				qual = so.AppendRelName // childNeededColumns has the same name
			}
			if prob.outputColsKnown && prob.outputCols != nil {
				// Either set can hold a name for the sake of another relation,
				// so the column is read only if both have it.
				if !neededColumnNamedFor(prob.outputCols, qual, col.Name) {
					return col, true
				}
			}
			if neededColumnNamedFor(prob.neededCols, qual, col.Name) {
				return SchemaColumn{}, false
			}
			return col, true
		}
		return SchemaColumn{}, false
	}
	if s.cp.enablePartitionwiseAggregate {
		s.partitionOf(p.Rel) // of a single table; that of a join is known
	}
	node := createPlanAtSearchRootRange(p, base, width, fill)
	// M0146-0148: the sub-problem's ordered runner-up paths, rebuilt on
	// demand by the enclosing problem (baseRelInfo.subproblemAlts).
	alts := func() []Node { return subproblemAltTrees(p, node, base, width, fill) }
	var partition func(s *searchCtx, rel *RelOptInfo, i int) *relPartition
	if len(items) > 1 && p.Rel != nil && p.Rel.part != nil {
		partition = p.Rel.part.asItem(s, p.Rel, func(m *Path) Node { return buildSubproblemAltTree(m, base, width, fill) })
	}
	return joinlistRel{
		// The hole-filler licenses a PADDED boundary slot for exactly the
		// coordinates a narrowed leaf legitimately dropped. Take2 P4-01
		// Slice 3: besides the statement-unneeded columns (the Slice-2
		// holes), a below-only join key — read by the statement but by
		// nothing above this root — may be padded, so the license is the
		// above-tree set when it is known and the needed set otherwise.
		// Anything the filler does not license still panics, and the seam
		// falls the search back when the above-root residual references a
		// padded coordinate — the totality assertion stays loud for real
		// producer bugs (M0134-0187, DESIGN §21).
		node: node,
		// The searched tree enters the enclosing problem as a leaf at the first
		// coordinate it publishes. Nothing else of the sub-problem crosses:
		// `info` is deliberately table-less so that every producer that assumes
		// a base relation declines it, and its cardinality is re-derived from
		// the built node by `initialRelRows` — the pathlist-and-rows collapse
		// this boundary performs (file header; ledgered).
		binding: rangeBinding{offset: base},
		info:    baseRelInfo{bindingIdx: -1, sourceIdx: -1, subproblemAlts: alts, subproblemBaseRows: baseRows, subproblemBaseVars: baseVars},
		partition: partition,
		lo:      lo,
		hi:      hi,
		// R21 slice 1: the chosen path's parent rel — the search's own
		// RelOptInfo, which used to end here.
		rel: p.Rel,
	}, nil
}

// onlySemiJoins reports whether every special join is a SEMI join — none can
// null-extend an equivalence-class member (M0146-0128).
// onlySemiOrAntiJoins reports whether every special join is SEMI or ANTI —
// none of them null-extends a relation visible above it (M0146-0200).
func onlySemiOrAntiJoins(sjis []*SpecialJoinInfo) bool {
	for _, sj := range sjis {
		if !sj.dropsInner() {
			return false
		}
	}
	return true
}

// antiRighthands is the union of the ANTI joins' syntactic right-hand sides.
func antiRighthands(sjis []*SpecialJoinInfo) RelSet {
	var r RelSet
	for _, sj := range sjis {
		if sj.dropsInner() && sj.Jointype == parser.JoinAnti {
			r |= sj.SynRighthand
		}
	}
	return r
}

// nullableSides are the sides that the outer joins fill up with NULLs.
func nullableSides(sjis []*SpecialJoinInfo) (sides []RelSet) {
	for _, sj := range sjis {
		if sj == nil {
			continue
		}
		if sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinFull || sj.NullsInner {
			sides = append(sides, sj.SynRighthand)
		}
		if sj.Jointype == parser.JoinFull {
			sides = append(sides, sj.SynLefthand)
		}
	}
	return sides
}

func onlySemiJoins(sjis []*SpecialJoinInfo) bool {
	for _, sj := range sjis {
		if sj == nil || sj.Jointype != parser.JoinSemi {
			return false
		}
	}
	return true
}

// maxSubproblemAlts bounds how many ordered runner-up trees a sub-problem
// hands up. PG keeps every path add_path kept; each rebuild here is a full
// tree lowering, so the count is capped.
const maxSubproblemAlts = 4

// subproblemAltTrees rebuilds the ordered runner-up paths of a searched
// sub-problem's rel as boundary trees, for the enclosing problem to offer
// beside the winner (M0146-0148). make_rel_from_joinlist (allpaths.c) returns
// the sub-problem's RelOptInfo, so the enclosing join search sees every path
// it kept — TPC-DS Q72 SF1 builds its d3 and promotion nested loops on the
// 8-rel sub-problem's sorted Gather Merge, which feeds the GroupAggregate with
// no Sort, while goopg handed up only the cheaper Gather.
//
// Only unparameterised paths with pathkeys are rebuilt (an unordered runner-up
// is dominated by the winner). Each is built with the winner's base, width and
// hole-filler and kept only when it publishes the winner's exact row, so the
// enclosing problem's coordinates hold for it; a rebuild that declines (a
// boundary panic) is dropped, as searchedBoundaryRebuild drops one.
func subproblemAltTrees(p *Path, winner Node, base, width int, fill func(int) (SchemaColumn, bool)) []Node {
	if p == nil || p.Rel == nil || winner == nil {
		return nil
	}
	var out []Node
	for _, q := range p.Rel.Pathlist {
		if q == nil || q == p || q.RequiredOuter != 0 || len(q.Pathkeys) == 0 {
			continue
		}
		n := buildSubproblemAltTree(q, base, width, fill)
		if n == nil || !outputSchemaEqual(n.Output(), winner.Output()) {
			continue
		}
		out = append(out, n)
		if len(out) >= maxSubproblemAlts {
			break
		}
	}
	return out
}

// buildSubproblemAltTree lowers one runner-up path at the sub-problem's
// boundary, declining (nil) where the lowering panics.
func buildSubproblemAltTree(q *Path, base, width int, fill func(int) (SchemaColumn, bool)) (r Node) {
	defer func() {
		if rec := recover(); rec != nil {
			if dpTraceEnabled() {
				fmt.Fprintf(os.Stderr, "DPPATH subproblem-alt declined: %v\n", rec)
			}
			r = nil
		}
	}()
	r = createPlanAtSearchRootRange(q, base, width, fill)
	if r != nil && q.Rel != nil {
		applyECOrientation(r, q.Rel.ecWant)
	}
	return r
}

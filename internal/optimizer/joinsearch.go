package optimizer

// M0127-P5.1 — the join search's level lists, its relset map, and
// buildInitialRels: the substrate `joinSearchOneLevel` (P5.3) enumerates over.
//
// PG oracle: `standard_join_search` (allpaths.c:3457) owns
// `root->join_rel_level[]`, a level-indexed array of Lists where entry `lev`
// holds every RelOptInfo whose relid set has exactly `lev` base rels
// (:3475-3496); `build_join_rel` (relnode.c:696) resolves a relset to its
// RelOptInfo through `root->join_rel_hash` / `join_rel_list`, creating the rel
// on a miss. This file reproduces both halves — the level lists and the lookup
// beside them — plus PG's level-1 population (`set_base_rel_pathlists`,
// allpaths.c:191) at goopg's fidelity level. Design: leftdeep-joins 03 §1-§2.
//
// NOTHING here was called from `planSelect` when this file landed — the
// wiring arrived at P5.9-b (joinsearchseam.go) and the search has been ON by
// default since P5.9 (`GOOPG_PGSHAPED_DP`, 08 §2), so everything here moves
// plans. The file's original validation vehicle was `joinsearch_test.go`.
//
// What it DOES settle is the leaf-whitelist gap. `tryBushyDP` abandons the
// entire search when any FROM item is not a `*SeqScan` / `*IndexScan`
// (bushy.go's leaf whitelist) — a single subquery, CTE or VALUES item
// disables join reordering for the whole statement (ledger rows M0125-0034 /
// -0036, and M0125-0037 stage (ii)). `buildInitialRels` admits every FROM item
// instead: each becomes one initial rel whose single path carries the leaf the
// pre-search pipeline already produced.

import (
	"fmt"
	"math/bits"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// maxSearchRels is the relset width. `RelSet` is a uint16 (path.go:29), so the
// search can address 16 base relations — above the level the collapse limits
// admit (03 §7), and above the old DP's own 12-table bail-out (bushy.go:99).
//
// This constant is that bail-out's REPLACEMENT, not its executioner: it is a
// representation limit on the new search, while `bushy.go:99` is a runtime
// guard on the old subset-bitmask DP, whose enumeration is 3ⁿ over splits of
// subsets (3¹⁶ ≈ 43 M) rather than this search's clause-connected pair
// enumeration. Deleting the old guard while the old DP is still the production
// path would hand it 13-16-relation queries it cannot finish, so the deletion
// happens WITH that DP in P6.3 — which is what 03 §7 says ("deleted with the
// bushy DP"), and which the P5.8 TODO line stated more loosely. M0127-P5.8.
// take2 P3-09: 32, following RelSet's width rather than restating it. The
// ceiling was 16 because RelSet was uint16, and the comment above calls it
// "a representation limit on the new search" — so widening the
// representation IS the change. The old bushy DP's separate 3^n runtime
// guard, which that comment warned must not be raised alongside this one, no
// longer exists: bushy.go was deleted with that DP at M0127-P6.3.
const maxSearchRels = 32

// The PG-shaped search is unconditional. It was gated by GOOPG_PGSHAPED_DP
// (flipped on by M0127-P5.9 on 2026-08-06, then kept as a kill-switch whose
// `=0` meant "no join-order search at all" once M0127-P6.3 deleted the bushy
// enumerator). M0145-0008 retired the knob with the legacy pipeline: `=0` was a
// planner nothing ships, and arm scripts defaulting to it measured that
// planner by accident.

// SetPGShapedJoinSearch — the cross-package test pin for the other enumerator
// arm — went away with the old DP at M0127-P6.3 (08 §4), as its doc always
// said it would. The planner-internal `useLegacyEnumerator` (legacyarm_test.go)
// remains and now pins the kill-switch arm: no search, syntactic order, rule
// rewrites.

// searchCtx is the join search's working state — the subset of PG's
// PlannerInfo the search itself reads. One per join problem.
type searchCtx struct {
	// exprKeys memoises exprIdentityKey by expression node for the whole
	// search; every rel's pathkeyUsefulness shares it (M0122-0012 slice 42).
	// The search is single-goroutine and the clause and pathkey expressions
	// it keys are not mutated in place during it.
	exprKeys map[Expr]cachedKey
	// ecIdx is the search's equivalence-class index for pathkeyUsefulness
	// (classIndex): built once per clause list and shared by every rel and
	// every GEQO tour, like exprKeys (M0122-0012 slice 78).
	ecIdx *classIndex
	// narrowColsMemo / attrNeededMemo memoise joinrelNarrowedWidths' pure
	// inputs for the whole search: a member rel's kept columns, and the
	// above-tree NAME set per relids. GEQO rebuilds every joinrel on each of
	// its ~500 tours (TPC-DS Q64), and PG reads attr_needed computed once per
	// base rel (build_joinrel_tlist, relnode.c) rather than re-deriving it per
	// joinrel. attrNeededMemo is valid for attrMemoList at attrMemoLen
	// clauses only (M0122-0012 C16a).
	narrowColsMemo map[*RelOptInfo]narrowColsEntry
	attrNeededMemo map[RelSet]attrNeededEntry
	attrMemoList   *restrictInfoList
	attrMemoLen    int
	// innerUniqueMemo memoises innerRelProvenUnique for the search, like
	// PG's innerrel_is_unique caching its verdicts in unique_for_rels /
	// non_unique_for_rels (analyzejoins.c): GEQO re-asks the same pairs on
	// every tour (M0122-0012 C16b).
	innerUniqueMemo map[innerUniqueKey][]innerUniqueEntry
	// usefulMemo memoises pathkeyUsefulnessFor per joinrel relids: its
	// fields read only the relids, the clause list and the query's
	// ordering/grouping/distinct pathkeys, and GEQO rebuilds the same joinrel
	// on every tour (M0122-0012 C16c). usefulMemoOwner records the inputs it
	// was filled for; any change resets it.
	usefulMemo      map[RelSet]*pathkeyUsefulness
	usefulMemoOwner usefulMemoOwner
	// geqoEvalSeq / geqoProbe: the M0146-0214 GEQO trace (geqo.go) — the
	// search's evaluation counter, and whether this evaluation context's join
	// rels are traced. Trace-only; zero unless GOOPG_GEQO_TRACE is set.
	geqoEvalSeq int
	geqoProbe   bool
	// orClauseSelDivisor: see joinlistProblem.orClauseSelDivisor.
	orClauseSelDivisor map[Expr]float64
	// semiDerivedRHS is the union of the SEMI join RHS relations (item
	// coordinates) that M0146-0127's derived equalities read; a
	// parameterised inner that needs one of them may sit only under an
	// outer path that kept its columns (paramOuterKeepsRHS).
	semiDerivedRHS RelSet
	// holders has the relations that each PlaceHolder is computed from, ph_eval_at
	// without outer joins.
	holders []RelSet

	// joinrels is PG's `root->join_rel_level`: `joinrels[lev]` holds every
	// RelOptInfo whose relset has exactly `lev` base rels. Index 0 is unused
	// (PG's array is 1-based) and `joinrels[1]` is the initial rels, in FROM
	// order. Level order is significant: phase 1 pairs `joinrels[lev-1]` with
	// `joinrels[1]`, phase 2 pairs `joinrels[k]` with `joinrels[lev-k]`, and
	// phase 2's mirror-image rule (joinrels.c:174-177) indexes INTO the level
	// list, so entries must never be reordered once appended.
	joinrels [][]*RelOptInfo

	// relMap is the relset -> rel lookup that sits beside the level lists —
	// PG's `join_rel_hash` (relnode.c). Base rels are registered here too, so
	// a singleton relset resolves through the same door as a composite one.
	// This is what makes `makeJoinRel` (P5.3) a find-or-create rather than an
	// unconditional allocation: the same joinrel is reached from every pair
	// of subsets that spans it, and every such pair must add its paths to ONE
	// rel or add_path cannot prune across them.
	relMap map[RelSet]*RelOptInfo

	// nrels is the number of base relations in this join problem; the search
	// runs levels 2..nrels and the final rel is the sole entry at nrels.
	nrels int

	// cp is the cost currency every path in this search is priced in (04 §1).
	cp costParams

	// tupleFraction is PG's `root->tuple_fraction` (pathnodes.h:341): how much
	// of the result will actually be fetched, in upstream's overloaded
	// encoding — 0 for all rows, (0,1) for a fraction, >= 1 for an absolute
	// count. `preprocessLimit` (tuplefraction.go) derives it from the `*Limit`
	// above the join and `buildInitialRels` records it here.
	//
	// It is on the CONTEXT rather than on each rel because it is a property of
	// the query, not of a relation: every rel the search creates copies it into
	// its own `ConsiderStartup`, exactly as `build_simple_rel` /
	// `build_join_rel` do (relnode.c:211/707), and `finalPath` reads it once at
	// the root. Zero is the "fetch everything" default, which is the regime
	// every search ran in before M0127-P5.7-b.
	tupleFraction float64

	// rootCheapestTotal makes finalPath (and GEQO's root) hand up the final
	// rel's CheapestTotal instead of the fractional pick: an aggregate stage
	// above consumes every row, and PG applies the fraction only at
	// final_rel (M0146-0150; resolveContext.rootCheapestTotal).
	rootCheapestTotal bool

	// relInfos is the per-initial-rel estimate `buildInitialRels` was handed,
	// kept because the parameterised index paths of P5.4b-ii-a need each base
	// rel's `catalog.Table` and cannot be built until the clause list exists
	// (pathparamindex.go). Index i corresponds to `joinrels[1][i]`, which is
	// FROM order — the same correspondence `buildInitialRels` established when
	// it derived relid `1<<i` from position i.
	relInfos []baseRelInfo
	// sizedMembers has the members that sizeForeignAppendRels made.
	sizedMembers map[*RelOptInfo]*sizedAppend

	// clauses is the join-clause bookkeeping the enumerator gates on — PG's
	// per-rel `joininfo` lists, flattened (joinrestrict.go:91). nil is legal
	// and means "no join qual anywhere", which phase 1's clauseless branch
	// handles; every predicate on it is nil-safe. Set by `joinSearch`.
	clauses *restrictInfoList
	// conjuncts are what clauses is made of, for what comes before that.
	conjuncts []Expr

	// builder is the sizing-and-costing collaborator `makeJoinRel` calls —
	// P5.6's calcJoinrelSize and P5.4's add_paths_to_joinrel
	// (joinsearchlevel.go:36). Set by `joinSearch`, which refuses a nil one.
	builder joinRelBuilder

	// trace is the enumeration-provenance record (M0127-P5.9-l-ii,
	// joinsearchtrace.go) — nil unless `GOOPG_PGSHAPED_DP_TRACE=1`, and read
	// only through its own nil-safe methods. It answers the one question the
	// chosen plan cannot: whether a pairing PG chose was ever OFFERED here.
	trace *searchTrace

	// tracePhase is which `join_search_one_level` pass is currently
	// enumerating, so `makeJoinRel` can record a pair's provenance without
	// being handed a phase argument it would otherwise ignore. Meaningless
	// while `trace` is nil.
	tracePhase int

	// joinInfoList is root->join_info_list: every SpecialJoinInfo built during
	// jointree deconstruction, in bottom-up order. Consumed by join_is_legal
	// (joinIsLegal), joinOrderRestricted, and hasJoinRestriction. nil means
	// "no special joins" — a simple inner-join-only FROM clause — which is
	// the fast path equivalent of an empty list. M0128-P1.2.
	joinInfoList []*SpecialJoinInfo
	nullsInner   []*SpecialJoinInfo // those with NullsInner
	// joinRelsBefore is the number of join relations of the other searches of the
	// query so far.
	joinRelsBefore int
	// memberJoins counts the joins of members (build_child_join_rel), which are in
	// join_rel_list too.
	memberJoins *int
	// itemRank orders the initial rels, by relid (searchOrder); nil if they are in order.
	itemRank []int
	// fdwDerived has the side written first of the equivalence-class clauses
	// that foreign relations have used (FdwRelContext.derive).
	fdwDerived map[*restrictInfo]RelSet

	// problemItems is the FROM-item run this problem searches, in order:
	// item i owns relid 1<<i. Stamped by searchOneProblem beside the
	// clause list; read by the C-08 param_source_rels derivation, which
	// must remap statement-global SJI hands into this problem's frame
	// (an item is NOT always statement leaf lo+i — see the remap rule).
	// Nil in hand-built test contexts → the derivation yields 0 (legacy).
	problemItems []joinlistRel

	// itemSpans is the same item-coordinate binding window list
	// `buildRestrictInfos` resolved `prob.conjuncts` against: itemSpans[i]
	// is item i's `[lo,hi)` span of statement binding coordinates, which is
	// the input `relidsOfExpr` needs to attribute an expression's ColumnRefs
	// to item bits. Stamped beside `problemItems` in `searchOneProblem`; nil
	// in hand-built contexts, where consumers decline (nil-spans
	// `relidsOfExpr` answers not-ok). Read by `usefulPathkeysForRelation`
	// (gatherpaths.go) for `relation_can_be_sorted_early`'s computable-from-
	// reltarget test — M0146-0027.
	itemSpans []leafSpan

	// queryPathkeys is `PlannerInfo.query_pathkeys` (C-07/P3-06,
	// querypathkeys.go): the ordering the STATEMENT wants from this level,
	// derived once by `standard_qp_callback` before the first rel exists and
	// carried here for the same reason `tupleFraction` is — it is a property
	// of the query, not of a relation. Read by `hasUsefulPathkeys`. Empty
	// means "no special ordering requested", which is upstream's NIL.
	queryPathkeys []PathKey
	// partOfQuery says that the search is for some of the FROM clause's relations
	// only: a joinlist inside another one.
	partOfQuery bool
	// outsideKeys are the sides of equalities with relations outside the search.
	outsideKeys []outsideKey
	// queryPathkeysCut says that the statement wants more than this. What a wrapper
	// sorts has to be all of it.
	queryPathkeysCut bool
	target           targetCost // joinlistProblem.target
	// foreignPathkeys says that queryPathkeys are in the columns of the scans of
	// members (joinForeignMembers), and memberClauses are the originals of the
	// clauses that forMembers has copied.
	foreignPathkeys bool
	memberClauses   []*restrictInfo
	// groupPathkeys / distinctPathkeys are `root->group_pathkeys` and
	// `distinct_pathkeys` (M0146-0223), read by truncate_useless_pathkeys'
	// grouping and distinct arms (pathkeys_useful.go).
	groupPathkeys    []PathKey
	distinctPathkeys []PathKey

	// neededCols / neededColsKnown are PG's `reltarget` + `attr_needed` for
	// this statement, by COLUMN NAME — see pathindexonlyneed.go for the
	// direction of the approximation. `neededColsKnown == false` means
	// "assume every column is needed", which is what the pre-index-only
	// planner assumed unconditionally. Consumed by `addIndexOnlyPaths`.
	neededCols      map[string]bool
	neededColsKnown bool
	neededWithout   func(implied map[string]bool) map[string]bool

	// volatileScans caches scanIsVolatile.
	volatileScans map[*RelOptInfo]bool
	// lateralKeys caches lateralLeafKeys.
	lateralKeys map[*RelOptInfo][]*ColumnRef

	// outputCols / outputColsKnown are the statement's ABOVE-TREE
	// needed-column set (outputColumnNames), the union needed above the
	// scan/join tree. Take2 P4-01 Slice 3: per-joinrel keep-sets derive
	// from it. outputEligible folds the positional gates (statement-top
	// problem, no pinned spine above, no outer-scope reads): only an
	// eligible problem stamps the set onto its rels, so the derivation
	// declines everywhere else by construction.
	outputCols      map[string]bool
	outputColsKnown bool
	outputEligible  bool
	// queryTopRelids is root->all_query_rels when this problem's final rel
	// is the query's topmost scan/join rel, else 0. PG gathers partial paths
	// on every joinrel EXCEPT that one inside the join search (merge_clump,
	// standard_join_search) and gathers it later, in
	// apply_scanjoin_target_to_paths.
	queryTopRelids RelSet

	// parallelModeOK is `root->glob->parallelModeOK` for this search
	// (considerparallel.go); cat is the catalog the qual-safety walk resolves
	// user routines through. Both are set by `setBaseRelConsiderParallel`,
	// the C-19a protocol step; a search that skips the step (every direct
	// test caller) keeps the zero values — no rel considers parallel, no
	// partial path exists — which is the pre-C-19 regime exactly.
	parallelModeOK bool
	cat            catalog.Catalog
}

// newSearchCtx allocates the level lists for an nrels-relation join problem.
// joinInfoList is the statement's SpecialJoinInfo list (nil if none — a simple
// inner-join FROM clause).
func newSearchCtx(nrels int, cp costParams, joinInfoList []*SpecialJoinInfo) (*searchCtx, error) {
	if nrels < 1 {
		return nil, fmt.Errorf("join search: need at least one base relation, got %d", nrels)
	}
	if nrels > maxSearchRels {
		return nil, fmt.Errorf("join search: %d base relations exceeds the %d-relation relset width", nrels, maxSearchRels)
	}
	s := &searchCtx{
		joinrels:     make([][]*RelOptInfo, nrels+1),
		memberJoins:  new(int),
		relMap:       make(map[RelSet]*RelOptInfo),
		nrels:        nrels,
		cp:           cp,
		joinInfoList: joinInfoList,
	}
	for _, sj := range joinInfoList {
		if sj != nil && sj.NullsInner {
			s.nullsInner = append(s.nullsInner, sj)
		}
	}
	return s, nil
}

// joinRelCount is the length of join_rel_list.
func (s *searchCtx) joinRelCount() int {
	n := 0
	if s.memberJoins != nil {
		n = *s.memberJoins
	}
	for lev := 2; lev < len(s.joinrels); lev++ {
		n += len(s.joinrels[lev])
	}
	return n
}

// levelRels returns the rels at the given level, or nil when the level is out
// of range or still empty. The slice is the live list, not a copy: phase 2
// reads it by index (the mirror-image `first_rel` rule).
func (s *searchCtx) levelRels(lev int) []*RelOptInfo {
	if lev < 1 || lev >= len(s.joinrels) {
		return nil
	}
	return s.joinrels[lev]
}

// findRel resolves a relset to its RelOptInfo, or nil. PG's `find_join_rel`
// (relnode.c), which `build_join_rel` calls before allocating.
func (s *searchCtx) findRel(relids RelSet) *RelOptInfo {
	return s.relMap[relids]
}

// relLevel is the level a relset belongs to: its member count. PG's
// `bms_num_members(relids)`.
func relLevel(relids RelSet) int { return bits.OnesCount32(uint32(relids)) }

// addRel files a rel into its level list and the relset map. The level is
// derived from the relset, never passed in, so the two indexes cannot disagree
// about where a rel lives — the failure mode that would let phase 2 pair a rel
// with itself.
//
// A duplicate relset is a caller bug, not a recoverable condition: every
// creation site must go through findRel first (`makeJoinRel`'s find-or-create,
// P5.3), because two RelOptInfos over the same relset would split the pathlist
// add_path is supposed to prune within.
func (s *searchCtx) addRel(rel *RelOptInfo) error {
	if rel == nil {
		return fmt.Errorf("join search: nil rel")
	}
	if rel.Relids == 0 {
		return fmt.Errorf("join search: rel with an empty relset")
	}
	lev := relLevel(rel.Relids)
	if lev >= len(s.joinrels) {
		return fmt.Errorf("join search: rel at level %d exceeds the %d-relation problem", lev, s.nrels)
	}
	if prev := s.relMap[rel.Relids]; prev != nil {
		return fmt.Errorf("join search: relset %#08x already registered", uint32(rel.Relids))
	}
	s.relMap[rel.Relids] = rel
	s.joinrels[lev] = append(s.joinrels[lev], rel)
	return nil
}

// finalRel returns the top-level rel — the sole entry at level nrels — or nil
// when the search has not reached it. PG's `standard_join_search` asserts the
// final level holds exactly one rel (allpaths.c:3508-3512); goopg reports the
// violation to its caller instead of asserting, because P5.3's fallback on a
// failed search is the syntactic shape rather than an error (03 §4.2).
func (s *searchCtx) finalRel() (*RelOptInfo, error) {
	top := s.levelRels(s.nrels)
	switch len(top) {
	case 1:
		return top[0], nil
	case 0:
		return nil, fmt.Errorf("join search: no rel at the final level %d", s.nrels)
	default:
		return nil, fmt.Errorf("join search: %d rels at the final level %d, expected exactly 1", len(top), s.nrels)
	}
}

// finalPath is the path the search CHOSE: `standard_planner`'s
// `best_path = get_cheapest_fractional_path(final_rel, root->tuple_fraction)`
// (planner.c:437), and the one value a caller may hand
// `createPlanAtSearchRoot`.
//
// It exists as a method rather than leaving the caller to read
// `finalRel().CheapestTotal` because those two are not the same path under a
// LIMIT, and the difference is the whole of M0127-P5.7-b: with a fraction in
// play the cheapest way to produce ALL the rows is not the cheapest way to
// produce the first ten. Reading CheapestTotal directly would silently discard
// the fraction, so the search publishes the answer instead of the ingredients.
//
// With no LIMIT (`tupleFraction == 0`) this returns `CheapestTotal` exactly,
// which is what every caller would have got before.
//
// M0145-0019a: the fraction is only allowed to SELECT among paths that already
// deliver `queryPathkeys` — see fractionalCandidatePathkeys for why, and for
// the upstream rule this reproduces.
func (s *searchCtx) finalPath() (*Path, error) {
	rel, err := s.finalRel()
	if err != nil {
		return nil, err
	}
	p := s.rootPathOf(rel)
	if p == nil {
		// setCheapest leaves every slot nil only for an empty pathlist, which
		// joinSearch already rejects per level; reaching here means the final
		// rel was assembled outside that path.
		return nil, fmt.Errorf("join search: final rel %#08x has no cheapest path", uint32(rel.Relids))
	}
	return p, nil
}

// rootPathOf is the path the search root hands up from its final rel — the
// one choice finalPath and GEQO's root share. With an aggregate stage above
// (rootCheapestTotal) it is CheapestTotal: PG applies the tuple fraction only
// at final_rel, above grouping, and create_grouping_paths reads the scan/join
// rel's cheapest_total_path (TPC-DS Q70: the LIMIT fraction had elected an
// ordered nested loop over the cheaper Hash Semi Join, M0146-0150).
// Otherwise it is the fractional pick getCheapestFractionalPathOrdered makes.
func (s *searchCtx) rootPathOf(rel *RelOptInfo) *Path {
	if s.rootCheapestTotal && rel.CheapestTotal != nil {
		return rel.CheapestTotal
	}
	return getCheapestFractionalPathOrdered(rel, s.tupleFraction, s.queryPathkeys)
}

// buildInitialRels populates level 1: one RelOptInfo per FROM item, each with
// its cardinality and one costed path. `bindings`, `scans` and `relInfos` are
// the three parallel per-FROM-item slices the existing pipeline already
// assembles for the bushy DP (bushy.go:184-196), so P5.3's entry point hands
// over exactly what `tryBushyDP` collects.
//
// Every FROM item becomes an initial rel — this is where the leaf-whitelist
// gap closes. A subquery / CTE / VALUES / function-scan leaf is not a reason to
// abandon the search; it is a relation whose one path is a `PathPrebuilt` over
// the already-planned subtree, with rows and cost read off that subtree's own
// estimate, which is 03 §2's `set_subquery_pathlist` analogue at our fidelity
// level.
//
// The path is `PathPrebuilt` for base-table leaves too, and that is deliberate
// rather than a shortcut: goopg's leaf is not a bare relation but a scan node
// the pre-search pipeline has already chosen an access method for and already
// attached this relation's local quals to. Carrying the node whole is what lets
// P5.5's createPlan re-emit an `*IndexScan` leaf as an index scan instead of
// silently demoting it to a seq scan. Its COST, however, is re-derived here in
// the search's own currency (04 §1) rather than inherited, because the two
// cost models must not be mixed inside one comparison.
//
// The parameterised index paths NLI needs (03 §2's base-table row, §5.2) are
// NOT added here, and their absence is not the deferral it once was: they
// depend on the clause list, which is built after the initial rels, so they are
// a separate step — `addParameterizedIndexPaths` (pathparamindex.go), run
// between this and `joinSearch`. That mirrors PG, where `set_base_rel_pathlists`
// (allpaths.c:191) likewise runs only once `deconstruct_jointree` has produced
// the `joininfo` lists `create_index_paths` reads. Real UNPARAMETERISED
// per-index path generation is still P5.4's and still ledgered as deferred.
// `tupleFraction` is the query's `root->tuple_fraction` (see searchCtx), and it
// is a PARAMETER rather than something set afterwards because PG fixes it in
// `subquery_planner` before any rel exists: `build_simple_rel` reads it while
// constructing the rel (relnode.c:211), and a flag that arrived after the first
// `addPath` would have let one dominance decision be taken in the wrong regime.
// Pass 0 for "fetch all rows", which is every caller that has no LIMIT.
func buildInitialRels(bindings []rangeBinding, scans []Node, relInfos []baseRelInfo, cp costParams, tupleFraction float64, joinInfoList []*SpecialJoinInfo) (*searchCtx, error) {
	if len(bindings) == 0 {
		return nil, fmt.Errorf("join search: empty FROM list")
	}
	if len(scans) != len(bindings) || len(relInfos) != len(bindings) {
		return nil, fmt.Errorf("join search: %d bindings but %d scans and %d rel infos",
			len(bindings), len(scans), len(relInfos))
	}
	s, err := newSearchCtx(len(bindings), cp, joinInfoList)
	if err != nil {
		return nil, err
	}
	s.relInfos = relInfos
	s.tupleFraction = tupleFraction
	// The relid → relation-name map has to be taken HERE, from the same
	// `bindings` slice whose position i defines relid `1<<i` below: taking it
	// anywhere else would be a second derivation of the correspondence the
	// whole trace is read through (M0127-P5.9-l-ii). nil unless the gate is on.
	s.trace = newSearchTrace(bindings)
	for i := range bindings {
		leaf := scans[i]
		if leaf == nil {
			return nil, fmt.Errorf("join search: FROM item %d has no leaf node", i)
		}
		rows := initialRelRows(leaf, relInfos[i])
		relInfos[i].filteredRows = int64(rows) // examine_variable reads vardata->rel->rows
		width := nodeTupleWidth(leaf)
		rel := newRelOptInfo(RelSet(1)<<uint(i), rows, width)
		// The column count the hash geometry is solved for, from the same
		// schema the executor will call len() on (M0127-P5.7-a).
		rel.NCols = len(leaf.Output())
		// AvgVarBytes: sum the per-column AvgWidth from ANALYZE stats
		// across every column of this relation. Zero when the relation
		// has never been ANALYZEd or is all-fixed-width — both are
		// correct for hash sizing (M0128-P3.1).
		ri := relInfos[i]
		st := ri.statistics()
		if st != nil && st.Stats != nil && len(st.Stats.Columns) > 0 {
			var sum float64
			for _, cs := range st.Stats.Columns {
				sum += cs.AvgWidth
			}
			rel.AvgVarBytes = sum
			// The same widths unsummed, for the build-side narrowing
			// (see RelOptInfo.ColVarBytes).
			rel.ColVarBytes = tableColVarBytes(st)
			rel.Width = columnsWidth(leaf.Output(), rel.ColVarBytes)
		}
		// `rel->consider_startup = (root->tuple_fraction > 0)`
		// (relnode.c:211): a fast start is worth keeping paths for exactly when
		// something will ask for a fraction (M0127-P5.7-b).
		rel.ConsiderStartup = s.tupleFraction > 0
		// The leaf is recorded on the rel as well as inside the PathPrebuilt
		// below, because two different consumers need it two different ways:
		// createPlan's PathPrebuilt arm returns the node it wrapped, while the
		// index-scan arm (M0127-P5.5-c) rebuilds a DIFFERENT node and needs the
		// original leaf's identity — alias, schema, local-qual wrappers — to
		// copy forward (createplanindex.go).
		rel.baseLeaf = leaf
		if relInfos[i].subproblemAlts != nil {
			rel.altLeaves = relInfos[i].subproblemAlts()
		}
		// …and WHERE it sat, which is the half of 03 §10's map the leaf node
		// itself cannot supply: a `*SeqScan` knows its own schema but not the
		// offset at which that schema was spliced into the pre-search
		// concatenation the search's clauses are written in. Recorded here
		// because this is the only place both facts are in scope at once
		// (M0127-P5.5-e-i; see RelOptInfo.baseOffset).
		rel.baseOffset = bindings[i].offset
		if err := s.addRel(rel); err != nil {
			return nil, err
		}
		p := newPrebuiltPath(rel, leaf)
		if c, ok := costKeptCTEScanLeaf(cp, ri, leaf); ok {
			// M0146-0005az: a reference to a CTE that stays a CTE is
			// cost_ctescan, not a sub-plan: its body is an initPlan.
			p.Cost = c
		} else if c, ok := appendRelSeqScanCost(cp, leaf, rel); ok {
			// M0148-0001c3a10 slice 9: a partitioned / inherited table's
			// appendrel is cost_append over its members' seq scans, not the
			// sub-plan floor below (which charged a cpu_tuple_cost per row at
			// every UNION ALL link and every member's tableoid wrapper).
			// A restricted one has the paths of its members (addAppendRelChildPaths).
			p.Cost = c
		} else if ri.appendrel && len(bindings) == 1 {
			// An Append, not a SubqueryScan over one. In a join it still has the
			// price of the scan.
			pc := upperInputPathCost(leaf)
			p.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
			p.DisabledNodes = prebuiltLeafDisabledNodes(cp, leaf)
		} else if c, ok := costFunctionScanLeaf(cp, ri, leaf); ok {
			// M0149-0001h1a80: a function scan is cost_functionscan, not a
			// sub-plan.
			p.Cost = c
		} else if ri.subproblemAlts != nil || ri.trivialTarget {
			p.Cost = costSubproblemLeaf(leaf)
		} else if isSubplanLeaf(leaf) {
			// M0144-0011b-1: a leaf that wraps a finished SUB-PLAN is not a
			// relation and must not be priced as a scan of one — see
			// costSubplanLeaf.
			p.Cost = costSubplanLeaf(cp, leaf, rows)
			if only, _, _ := onlyMember(leaf); only != nil {
				// An Append over one child costs what the child does.
				p.Cost = costSubproblemLeaf(leaf)
			}
		} else {
			// The scan-cost currency of 04 §1, on `cost_seqscan`'s OWN inputs:
			// `baserel->pages` and `baserel->tuples`, not the post-restriction
			// row count. See baseSeqScanCostInputs.
			scanPages, scanTuples, scanQualOps := baseSeqScanCostInputs(ri, leaf, rows, width)
			p.Cost = costSeqscan(cp, scanPages, scanTuples, scanQualOps)
			// The sibling of generateScanPaths' B-17d count: the prebuilt leaf
			// IS the relation's scan, so `enable_seqscan` / `enable_indexscan`
			// / `enable_bitmapscan` count onto it by the scan it carries
			// (costsize.c:295, 560, 1023). It was never counted, so a disabled
			// method still won on cost (M0145-0029 follow-up).
			p.DisabledNodes = prebuiltLeafDisabledNodes(cp, leaf)
		}
		if so, _ := appendRelLeafNode(leaf); so != nil {
			p.DisabledNodes, p.disabledBelow = prebuiltLeafDisabledNodes(cp, leaf), true
		}
		if ri.lateral != 0 {
			// PG's subquery scan path with required_outer = lateral_relids.
			p.RequiredOuter, p.ParallelSafe = ri.lateral, false
		}
		addPath(rel, p, "joinsearch.prebuilt")
		setCheapest(rel)
	}
	return s, nil
}

// appendRelSeqScanCost is set_append_rel_pathlist's Append over the members'
// seq scans for an UNRESTRICTED partitioned or inherited table's appendrel
// leaf (setOpExpandsTableHierarchy) whose members are plain seq scans:
// cost_append (costsize.c) — the first member's startup, Σ of each member's
// cost_seqscan on its own estimate_rel_size pages and tuples
// (memberSeqScanSize), plus cpu_tuple_cost *
// APPEND_CPU_COST_MULTIPLIER per output row. The leaf was otherwise priced as
// ONE synthetic seq scan over row-derived pages (baseSeqScanCostInputs'
// fallback) — regress aggregates' p_t1 Append at 148.00 where PG's is 75.50 —
// and the HashAggregate over it lost to ordered child index paths
// (M0148-0001c3a10 slice 9). createPlanNode stamps this cost on the SetOp,
// which is what EXPLAIN prints and what the upper stages read
// (upperInputPathCost). Declines (ok=false) for anything else.
func appendRelSeqScanCost(cp costParams, leaf Node, rel *RelOptInfo) (Cost, bool) {
	if rel == nil {
		return Cost{}, false
	}
	so, parentFilter := appendRelLeafNode(leaf)
	if parentFilter != nil || so == nil || so.Op != parser.SetOpUnion || !so.All || len(so.MergeKeys) > 0 || !setOpExpandsTableHierarchy(so) {
		return Cost{}, false
	}
	members := unionAllMembers(so)
	if len(members) == 0 {
		return Cost{}, false
	}
	var c Cost
	for i, m := range members {
		scan, ok := leafBaseScan(memberScanRoot(m)).(*SeqScan)
		if !ok || scan.Table == nil || memberLocalFilter(m) != nil {
			return Cost{}, false
		}
		pages, tuples := memberSeqScanSize(m, scan.Table, i == 0 && scan.Table.PartitionParentOID == 0)
		mc := costSeqscan(cp, pages, tuples, 0)
		if i == 0 {
			c.Startup = mc.Startup
		}
		c.Total += mc.Total
		scan.setPlanCost(PlanCost{StartupCost: mc.Startup, TotalCost: mc.Total, PlanRows: tuples, PlanWidth: TupleWidth(scan.Output()),
			Disabled: !cp.enableSeqScan})
	}
	// The Append's rows are the members' rows summed — the rel's own size
	// (set_append_rel_size).
	c.Total += cp.cpuTupleCost * appendCPUCostMultiplier * rel.Rows
	return c, true
}

// hasInheritors says that tbl is no partitioned table and has children.
func (s *searchCtx) hasInheritors(tbl *catalog.Table) bool {
	im := inMemoryCat(s.cat)
	return im != nil && tbl != nil && len(tbl.PartitionKey) == 0 && len(im.InheritanceChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid))) > 0
}

// memberSeqScanSize is estimate_rel_size (plancat.c,
// table_block_relation_estimate_size) for an appendrel member's table: the
// live size when the table is ANALYZEd (liveRelSize), otherwise its current
// block count through the 10-page heuristic for a never-vacuumed relation —
// PG prices an empty regress partition at 10 pages and their tuple density.
// parent marks the table whose children the others are.
func memberSeqScanSize(member Node, tbl *catalog.Table, parent bool) (int64, float64) {
	if p, t, ok := liveRelSize(tbl); ok {
		return p, t
	}
	tuples := float64(childScanRows(member, tbl))
	if tbl == nil || tbl.Virtual || catalog.RelationBlocksFunc == nil {
		return baseRelPages(tbl, tuples), tuples
	}
	blocks, known := catalog.RelationBlocksFunc(tbl)
	if !known {
		return baseRelPages(tbl, tuples), tuples
	}
	in := relSizeInputs{
		curpages:    blocks,
		hasSubclass: parent || len(tbl.PartitionKey) > 0,
		fillfactor:  tbl.Fillfactor,
		dataWidth:   tableDataWidth(tbl),
	}
	if tbl.Stats != nil {
		in.relpages, in.reltuples, in.analyzed = int64(tbl.Stats.Pages), tbl.Stats.RowCount, tbl.Stats.Analyzed
	}
	pages, t := estimateRelSize(in)
	if t < 1 && !parent {
		t = tuples
	}
	return pages, t
}

// baseSeqScanCostInputs resolves `cost_seqscan`'s three inputs for a base
// relation's prebuilt leaf path, and is the single place the serial scan and
// its partial twin (`addBaseRelPartialPaths`) agree on them.
//
// PG charges the two halves of a parallel plan on TWO DIFFERENT row counts,
// and that difference is the entire reason a selective scan has a Gather
// crossover (costsize.c:295 `cost_seqscan` vs :447 `cost_gather`):
//
//	cost_seqscan   (cpu_tuple_cost + qual cost) x baserel->tuples — every
//	               tuple SCANNED, and that is the term `get_parallel_divisor`
//	               divides — over seq_page_cost x baserel->pages.
//	cost_gather    parallel_tuple_cost x baserel->rows — only the survivors
//	               CROSSING the worker boundary.
//
// goopg used to substitute the post-restriction row count into BOTH (and a
// page count derived from that same number), which collapses the difference to
// `gather - serial = parallel_setup_cost + (parallel_tuple_cost -
// per_tuple_cpu x (1 - 1/d)) x rows`: strictly positive at every row count and
// every selectivity, so no crossover existed at all and a plain filtered
// SELECT lost the Gather that vanilla PG 18.3 keeps. Ledger
// `c19-baserel-scan-priced-on-output-rows`; pinned both ways in
// gatherpaths_crossover_test.go.
//
// The qual cost comes back with the tuples it is charged on: the local filter's
// conjuncts are evaluated on every scanned tuple, which is exactly what pays
// for the rows the scan then does NOT emit. Charging it was double-counting
// only while the tuple count was already post-restriction.
//
// PG's inputs need a real relation to read them from, so the legacy pricing is
// kept for every leaf class that is not a plain heap scan of a catalog table:
// an index leaf is the rule-based planner's own choice standing in for the
// relation and must not be repriced as a full sequential scan, and a subquery
// or CTE leaf has no `baserel->tuples` to speak of.
func baseSeqScanCostInputs(ri baseRelInfo, leaf Node, fallbackRows float64, fallbackWidth int) (pages int64, tuples float64, numQualOps float64) {
	if _, ok := leafBaseScan(leaf).(*SeqScan); !ok || ri.table == nil || ri.baseRows < 1 {
		return estScanPages(fallbackRows, fallbackWidth), fallbackRows, 0
	}
	tuples = float64(ri.baseRows)
	if ri.localFilter != nil {
		// M0146-0005ba: cost_qual_eval's operator currency, not a
		// conjunct count (qualEvalOps).
		_, numQualOps = conjunctsEvalOps(splitConjuncts(ri.localFilter, nil))
	}
	return baseRelPages(ri.table, tuples), tuples, numQualOps
}

// initialRelRows is the initial rel's cardinality: post-local-filter for a base
// table (today's `baseRelInfo.filteredRows`, kept per 03 §2), and the subtree's
// own estimate for every other leaf class. Floored at 1 — the bushy DP's
// "no zero-row singletons" invariant (cardinality.go:311), which matters more
// here because a 0-row initial rel would make every join above it free.
func initialRelRows(leaf Node, info baseRelInfo) float64 {
	rows := info.filteredRows
	switch leafBaseScan(leaf).(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan:
		// Base-table leaf: `filteredRows` is the authority.
	default:
		// Subquery / CTE / VALUES / function scan / set-op / an
		// already-built join subtree: `filteredRows` was derived from a
		// synthetic catalog.Table and means nothing, so read the subtree.
		rows = EstimateRows(leaf)
		if n, ok := restrictedAppendRows(leaf); ok {
			rows = n
		}
		// A searched join tree (a join_collapse_limit sub-problem, or a
		// subquery whose plan is the search's tree under row-preserving
		// wrappers) carries the RelOptInfo the search sized. PG's enclosing
		// search reads that joinrel's own `rows` — make_rel_from_joinlist
		// returns the RelOptInfo itself, and set_subquery_size_estimates
		// reads the subquery's final rel — so do the same instead of
		// re-estimating the built tree bottom-up, which drifts from the
		// rel's size (TPC-DS Q72 SF1: 1623 against 5, M0146-0141).
		if sr := searchedJoinInputRelOf(leaf); sr != nil && sr.Rows >= 1 {
			return sr.Rows
		}
		// A CTE leaf keeps its own (possibly collapsed) estimate, as PG's
		// `set_cte_size_estimates` does: the only adjustment is the
		// `clamp_row_est` floor at 1 below
		// (postgres/src/backend/optimizer/path/costsize.c:5356-5363).
		//
		// goopg used to substitute the CTE body's UNFILTERED row count when
		// the estimate collapsed to <=1 (M0129-S1). PG has no such arm.
		// M0145-0024 showed that on the current tree it fired on TPC-DS Q74
		// alone, and there it made goopg diverge from the plan PG 18.3
		// itself elects (the collapsed Nested Loop shape). M0145-0012
		// retired it for plan parity (owner decision 2026-09-24): Q74 runs
		// 2.27 s -> 29.61 s on goopg, still faster than PG's 53.49 s on the
		// same plan. The upstream route to a better estimate is
		// `examine_simple_variable`'s CTE arm (selfuncs.c), not a
		// substitution here.
	}
	if rows < 1 {
		return 1
	}
	return float64(rows)
}

// restrictedAppendRows is set_append_rel_size: the condition on an appendrel is
// estimated for each member, with the statistics of its table.
func restrictedAppendRows(leaf Node) (int64, bool) {
	so, f := appendRelLeafNode(leaf)
	if so == nil || f == nil || f.Predicate == nil || so.Op != parser.SetOpUnion || !so.All {
		return 0, false
	}
	var rows int64
	for _, m := range restrictMembers(unionAllMembers(so), f, so.Output()) {
		rows += max(EstimateRows(m), 1)
	}
	return rows, rows > 0
}

// leafBaseScan peels the `*Filter` wrappers off a search leaf and returns what
// is underneath — the same peel `scanLeafFor` (createplanindex.go) does, and
// for the same reason: a base-relation leaf whose local quals have been pushed
// into it is a `*Filter` over a scan, not a scan (M0127-P5.9-b attaches them
// before the search rather than after it, joinsearchseam.go).
//
// It matters HERE because the wrapper decides which cardinality is believed. A
// filter-wrapped base table reaching `initialRelRows`' default arm would be
// re-estimated by `EstimateRows` — a second selectivity computation over the
// same predicate `estimateBaseRelInfo` already applied to produce
// `filteredRows`, and a different one, which is the sibling-divergence shape
// this planner keeps paying for.
func leafBaseScan(n Node) Node {
	for {
		switch x := n.(type) {
		case *Filter:
			if x.Child == nil {
				return n
			}
			n = x.Child
			continue
		case *SubqueryScan:
			// M0146-0005w: labelling wrapper — strip to the subplan's
			// own top so the set-op leaf readers (setOpLeafDistinctFor)
			// see the same node they saw unwrapped.
			if x.Child == nil {
				return n
			}
			n = x.Child
			continue
		case *Materialize:
			// M0146-0010: transparent wrapper — same strip rule.
			if x.Child == nil {
				return n
			}
			n = x.Child
			continue
		}
		return n
	}
}

// isSubplanLeaf reports whether a join-search leaf wraps a finished SUB-PLAN
// rather than an access path to a base relation: a set-op, CTE, subquery,
// VALUES, function scan, or an already-built join/aggregate subtree.
//
// The four node kinds it excludes are the base-table accesses. `*SeqScan` is
// the ordinary case `baseSeqScanCostInputs` was written for; `*IndexScan`,
// `*IndexOnlyScan` and `*BitmapHeapScan` are the rule-based planner's own
// choice standing in for the relation. Those three are deliberately LEFT on
// today's pricing by M0144-0011b-1 even though it is also wrong for them
// (they are charged a fabricated sequential scan): repricing them is a
// different question with a different PG function (`cost_index`), and folding
// it into the same commit would make any category movement unattributable.
// Ledger row `m0144-0011b-1-index-leaf-still-priced-as-seqscan`.
func isSubplanLeaf(leaf Node) bool {
	if leaf == nil {
		return false
	}
	switch leafBaseScan(leaf).(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan, *TidScan:
		return false
	case *ForeignScan:
		// Before planning it is a relation, whose paths the wrapper adds;
		// afterwards it is priced like a finished plan.
		scan, _ := foreignLeafOf(leaf)
		return scan == nil
	default:
		return true
	}
}

// costKeptCTEScanLeaf is cost_ctescan (costsize.c) for a leaf over a CTE
// reference that stays a CTE (not inlined): the referenced query is an
// initPlan charged to the plan root, so the scan pays only for reading the
// tuplestore — cpu_tuple_cost per stored tuple for the tuplestore plus
// cpu_tuple_cost and the restriction quals per tuple scanned. The row count is
// the CTE's whole output, the tuples the scan reads, not the rows its filter
// keeps: TPC-DS Q47's filtered `v1` reads 3850 rows (PG 144.38), where the
// sub-plan shape charged its 2 surviving rows. The qual term is
// cost_qual_eval's (qualEvalOps), the currency every scan leaf uses.
func costKeptCTEScanLeaf(cp costParams, ri baseRelInfo, leaf Node) (Cost, bool) {
	cs := leafBaseScan(leaf)
	switch x := cs.(type) {
	case *CTEScan:
		if x.Inlined() {
			return Cost{}, false
		}
	case *MaterializedCTEScan:
	default:
		return Cost{}, false
	}
	tuples := float64(EstimateRows(cs))
	if tuples < 0 {
		tuples = 0
	}
	var quals float64
	if ri.localFilter != nil {
		_, quals = conjunctsEvalOps(splitConjuncts(ri.localFilter, nil))
	}
	perTuple := 2*cp.cpuTupleCost + cp.cpuOperatorCost*quals
	return Cost{Startup: 0, Total: perTuple * tuples}, true
}

// costSubplanLeaf is `cost_subqueryscan`'s shape for a sub-plan leaf entering
// the join search (M0144-0011b-1).
//
// PG never re-derives a sub-plan's work from a page count. It starts from the
// subpath and adds overhead:
//
//	/* postgres/src/backend/optimizer/path/costsize.c:1491-1493 */
//	path->path.startup_cost = path->subpath->startup_cost;
//	path->path.total_cost = path->subpath->total_cost;
//
// then charges `cpu_tuple_cost` per row for selection and projection
// (costsize.c:1516-1525). `cost_ctescan` and `cost_functionscan` have the same
// shape. Before this function, goopg priced such a leaf with `costSeqscan`
// over a page count INVENTED from the row count, so the whole subtree was
// free: TPC-DS SF0.25 Q8 entered its `HashSetOp Intersect` — a subtree
// estimated at 7360.42 — into the search at 8.35, and the hash join above it
// printed a total of 11.28, 650x cheaper than its own child.
//
// The qual term PG adds alongside `cpu_tuple_cost` is deliberately NOT added
// here. PG is pricing a scan node over a bare RTE with a `baserestrictinfo`
// list still to be applied; goopg's leaf is a FINISHED tree whose local filter
// is already inside the node being priced, so charging it again would
// double-count.
//
// SCOPE, STATED PLAINLY: `legacyDisplayCostOf` prefers the leaf's carried
// `PlanCost` and falls back to `DeriveLegacyDisplayCost`, whose own header
// bars planning against it. For a leaf class that carries a real cost the base
// here IS real. For `SetOp` and the other classes with no `PlanCost` field the
// base is that function's pass-through arm — children's own (largely real)
// costs plus a per-tuple charge, which is `cost_subqueryscan`'s shape again,
// but which does NOT model the set-op's own hashing work. It is therefore a
// FLOOR, not PG's number, and the full-fidelity answer is a real upper-rel
// path per sub-plan class. Ledger row
// `m0144-0011b-1-subplan-leaf-base-is-legacy-estimate`; design doc
// docs/design/0100-0149/m0144-0011b-1-subplan-leaf-cost.md §4.
//
// Pricing the subtree at a floor is strictly better than pricing it at ZERO,
// which is what the seq-scan fabrication amounted to.
func costSubplanLeaf(cp costParams, leaf Node, rows float64) Cost {
	chargeDerivedLeafLevel(leaf)
	if c, ok := filteredSubqueryScanCost(cp, leaf); ok {
		return c
	}
	sub := subplanLeafSubpathCost(leaf)
	if rows < 0 {
		rows = 0
	}
	return Cost{
		Startup: sub.StartupCost,
		Total:   sub.TotalCost + cp.cpuTupleCost*rows,
	}
}

// filteredSubqueryScanCost is cost_subqueryscan for a subquery with conditions of
// its own: they and cpu_tuple_cost are charged for every row of the subpath.
func filteredSubqueryScanCost(cp costParams, n Node) (Cost, bool) {
	f, ok := n.(*Filter)
	if !ok {
		return Cost{}, false
	}
	switch c := f.Child.(type) {
	case *SubqueryScan:
	case *CTEScan:
		if !c.Inlined() {
			return Cost{}, false
		}
	default:
		return Cost{}, false
	}
	sub, rows := subplanLeafSubpathCost(f.Child), float64(EstimateRows(f.Child))
	startup, perTuple := qualEvalOps(f.Predicate)
	init := InitPlanChargeOf(f)
	out := Cost{Startup: sub.StartupCost + startup*cp.cpuOperatorCost + init}
	out.Total = sub.TotalCost + startup*cp.cpuOperatorCost + init + (cp.cpuTupleCost+perTuple*cp.cpuOperatorCost)*rows
	return out, true
}

// costSubproblemLeaf is the cost of a searched sub-problem: make_rel_from_joinlist
// hands its joinrel to the enclosing search as it is, with no scan above it.
func costSubproblemLeaf(leaf Node) Cost {
	chargeDerivedLeafLevel(leaf)
	sub := subplanLeafSubpathCost(leaf)
	return Cost{Startup: sub.StartupCost, Total: sub.TotalCost}
}

// subplanLeafSubpathCost is the subpath cost cost_subqueryscan starts from
// (M0146-0224). A derived leaf arrives as SubqueryScan → Project → body, and
// the legacy display cost charges cpu_tuple_cost per row at both wrappers —
// on top of the one costSubplanLeaf adds as cost_subqueryscan's own. PG
// charges neither:
//
//   - the SubqueryScan IS the scan cost_subqueryscan prices, so its subpath is
//     the node beneath it;
//   - a projection over a projection-capable path adds only its target
//     list's eval cost, with no cpu_tuple_cost (create_projection_path's
//     dummypp arm, pathnode.c), and goopg prices target-list evaluation at
//     zero everywhere.
//
// TPC-DS Q78's three grouped CTE legs entered the search at 0.03 per row above
// their aggregates where PG has 0.01, which tied PG's outer-join order with
// the written one. A wrapper is peeled only when it carries no path cost of
// its own; its initPlan charge stays.
func subplanLeafSubpathCost(leaf Node) PlanCost {
	n := leaf
	var initPlans float64
	peel := func(w, child Node) bool {
		if child == nil {
			return false
		}
		if c, ok := w.(PlanCostCarrier); ok {
			if _, set := c.PlanCostInfo(); set {
				return false
			}
		}
		initPlans += InitPlanChargeOf(w)
		n = child
		return true
	}
	if sq, ok := n.(*SubqueryScan); ok {
		peel(sq, sq.Child)
	}
	// M0146-0214: an inlined CTE reference is the subquery PG plans in its
	// place (inline_cte), priced by the same cost_subqueryscan; peel it like
	// the SubqueryScan above. A kept CTE is cost_ctescan's, not this.
	if cs, ok := n.(*CTEScan); ok && cs.Inlined() && cs.Child != nil {
		peel(cs, cs.Child)
	}
	if p, ok := n.(*Project); ok && projectionCapableNode(p.Child) {
		peel(p, p.Child)
	} else if ok && projectIsPositionalIdentity(p) {
		// M0149-0001h1a78a: a ProjectSet is not projection-capable, but a
		// Project that returns its columns unchanged is no projection at
		// all to PG — the subquery's target list is the ProjectSet's own
		// (`select generate_series(1, 10) x` under `where x > 3`).
		if ps, isPS := p.Child.(*ProjectSet); isPS && isSelectListProjectSet(ps) {
			peel(p, p.Child)
		}
	}
	sub := legacyDisplayCostOf(n)
	sub.StartupCost += initPlans
	sub.TotalCost += initPlans
	return sub
}

// projectionCapableNode is is_projection_capable_path (createplan.c) over
// the node kinds it names capable: scans, joins, aggregation, window
// aggregation, Gather and Result. The kinds PG lists as incapable (Sort,
// Material, Memoize, Limit, LockRows, SetOp, Unique, Append, RecursiveUnion,
// ProjectSet) and any goopg kind whose PG counterpart is ambiguous report
// false, so their projection keeps its cpu_tuple_cost.
func projectionCapableNode(n Node) bool {
	switch x := n.(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan, *TidScan, *ForeignScan, *Join, *NestedLoopIndexJoin,
		*Aggregate, *WindowAgg, *Gather, *GatherMerge, *Result:
		return true
	case *Filter:
		// M0146-0214: goopg's Filter is a qual PG keeps on the node beneath
		// it (a scan's or join's qpqual, an Agg's HAVING), so it projects
		// exactly when that node does.
		return projectionCapableNode(x.Child)
	}
	return false
}

// stampNeededColsOnRels copies the statement's needed-column set onto every rel
// the search has built so far. take2 P4-01 rev 10 step 1.
//
// The set is a statement property, so every rel gets the same map by reference
// rather than a copy — it is read-only from here on, and `createPlanNode`
// reaches it through `Path.Rel`.
func (s *searchCtx) stampNeededColsOnRels() {
	if s == nil {
		return
	}
	for _, level := range s.joinrels {
		for _, r := range level {
			if r == nil {
				continue
			}
			r.NeededCols, r.NeededColsKnown = s.neededCols, s.neededColsKnown
		}
	}
}

// stampOutputColsOnRels copies the statement's above-tree needed-column set
// onto every rel the search has built so far. Take2 P4-01 Slice 3: the union
// needed above the scan/join tree, from which per-joinrel keep-sets derive.
//
// Called only when s.outputEligible (the statement-top problem with no pinned
// spine above it and no outer-scope reads); every other problem leaves the
// zero value on its rels and the derivation declines there. Same by-reference
// sharing as the needed set.
func (s *searchCtx) stampOutputColsOnRels() {
	if s == nil || !s.outputEligible {
		return
	}
	for _, level := range s.joinrels {
		for _, r := range level {
			if r == nil {
				continue
			}
			r.OutputCols, r.OutputColsKnown = s.outputCols, s.outputColsKnown
		}
	}
}

// prebuiltLeafDisabledNodes is the scan-method toggle count for a prebuilt
// base leaf: the scan under its Filter wrappers decides which enable_* flag
// applies. Anything else (a sub-plan, a function scan, …) carries no scan
// toggle, as in PG.
func prebuiltLeafDisabledNodes(cp costParams, leaf Node) int {
	n := leaf
	for {
		f, ok := n.(*Filter)
		if !ok {
			break
		}
		n = f.Child
	}
	switch n.(type) {
	case *SeqScan:
		return disabledNodesFor(!cp.enableSeqScan)
	case *IndexScan, *IndexOnlyScan:
		return disabledNodesFor(!cp.enableIndexScan)
	case *BitmapHeapScan:
		return disabledNodesFor(!cp.enableBitmapScan)
	case *SetOp: // cost_append adds up those of the members
		disabled := 0
		for _, m := range unionAllMembers(n) {
			disabled += prebuiltLeafDisabledNodes(cp, memberScanRoot(m))
		}
		return disabled
	}
	return 0
}

// setBaseRelsConsiderStartup is set_base_rel_consider_startup (allpaths.c): the only
// relation on the inner side of a semi or anti join is read up to the first match
// for each outer row, so a parameterized path of it that starts cheaply is kept.
func (s *searchCtx) setBaseRelsConsiderStartup() {
	rels := s.levelRels(1)
	for _, sj := range s.joinInfoList {
		if sj == nil || sj.Jointype != parser.JoinSemi && sj.Jointype != parser.JoinAnti {
			continue
		}
		if r := sj.SynRighthand; r != 0 && r&(r-1) == 0 {
			if i := bits.TrailingZeros32(uint32(r)); i < len(rels) && rels[i] != nil {
				rels[i].ConsiderParamStartup = true
			}
		}
	}
}

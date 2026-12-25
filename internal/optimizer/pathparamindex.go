package optimizer

// M0127-P5.4b-ii-a — parameterised base index paths: the half of PG's level-1
// population the M0127-P5.1 ledger row deferred, and the thing without which
// nothing in the search can be parameterised at all.
//
// PG oracle: `create_index_paths` (indxpath.c:235) and its join half
// `consider_index_join_clauses` / `get_join_index_paths` (:446-:544);
// `get_baserel_parampathinfo` (relnode.c:1550) for the ParamPathInfo;
// `get_parameterized_baserel_size` (costsize.c:5379) for `ppi_rows`;
// `var_eq_non_const` (selfuncs.c) for the per-clause selectivity that sizing
// reduces to. Design: leftdeep-joins 03 §5.2 (the NLI inner), 03 §9 (the
// discipline these paths are the first citizens of).
//
// Why this is a slice of its own, ahead of the NLI arm it exists to feed
// (P5.4b-ii-b): the arm iterates `inner.CheapestParameterized`, and that list
// is empty for every rel in every query until something puts a `RequiredOuter`
// path into a pathlist. The discipline that governs such a path landed first
// (P5.4b-i, `pathparam.go`); this is the first path that exercises it, and the
// arm that consumes it is the last of the three. Each step is separately
// falsifiable, which a single combined change would not be.
//
// Live since M0127-P5.9 (2026-08-06): `addParameterizedIndexPaths` is reached
// from `searchOneProblem` via `addBaseRelIndexPaths` (pathindexordered.go:49)
// and `GOOPG_PGSHAPED_DP` defaults ON, so these paths DO compete for
// production plans. Validated by `pathparamindex_test.go`, no longer in
// isolation.

import (
	"math"
	"math/bits"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// paramIndexClause is one join clause that could drive an index probe of a base
// relation: an equality whose INNER operand is a bare column of that relation
// and whose OUTER operand is computable entirely outside it.
//
// `outerRels` is the parameterisation this clause would impose — PG's
// `clause_relids` minus the rel itself (indxpath.c:519), which for goopg's
// two-sided operand split is simply the other operand's relids.
type paramIndexClause struct {
	ri       *restrictInfo
	innerCol string // the base rel's column name; matched against Index.Columns
	// innerKey is the `*ColumnRef` `innerCol` was read off. Kept beside the
	// name because `buildIndexPathkeys` (P5.4c-ii-a) needs the very expression
	// the query's clauses carry — goopg's pathkeys are syntactic, so a
	// re-synthesised ColumnRef with a different `Index`/`SourceTableIdx` would
	// read as a different column under `exprEqual`.
	innerKey  Expr
	outerKey  Expr // the value the outer side supplies for the probe
	outerRels RelSet
}

// indexableJoinClausesFor selects, from the search's whole clause list, the
// clauses that could parameterise `relids`.
//
// The test has three parts, and each rejects a shape that would otherwise
// produce an index path the executor cannot build:
//
//   - the clause must be an equijoin (`isEquijoin`), because only an equality
//     has the two-sided operand split a probe key is read off;
//   - ONE operand's relids must be exactly `relids` — a single-rel operand of
//     this rel. `a.x = b.y + c.z` at rel {b} fails here: the operand containing
//     `b` also contains `c`, so no value of `b`'s column is being equated;
//   - that operand must be a bare `*ColumnRef` or an expression that is a key
//     of an index (exprkeyview.go).
//
// The outer operand needs no disjointness check of its own: `isEquijoin` is set
// only when the two operand relsets are disjoint (joinrestrict.go), so an
// operand equal to `relids` guarantees the other side is outside it.
//
// exprKeyOf finds the key of an index that an operand is; nil if there are no
// indexes on expressions.
func indexableJoinClausesFor(relids RelSet, clauses []*restrictInfo, exprKeyOf func(Expr) *exprKey) []paramIndexClause {
	var out []paramIndexClause
	for _, ri := range clauses {
		// M0146-0207: a SubPlan key is a hash clause only.
		if ri == nil || !ri.isEquijoin || ri.subplanKey {
			continue
		}
		var innerKey, outerKey Expr
		var outerRels RelSet
		switch {
		case ri.leftRelids == relids:
			innerKey, outerKey, outerRels = ri.leftKey, ri.rightKey, ri.rightRelids
		case ri.rightRelids == relids:
			innerKey, outerKey, outerRels = ri.rightKey, ri.leftKey, ri.leftRelids
		default:
			continue
		}
		if outerKey == nil || outerRels == 0 {
			continue
		}
		col, _, isCol := comparedColumn(innerKey)
		if !isCol && exprKeyOf != nil {
			if k := exprKeyOf(innerKey); k != nil && sameBtreeFamily(k.typ, exprType(innerKey)) && sameBtreeFamily(k.typ, exprType(outerKey)) {
				out = append(out, paramIndexClause{ri: ri, innerCol: k.name, innerKey: withoutRelabel(BelowComparedCast(innerKey)),
					outerKey: outerKey, outerRels: outerRels})
			}
			continue
		}
		if !isCol || col.Name == "" {
			continue
		}
		if !indexKeyTypeFits(col.Type, exprType(outerKey)) {
			continue
		}
		out = append(out, paramIndexClause{
			ri:        ri,
			innerCol:  col.Name,
			innerKey:  col,
			outerKey:  outerKey,
			outerRels: outerRels,
		})
	}
	return out
}

// consideredParameterizations is PG's `considered_relids` list, built by
// `consider_index_join_outer_rels` (indxpath.c:503-591): every candidate outer
// relset worth offering the index, which is each clause's own outer relids PLUS
// the union of that clause's relids with each set already considered.
//
// The unions are what make a COMPOSITE index reachable from a join. A
// two-column index whose columns are equated to two DIFFERENT outer rels — the
// composite-FK shape, `lineitem(l_partkey, l_suppkey)` probed from `part` and
// `supplier` — has no single clause that binds it, so a singleton-only list
// offers the index two half-bound key sets and
// `pickIndexCoveringLeadingPrefix` correctly declines both. Only the union
// {part, supplier} binds the whole key. This half was ledgered against
// P5.4b-ii-b, deliberately: until the NLI arm existed to consume a
// parameterised path, the extra sets would have been generated, priced, and
// never read. It lands with the arm.
//
// Three details of PG's loop are reproduced because each is load-bearing:
//
//   - The unions are generated against a SNAPSHOT of the list (PG's
//     `num_considered_relids`, :540), not against the growing list. Unions of
//     unions are already covered by pairing the newest clause with each
//     earlier singleton, and iterating the live list would compound
//     exponentially.
//   - A pair where one set contains the other is skipped (`bms_subset_compare
//     != BMS_DIFFERENT`, :552): the union is then just the larger set, already
//     present.
//   - The equivalence-class skip (:562, `eclassAlreadyUsed` below).
//   - The `10 * considered_clauses` valve (:571): PG stops COMBINING once the
//     list outgrows the number of clauses that produced it, but still offers
//     each clause's own set. goopg's ceiling of 16 relations makes the valve
//     nearly unreachable, but reproducing it keeps the path count bounded by
//     the same arithmetic PG's is.
//
// The order is PG's — for each clause, its unions with earlier sets first, then
// the clause's own set — so path generation stays deterministic.
//
// Representation note: PG's `considered_relids` entries INCLUDE the indexed rel
// itself (they are maximal `clause_relids` sets), while goopg's carry only the
// outer part. The two differ by the same constant rel in every entry, so subset
// and union comparisons agree; keeping the rel out is what lets the result be
// used directly as a `RequiredOuter`.
func consideredParameterizations(cands []paramIndexClause) []RelSet {
	var out []RelSet
	seen := make(map[RelSet]bool, len(cands))
	add := func(rels RelSet) {
		if rels == 0 || seen[rels] {
			return
		}
		seen[rels] = true
		out = append(out, rels)
	}
	for n, c := range cands {
		if seen[c.outerRels] {
			continue
		}
		snapshot := len(out)
		for pos := 0; pos < snapshot; pos++ {
			old := out[pos]
			if relsSubset(c.outerRels, old) || relsSubset(old, c.outerRels) {
				continue
			}
			if eclassAlreadyUsed(c.ri.ecID, old, cands) {
				continue
			}
			// `n+1` clauses have been considered by the time this one is
			// processed, mirroring PG's running `considered_clauses`.
			if len(out) >= 10*(n+1) {
				break
			}
			add(c.outerRels | old)
		}
		add(c.outerRels)
	}
	return out
}

// eclassAlreadyUsed is `eclass_already_used` (indxpath.c:600): would combining
// this clause with `oldRels` produce a usefully different parameterisation, or
// is some OTHER clause from the same equivalence class already usable at
// `oldRels`?
//
// The case it prevents: `a.x = c.x` and `b.x = c.x` are one equivalence class,
// so at a parameterisation of {a} the rel `c` is already probed on column `x`.
// Offering {a,b} as well would generate a second path with a strictly larger
// `RequiredOuter` and the same index key set — dominated, but only after being
// built and priced, and a needless extra parameterisation for every join level
// above to consider.
func eclassAlreadyUsed(ecID int, oldRels RelSet, cands []paramIndexClause) bool {
	if ecID == noEquivClass {
		return false
	}
	for _, c := range cands {
		if c.ri != nil && c.ri.ecID == ecID && relsSubset(c.outerRels, oldRels) {
			return true
		}
	}
	return false
}

// addParameterizedIndexPaths is `create_index_paths`' join half for every base
// relation in the search: for each candidate parameterisation, the clauses
// movable into the rel under it, the longest B-tree index they fully cover, and
// one path priced and sized for ONE execution with that parameter bound.
//
// It is a step of its own rather than part of `buildInitialRels` because of
// PG's own ordering: `set_base_rel_pathlists` (allpaths.c:191) runs after
// `deconstruct_jointree` has built the `joininfo` lists it reads, and goopg's
// clause list (P5.2) is likewise built after the initial rels. The protocol is
// therefore three steps — `buildInitialRels`, this, then `joinSearch` — and
// this one is optional in exactly the case where it has nothing to say: a
// caller with no catalog (every unit test of the enumerator) gets no index
// paths and an unchanged search.
//
// `setCheapest` is re-run on every rel that gained a path, because
// `joinSearch`'s invariant is that every initial rel already has its cheapest
// slots filled, and a new parameterised path changes `CheapestParameterized`
// even though it can never change `CheapestTotal` (03 §9 rule 1).
func (s *searchCtx) addParameterizedIndexPaths(cat catalog.Catalog) {
	if s == nil || cat == nil || s.clauses == nil || len(s.clauses.all) == 0 {
		return
	}
	totalPages := s.totalTablePages()
	for i, rel := range s.levelRels(1) {
		if i >= len(s.relInfos) {
			break
		}
		tbl := s.relInfos[i].table
		if tbl == nil {
			continue
		}
		// The CONSUMER's eligibility test, applied at the producer
		// (M0127-P5.5-c): a leaf `createPlan` cannot rebuild as an `*IndexScan`
		// must not have an index path costed over it either, or the DP prices a
		// plan the builder then refuses. One predicate, two callers, no drift
		// (rule #2; createplanindex.go).
		if _, _, ok := scanLeafFor(rel.baseLeaf); !ok {
			continue
		}
		// And the NLI arm's stricter half (M0127-P5.5-e-ii-b): the ONLY consumer
		// of a parameterised index path is `createNestLoopIndexJoinPlan`, whose
		// `NestedLoopIndexJoin.Inner` is typed `*IndexScan` and so cannot carry
		// the `*Filter` wrappers a leaf's local quals live in. Costing a path
		// here whose only consumer must refuse it would let the DP choose a plan
		// the builder cannot honour — so the producer applies the consumer's own
		// rule (rule #2).
		//
		// That rule used to be `scanLeafIsBare`: no wrappers at all. It is now
		// `absorbableLeafCond`, because the quals have somewhere to go —
		// `IndexScan.Cond`, PG's `Filter:` alongside `Index Cond:` on one node.
		// The bare rule declined every filtered relation, which is precisely the
		// shape PG parameterises in TPC-H (Q19's `lineitem` behind
		// `l_shipmode`/`l_shipinstruct`, Q3's behind `l_shipdate`), so goopg
		// could not reach those plans at any cost setting. A leaf whose wrappers
		// are NOT leaf-local is still declined — see `absorbableLeafCond` for
		// why that one is a coordinates question and not a shape question.
		//
		// Note the row estimate needs no adjustment for the absorbed quals:
		// `parameterizedBaserelRows` multiplies `rel.Rows`, which already
		// carries the leaf's baserestrict selectivity (see its comment), so the
		// local quals are priced exactly once whether they sit in a wrapper or
		// in `Cond`.
		if _, _, ok := absorbableLeafCond(rel.baseLeaf); !ok {
			continue
		}
		cands := indexableJoinClausesFor(rel.Relids, s.clauses.all, leafExprKeyOf(rel.baseLeaf))
		if len(cands) == 0 {
			continue
		}
		// `baserel->tuples` — the PRE-restriction count `cost_index` charges
		// over, and the count `get_variable_numdistinct` scales a fractional
		// distinct estimate by. Not `rel.Rows`, which is post-restriction.
		relTuples := float64(s.relInfos[i].baseRows)
		if relTuples < 1 {
			// Not always populated (no catalog estimate; every enumerator unit
			// test). Falling back to the rel's own row count keeps this a real
			// relation size instead of 1, which would make
			// `get_variable_numdistinct` scale a fractional distinct estimate
			// by nothing and hand `cost_index` a one-row table.
			relTuples = rel.Rows
		}
		if relTuples < 1 {
			relTuples = 1
		}
		relPages := baseRelPages(tbl, relTuples)
		added := false
		for _, req := range consideredParameterizations(cands) {
			if s.addOneParameterizedIndexPath(rel, tbl, cat, cands, req, relPages, relTuples, totalPages) {
				added = true
			}
		}
		if added {
			setCheapest(rel)
		}
	}
}

// addOneParameterizedIndexPath is `get_join_index_paths` (indxpath.c:93) for a
// single candidate parameterisation `req`: every candidate clause whose outer
// operand is computable within `req` is movable into the rel under it
// (`join_clause_is_movable_into`, relnode.c:1580), so they are collected
// together and offered to the index as one key set.
//
// Returns whether a path was added.
func (s *searchCtx) addOneParameterizedIndexPath(rel *RelOptInfo, tbl *catalog.Table, cat catalog.Catalog, cands []paramIndexClause, req RelSet, relPages int64, relTuples, totalPages float64) bool {
	innerToOuter := make(map[string]Expr, len(cands))
	// The inner-side operand of the same clauses, keyed the same way — the
	// column expressions `buildIndexPathkeys` names the index's key columns
	// with (P5.4c-ii-a).
	innerExprs := make(map[string]Expr, len(cands))
	var bound []paramIndexClause
	for _, c := range cands {
		if !relsSubset(c.outerRels, req) {
			continue
		}
		// First clause per column wins, so a rel equated to the same outer
		// column twice does not double-count its selectivity below.
		if _, dup := innerToOuter[c.innerCol]; dup {
			continue
		}
		innerToOuter[c.innerCol] = c.outerKey
		innerExprs[c.innerCol] = c.innerKey
		bound = append(bound, c)
	}
	if len(bound) == 0 {
		return false
	}
	// The SAME index-eligibility rule the NLI constructor applies
	// (`pickIndexCoveringLeadingPrefix`, nl_index_join.go): an index
	// qualifies when its LEADING column is bound, and the probe binds the
	// gapless prefix that is bound from there — PG's `amoptionalkey` rule
	// (indxpath.c:1029-1076). Sharing the function is what keeps path
	// generation from costing an index the constructor would decline — the
	// first half of 03 §5.2's binding contract; the second half (sharing
	// `tryBuildNLI`'s whole gauntlet) belongs to the arm that builds the
	// join, P5.4b-ii-b.
	//
	// Requiring TOTAL coverage here is what made goopg choose a Bitmap Heap
	// Scan for TPC-H Q8 where PG chooses `Index Scan using
	// lineitem_part_supp_fkidx`: with only `l_partkey` bound, this producer
	// declined and the bitmap producer — which never had the restriction —
	// was the only candidate left. It was never a costing difference. At
	// every parameterisation where both produced a path, the index path was
	// already cheaper and `addPath` already discarded the bitmap.
	//
	// M0146-0197: every eligible index gets its own path, as
	// `build_index_paths` builds one per index and `add_path` keeps the
	// cheapest (indxpath.c). goopg used to keep a single index — the one
	// binding the most columns, ties to the first by name — so two indexes
	// on the same column were never chosen between by cost: TPC-H's bloated
	// `order_customer_fkidx` (7.07 per probe) beat a compact twin (4.65) only
	// because its name sorted first.
	seenTbl, idxs := probeIndexes(cat, tbl, rel.baseLeaf, bound)
	idxs = slices.DeleteFunc(idxs, func(ix probeIndex) bool {
		_, ok := leadingPrefixProbeKeys(seenTbl, ix.seen, innerToOuter)
		return !ok
	})
	if len(idxs) == 0 {
		// No index starts a leading-prefix probe under this
		// parameterisation — the only remaining way an index can drive the
		// scan is a btree skip (M0146-0005v): a bound column PAST the first
		// unbound one, with the unbound leading columns enumerated at run
		// time. Same `bound` population, different eligibility rule.
		return s.addOneParameterizedSkipPath(rel, tbl, cat, innerToOuter, innerExprs, bound, req, relPages, relTuples, totalPages)
	}
	for _, idx := range idxs {
		s.addParamIndexPathFor(rel, seenTbl, cat, idx.seen, idx.of, bound, innerExprs, req, relPages, relTuples, totalPages)
	}
	// The leading-prefix paths existing do not preclude a skip path on a
	// DIFFERENT index — PG's `create_index_paths` offers every usable index
	// and lets add_path decide, so offer the skip candidate too.
	s.addOneParameterizedSkipPath(rel, tbl, cat, innerToOuter, innerExprs, bound, req, relPages, relTuples, totalPages)
	return true
}

// addParamIndexPathFor builds the parameterised leading-prefix probe path on
// one index idx — `build_index_paths` for a single IndexOptInfo — and offers it
// to add_path. tbl and idx are as probeIndexes shows them, of is the catalog's.
func (s *searchCtx) addParamIndexPathFor(rel *RelOptInfo, tbl *catalog.Table, cat catalog.Catalog, idx, of *catalog.Index, bound []paramIndexClause, innerExprs map[string]Expr, req RelSet, relPages int64, relTuples, totalPages float64) {
	// The probe binds a gapless leading prefix, which may be SHORTER than
	// `bound`: a clause on a column past the first unbound one is not an index
	// qual at all. Splitting the two selectivities is PG's own split — the
	// index quals drive `cost_index`'s page estimate (`indexSelectivity`),
	// while `ppi_rows` counts every movable clause because the ones that are
	// not index quals still filter (`get_parameterized_baserel_size`,
	// costsize.c:5379). Sharing one number would either over-charge the probe
	// or under-count the filter.
	clauses := indexPathClauses(idx, bound)
	nameExprKeys(clauses, idx, rel.baseLeaf)
	probed := boundPrefixClauses(bound, clauses)
	fullyBound := len(clauses) == len(idx.Columns)
	sel := parameterizedIndexSelectivity(tbl, idx, probed, relTuples, fullyBound)
	rows := clampRowEst(parameterizedBaserelRows(rel, idx, parameterizedIndexSelectivity(tbl, idx, bound, relTuples, fullyBound), fullyBound) *
		s.movableNonEquiJoinSelectivity(rel, req))
	// The index's own ordering (`build_index_pathkeys`, pathkeys.c:740) AND the
	// direction it was computed for, taken together so they cannot disagree
	// (M0127-P5.5-a, pathindexcarrier.go). PG passes the same `useful_pathkeys`
	// to the parameterised path that it passes to the plain one
	// (`build_index_paths`, indxpath.c:750-800), so this is not a special case
	// for parameterisation — it is simply the only index path goopg builds
	// today. Forward scan only: goopg's index scan has no backward mode to
	// select, and PG's own `pathkeys_possibly_useful` gate needs
	// `query_pathkeys`, which this seam does not have (03 §10). Both ledgered.
	keys, dir := indexPathOrdering(idx, innerExprs, false)
	// `cost_index(path, root, loop_count, false)` (costsize.c:520) with the
	// loop count `create_index_path` takes from `get_loop_count` — the SAME
	// scan model the unparameterised ordered path uses (pathindexordered.go),
	// not a second one.
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	// M0146-0005bq: build_index_paths' single `index_only_scan` flag
	// (indxpath.c) — when check_index_only finds the index covers every
	// column the statement reads from this rel, the ONE path PG builds for
	// the index is index-only, parameterised or not; the visibility map only
	// prices it (cost_index's allvisfrac). goopg built a plain probe here
	// and never the index-only one, so PG's `Index Only Scan` inner probes
	// (TPC-DS Q13/Q18/Q50/Q82/Q84/Q94) were unreachable. A leaf with local
	// quals keeps the plain probe: an index-only probe would need them as a
	// Filter over its covered schema (M0146-0019a).
	var ioCovered []catalog.Column
	indexOnly := false
	if s.neededColsKnown && !indexOnlyHardDisabled(cat) && scanLeafIsBare(rel.baseLeaf) && !hasExprKeyColumn(idx) {
		if needed := s.neededColumnsOfRel(rel, tbl); len(needed) > 0 {
			ioCovered, indexOnly = indexCoversColumns(cat, idx, needed)
		}
	}
	allVisFrac := 0.0
	if indexOnly {
		allVisFrac = relAllVisibleFraction(cat, tbl, relPages)
	}
	cost := costIndexScan(s.cp, indexScanInputs{
		indexOnly:       indexOnly,
		allVisFrac:      allVisFrac,
		relPages:        relPages,
		relTuples:       relTuples,
		indexPages:      indexPages,
		indexTuples:     indexTuples,
		treeHeight:      treeHeight,
		selectivity:     sel,
		// take2 P2-09: a unique index bound by equality on every key column
		// yields at most one tuple. `fullyBound` is exactly PG's "equality on
		// every key column" precondition — it is what parameterizedIndexSelectivity
		// already takes for the same reason.
		uniqueEqualityOnAllKeys: idx != nil && idx.Unique && fullyBound,
		correlation:             indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages: totalPages,
		loopCount:       s.loopCountForKeys(rel, req, paramOuterKeys(bound)),
		// R1 (plan-parity-fix-take2): qpquals are the clauses evaluated on
		// the HEAP tuple — PG's `cost_index` takes them as
		// `baserestrictinfo + ppi_clauses` minus the index quals
		// (costsize.c:806-820, `qpquals` built by `create_index_path`'s
		// caller). Two disjoint populations here:
		//   * every LOCAL conjunct (`rel.baseLeaf`'s Filter chain) — none
		//     of them is an index qual on this path, since the index quals
		//     come from the join clauses; `absorbableLeafCond` puts them in
		//     `IndexScan.Cond`, which is PG's `Filter:` line, not
		//     `Index Cond:`;
		//   * the movable JOIN clauses the probe does not bind as index
		//     quals — `bound` (all movable into `req`) minus `clauses` (the
		//     gapless leading prefix that becomes the index qual). A clause
		//     past the first gap still filters, on the heap.
		// The two are counted, never subtracted from one another: `clauses`
		// is drawn from `bound`, so `len(bound)-len(clauses) >= 0` and the
		// count can never go negative (a negative would CREDIT the index
		// path — the very asymmetry R1 removes).
		numQualOps:    paramIndexQualOpCount(rel.baseLeaf, len(bound), len(clauses)),
		numIndexQuals: float64(len(clauses)),
	})
	// take2 P4-01 Slice 1: the scan Target, computed from NeededCols at
	// path-creation time. Assert-only — never applied, never costed.
	tgt, tgtKnown := scanPathTarget(rel)
	path := &Path{
		Kind:     PathIndexScan,
		Rel:      rel,
		Rows:     rows,
		Cost:     cost,
		// create_index_path (pathnode.c:1078): `rel->consider_parallel`. C-19a.
		ParallelSafe: rel.ParallelSafeForPath(),
		// B-17d: `cost_index`'s own flag (costsize.c:560). The producer
		// always runs, parameterised or not.
		DisabledNodes: disabledNodesFor(!s.cp.enableIndexScan),
		Pathkeys: keys,
		// `IndexPath.indexinfo` / `indexscandir` (pathnodes.h:1845/1849): the
		// index this path's cost and rows were computed FOR, named so P5.5's
		// createPlan can re-emit exactly this probe rather than re-deriving one.
		IndexInfo:    of,
		IndexScanDir: dir,
		// `IndexPath.indexclauses` (pathnodes.h:1846), re-presented in
		// INDEX-COLUMN order by `indexPathClauses` (M0127-P5.5-b). `bound` is in
		// the search's candidate order and `IndexScan.Keys[i]` binds
		// `Index.Columns[i]` positionally, so the reordering is the difference
		// between the right answer and a probe that compares the wrong pair of
		// columns. Never empty here: `leadingPrefixProbeKeys` accepted `idx`
		// only because its leading column is bound.
		IndexClauses:  clauses,
		RequiredOuter: req,
		Target:        tgt,
		TargetKnown:   tgtKnown,
	}
	producer := "index.parameterised"
	if indexOnly {
		// The same width fields the unparameterised index-only path carries
		// (addOneIndexOnlyPath): the probe emits only the covered columns.
		path.IndexOnly = true
		path.IndexOnlyCovered = ioCovered
		path.NCols = len(ioCovered)
		path.AvgVarBytes = coveredAvgVarBytes(tbl, ioCovered)
		path.OutputWidth = indexOnlyOutputWidth(ioCovered)
		producer = "indexonly.parameterised"
	}
	addPath(rel, path, producer)
}

// maxSkipProbeRows bounds the per-execution output of a parameterized
// skip probe. PG files every usable skip path and lets cost decide;
// goopg's executor pays a much higher per-descent and per-heap-tuple
// cost than PG's, so a probe that returns hundreds of rows per rescan —
// each a heap fetch plus visibility check — is a bulk scan in disguise
// whose election risk the engine cannot afford: an underestimated outer
// turns directly into rescans of an expensive probe, and the same probe
// can be reached through any outer rel supplying the bound column, so a
// per-execution bound is the airtight one. Declining is fail-closed:
// the rel keeps its ordinary parameterized and restriction paths and
// the join search elects among them.
//
// Witness: TPC-DS Q72 at SF1 — a skip probe on
// inventory_pkey(inv_item_sk) estimated at 709 rows/execution was
// elected over PostgreSQL's d2-first prefix-probe order by an ~8%
// margin the join-cost model drifted on; the elected shape executed
// ~9.5k rescans of a ~1s/rescan probe and timed out. Every verified
// skip election (Q16/Q37/Q82/Q94 at both scales) estimates ≤ ~530 rows
// per probe; Q37/Q82 sit at ~200-270. Thin probes under large
// modelled outer estimates get a second bound below.
const maxSkipProbeRows = 600

// maxSkipProbeLifetimeRows bounds the modelled lifetime output of a
// parameterized skip probe: per-execution rows × get_loop_count (the
// outer baserel's row estimate — the same quantity cost_index
// amortizes over). It catches the other blowup signature: a THIN probe
// (few rows per rescan) under a huge modelled rescan count still
// models a lifetime of hundreds of millions of emitted tuples.
// Verified elections model under ~2e8; the Q72 {catalog_sales}-
// parameterized inventory probe modelled ~1.0e9.
const maxSkipProbeLifetimeRows = 5e8

// addOneParameterizedSkipPath is the skip-scan arm of
// addOneParameterizedIndexPath (M0146-0005v, PG18's `_bt_skiparray`
// mechanism — see nbtpreprocesskeys.c and `btcostestimate`'s num_sa_scans
// loop, selfuncs.c:7444-7577). A btree whose first BOUND column sits at
// position `skip` (1 or later) can still drive the scan: nbtree enumerates
// the distinct values of the unbound leading columns and performs a bounded
// descent per value. The bound run must be contiguous from `skip` — the
// same `amoptionalkey` gaplessness PG applies after the skip — and every
// UNBOUND key column (the skipped prefix AND any trailing columns) must be
// NOT NULL, or the byte/tuple-key btree — which keeps no NULL-keyed
// entries — would silently lose matching rows.
//
// Only the pure-skip shape is admitted: no bound column may precede the
// skipped columns, the bound columns must be equality clauses (the only
// kind `bound` carries), and the skipped columns must be ordinary ASC
// columns resolvable to the table — an expression or DESC key there is a
// harder enumeration this slice declines.
//
// The cost model is `btcostestimate` verbatim where it matters: each
// skipped column multiplies `num_sa_scans` by its
// `get_variable_numdistinct` (+1 — the initial probe counts as a value
// when no skip quals constrain it), a default ndistinct REVERTS the
// multiply rather than declining the path (PG still produces it — the
// executor still skips at run time), and a cumulative estimate beyond
// `index->pages` reverts the same way (`index->pages < num_sa_scans`).
func (s *searchCtx) addOneParameterizedSkipPath(rel *RelOptInfo, tbl *catalog.Table, cat catalog.Catalog, innerToOuter, innerExprs map[string]Expr, bound []paramIndexClause, req RelSet, relPages int64, relTuples, totalPages float64) bool {
	// M0146-0197: a skip path for every eligible index, as PG 18 builds the
	// skip array into each index's own path; add_path keeps the cheapest.
	added := false
	for _, c := range eligibleSkipRuns(cat, tbl, innerToOuter) {
		if s.addParamSkipPathFor(rel, tbl, cat, c.idx, c.skip, c.run, innerExprs, bound, req, relPages, relTuples, totalPages) {
			added = true
		}
	}
	return added
}

// addParamSkipPathFor builds the parameterised skip-scan path on one index —
// the body addOneParameterizedSkipPath runs per eligible index.
func (s *searchCtx) addParamSkipPathFor(rel *RelOptInfo, tbl *catalog.Table, cat catalog.Catalog, idx *catalog.Index, skip, run int, innerExprs map[string]Expr, bound []paramIndexClause, req RelSet, relPages int64, relTuples, totalPages float64) bool {
	clauses := indexSkipClauses(idx, bound, skip, run)
	if len(clauses) == 0 {
		return false
	}
	probed := boundPrefixClauses(bound, clauses)
	// `fullyBound` is false by construction: the skipped prefix is never
	// bound, so a unique index cannot collapse the probe to one tuple, and
	// PG's unique-index clamp does not apply.
	sel := parameterizedIndexSelectivity(tbl, idx, probed, relTuples, false)
	rows := clampRowEst(parameterizedBaserelRows(rel, idx, parameterizedIndexSelectivity(tbl, idx, bound, relTuples, false), false) *
		s.movableNonEquiJoinSelectivity(rel, req))
	// The emitted stream is globally key-ordered — groups are enumerated
	// in prefix order and each group's probe is suffix-ordered — so the
	// index's pathkeys are as valid here as on the prefix path.
	keys, dir := indexPathOrdering(idx, innerExprs, false)
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	numSA, boundCounted := skipScanDescents(tbl, idx, skip, relTuples, indexPages)
	// `indexBoundQuals` vs `indexQuals` (selfuncs.c:7643-7680): the heap
	// side always filters by the probe's quals (`selectivity`), but the
	// index side counts them only when the skip estimate SURVIVED — a
	// default-ndistinct or past-pages revert drops them from the bound
	// list, and numIndexTuples is then estimated over the whole index.
	boundSel := sel
	if !boundCounted {
		boundSel = 1
	}
	loopCount := s.loopCountForKeys(rel, req, paramOuterKeys(bound))
	if rows > maxSkipProbeRows || (loopCount > 0 && rows*loopCount > maxSkipProbeLifetimeRows) {
		return false
	}
	// M0146-0005bt: the skip probe is index-only under the same
	// check_index_only rule the prefix probe uses (M0146-0005bq) — PG 18's
	// skip scan is an ordinary index path, so build_index_paths' single
	// `index_only_scan` flag applies to it too (TPC-DS Q94's `wr1` probe on
	// web_returns_pkey's second key).
	var ioCovered []catalog.Column
	indexOnly := false
	if s.neededColsKnown && !indexOnlyHardDisabled(cat) && scanLeafIsBare(rel.baseLeaf) {
		if needed := s.neededColumnsOfRel(rel, tbl); len(needed) > 0 {
			ioCovered, indexOnly = indexCoversColumns(cat, idx, needed)
		}
	}
	allVisFrac := 0.0
	if indexOnly {
		allVisFrac = relAllVisibleFraction(cat, tbl, relPages)
	}
	cost := costIndexScan(s.cp, indexScanInputs{
		indexOnly:        indexOnly,
		allVisFrac:       allVisFrac,
		relPages:         relPages,
		relTuples:        relTuples,
		indexPages:       indexPages,
		indexTuples:      indexTuples,
		treeHeight:       treeHeight,
		selectivity:      sel,
		correlation:      indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages:  totalPages,
		loopCount:        loopCount,
		numQualOps:       paramIndexQualOpCount(rel.baseLeaf, len(bound), len(clauses)),
		numIndexQuals:    float64(len(clauses)),
		numSAScans:       numSA,
		boundSelectivity: boundSel,
	})
	tgt, tgtKnown := scanPathTarget(rel)
	path := &Path{
		Kind:            PathIndexScan,
		Rel:             rel,
		Rows:            rows,
		Cost:            cost,
		ParallelSafe:    rel.ParallelSafeForPath(),
		DisabledNodes:   disabledNodesFor(!s.cp.enableIndexScan),
		Pathkeys:        keys,
		IndexInfo:       idx,
		IndexScanDir:    dir,
		IndexClauses:    clauses,
		IndexSkipPrefix: skip,
		RequiredOuter:   req,
		Target:          tgt,
		TargetKnown:     tgtKnown,
	}
	producer := "index.parameterised.skip"
	if indexOnly {
		path.IndexOnly = true
		path.IndexOnlyCovered = ioCovered
		path.NCols = len(ioCovered)
		path.AvgVarBytes = coveredAvgVarBytes(tbl, ioCovered)
		path.OutputWidth = indexOnlyOutputWidth(ioCovered)
		producer = "indexonly.parameterised.skip"
	}
	addPath(rel, path, producer)
	return true
}

// pickIndexSkipRun finds the best btree index whose FIRST bound column sits
// at position `skip >= 1` — the eligibility predicate of a skip-scan probe.
// Returns (index, skipped-column count, contiguous bound-run length).
//
// The rules, all fail-closed, and what each prevents:
//
//   - btree, non-partial, all-plain columns — the same gates the prefix
//     picker applies, plus expression keys ("" names) declined;
//   - `skip` is the FIRST bound position: a bound column before it would
//     be a prefix+skip mix PG handles and this slice declines;
//   - the bound run is contiguous from `skip` — `amoptionalkey` after the
//     skip;
//   - a DESC column inside the skipped prefix declines (the enumeration
//     semantics of descending groups are untested);
//   - every UNBOUND key column — the skipped prefix and the tail after
//     the run — must be NOT NULL: NULL-keyed rows are absent from the
//     index, so a skipped column that can be NULL would lose matches
//     (an index that stores NULL-keyed entries is exempt — same rule
//     `indexUnboundKeysNotNull` applies to the tail of a prefix probe).
//
// Ranking prefers the longest bound run (narrower probe), then the
// shortest skipped prefix (fewer descents), then the first index seen.
func pickIndexSkipRun(cat catalog.Catalog, tbl *catalog.Table, innerToOuter map[string]Expr) (*catalog.Index, int, int) {
	var best *catalog.Index
	bestSkip, bestRun := 0, 0
	for _, c := range eligibleSkipRuns(cat, tbl, innerToOuter) {
		if best == nil || c.run > bestRun || (c.run == bestRun && c.skip < bestSkip) {
			best, bestSkip, bestRun = c.idx, c.skip, c.run
		}
	}
	return best, bestSkip, bestRun
}

// skipRunCandidate is one index's skip-scan probe shape: its first `skip` key
// columns are enumerated and the next `run` are bound.
type skipRunCandidate struct {
	idx       *catalog.Index
	skip, run int
}

// eligibleSkipRuns lists every index on tbl that admits a skip-scan probe
// under innerToOuter, in IndexesOnTable order — PG 18 builds the skip array
// into each index's own path (build_index_paths, btcostestimate's
// num_sa_scans), so each eligible index gets a path and add_path picks
// (M0146-0197). pickIndexSkipRun keeps the single-index ranking.
func eligibleSkipRuns(cat catalog.Catalog, tbl *catalog.Table, innerToOuter map[string]Expr) []skipRunCandidate {
	var out []skipRunCandidate
	for _, idx := range plannerIndexes(cat, tbl) {
		if skip, run, ok := skipRunFor(tbl, idx, innerToOuter); ok {
			out = append(out, skipRunCandidate{idx: idx, skip: skip, run: run})
		}
	}
	return out
}

// skipRunFor applies the skip-probe eligibility rules documented on
// pickIndexSkipRun to one index.
func skipRunFor(tbl *catalog.Table, idx *catalog.Index, innerToOuter map[string]Expr) (skip, run int, ok bool) {
	if !isBTreeIndex(idx) || idx.HasPredicate || len(idx.Columns) < 2 {
		return 0, 0, false
	}
	// The first bound position — 0 is the prefix picker's domain.
	s := -1
	for pos, col := range idx.Columns {
		if _, bound := innerToOuter[col]; bound {
			s = pos
			break
		}
	}
	if s <= 0 {
		return 0, 0, false
	}
	// Contiguous bound run from s.
	for pos := s; pos < len(idx.Columns); pos++ {
		if _, bound := innerToOuter[idx.Columns[pos]]; !bound {
			break
		}
		run++
	}
	for i := 0; i < s; i++ {
		if idx.Columns[i] == "" || (i < len(idx.ColDescending) && idx.ColDescending[i]) {
			return 0, 0, false
		}
	}
	if !indexSkipNullSafe(tbl, idx, s, run) {
		return 0, 0, false
	}
	return s, run, true
}

// indexSkipNullSafe is `indexUnboundKeysNotNull` generalised to a bound run
// that does not start at column 0: every key column OUTSIDE [skip, skip+run)
// is unbound, and each must be NOT NULL (or the index stores NULL-keyed
// entries and the whole check is moot) — a NULL in any unbound position is
// a row the probe cannot see.
func indexSkipNullSafe(tbl *catalog.Table, idx *catalog.Index, skip, run int) bool {
	if tbl == nil || idx == nil {
		return false
	}
	if indexHasNullEntries(idx) {
		return true
	}
	for i := 0; i < len(idx.Columns); i++ {
		if i >= skip && i < skip+run {
			continue
		}
		name := idx.Columns[i]
		if name == "" {
			return false
		}
		found := false
		for _, c := range tbl.Columns {
			if c.Name == name {
				found = true
				if !c.NotNull {
					return false
				}
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// indexSkipClauses is `indexPathClauses` for a skip path: the clauses the
// probe binds, one per index column of the contiguous run
// [skip, skip+run), with `indexCol` recording the TRUE position — the
// positional-contract check downstream (`IndexScan.Keys[i]` binds
// `Columns[IndexSkipPrefix+i]`) reads it.
func indexSkipClauses(idx *catalog.Index, bound []paramIndexClause, skip, run int) []indexPathClause {
	out := make([]indexPathClause, 0, run)
	for pos := skip; pos < skip+run; pos++ {
		c, ok := boundClauseForColumn(bound, idx.Columns[pos])
		if !ok {
			// pickIndexSkipRun measured the run contiguous — a gap here is
			// a contract break, not a shorter probe.
			return nil
		}
		out = append(out, indexPathClause{ri: c.ri, indexCol: pos, key: c.outerKey})
	}
	return out
}

// skipScanDescents is the `num_sa_scans` side of `btcostestimate`
// (selfuncs.c:7391-7577) for a pure leading skip: one multiply of
// `get_variable_numdistinct` (+1 — `indexSkipQuals == NIL` counts the
// initial probe as a value, :7539) per skipped column, with PG's two
// reverts — a DEFAULT ndistinct estimate (no statistics) and a cumulative
// product that exceeds `index->pages` — each reverting to the product of
// the columns that survived (`num_sa_scans_prev_cols`).
//
// The second return reports whether the run's quals reached
// `indexBoundQuals`: a revert `break`s the clause loop before they are
// added (selfuncs.c:7590), so the caller must then price the index side
// over the whole index. A revert still produces the path — PG executes
// the skip arrays at run time regardless; only the cost reverts.
func skipScanDescents(tbl *catalog.Table, idx *catalog.Index, skip int, relTuples, indexPages float64) (numSA float64, boundCounted bool) {
	numSA = 1.0
	for i := 0; i < skip; i++ {
		stats := columnStatsByName(tbl, idx.Columns[i])
		nd, isDefault := getVariableNumDistinct(joinVarStats{stats: stats, tuples: relTuples})
		if isDefault {
			return numSA, false
		}
		prev := numSA
		numSA *= nd + 1
		if numSA > indexPages {
			return prev, false
		}
	}
	return numSA, true
}

// parameterizedIndexSelectivity is `indexSelectivity` for the clauses bound
// into this probe: the fraction of the relation the INDEX QUALS alone admit
// (PG computes it in `btcostestimate` via `clauselist_selectivity` over
// `indexQuals`). Index quals only — the relation's local quals are not in it,
// because `cost_index` charges over `baserel->tuples` and including them would
// count them twice.
func parameterizedIndexSelectivity(tbl *catalog.Table, idx *catalog.Index, bound []paramIndexClause, relTuples float64, fullyBound bool) float64 {
	// PG's `vardata->isunique` short circuit (`var_eq_non_const`, selfuncs.c):
	// when the equated column matched a unique index, assume exactly one match
	// regardless of what the statistics say.
	//
	// `fullyBound` is the precondition, and it is a PARAMETER because it
	// stopped being a guarantee when the producer began emitting prefix
	// probes. Uniqueness of an index on (a, b) says nothing about how many
	// rows share one value of `a` — asserting one row for a prefix probe would
	// under-count `lineitem_part_supp_fkidx` bound on `l_partkey` alone by the
	// ~30 lineitems per part, and it is the ROW estimate that decides whether
	// the nested loop above is affordable.
	if idx.Unique && fullyBound {
		if relTuples <= 1 {
			return 1
		}
		return 1 / relTuples
	}
	sel := 1.0
	for _, c := range bound {
		sel *= varEqNonConstSelectivity(columnStatsByName(tbl, c.innerCol), relTuples)
	}
	if sel > 1 {
		return 1
	}
	if sel < 0 {
		return 0
	}
	return sel
}

// parameterizedBaserelRows is `get_parameterized_baserel_size`
// (costsize.c:5379): the rows ONE execution of the parameterised scan returns.
//
// PG computes `rel->tuples * clauselist_selectivity(param_clauses u
// baserestrictinfo)` and caps at `rel->rows`. goopg's `rel.Rows` already
// carries the baserestrict selectivity (the local quals live inside the leaf
// node and their effect is inside `initialRelRows`, joinsearch.go:236), so the
// same product is `rel.Rows * selectivity(param_clauses)` — the two forms are
// equal, and this one cannot double-count the local quals.
//
// PG's floor is `clamp_row_est`: a scan that returns "0.3 rows" still costs a
// probe, and a zero would make every join above it free.
func parameterizedBaserelRows(rel *RelOptInfo, idx *catalog.Index, sel float64, fullyBound bool) float64 {
	// The uniqueness short-circuit is on the ROWS side and not merely inherited
	// from the selectivity: `parameterizedIndexSelectivity` expresses "one
	// tuple" as `1/relTuples`, which reproduces one row only when `rel.Rows`
	// and `relTuples` agree. They need not — `rel.Rows` is post-restriction —
	// and a unique index FULLY bound by equality returns at most one row by
	// definition of the constraint, whatever the restriction did. A prefix
	// probe has no such guarantee — see `parameterizedIndexSelectivity`.
	if idx != nil && idx.Unique && fullyBound {
		return 1
	}
	rows := rel.Rows * sel
	if rows > rel.Rows {
		rows = rel.Rows
	}
	if rows < 1 || math.IsNaN(rows) {
		return 1
	}
	return rows
}

// movableNonEquiJoinSelectivity is the share of
// `get_parameterized_baserel_size`'s clauselist_selectivity over `ppi_clauses`
// (costsize.c) that the parameterised producers' key selectivity does not
// cover (M0146-0009p): every join clause movable into `rel` under `req`
// (`join_clause_is_movable_into`) that is not an equijoin. The equijoins are
// the probe-key candidates the producers already price; a comparison such as
// TPC-DS Q72's `inv_quantity_on_hand < cs_quantity` binds no key but still
// belongs to the parameterised path's clauses, so it filters the rows one
// execution returns (PG: inventory_pkey probe rows=176, 1/3 of the 527 the
// equalities alone give).
func (s *searchCtx) movableNonEquiJoinSelectivity(rel *RelOptInfo, req RelSet) float64 {
	if s == nil || s.clauses == nil || rel == nil {
		return 1
	}
	sel := 1.0
	for _, ri := range s.clauses.all {
		if ri == nil || ri.isEquijoin || ri.relids == rel.Relids {
			continue
		}
		if !joinClauseIsMovableInto(ri, rel.Relids, rel.Relids|req) {
			continue
		}
		sel *= s.joinClauseSelectivity(ri)
	}
	return sel
}

// loopCountFor is `get_loop_count` (indxpath.c:3266): how many times a scan
// parameterised by `req` is expected to be re-executed.
//
// PG's rule is the SMALLEST row count among the relations supplying the
// parameter — not the product and not the sum. Worth keeping exactly, because
// `cost_index`'s repeated-scan arm DIVIDES by this number, so an inflated one
// would make a parameterised inner look free.
//
// M0146-0121: each outer rel's count first passes through
// adjust_rowcount_for_semijoins — an outer rel on the inside of a semijoin the
// probed rel is outside of can supply the parameter only once unique-ified, so
// its unique row count stands in for its raw rows.
func (s *searchCtx) loopCountFor(cur *RelOptInfo, req RelSet) float64 {
	return s.loopCountForKeys(cur, req, nil)
}

// loopCountForKeys is loopCountFor with the parameter's outer values. Those
// name, through their columns' SourceTableIdx, the base relations that
// supply the parameter when an outer rel is a searched sub-problem leaf
// (M0146-0222). Such a leaf stands for a whole sub-joinlist. PG keeps that as
// a joinrel, and get_loop_count iterates the base relids of required_outer,
// so a probe driven by one base relation inside it is repeated once per row
// of that relation, not once per row of the sub-joinlist's result. TPC-DS Q72's
// date_dim d3 probe on catalog_sales.cs_ship_date_sk is the case: the leaf
// returns 1 row, while catalog_sales has 360397.
func (s *searchCtx) loopCountForKeys(cur *RelOptInfo, req RelSet, outerKeys []Expr) float64 {
	if req == 0 {
		return 1
	}
	result := 0.0
	for _, rel := range s.levelRels(1) {
		if rel == nil || rel.Relids&req == 0 || rel.Rows <= 0 {
			continue
		}
		rows := rel.Rows
		if base, ok := s.subproblemSupplierRows(rel, outerKeys); ok {
			rows = base
		}
		rowcount := s.adjustRowcountForSemijoins(cur, rel, rows)
		if result == 0 || rowcount < result {
			result = rowcount
		}
	}
	if result > 0 {
		return result
	}
	return 1
}

// subproblemSupplierRows returns the smallest base-relation row count among
// the relations inside sub-problem leaf rel that the parameter values read,
// or false when rel is not such a leaf or no value names a relation inside it.
func (s *searchCtx) subproblemSupplierRows(rel *RelOptInfo, outerKeys []Expr) (float64, bool) {
	if s == nil || len(outerKeys) == 0 || relLevel(rel.Relids) != 1 {
		return 0, false
	}
	idx := bits.TrailingZeros32(uint32(rel.Relids))
	if idx < 0 || idx >= len(s.relInfos) || s.relInfos[idx].subproblemBaseRows == nil {
		return 0, false
	}
	base := s.relInfos[idx].subproblemBaseRows
	best, found := 0.0, false
	for _, k := range outerKeys {
		walkColumnRefsImpl(k, nil, func(c *ColumnRef) {
			if r, ok := base[c.SourceTableIdx]; ok && r > 0 && (!found || r < best) {
				best, found = r, true
			}
		}, func() {})
	}
	return best, found
}

// adjustRowcountForSemijoins is `adjust_rowcount_for_semijoins`
// (indxpath.c): when outer is on the inside (syn_righthand) of a JOIN_SEMI
// whose syn_lefthand holds cur, a parameterised path on cur can only be
// driven by outer's unique-ified rows, so the loop count is clamped to
// estimate_num_groups(semi_rhs_exprs) over the RHS. A one-relation RHS
// resolves the uniq exprs against its own leaf; a multi-relation RHS is sized
// as approximate_joinrel_size does (M0146-0226b, below).
func (s *searchCtx) adjustRowcountForSemijoins(cur, outer *RelOptInfo, rowcount float64) float64 {
	if cur == nil || outer == nil {
		return rowcount
	}
	for _, sj := range s.joinInfoList {
		if sj == nil || sj.Jointype != parser.JoinSemi ||
			cur.Relids&sj.SynLefthand == 0 || outer.Relids&sj.SynRighthand == 0 {
			continue
		}
		var nunique float64
		var ok bool
		if sj.SynRighthand == outer.Relids {
			nunique, ok = semiRhsUniqueRows(sj, outer)
		} else {
			nunique, ok = s.multiRelSemiRhsUniqueRows(sj)
		}
		if ok && rowcount > nunique {
			rowcount = nunique
		}
	}
	return rowcount
}

// multiRelSemiRhsUniqueRows is adjust_rowcount_for_semijoins' estimate for a
// semijoin RHS of several base relations (M0146-0227). PG takes
// nraw = approximate_joinrel_size(syn_righthand), the plain PRODUCT of the
// RHS relations' rows with no join selectivity, and
// nunique = estimate_num_groups(semi_rhs_exprs, nraw). estimate_num_groups
// sizes each relation's grouping vars on that relation and multiplies the
// per-relation counts before clamping to the input rows, so each uniq expr is
// resolved against the base relation that owns it. TPC-DS Q69's EXISTS
// (store_sales ⋈ date_dim) drives the customer probe: PG's loop count is
// ss_customer_sk's 39023 distinct values; goopg left it at store_sales'
// 719876 rows and priced the probe at half PG's cost.
//
// The uniq exprs must be problem-space column refs, each inside one RHS
// relation's coordinate range; anything else declines and the count stays
// unadjusted, as before.
func (s *searchCtx) multiRelSemiRhsUniqueRows(sj *SpecialJoinInfo) (float64, bool) {
	if !sj.SemiRhsProblemSpace || len(sj.SemiRhsExprs) == 0 {
		return 0, false
	}
	var rhs []*RelOptInfo
	nraw := 1.0
	for _, rel := range s.levelRels(1) {
		if rel == nil || rel.Relids&sj.SynRighthand == 0 {
			continue
		}
		if rel.baseLeaf == nil || rel.Rows <= 0 {
			return 0, false
		}
		rhs = append(rhs, rel)
		nraw *= rel.Rows
	}
	if len(rhs) == 0 {
		return 0, false
	}
	perRel := make(map[*RelOptInfo][]Expr, len(rhs))
	for _, e := range sj.SemiRhsExprs {
		cr, ok := e.(*ColumnRef)
		if !ok {
			return 0, false
		}
		var owner *RelOptInfo
		for _, rel := range rhs {
			out := rel.baseLeaf.Output()
			if i := cr.Index - rel.baseOffset; i >= 0 && i < len(out) && out[i].Name == cr.Name {
				owner = rel
				lc := *cr
				lc.Index = i
				perRel[rel] = append(perRel[rel], &lc)
				break
			}
		}
		if owner == nil {
			return 0, false
		}
	}
	nunique := 1.0
	for _, rel := range rhs {
		if exprs := perRel[rel]; len(exprs) > 0 {
			nunique *= float64(estimateNumGroups(exprs, rel.baseLeaf, int64(rel.Rows)))
		}
	}
	if nunique > nraw {
		nunique = nraw
	}
	if nunique < 1 {
		return 0, false
	}
	return nunique, true
}

// semiRhsUniqueRows is the estimate_num_groups(semi_rhs_exprs, nraw) half of
// adjust_rowcount_for_semijoins for a one-relation RHS: the uniq exprs
// resolved against the RHS leaf, as createPulledBaseUniquePath resolves
// them. An RHS whose sub-select is already distinct on its one output
// (SemiRhsDistinct) has its own rows as groups.
func semiRhsUniqueRows(sj *SpecialJoinInfo, rhs *RelOptInfo) (float64, bool) {
	if rhs.baseLeaf == nil || len(sj.SemiRhsExprs) == 0 {
		return 0, false
	}
	if sj.SemiRhsDistinct {
		return rhs.Rows, true
	}
	out := rhs.baseLeaf.Output()
	local := make([]Expr, 0, len(sj.SemiRhsExprs))
	for _, e := range sj.SemiRhsExprs {
		cr, ok := e.(*ColumnRef)
		if !ok {
			return 0, false
		}
		i := cr.Index
		if sj.SemiRhsProblemSpace {
			i -= rhs.baseOffset
		}
		if i < 0 || i >= len(out) || out[i].Name != cr.Name {
			return 0, false
		}
		lc := *cr
		lc.Index = i
		local = append(local, &lc)
	}
	n := float64(estimateNumGroups(local, rhs.baseLeaf, int64(rhs.Rows)))
	if n < 1 {
		return 0, false
	}
	return n, true
}

// varEqNonConstSelectivity is `var_eq_non_const` (selfuncs.c) for the case this
// slice needs: `column = <value not known at plan time>`.
//
// PG's reasoning, reproduced because it is not the obvious formula: the probe
// value is unknown, so the estimate is averaged over all possible values —
// non-null fraction divided by the number of distinct values — rather than read
// off the MCV list, which would only be right if the probe value were the most
// common one. The MCV cross-check that follows is the other half of that
// argument: the average can never exceed the most common value's own frequency.
//
// With no statistics PG falls back to `get_variable_numdistinct`'s default
// (DEFAULT_NUM_DISTINCT = 200, selfuncs.h), which is what the zero-stats branch
// returns here — through the package-level `defaultNumDistinct`
// (joinselectivity.go), so this arm and the join estimator's cannot drift apart.
func varEqNonConstSelectivity(stats *catalog.ColumnStats, relRows float64) float64 {
	if stats == nil {
		return 1.0 / defaultNumDistinct
	}
	sel := 1.0 - stats.NullFrac
	if nd := variableNumDistinct(stats, relRows); nd > 1 {
		sel /= nd
	}
	if len(stats.MCV) > 0 && stats.MCV[0].Frequency > 0 && sel > stats.MCV[0].Frequency {
		sel = stats.MCV[0].Frequency
	}
	if sel < 0 {
		return 0
	}
	if sel > 1 {
		return 1
	}
	return sel
}

// variableNumDistinct is `get_variable_numdistinct` (selfuncs.c:6341) for the
// case this file needs, and it is a THIN WRAPPER on purpose.
//
// The reduction it performs — absolute count, else fraction times relation
// size, else the small-relation/default split — had already been written and
// centralised in `getVariableNumDistinct` (joinselectivity.go). An earlier
// version of this function open-coded it again, which made it the FOURTH copy
// (`catalog.go`'s `StaDistinct` comment names the three) and, worse, a copy
// that disagreed: it returned the absolute `NDistinct` whenever that was
// positive, while `StaDistinct()` applies PG's analyze.c rule that the FRACTION
// wins once it exceeds 0.1, absolute count or not. ANALYZE sets both fields, so
// for any column with `NDistinctFrac > 0.1` the join estimator and this one
// would have returned different distinct counts for the same column in the
// same plan — the exact sibling-path divergence this repo has been bitten by
// repeatedly, and silent because both answers are plausible.
//
// So the only thing left here is the shape conversion.
func variableNumDistinct(stats *catalog.ColumnStats, relRows float64) float64 {
	nd, _ := getVariableNumDistinct(joinVarStats{stats: stats, tuples: relRows})
	return nd
}

// columnStatsByName resolves a column name to its ANALYZE statistics, or nil
// when the table has never been analysed or the name is not one of its columns.
// `Table.Stats.Columns` is positional over `Table.Columns`, so the lookup is by
// ordinal rather than by a second name index.
func columnStatsByName(tbl *catalog.Table, name string) *catalog.ColumnStats {
	if tbl == nil || tbl.Stats == nil {
		return nil
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name != name {
			continue
		}
		if i >= len(tbl.Stats.Columns) {
			return nil
		}
		return &tbl.Stats.Columns[i]
	}
	return nil
}

// columnTypeByName resolves a column name to its declared catalog type name
// ("" when unknown). The stats-stamped value compares — statLiteralEqual /
// histCmp — need it to pick the bpchar family's truelen semantics; a stats
// lookup cannot carry it because ColumnStats has no type field.
func columnTypeByName(tbl *catalog.Table, name string) string {
	if tbl == nil {
		return ""
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name == name {
			return statTypeName(tbl.Columns[i].Type)
		}
	}
	return ""
}

// boundPrefixClauses narrows `bound` to just the clauses the probe actually
// binds, named by the index-column list `indexPathClauses` produced. The
// remainder are movable clauses that could not become index quals; they still
// filter, so they belong to the row estimate but not to the probe's page cost.
func boundPrefixClauses(bound []paramIndexClause, clauses []indexPathClause) []paramIndexClause {
	if len(clauses) >= len(bound) {
		return bound
	}
	keep := make([]paramIndexClause, 0, len(clauses))
	for _, ipc := range clauses {
		for _, c := range bound {
			if c.ri == ipc.ri {
				keep = append(keep, c)
				break
			}
		}
	}
	return keep
}

// paramOuterKeys lists the outer values that bind a probe's clauses.
func paramOuterKeys(bound []paramIndexClause) []Expr {
	out := make([]Expr, 0, len(bound))
	for _, c := range bound {
		out = append(out, c.outerKey)
	}
	return out
}

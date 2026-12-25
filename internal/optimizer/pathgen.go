package optimizer

// Path generation — building the candidate Paths for a relation and letting
// add_path prune them. See docs/design/cost-model/ chapter 06. Phase C3.2: the
// generation primitives as pure functions over RelOptInfo, unit-tested in
// isolation.
//
// # Live since M0127-P5.9 (2026-08-06)
//
// The C4 wiring this header used to say was still pending ("NOT yet called from
// the live DP … so they cannot change a plan") HAPPENED: `addPathsToJoinrel`
// (joinpaths.go:197) calls `addHashJoinPath` for every pair the live search
// offers, and `GOOPG_PGSHAPED_DP` defaults ON. These primitives generate the
// paths production selects from.
//
// The build side and the parallel/serial choice are not decided by a private
// rule here: both hash-build orientations (and, from C4, merge / nestloop / MHJ)
// are generated and add_path keeps whichever is cheapest (design ch. 06 §2.1).
// The small dimension ends up on the build side because building it is cheaper,
// not because it was tagged by name.

// generateScanPaths adds the base-relation scan paths to rel: a serial SeqScan
// and, when the relation clears the parallel size ladder (parallelWorkers > 0), a
// partial SeqScan priced by cost_seqscan's parallel arm (design ch. 06 §1.1;
// C-19b, `addPartialSeqScanPath`). relPages is the live block count; numQualOps
// is the per-tuple operator count of the scan's restriction qual.
//
// `leaderParticipates` is honoured by copying it onto cp: the production
// producer (`addBaseRelPartialPaths`) reads the session's value from costParams,
// and this test-facing entry keeps its explicit parameter.
import "github.com/goopg/goopg/internal/parser"

func generateScanPaths(rel *RelOptInfo, cp costParams, relPages int64, numQualOps, parallelWorkers int, leaderParticipates bool) {
	seqCost := costSeqscan(cp, relPages, rel.Rows, float64(numQualOps))
	// B-17d: `cost_seqscan`'s own flag (costsize.c:295). The producer always
	// runs; a disabled seqscan is counted, not skipped.
	seqDisabled := disabledNodesFor(!cp.enableSeqScan)
	// take2 P4-01 Slice 1: the scan Target, computed from NeededCols at
	// path-creation time. Assert-only — never applied, never costed.
	tgt, tgtKnown := scanPathTarget(rel)
	addPath(rel, &Path{
		Kind:         PathSeqScan,
		Rel:          rel,
		Rows:         rel.Rows,
		Cost:         seqCost,
		DisabledNodes: seqDisabled,
		ParallelSafe: rel.ParallelSafeForPath(),
		Target:       tgt,
		TargetKnown:  tgtKnown,
	}, "scan.seq")
	if parallelWorkers > 0 {
		cp.parallelLeaderParticipation = leaderParticipates
		// C-19c: add_partial_path asserts `parent_rel->consider_parallel`
		// and goopg's refuses instead. A caller asking this entry for a
		// partial path is vouching for the rel — the production producer
		// checks the flag itself (addBaseRelPartialPaths) — so the flag is
		// stamped here, AFTER the serial path, whose parallel_safe stays
		// whatever the rel said before.
		rel.ConsiderParallel = true
		addPartialSeqScanPath(rel, cp, relPages, rel.Rows, float64(numQualOps), parallelWorkers)
	}
}

// addHashJoinPath adds ONE hash-join orientation: `probe` streams, `build` is
// hashed. `keys` is the equality clause set the hash keys on (all of them —
// multi-column keys are the rule, not a special case, leftdeep-joins 05 §5) and
// `residual` the clauses the join evaluates on the tuples that survive the key
// match.
//
// Single-orientation is the primitive because that is the granularity the join
// search offers pairs at: `makeJoinRel` calls `add_paths_to_joinrel` once per
// input order (joinsearchlevel.go:335-340), so generating both here would
// produce each path twice. `generateHashJoinPaths` below is the two-orientation
// wrapper for callers that own both directions themselves.
//
// Child convention: Children[0] is the probe (outer) side, Children[1] is the
// build (inner) side. createPlan reads it to set the executor Join's BuildLeft.
func addHashJoinPath(joinRel, probe, build *RelOptInfo, cp costParams, jt parser.JoinType, keys, residual []*restrictInfo, innerBuckets hashKeyBuckets, final hashJoinFinalCostInput, uniq uniqueSide, sjinfo *SpecialJoinInfo) {
	p, b := probe.CheapestTotal, build.CheapestTotal
	// M0142-0008c-3c: `hash_inner_and_outer`'s own unique-ify substitution
	// (joinpath.c:2301-2341) — JOIN_UNIQUE_OUTER replaces the probe with its
	// unique-ified cheapest-total (one try, no cheap-startup variant — PG
	// makes none for a unique-ified outer);
	// JOIN_UNIQUE_INNER replaces the build side the same way. `jt` has
	// already been demoted to JoinInner by `addPathsToJoinrel` before this
	// call (M0142-0008c-3a), exactly mirroring PG's own `jointype = JOIN_INNER`
	// reassignment at the same two call sites.
	switch uniq {
	case uniqueSideOuter:
		p = createUniquePath(probe, probe.CheapestTotal, sjinfo, cp)
	case uniqueSideInner:
		b = createUniquePath(build, build.CheapestTotal, sjinfo, cp)
	}
	if p == nil || b == nil {
		return
	}
	// M0146-0214 slice 4: hash_inner_and_outer's outer candidates
	// (joinpath.c), in its order — add_path keeps the incumbent on a fuzzy
	// tie, so the order is part of the answer.
	//   - JOIN_UNIQUE_OUTER: the unique-ified cheapest-total outer only.
	//   - JOIN_UNIQUE_INNER: the cheapest-total outer, then the cheapest-
	//     startup outer when it is a different path.
	//   - otherwise: the cheapest-startup outer against the cheapest-total
	//     inner FIRST, then the cheapest-total pair (cheapest_parameterized_
	//     paths' unparameterised member), skipped when it is the pair already
	//     tried. TPC-DS Q64's GEQO tours price a hash join over a fast-start
	//     nested loop that the total-only pairing never built.
	// cheapest_startup_path is chosen among unparameterised paths only
	// (setCheapest), so it is never parameterised by the build side.
	startupOuter := probe.CheapestStartup
	switch uniq {
	case uniqueSideOuter:
		addHashJoinPathPair(joinRel, probe, build, p, b, cp, jt, keys, residual, innerBuckets, final, sjinfo)
	case uniqueSideInner:
		addHashJoinPathPair(joinRel, probe, build, p, b, cp, jt, keys, residual, innerBuckets, final, sjinfo)
		if startupOuter != nil && startupOuter != p {
			addHashJoinPathPair(joinRel, probe, build, startupOuter, b, cp, jt, keys, residual, innerBuckets, final, sjinfo)
		}
	default:
		if startupOuter != nil {
			addHashJoinPathPair(joinRel, probe, build, startupOuter, b, cp, jt, keys, residual, innerBuckets, final, sjinfo)
		}
		if startupOuter != p {
			addHashJoinPathPair(joinRel, probe, build, p, b, cp, jt, keys, residual, innerBuckets, final, sjinfo)
		}
	}
}

// addHashJoinPathPair prices and files one hash join over the probe path p and
// the build path b — try_hashjoin_path's body.
func addHashJoinPathPair(joinRel, probe, build *RelOptInfo, p, b *Path, cp costParams, jt parser.JoinType, keys, residual []*restrictInfo, innerBuckets hashKeyBuckets, final hashJoinFinalCostInput, sjinfo *SpecialJoinInfo) {
	// Row counts come from the CHILD PATHS, not their RelOptInfos: for a
	// parameterised path the two differ, and the path's own count is the
	// per-parameterisation one (PG's ppi_rows; cost_hashjoin reads
	// outer_path->rows / inner_path->rows, costsize.c:3563-3564). See
	// leftdeep-joins 03 §9 rule 3 and Path.Rows.
	hin := hashJoinInputs{
		qualPerTuple: joinQualPerTuple(cp, residual),
		outer:        p.Cost, inner: b.Cost,
		outerRows: p.Rows, innerRows: b.Rows,
		outputRows:      joinRel.Rows,
		numHashClauses:  len(keys),
		hashQualCost:    hashClausesPerTuple(cp, keys),
		innerBuckets:    innerBuckets,
		final:           final,
		outerWidth:      pathWidth(p),
		innerWidth:      pathWidth(b),
		// take2 P4-01: column counts come from the PATHS, falling back to the
		// rels. The previous comment here read "Column counts come from the
		// RELS, not the paths: a parameterised path returns fewer ROWS than
		// its rel but the same columns" — true of parameterisation, false of
		// PROJECTION. An index-only path emits only the columns its index
		// covers, so the geometry was solved for the relation's full width
		// while the executor measured the narrowed node's schema at runtime.
		outerCols: pathNCols(p), innerCols: pathNCols(b),
		outerAvgVarBytes: pathAvgVarBytes(p), innerAvgVarBytes: pathAvgVarBytes(b),
	}
	// try_hashjoin_path's add_path_precheck on the initial cost (M0146-0231).
	init := hashJoinInitialCost(cp, hin)
	if !addPathPrecheck(joinRel, disabledNodesFor(!cp.enableHashJoin, p, b), init.Startup, init.Total,
		nil, calcNonNestloopRequiredOuter(p, b)) {
		return
	}
	cost := hashJoinCost(cp, hin)
	tracePGHashTupleGeometry(p, b, cp)
	// The residual is evaluated only on tuples that already matched on the
	// keys: hashJoinCost charges it (qualPerTuple) on `hashjointuples`, the
	// matched outer rows for an inner-unique join (costsize.c
	// final_cost_hashjoin, M0146-0012a slice C).
	addPath(joinRel, &Path{
		Kind: PathHashJoin,
		InnerUnique: cp.innerUnique,
		// C-03b: the join this path performs, decided by `addPathsToJoinrel`
		// from the SpecialJoinInfo and this direction's orientation. PG passes
		// `jointype` into every `try_*_path` the same way (joinpath.c:2398
		// `try_hashjoin_path`), because the operator and the join semantics are
		// orthogonal: hash/merge/nestloop is the ALGORITHM, jointype is WHAT IS
		// COMPUTED.
		Jointype:      jt,
		SJInfo:        sjinfo,
		DisabledNodes: disabledNodesFor(!cp.enableHashJoin, p, b),
		Rel:           joinRel,
		Rows:          joinRel.Rows,
		Cost:          cost,
		Children:      []*Path{p, b},
		// R53 slice 1: the partition, in Children order (probe, build).
		OuterRelids:   probe.Relids,
		InnerRelids:   build.Relids,
		HashKeys:      keys,
		Residual:      residual,
		RequiredOuter: calcNonNestloopRequiredOuter(p, b),
		// create_hashjoin_path (pathnode.c:2740): the rel's flag AND both
		// inputs'. C-19a.
		ParallelSafe: parallelSafeWith(joinRel, p, b),
	}, "join.hash")
}

// addNestLoopPath adds a plain nested loop with `outer` driving: for every
// outer row the inner path is rescanned from scratch. It keys on nothing, so
// EVERY clause is residual — and it is evaluated on the full cross product,
// which is what makes this path correctly ruinous for two large inputs and the
// only available path for a cartesian pair.
//
// M0146-0010: the inner side is filed TWICE where PG files twice —
// match_unsorted_outer's bare `inner_cheapest_total` AND the materialised
// form `create_material_path` builds over it (joinpath.c:1890-1901), the
// latter gated by `enable_material` and `ExecMaterializesOutput`
// (materialize.go). The bare candidate pays true re-execution per rescan
// (cost_rescan's default arm); the matpath pays cost_material once and the
// T_Material replay per rescan — `addPath` then elects on cost, which is the
// whole point of pricing both. Before this, `nestLoopInnerRescanCost` fused
// the materialised price into EVERY inner: PG-shaped by accident of having
// only one candidate, wrong the moment the election exists.
//
// M0142-0008c-3b: `uniq == uniqueSideInner` is PG's separate, narrower
// `JOIN_UNIQUE_INNER` branch of `match_unsorted_outer` (joinpath.c, design
// doc §19.2/§19.3) — it substitutes the inner's cheapest-total path with
// `createUniquePath`'s result ONCE, before this function's own cost/build
// logic runs, and never considers a parameterised (indexed) inner for this
// case (PG's own `XXX` comment at `:1916` admits the omission is deliberate).
// That asymmetry is why `addNLIPaths` does NOT also take a
// `uniqueSideInner` arm: PG's `JOIN_UNIQUE_INNER` only ever calls
// `try_nestloop_path` with the single substituted inner, this function's
// domain. A nil substitution declines the whole path, matching
// `create_unique_path`'s own "can't unique-ify, return NULL" contract.
func addNestLoopPath(joinRel, outer, inner *RelOptInfo, cp costParams, jt parser.JoinType, quals []*restrictInfo, uniq uniqueSide, sjinfo *SpecialJoinInfo, semi semiAntiJoinFactors) {
	i := inner.CheapestTotal
	if uniq == uniqueSideInner {
		// JOIN_UNIQUE_INNER substitutes the unique-ified cheapest inner.
		i = createUniquePath(inner, inner.CheapestTotal, sjinfo, cp)
	}
	if i == nil {
		return
	}
	for _, o := range nestLoopPlainOuters(outer, uniq, sjinfo, cp) {
		addNestLoopPathFor(joinRel, outer, inner, o, i, cp, jt, quals, sjinfo, semi)
	}
}

// addMaterialNestLoopPath files the nested loop over the materialised
// cheapest inner — match_unsorted_outer's `matpath` (joinpath.c:1883-1901,
// built by create_material_path, gated by enable_material and
// ExecMaterializesOutput in materialInnerPathFor). It is a separate call
// because PG offers it LAST for each outer path, after the
// cheapest_parameterized_paths loop that yields the bare inner AND the
// parameterised index probes (:1924-1971): a probe that ties the matpath
// within STD_FUZZ_FACTOR is then PG's incumbent, and add_path keeps it
// (M0146-0005dx1: TPC-DS Q10's customer_address probe ties its
// Materialize(Seq Scan) at a total near 2.2e7 and, under LIMIT's
// consider_startup, the tight-fuzz comparison is COSTS_DIFFERENT, so the
// first-filed path wins). The caller therefore runs it after addNLIPaths.
// A unique-ified inner gets no Material — the `if` arm PG's matpath
// `else if` chain excludes.
func addMaterialNestLoopPath(joinRel, outer, inner *RelOptInfo, cp costParams, jt parser.JoinType, quals []*restrictInfo, uniq uniqueSide, sjinfo *SpecialJoinInfo, semi semiAntiJoinFactors) {
	if uniq == uniqueSideInner {
		return
	}
	matpath := materialInnerPathFor(inner.CheapestTotal, inner, cp)
	if matpath == nil {
		return
	}
	for _, o := range nestLoopPlainOuters(outer, uniq, sjinfo, cp) {
		addNestLoopPathFor(joinRel, outer, inner, o, matpath, cp, jt, quals, sjinfo, semi)
	}
}

// nestLoopPlainOuters is match_unsorted_outer's outer loop for the plain
// nested loop (M0146-0005m): every unparameterised outer path, so an ordered
// non-cheapest outer yields an ordered nested loop. JOIN_UNIQUE_OUTER loops
// over the cheapest-total path only, and — as for every nested loop of that
// branch (joinpath.c: `outerpath = create_unique_path(...)`) — over its
// unique-ified form, the same answer nestLoopOuterPaths gives the probe arm.
// The raw path is only right when unique-ifying is free (UNIQUE_PATH_NOOP);
// a paid one (sort or hash) both removes duplicates and carries no pathkeys,
// which is what lets TPC-DS Q70's hash semi join win its tie (M0146-0179).
func nestLoopPlainOuters(outer *RelOptInfo, uniq uniqueSide, sjinfo *SpecialJoinInfo, cp costParams) []*Path {
	if uniq == uniqueSideOuter {
		return nestLoopOuterPaths(outer, uniq, sjinfo, cp)
	}
	return nestLoopOuterPaths(outer, uniqueSideNone, nil, cp)
}

// addNestLoopPathFor files the plain nested loop for one (outer, inner) path
// pair.
func addNestLoopPathFor(joinRel, outer, inner *RelOptInfo, o, i *Path, cp costParams, jt parser.JoinType, quals []*restrictInfo, sjinfo *SpecialJoinInfo, semi semiAntiJoinFactors) {
	// Child-path row counts, per 03 §9 rule 3 (see addHashJoinPath). The cross
	// product a plain nested loop evaluates its quals on is therefore
	// `o.Rows * i.Rows`, which for a parameterised inner is the per-outer-row
	// count — exactly PG's cost_nestloop (costsize.c:3355-3356).
	//
	// M0146-0010: the rescan is `cost_rescan` of whatever inner THIS candidate
	// carries (joinpathsmemoize.go): a bare scan re-executes (default arm —
	// startup re-paid, full total per outer row); a PathMaterial replays the
	// buffer (T_Material arm — no startup, cpu_operator_cost per tuple). A
	// PathMaterial's build overhead is inside i.Cost already
	// (cost_material, materialize.go), so nothing is added here — this is the
	// separation PG draws between inner_path->total_cost (one scan + fill)
	// and rescan cost (replays 2..N).
	// try_nestloop_path's add_path_precheck on the initial cost
	// (M0146-0231).
	init := nliNestLoopInitialCost(cp, o, i, semi)
	if !addPathPrecheck(joinRel, disabledNodesFor(!cp.enableNestLoop, o, i), init.Startup, init.Total,
		buildJoinPathkeysFor(joinRel, jt, o.Pathkeys),
		calcNestloopRequiredOuter(outer.Relids, o.RequiredOuter, inner.Relids, i.RequiredOuter)) {
		return
	}
	rsStart, rsTotal := pathRescanCost(i, cp)
	var cost Cost
	if semi.apply {
		// M0145-0008l: SEMI/ANTI stop at the first inner match
		// (final_cost_nestloop's semi/anti branch). An unparameterised inner
		// is never "indexed", so an unmatched outer row scans it all.
		cost = nestloopCostSemiAntiQual(cp, o.Cost, i.Cost, o.Rows, i.Rows, rsStart, rsTotal, semi, false, joinQualPerTuple(cp, quals))
	} else {
		cost = nestloopCost(cp, o.Cost, i.Cost, o.Rows, i.Rows, rsStart, rsTotal)
		cost.Total += joinQualEvalCost(cp, quals, o.Rows*i.Rows)
	}
	addPath(joinRel, &Path{
		Kind:          PathNestLoop,
		InnerUnique:   cp.innerUnique,
		Jointype:      jt, // C-03b; see addHashJoinPath.
		SJInfo:        sjinfo,
		DisabledNodes: disabledNodesFor(!cp.enableNestLoop, o, i),
		Rel:           joinRel,
		Rows:          joinRel.Rows,
		Cost:          cost,
		Children:      []*Path{o, i},
		// R53 slice 1: the partition, in Children order.
		OuterRelids: outer.Relids,
		InnerRelids: inner.Relids,
		Residual:    quals,
		// match_unsorted_outer (joinpath.c): a nested loop streams its outer
		// row by row, so it delivers build_join_pathkeys of the outer path's
		// ordering (M0146-0005l).
		Pathkeys: buildJoinPathkeysFor(joinRel, jt, o.Pathkeys),
		// A nested loop DISCHARGES an inner parameterised by the outer, so
		// this is a subtraction, not a union (pathnode.c:2592).
		RequiredOuter: calcNestloopRequiredOuter(outer.Relids, o.RequiredOuter, inner.Relids, i.RequiredOuter),
		// create_nestloop_path (pathnode.c:2590). C-19a.
		ParallelSafe: parallelSafeWith(joinRel, o, i),
	}, "join.nestloop")
}

// generateHashJoinPaths adds both build-side orientations of a hash join over the
// two child rels' cheapest paths to joinRel, and add_path keeps the cheaper. The
// build side is charged as startup, so the orientation with the smaller inner
// side wins automatically — retiring the SmallDimension name-tag as the primary
// rule (design ch. 06 §2.1). setCheapest must have been called on the child rels.
//
// The key set is orientation-independent — PG's `clause_sides_match_join`
// (joinpath.c:2205) accepts an equality whose operands land on the two sides in
// either order — so both calls pass the same `keys`/`residual`.
// take2 P2-11: `bucketFor` reports the inner-bucket statistics for whichever side
// is being HASHED, so the two orientations get their own figure — they build
// different relations, and that is the whole point of costing them separately.
// A nil closure means "no statistics available" and suppresses the term, which
// is what keeps this function usable from tests that build bare RelOptInfos.
func generateHashJoinPaths(joinRel, outer, inner *RelOptInfo, cp costParams, jt parser.JoinType, keys, residual []*restrictInfo, bucketFor func(RelSet) hashKeyBuckets) {
	bucket := func(build *RelOptInfo) hashKeyBuckets {
		if bucketFor == nil || build == nil {
			return nil
		}
		return bucketFor(build.Relids)
	}
	// Orientation 1: build the inner side. Test-only helper (no production
	// caller — see doc comment): never a unique-ify candidate, so uniq/sjinfo
	// are always the no-op values.
	addHashJoinPath(joinRel, outer, inner, cp, jt, keys, residual, bucket(inner), hashJoinFinalCostInput{}, uniqueSideNone, nil)
	// Orientation 2: build the outer side (swap the roles). The join output is
	// the same; only which side is hashed differs.
	addHashJoinPath(joinRel, inner, outer, cp, jt, keys, residual, bucket(outer), hashJoinFinalCostInput{}, uniqueSideNone, nil)
}

// The C1-era `generateNLIPath` used to live here. It was retired by
// M0127-P5.4b-ii-b-1: it priced every rescan at a flat `indexProbeCost`
// regardless of which inner path was actually being rescanned, which was the
// best a path-level NLI could do while no inner could be parameterised. The
// real arm is `addNLIPaths` (joinpathsnli.go), which reads the parameterised
// inner PATH's own cost — PG's `cost_rescan` — and there is deliberately only
// one NLI path constructor now, for the same reason 03 §5.2 insists on one
// operator constructor: two of them drift, and the drift is invisible until a
// plan is costed by one and built by the other.

// `generateMultiHashJoinPath` was here until M0127-P6.2. It added a
// PathMultiHash over one driving (probe) rel and several dimension (build)
// rels, to compete in add_path against the equivalent hash cascade. It never
// acquired a production caller — nothing in the PG-shaped search ever
// enumerated the N-way shape — so the DP only ever saw the cascade, which is
// the shape PG has. 0126-0011 §3 asked how this constructor should be
// disposed of; the answer is: deleted.

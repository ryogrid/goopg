package optimizer

// M0127-P5.4b-ii-b-2 — `get_memoize_path` (joinpath.c:674): the cache that turns
// a repeated index probe into a lookup, decided where PG decides it — in path
// generation, against a cost — rather than as a post-hoc opinion about a tree
// that was already chosen.
//
// PG oracle: `get_memoize_path` (joinpath.c:674), `create_memoize_path`
// (pathnode.c:1671), `cost_memoize_rescan` (costsize.c:2541) and the
// `ExecEstimateCacheEntryOverheadBytes` it calls (nodeMemoize.c:1172). Design:
// leftdeep-joins 03 §5.2.
//
// # Why this is a PATH and not an attachment
//
// goopg had a Memoize insertion rule — `maybeAttachMemoize` — that ran on a
// BUILT `*NestedLoopIndexJoin` after the legacy NLI post-pass had chosen the
// method (both deleted at M0147-0051). That suited an enumerator whose join
// method was decided by rules rather than by a cost comparison. It is exactly
// what it must NOT be for the searched arm: the post-pass skipped a searched
// subtree, so a searched NLI never reached it at all, and bolting it on at
// `createPlan` time
// would make the executed plan cheaper than the plan the search costed — the
// costed-≠-executed class this architecture exists to kill (06 §2.1). A cache
// that only ever makes an NLI faster still changes which METHOD wins: the whole
// point of memoizing is that the NLI beats a hash join it would otherwise lose
// to, and that comparison happens in `addPath` or not at all.
//
// So the cache is a path. `getMemoizePath` wraps the parameterised inner, prices
// the rescan, and `addNLIPaths` offers BOTH the wrapped and the unwrapped
// candidate to `addPath` — which is `match_unsorted_outer`'s own shape
// (joinpath.c:1960-1975 tries `memoize_path` first and falls back to the plain
// inner).
//
// # What a stats-free server does, and why that is the safety property
//
// `cost_memoize_rescan`'s ndistinct comes from `estimate_num_groups`, and when
// THAT fell back on a default PG replaces it with `calls` — one distinct
// parameter set per call — precisely so "we do not know" cannot buy a cache
// (costsize.c:2592, "it's a bit too risky"). goopg reaches the same place
// through `getVariableNumDistinct`'s `isdefault` return (P5.6-a), and the
// arithmetic then gives `hitRatio == 0`, so the wrapped path costs the
// unwrapped path plus the caching charges and can never win `addPath`.
//
// That is what bounds this slice's blast radius, but only where the statistics
// are genuinely absent, and the two gates differ:
//
//   - the TPC-H spot-check runs a fresh capped server and never ANALYZEs, and
//     goopg's in-session ANALYZE statistics do not survive a restart, so every
//     candidate there takes the isdefault arm and no plan can move;
//   - the TPC-DS SF0.5 cluster is a different case since M0125-0028/-0029: its
//     per-column statistics and `reltuples` DO survive a restart through the
//     goopg-private sidecar, so the sweep plans WITH statistics and a Memoize
//     path can genuinely win there. That gate is load-bearing for this slice,
//     not a formality.

import (
	"slices"
	"fmt"
	"math"
	"math/bits"

	"github.com/goopg/goopg/internal/executor/hashsize"
)

// memoizePathInfo is the `MemoizePath`-only payload carried on `Path`. Both
// fields come out of one `costMemoizeRescan` call because PG computes them
// together (costsize.c:2604 sets `est_entries` inside the cost function, with
// its own apology for doing so) — and they must stay together, since an entry
// count computed from one ndistinct beside a rescan cost computed from another
// would size a cache the cost model never priced.
type memoizePathInfo struct {
	// estEntries is `MemoizePath.est_entries`: the hash-table size the executor
	// should start at, `min(ndistinct, estCacheEntries)`. It becomes
	// `Memoize.EstEntries` at `createPlan` time.
	estEntries int64
	// rescan is `cost_rescan`'s answer for this node: what ONE re-execution of
	// the cached inner costs, which is the number `nestloopCost` charges per
	// outer row. It is NOT the path's own `Cost` — that stays the subpath's,
	// exactly as `create_memoize_path` sets it (pathnode.c:1697-1698), because
	// the FIRST execution is a guaranteed miss and costs the full probe.
	rescan Cost
	keys   []memoizeKey
	binary bool
}

// memoizeKey is one of `param_exprs`: what the inner side reads of the outer row,
// and the relations it comes from.
type memoizeKey struct {
	expr   Expr
	relids RelSet
}

// memoizeEntryOverheadBytes is `ExecEstimateCacheEntryOverheadBytes`
// (nodeMemoize.c:1172) at goopg's shapes: PG charges one `MemoizeEntry` plus one
// `MemoizeKey` per cache entry and one `MemoizeTuple` per tuple inside it.
//
// goopg's cache entry (`memoizeOp`, operators_memoize.go) is a `kvcache` entry
// holding a key slice and a `[]Row`, so the same three costs exist with Go's
// sizes rather than C's. The per-TUPLE part is the one that matters for the
// estimate — it is what makes a wide, many-row inner expensive to cache — and it
// is a slice header plus the `[]Datum` backing array's own header, since the
// Datum bytes themselves are counted separately by `hashsize.EntryBytes`.
const (
	memoizeEntryFixedBytes  = 96.0
	memoizeTupleFixedBytes  = 48.0
	memoizeMinEntryBytes    = 1.0
	memoizeMaxEstEntriesPG  = float64(1<<32 - 1) // PG's PG_UINT32_MAX clamp
	memoizeMinCacheEntries  = 1.0
	memoizeMinCallsForCache = 2.0 // `outer_path->parent->rows < 2` (joinpath.c:696)
)

func memoizeEntryOverheadBytes(tuples float64) float64 {
	return memoizeEntryFixedBytes + memoizeTupleFixedBytes*tuples
}

// costMemoizeRescan is `cost_memoize_rescan` (costsize.c:2541), transcribed.
//
// Two substitutions, each because goopg does not have the input PG reads,
// plus one now-ported term (M0139-0007c):
//
//   - `relation_byte_size(tuples, width)` needs a per-column average width,
//     which goopg has no statistic for (ledger 2026-08-03 M0127-P3.1). The
//     substitute is `hashsize.EntryBytes(ncols, 0)` — the SAME function the hash
//     join's sizing goes through, so a cached row and a hashed row are measured
//     by one ruler and not two.
//   - `get_expr_width` per cache key (`keyWidth`, `memoizeKeyWidths` below) IS
//     now ported and used whenever `pgRelationByteSize` succeeds: every cache key here is a bare
//     `*ColumnRef` (`memoizeCacheKeys`'s only admitted shape), so `get_expr_width`
//     reduces to the same ANALYZEd-width-or-typeWidth lookup every other width
//     consumer in this package already shares. When the PG byte-size
//     substitution declines, the per-key term stays
//     `hashsize.EntryBytes(nkeys, 0)` — the goopg-native ruler paired with the
//     goopg-native tuple-bytes term it sits beside, so neither term switches
//     currency without the other.
//   - `estimate_num_groups` over the param exprs is replaced by the caller's
//     ndistinct, clamped to `calls`. The clamp is not a simplification: PG's
//     `estimate_num_groups` clamps its answer to `input_rows` too
//     (selfuncs.c:3915), and without it a column with more distinct values than
//     the outer has rows would give a NEGATIVE hit ratio, which is the condition
//     PG asserts against at :2624.
//
// `isDefaultND` is PG's `SELFLAG_USED_DEFAULT` (:2592): a guessed ndistinct is
// replaced by `calls`, which drives the hit ratio to zero and makes the wrapped
// path strictly more expensive than the one it wraps.
func costMemoizeRescan(cp costParams, inner Cost, tuples, calls, ndistinct float64, isDefaultND bool, ncols, nkeys, width int, keyWidth float64) (Cost, int64) {
	if calls < 1 {
		calls = 1
	}
	if tuples < 0 {
		tuples = 0
	}

	// M0139-0007b's PG currency, promoted by M0147-0022:
	// PG prices the cached tuple bytes with `relation_byte_size(tuples,
	// width)` + `ExecEstimateCacheEntryOverheadBytes(tuples)`
	// (costsize.c:2565-2566), where `width` is the PG-equivalent pathtarget
	// width, not goopg's Datum/kvcache entry size.
	//
	// The per-key term (M0139-0007c) tracks the SAME currency choice as the
	// tuple-bytes term beside it: `keyWidth` (the caller's ported
	// `get_expr_width` sum, `memoizeKeyWidths`) whenever `pgRelationByteSize`
	// succeeds — if that substitution declines (no usable width), both terms
	// fall back to goopg's own `hashsize.EntryBytes` ruler together, never a
	// PG per-key width paired with a goopg tuple width or vice versa.
	var tupleBytes, perKeyBytes float64
	if pgBytes, ok := pgRelationByteSize(tuples, width); ok {
		tupleBytes = pgBytes + pgMemoizeEntryOverheadBytes(tuples)
		perKeyBytes = keyWidth
	} else {
		tupleBytes = hashsize.EntryBytes(ncols, 0)*tuples + memoizeEntryOverheadBytes(tuples)
		perKeyBytes = hashsize.EntryBytes(nkeys, 0)
	}

	estEntryBytes := tupleBytes + perKeyBytes
	if estEntryBytes < memoizeMinEntryBytes {
		estEntryBytes = memoizeMinEntryBytes
	}
	estCacheEntries := math.Floor(float64(hashsize.EffectiveMemLimit(cp.workMem)) / estEntryBytes)
	if estCacheEntries < memoizeMinCacheEntries {
		estCacheEntries = memoizeMinCacheEntries
	}

	if isDefaultND {
		ndistinct = calls
	}
	if ndistinct > calls {
		ndistinct = calls
	}
	if ndistinct < 1 {
		ndistinct = 1
	}

	evictRatio := 1.0 - math.Min(estCacheEntries, ndistinct)/ndistinct
	hitRatio := ((calls - ndistinct) / calls) *
		(estCacheEntries / math.Max(ndistinct, estCacheEntries))
	// PG asserts this range rather than clamping; goopg clamps, because the
	// inputs above are estimates from a statistics store that a user can make
	// arbitrary with a hand-written `pg_statistic` row, and a planner must not
	// panic on one.
	hitRatio = math.Max(0, math.Min(1, hitRatio))

	total := inner.Total*(1.0-hitRatio) + cp.cpuOperatorCost
	total += cp.cpuTupleCost * evictRatio
	total += cp.cpuOperatorCost / 10.0 * evictRatio * tuples
	total += cp.cpuTupleCost + cp.cpuOperatorCost*tuples

	startup := inner.Startup*(1.0-hitRatio) + cp.cpuTupleCost

	est := math.Min(math.Min(ndistinct, estCacheEntries), memoizeMaxEstEntriesPG)
	return Cost{Startup: startup, Total: total}, int64(est)
}

// getMemoizePath is `get_memoize_path` (joinpath.c:674): the eligibility
// gauntlet, then the cost. It returns nil — PG's NULL — when the cache is not
// usable, and the caller simply proceeds with the unwrapped inner.
//
// PG's gates, in PG's order, with the ones that are vacuous in goopg's searched
// shape named rather than dropped (a vacuous gate that is not written down is
// indistinguishable from a forgotten one the day 03 §4.4's pin is relaxed):
//
//  1. `enable_memoize` — the statement's `cp.enableMemoize`, the SAME setting
//     the legacy insertion rule receives, so `SET enable_memoize = off` kills
//     both arms.
//  2. `outer_path->parent->rows < 2` (:696): with one outer row every probe is
//     a first probe and a cache is pure overhead.
//  3. LATERAL cache keys (`extract_lateral_vars_from_PHVs`, :704): goopg's
//     searched shape has no LATERAL — 03 §4.4 pins every LATERAL construct
//     outside the search as an opaque initial rel — so the lateral half of the
//     key set is empty and the parameterised clauses are the whole of it.
//  4. no cache key at all (:711): for goopg that is an inner with no
//     `IndexClauses`, i.e. an unparameterised path, which `addNLIPaths` has
//     already excluded.
//  5. SEMI/ANTI without `inner_unique` (:726): nliMemoizeCandidate.
//  6. the `inner_unique` ppi-serial coverage test (:752): applied by the NLI
//     arm's caller (nliMemoizeCandidate, M0146-0222), which holds the pair's
//     extra->inner_unique (extraInnerUnique) and its residual join clauses.
//  7. volatile functions in the inner's target list, base restrictions, or
//     parameterised clauses (:773-799): subsumed by the key-shape test below —
//     every cache key must be a bare `*ColumnRef`, and a column reference is
//     never volatile — together with the fact that goopg's parameterised index
//     leaf is a bare `*IndexScan` with no filter of its own
//     (`addParameterizedIndexPaths` declines a wrapped leaf, P5.5-e-ii-b).
//  8. `paraminfo_get_equal_hashops` (:802): every key must be hashable. goopg's
//     memoize cache keys on `Datum` values through `kvcache`, and the shape it
//     can key on is the bare outer column (the test the deleted legacy
//     `maybeAttachMemoize` also applied, M0147-0051).
//
// PG's `binary_mode` has no goopg counterpart: `kvcache` compares Datums by
// their encoded form, which is the binary comparison PG switches into, so goopg
// is unconditionally in the strict mode and never in the "logical" one. That is
// a superset of what PG guarantees here, never a subset. Ledgered.
//
// leafQuals are the join clauses that a LATERAL leaf checks itself
// (createNestLoopLateralPlan).
func getMemoizePath(s *searchCtx, outer *RelOptInfo, outerPath, innerPath *Path, leafQuals []*restrictInfo, cp costParams) *Path {
	// take2 P2-02c: the per-STATEMENT setting, not a process global (the
	// GOOPG_MEMOIZE global was retired at M0147-0044).
	if !cp.enableMemoize {
		return nil
	}
	if outerPath == nil || innerPath == nil || outer == nil {
		return nil
	}
	// Gate 2. PG reads the outer REL's rows (`outer_path->parent->rows`), not
	// the path's, and the difference is real for a parameterised outer — which
	// `addNLIPaths` has already refused, so the two agree here. The rel is used
	// because that is what PG uses.
	if outer.Rows < memoizeMinCallsForCache {
		return nil
	}
	// Gates 4, 7 and 8: the cache keys are the probe's own bound expressions,
	// and each must be a bare column of the outer.
	keys, binary, ok := memoizeCacheKeys(s, innerPath, outer.Relids, leafQuals)
	if !ok || s.scanIsVolatile(innerPath) {
		return nil
	}

	ndistinct, isDefault := memoizeKeyNDistinct(s, keys)
	// `calls` is the OUTER PATH's row count, not the rel's: PG passes
	// `outer_path->rows` to create_memoize_path
	// (postgres/src/backend/optimizer/path/joinpath.c:812-819, stored as
	// `mpath->calls`, pathnode.c:1693, read by cost_memoize_rescan,
	// costsize.c:2549). Gate 2 above reads the rel on purpose; this does not.
	// The two differ for a PARTIAL outer, whose rows are per worker: with the
	// rel's count, each worker's cache looked 3-4x more reused than it can
	// be, and TPC-H Q3's partial Memoize nested loop undercut PG's Parallel
	// Hash Join (M0146-0005).
	rescan, est := costMemoizeRescan(cp, innerPath.Cost, innerPath.Rows, outerPath.Rows,
		// R121 Slice A(ii): was relNCols(innerPath.Rel) -- a DIRECT rel read
		// that bypassed pathNCols and so could never see any narrowing. It is
		// also the contract Path.NCols' own doc states ("read them through
		// pathNCols ..., never directly").
		//
		// UNCONDITIONAL. Cost-input narrowing has been unconditional since
		// M0147-0041 (default ON since R128), so narrowing normally DOES reach
		// pathNCols here. The invariant below covers a rel that declines to
		// narrow (and the un-narrowed test seam):
		// with no narrowing the ONLY writer of Path.NCols is
		// pathindexonly.go, and getMemoizePath cannot reach here on an
		// index-only inner -- memoizeCacheKeys returns (nil,false) when
		// len(innerPath.IndexClauses)==0, and the index-only producer emits
		// the full-index-scan shape with no index clauses (its partial twin is
		// a struct copy of the same). Pinned by
		// TestGetMemoizePathDeclinesIndexOnlyInner: if a parameterised
		// index-only path is ever added, that pin fails rather than the
		// narrowing-off arm silently re-pricing.
		ndistinct, isDefault, pathNCols(innerPath), len(keys), pathWidth(innerPath),
		memoizeKeyWidths(s, keys))

	mp := &Path{
		Kind: PathMemoize,
		// The wrapper stands for the same relation, the same rows and the same
		// parameterisation as what it wraps — `create_memoize_path`
		// (pathnode.c) copies `parent`, `param_info` and `rows` from the
		// subpath, and its first-scan costs are the subpath's plus one
		// cpu_tuple_cost ("a small additional charge for caching the first
		// entry"). The RESCAN cost is the number this path exists to carry.
		// The extra startup is what keeps PG's plain parameterised probe,
		// filed first, the incumbent when its Memoize twin ties it within
		// STD_FUZZ_FACTOR (TPC-DS Q8's store probe, M0146-0005ea).
		Rel:           innerPath.Rel,
		Rows:          innerPath.Rows,
		Cost:          Cost{Startup: innerPath.Cost.Startup + cp.cpuTupleCost, Total: innerPath.Cost.Total + cp.cpuTupleCost},
		Pathkeys:      innerPath.Pathkeys,
		RequiredOuter: innerPath.RequiredOuter,
		DisabledNodes: innerPath.DisabledNodes,
		Children:      []*Path{innerPath},
		MemoizeInfo:   &memoizePathInfo{estEntries: est, rescan: rescan, keys: keys, binary: binary},
		// create_memoize_path (pathnode.c:1694): `subpath->parallel_safe`.
		// C-19a.
		ParallelSafe: innerPath.ParallelSafe,
	}
	// R121 Slice A(ii): Memoize is a single-child WRAPPER (same rel, same
	// rows, same parameterisation), not a join — it emits its child's row.
	inheritNarrowedWidths(mp, innerPath)
	return mp
}

// memoizeCacheKeys is `paraminfo_get_equal_hashops` (joinpath.c:438): the outer
// sides of all clauses that the parameterised inner path checks. A clause that is no
// comparison of the two sides, or a type without hashing, makes it fail. binary is
// binary_mode: a clause whose operator is no hashable `=` may tell values apart that
// are equal. A LATERAL leaf adds what it reads of the outer row, always in binary
// mode.
func memoizeCacheKeys(s *searchCtx, innerPath *Path, outerRelids RelSet, leafQuals []*restrictInfo) (keys []memoizeKey, binary, ok bool) {
	if s == nil || innerPath == nil {
		return nil, false, false
	}
	add := func(e Expr, relids RelSet, ri *restrictInfo) bool {
		if e == nil || relids == 0 || exprCarriesSublink(e) || !groupingExprHashable(e) {
			return false
		}
		binary = binary || !ri.isEquijoin
		for _, k := range keys {
			if exprEqual(k.expr, e) {
				return true
			}
		}
		keys = append(keys, memoizeKey{e, relids})
		return true
	}
	// clause_sides_match_join
	addClause := func(ri *restrictInfo, inner RelSet) bool {
		left, right, l, r := ri.leftKey, ri.rightKey, ri.leftRelids, ri.rightRelids
		if !ri.isEquijoin {
			b, isBinary := ri.clause.(*BinaryOp)
			if !isBinary {
				return false
			}
			left, right, l, r = b.Left, b.Right, ri.opLeftRelids, ri.opRightRelids
		}
		switch {
		case l != 0 && relsSubset(l, outerRelids) && r == inner:
			return add(left, l, ri)
		case r != 0 && relsSubset(r, outerRelids) && l == inner:
			return add(right, r, ri)
		}
		return false
	}
	var collect func(p *Path) bool
	collect = func(p *Path) bool {
		switch {
		case p == nil:
			return false
		case p.Kind == PathParamAppend:
			for _, c := range p.Children {
				if !collect(c) {
					return false
				}
			}
			return true
		case p.Kind == PathBitmapHeapScan:
			ip := paramProbeIndexPath(p)
			return ip != nil && collect(ip)
		case p.Kind == PathForeign && p.fdwParam != nil:
			for _, jc := range p.fdwParam.Clauses {
				if !addClause(jc.ri, p.Rel.Relids) {
					return false
				}
			}
			return true
		}
		if refs := s.lateralLeafKeys(p); refs != nil {
			for _, ri := range leafQuals {
				if !addClause(ri, p.Rel.Relids) {
					return false
				}
			}
			binary = true
			for _, cr := range refs {
				relids, known := relidsOfExpr(cr, s.itemSpans)
				if !known || !relsSubset(relids, outerRelids) || !groupingExprHashable(cr) {
					return false
				}
				if !slices.ContainsFunc(keys, func(k memoizeKey) bool { return exprEqual(k.expr, cr) }) {
					keys = append(keys, memoizeKey{cr, relids})
				}
			}
			return true
		}
		for _, c := range p.IndexClauses {
			if c.ri == nil || !add(c.key, memoizeKeyRelids(c, outerRelids), c.ri) {
				return false
			}
		}
		return len(p.IndexClauses) > 0
	}
	if !collect(innerPath) || len(keys) == 0 {
		return nil, false, false
	}
	return keys, binary, true
}

// scanIsVolatile says whether the scan p has a volatile function, which a cache hit
// would not call. PostgreSQL does not look into a subquery.
func (s *searchCtx) scanIsVolatile(p *Path) bool {
	rel := p.Rel
	if rel == nil {
		return false
	}
	leaf := rel.baseLeaf
	if leaf == nil {
		leaf = p.node
	}
	if leaf == nil {
		return false
	}
	v, known := s.volatileScans[rel]
	if !known {
		v = planHasVolatileExpr(leaf, s.cat)
		if s.volatileScans == nil {
			s.volatileScans = map[*RelOptInfo]bool{}
		}
		s.volatileScans[rel] = v
	}
	return v
}

// lateralLeafKeys is extract_lateral_vars_from_PHVs and lateral_vars: the columns
// that the LATERAL leaf p reads of its siblings, in the coordinates of the search.
// It is nil for any other path.
func (s *searchCtx) lateralLeafKeys(p *Path) []*ColumnRef {
	if p.Kind != PathPrebuilt || p.RequiredOuter == 0 || len(p.IndexClauses) > 0 {
		return nil
	}
	keys, known := s.lateralKeys[p.Rel]
	if known {
		return keys
	}
	seen := map[int]bool{}
	r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		if o, isOuter := e.(*OuterColumnRef); isOuter && o.Level == depth+1 && !seen[o.Index] {
			seen[o.Index] = true
			keys = append(keys, &ColumnRef{pos: o.pos, Index: o.Index, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx})
		}
		return e, false
	})
	r.node(p.node, 0)
	if r.failed {
		keys = nil
	}
	if s.lateralKeys == nil {
		s.lateralKeys = map[*RelOptInfo][]*ColumnRef{}
	}
	s.lateralKeys[p.Rel] = keys
	return keys
}

// memoizeKeyRelids answers which relation a probe key belongs to, by taking the
// side of the clause that the outer supplies.
//
// It is a lookup rather than a `pull_varnos`: `restrictInfo` already carries the
// per-side relsets the whole search reasons with, so re-deriving them from the
// expression would create a second answer that could disagree with the one
// `addNLIPaths` admitted the pair on.
func memoizeKeyRelids(c indexPathClause, outerRelids RelSet) RelSet {
	if c.ri == nil {
		return 0
	}
	if relsSubset(c.ri.leftRelids, outerRelids) && c.ri.leftRelids != 0 {
		return c.ri.leftRelids
	}
	if relsSubset(c.ri.rightRelids, outerRelids) && c.ri.rightRelids != 0 {
		return c.ri.rightRelids
	}
	return 0
}

// memoizeKeyNDistinct is `estimate_num_groups` over the cache keys
// (selfuncs.c:3449), which `cost_memoize_rescan` calls with `calls` as the
// input row count (costsize.c:2581).
//
// The combination rule for a multi-column key is PG's own and is worth naming
// because it reads backwards: `estimate_num_groups` MULTIPLIES the per-column
// counts (selfuncs.c:3861), on the assumption that the columns are independent,
// and then clamps to the input row count. Multiplying is the CONSERVATIVE
// direction here — more distinct parameter sets means a lower hit ratio means a
// less attractive cache — which is the opposite of its effect on a GROUP BY
// estimate, and is why the same formula is right in both places.
//
// The keys are grouped by base relation, as upstream groups its Vars, and each
// relation's product takes upstream's two per-relation corrections
// (M0146-0199):
//
//   - the clamp to the relation's tuples, or a tenth of them when it
//     contributes several keys, never below the largest single ndistinct;
//   - the Yao/Dell'Era restriction term when the relation is filtered
//     (`rel->rows < rel->tuples`): p of N rows drawn from n distinct values
//     carry n·(1 - ((N-p)/N)^(N/n)) of them. Without it a key column of a
//     restricted outer kept the table-wide count, which the `calls` clamp
//     then pinned at `calls` — hit ratio 0 — where PG sees a few repeats
//     (TPC-DS SF1 Q32: catalog_sales filtered to 88 rows, cs_sold_date_sk
//     1830 distinct of 1.44M → 86, so PG's Memoize over the date_dim probe
//     wins by 1.3%).
//
// A key repeated in the list is counted once, as `add_unique_group_var`
// does. The multivariate-ndistinct lookup (`estimate_multivariate_ndistinct`)
// is not consulted here; the GROUP BY port's exact-set cut
// (`groupComboNDistinct`) is the one place goopg has it.
//
// The second return is PG's `SELFLAG_USED_DEFAULT`, and it is sticky: if ANY
// key column fell back on a default, the whole estimate is a guess and
// `costMemoizeRescan` replaces it with `calls`.
func memoizeKeyNDistinct(s *searchCtx, keys []memoizeKey) (float64, bool) {
	type owner struct {
		rel int
		src int16 // a relation inside a sub-problem
	}
	type relKeys struct {
		tuples, rows float64
		nds          []float64
	}
	anyDefault := false
	numdistinct := 1.0
	var order []owner
	byRel := map[owner]*relKeys{}
	seen := map[string]bool{}
	for _, c := range memoizeKeyColumns(s, keys) {
		v := s.examineJoinVar(c.cr, c.relids)
		colND, isDefault := getVariableNumDistinct(v)
		if isDefault {
			anyDefault = true
		}
		rel, _, ok := s.resolveJoinVarColumn(c.cr, c.relids)
		if !ok && (v.tuples <= 0 || relLevel(c.relids) != 1) {
			// No single base relation to group under: the key multiplies in
			// alone.
			numdistinct *= colND
			continue
		}
		i := owner{rel: rel, src: -1}
		if !ok {
			i = owner{rel: bits.TrailingZeros32(uint32(c.relids)), src: c.cr.SourceTableIdx}
		}
		dup := fmt.Sprint(i, c.cr.Name)
		if seen[dup] {
			continue
		}
		seen[dup] = true
		rk := byRel[i]
		if rk == nil {
			rk = &relKeys{tuples: v.tuples, rows: v.rows}
			byRel[i] = rk
			order = append(order, i)
		}
		rk.nds = append(rk.nds, colND)
	}
	for _, i := range order {
		rk := byRel[i]
		reldistinct, relmax := 1.0, 1.0
		for _, nd := range rk.nds {
			reldistinct *= nd
			if relmax < nd {
				relmax = nd
			}
		}
		if rk.tuples <= 0 {
			// "Sanity check --- don't divide by zero if empty relation":
			// upstream skips the relation's whole contribution.
			continue
		}
		clamp := rk.tuples
		if len(rk.nds) > 1 {
			clamp *= 0.1
			if clamp < relmax {
				clamp = math.Min(relmax, rk.tuples)
			}
		}
		if reldistinct > clamp {
			reldistinct = clamp
		}
		if reldistinct > 0 && rk.rows > 0 && rk.rows < rk.tuples {
			reldistinct *= 1 - math.Pow((rk.tuples-rk.rows)/rk.tuples, rk.tuples/reldistinct)
		}
		numdistinct *= clampRowEstF(reldistinct)
	}
	numdistinct = math.Ceil(numdistinct)
	if numdistinct < 1 {
		numdistinct = 1
	}
	return numdistinct, anyDefault
}

// memoizeKeyColumn is a column in a cache key and its relation.
type memoizeKeyColumn struct {
	cr     *ColumnRef
	relids RelSet
}

// memoizeKeyColumns are the columns of the cache keys: estimate_num_groups takes the
// Vars of an expression that has no statistics (pull_var_clause).
func memoizeKeyColumns(s *searchCtx, keys []memoizeKey) []memoizeKeyColumn {
	var out []memoizeKeyColumn
	for _, k := range keys {
		walkExprRefs(k.expr, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
			if cr, ok := n.(*ColumnRef); ok {
				out = append(out, memoizeKeyColumn{cr, s.columnRelids(cr, k.relids)})
			}
			return true
		}})
	}
	return out
}

// memoizeKeyWidths is PG's `get_expr_width` (costsize.c:6404) summed over
// `mpath->param_exprs` (costsize.c:2574-2575) — M0139-0007c's port. Every key
// `memoizeCacheKeys` admits is a bare `*ColumnRef` (the type assertion at its
// own loop), so `get_expr_width`'s Var arm is the only one reachable here: try
// the column's ANALYZEd average width first (PG's `RelOptInfo.attr_widths`
// cache, `columnStatsByName`'s `AvgWidth`, read through `examineJoinVar` the
// same way `memoizeKeyNDistinct` above reads `stats` for ndistinct), and fall
// back to the type's average width (`get_typavgwidth`, `typeWidth` — already
// shared by every other width consumer in this package) only when there is no
// statistic or it is non-positive, exactly PG's own fallback order.
func memoizeKeyWidths(s *searchCtx, keys []memoizeKey) float64 {
	var sum float64
	for _, k := range keys {
		cr, ok := k.expr.(*ColumnRef)
		if !ok {
			// get_expr_width's last arm: the width of the type.
			sum += float64(typeWidth(exprType(k.expr)))
			continue
		}
		if v := s.examineJoinVar(k.expr, k.relids); v.stats != nil && v.stats.AvgWidth > 0 {
			sum += v.stats.AvgWidth
			continue
		}
		sum += float64(typeWidth(cr.Type))
	}
	return sum
}

// pathRescanTotal is `cost_rescan` (costsize.c:4700) reduced to the two cases
// goopg's searched inner paths can be: a memoize wrapper, whose rescan is the
// cached one, and everything else, which caches nothing between rescans and
// therefore costs its own total every time (costsize.c:4577, the default arm PG
// takes for an index scan).
//
// It exists so `addNLIPaths` has ONE expression for "what does re-running this
// inner cost", rather than a conditional at each call site that could be
// updated in one place and not the other.
//
// EX3-03 cut 1 (§2.5 resolution — DOCUMENTED, not threaded): this helper is
// TEST-ONLY (sole callers: joinpathsmemoize_test.go); production rescan
// pricing takes an explicit cp via nestLoopInnerRescanCost below. The
// hard-wired defaultCostParams() here is a latent 1GiB trap: wiring this
// into a production path would silently reintroduce the planner/executor
// work_mem disagreement. Either thread cp through it or delete it before
// any production caller appears — the F7 grep-gate in
// settings_propagation_test.go fails the build if a fourth production
// defaultCostParams caller shows up.
func pathRescanTotal(p *Path) float64 {
	st, tot := pathRescanCost(p, defaultCostParams())
	_ = st
	return tot
}

// pathRescanCost is `cost_rescan` (costsize.c:4638): what it costs to run this
// path AGAIN, which for several node types is far less than running it the
// first time. take2 P2-07.
//
// Before this, every rescan but Memoize's was priced at the path's full
// total_cost — startup included, on every outer row. A nested loop over an
// inner that materialises (a Sort, say) was therefore charged its build cost
// once per outer row, when re-reading stored tuples is all that actually
// happens. That is a one-directional error: it can only make a nested loop look
// too EXPENSIVE, so the shapes it suppressed were never seen.
//
//	T_Material / T_Sort — "even cheaper to rescan than the ones above. We
//	charge only cpu_operator_cost per tuple" (costsize.c:4703-4712), plus a
//	re-read charge when the sort spills.
//	default — the path is re-executed from scratch: (startup, total) unchanged.
func pathRescanCost(p *Path, cp costParams) (startup, total float64) {
	if p == nil {
		return 0, 0
	}
	switch {
	case p.Kind == PathMemoize && p.MemoizeInfo != nil:
		return p.MemoizeInfo.rescan.Startup, p.MemoizeInfo.rescan.Total
	case p.Kind == PathSort, p.Kind == PathMaterial:
		// cost_rescan's shared T_Material/T_Sort arm (costsize.c:4703-4729):
		// `cpu_operator_cost` per tuple, no startup, plus a re-read charge
		// when the buffer spilled. materialRescanCost holds the expression so
		// the two kinds cannot drift.
		return 0, materialRescanCost(cp, p.Rows, pathAvgVarBytes(p), pathNCols(p))
	}
	switch leaf := pathLeafNode(p); {
	case isTuplestoreScanNode(leaf):
		// T_CteScan / T_WorkTableScan (costsize.c:4678-4700): the result sits
		// in a tuplestore after the first pass, so a rescan re-reads it at
		// cpu_tuple_cost per tuple (not cpu_operator_cost — unlike Material,
		// the scan still filters and projects), plus a re-read charge when
		// the store spilled.
		return 0, tuplestoreRescanCost(cp, p.Rows, pathAvgVarBytes(p), pathNCols(p))
	case isFunctionScanNode(leaf):
		// T_FunctionScan (costsize.c:4647-4658): the function runs to
		// completion into a tuplestore on the first pass, so its eval cost —
		// all startup — is not paid again; the run cost is.
		return 0, p.Cost.Total - p.Cost.Startup
	}
	// default — including PG's single-batch T_HashJoin arm, which needs the
	// path's batch count that goopg's hash-join Path does not carry
	// (deferral ledger, M0146-0010).
	return p.Cost.Startup, p.Cost.Total
}

// tuplestoreRescanCost is cost_rescan's T_CteScan/T_WorkTableScan expression
// (costsize.c:4684-4697) — materialRescanCost's shape at cpu_tuple_cost.
func tuplestoreRescanCost(cp costParams, rows, avgVarBytes float64, ncols int) float64 {
	run := cp.cpuTupleCost * rows
	if nbytes := relationByteSize(rows, avgVarBytes, ncols); nbytes > float64(cp.workMem) {
		run += cp.seqPageCost * math.Ceil(nbytes/blockSizeBytes)
	}
	return run
}

// relationByteSize is `relation_byte_size` (costsize.c): rows x per-tuple
// width, the same figure the sort and hash sizing already solve for.
func relationByteSize(rows, avgVarBytes float64, ncols int) float64 {
	w := avgVarBytes
	if w <= 0 {
		// No width stats: fall back to the column count at the same per-column
		// figure hashsize.EntryBytes assumes, rather than inventing a second
		// width model.
		w = float64(ncols) * 8
	}
	return rows * w
}

// M0146-0010 retired the two helpers that used to sit here
// (`nestLoopInnerRescanCost` / `nestLoopInnerRescanStartup`, take2 P2-06 and
// R69 slice (a)): they fused PG's materialise-election into the pricing of
// EVERY inner, which was right only while the executor materialised
// unconditionally and no PathMaterial existed. Both call sites now read
// `pathRescanCost` directly — `cost_rescan` per candidate, with the
// PathMaterial arm answering the replay price for the materialised form —
// and the build half moved into the PathMaterial's own Cost via
// costMaterial (materialize.go), where PG keeps it (costsize.c:2485).

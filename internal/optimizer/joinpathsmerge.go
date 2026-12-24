package optimizer

// M0127-P5.4c-i — `sort_inner_and_outer` (joinpath.c:1357): the merge arm that
// assumes a sort is required and pays for it, which is the only merge arm that
// can exist before any path in the search carries an ordering of its own.
//
// PG oracle: `sort_inner_and_outer` (joinpath.c:1357), `try_mergejoin_path`
// (:1029), `select_outer_pathkeys_for_merge` (pathkeys.c:1659),
// `make_inner_pathkeys_for_merge` (pathkeys.c:1858), `build_join_pathkeys`
// (pathkeys.c:1295), `create_sort_path` / `cost_sort` (costsize.c:2144).
// Design: leftdeep-joins 03 §5.3, 04 §4.
//
// Why this is the FIRST half of P5.4c and not the whole of it. PG has two merge
// arms and they need different things:
//
//   - `sort_inner_and_outer` takes the two cheapest-total paths and sorts BOTH.
//     It needs nothing from the inputs — no ordered path has to exist anywhere —
//     so it is expressible today, in full, against the search as it stands.
//   - `generate_mergejoin_paths` (joinpath.c:1564), inside `match_unsorted_outer`,
//     exploits an outer that is ALREADY ordered, and truncates the mergeclause
//     list to find a cheaper inner. It is dead code until some path carries
//     pathkeys — which today no path does, because `generateScanPaths` emits only
//     seq scans and `pathparamindex.go`'s index paths do not yet record the
//     index's ordering. That is P5.4c-ii's, together with the jointype gauntlet
//     and the FULL-without-usable-clause error contract, both of which stay
//     unreachable while 03 §4.4 pins every non-INNER construct outside the
//     search.
//
// Splitting there keeps this slice falsifiable on its own: every path it emits
// is a path PG would emit for the same pair, and the sort it charges for is a
// sort PG would charge for.
//
// Live since M0127-P5.9 (2026-08-06): `sortInnerAndOuter` is called from
// `addPathsToJoinrel` (joinpaths.go:188) and `GOOPG_PGSHAPED_DP` defaults ON,
// so the merge paths this file emits DO compete for production plans.
// Validated by `joinpathsmerge_test.go`, no longer in isolation.

// mergeKeyGroup is one distinct sort key of a merge join, together with every
// clause that key serves.
//
// The grouping is PG's, and it is not a tidiness measure. PG builds the outer
// pathkey list from the mergeclauses' EQUIVALENCE CLASSES and drops duplicates
// (`select_outer_pathkeys_for_merge`, pathkeys.c:1697-1704), so two clauses in
// one class contribute ONE pathkey while both remain mergeclauses. Concretely:
// at the pair ({a,b}, {c}) with `a.x = c.x` and `b.x = c.x`, the two clauses are
// transitively one restriction, `a.x = b.x` already holds inside the outer, and
// sorting the outer by `a.x` therefore sorts it by `b.x` too. Emitting two
// pathkeys would charge for a two-column sort where one column does the work,
// and would then fail to match a one-column ordered input.
//
// goopg's `restrictInfo.ecID` is the same fact, so the dedupe carries over
// directly. Clauses with `noEquivClass` fall back to comparing the outer-side
// key EXPRESSION, which is the same statement one level down: two clauses that
// induce the same sort key are one pathkey whether the search knows they are one
// equivalence class or merely sees the same expression. PG never needs that
// fallback because a canonical pathkey is per-EC by construction; goopg's
// pathkeys are syntactic (pathkeys.go, design ch. 04 §2.1) and so can collide
// without the classifier having said so.
import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

type mergeKeyGroup struct {
	outerKey PathKey
	innerKey PathKey
	clauses  []*restrictInfo
}

// mergeKeyGroups turns the pair's usable equalities into the ordered key groups
// a merge join sorts on, oriented so that `outerKey` is always computable on the
// outer side.
//
// `keys` is `splitJoinClauses`' key half, so every clause here has already
// passed `clause_sides_match_join` — its two operands land on opposite sides.
// That is exactly PG's mergeclause precondition minus the operator's
// `mergeopfamilies` test, which goopg cannot ask because it has no operator
// catalogue at this seam; `isEquijoin` is the standing analogue (the same one
// the hash arm uses) and the gap is ledgered.
//
// Orientation matters because the clause records `left`/`right` as the
// expression writer wrote them, and either side may be the outer at this pair.
// `select_mergejoin_clauses` records that per clause in `outer_is_left`
// (joinpath.c:2258); here it is recomputed per pair for the same reason
// `isKeyableFor` is — the same clause faces the other way at a different pair.
func mergeKeyGroups(keys []*restrictInfo, outer RelSet) []mergeKeyGroup {
	var groups []mergeKeyGroup
	// Index of the group already emitted for an equivalence class. Only
	// populated for real classes; `noEquivClass` clauses fall through to the
	// expression comparison below.
	byEC := map[int]int{}

	for _, ri := range keys {
		if ri == nil || ri.leftKey == nil || ri.rightKey == nil {
			// A key clause with no recorded operand split cannot be a merge
			// key: there is no expression to sort on. `isEquijoin` is set only
			// alongside both operands, so this is a broken restrictInfo rather
			// than a shape, and skipping it here would silently drop the qual.
			// Refusing the whole arm keeps the clause where it already is — a
			// hash key and/or a residual on the other arms' paths.
			return nil
		}
		outerExpr, innerExpr := ri.mergeKeys()
		if !relsSubset(ri.leftRelids, outer) {
			outerExpr, innerExpr = innerExpr, outerExpr
		}

		if ri.ecID != noEquivClass {
			if g, ok := byEC[ri.ecID]; ok {
				groups[g].clauses = append(groups[g].clauses, ri)
				continue
			}
		}
		// PG's `pathkey_is_redundant` check in `make_inner_pathkeys_for_merge`
		// (pathkeys.c:1918), reached here through expression identity.
		if g := indexOfOuterKey(groups, outerExpr); g >= 0 {
			groups[g].clauses = append(groups[g].clauses, ri)
			continue
		}

		if ri.ecID != noEquivClass {
			byEC[ri.ecID] = len(groups)
		}
		groups = append(groups, mergeKeyGroup{
			// `make_canonical_pathkey(..., COMPARE_LT, false)`
			// (pathkeys.c:1819): ascending, nulls last. A merge join needs only
			// that the two sides AGREE on an ordering, so PG picks the default
			// one and `make_inner_pathkeys_for_merge` copies the outer
			// pathkey's direction and null placement to the inner (:1911-1915).
			outerKey: PathKey{Expr: outerExpr, SortAsc: true, NullsFirst: false},
			innerKey: PathKey{Expr: innerExpr, SortAsc: true, NullsFirst: false},
			clauses:  []*restrictInfo{ri},
		})
	}
	return groups
}

// indexOfOuterKey finds the group already sorting on `expr`, or -1.
func indexOfOuterKey(groups []mergeKeyGroup, expr Expr) int {
	for i := range groups {
		if exprEqual(groups[i].outerKey.Expr, expr) {
			return i
		}
	}
	return -1
}

// mergeInnerExpr re-derives one clause's INNER-side operand at this pair, the
// mirror of the orientation `mergeKeyGroups` computes for the outer side. It is
// recomputed rather than stored for the same reason the orientation itself is:
// the same clause faces the other way at a different pair.
func mergeInnerExpr(ri *restrictInfo, outer RelSet) Expr {
	if ri == nil || ri.leftKey == nil || ri.rightKey == nil {
		return nil
	}
	left, right := ri.mergeKeys()
	if relsSubset(ri.leftRelids, outer) {
		return right
	}
	return left
}

// mergeInnerSortKeys is `make_inner_pathkeys_for_merge` (pathkeys.c:1858): the
// ordering the INNER input must deliver, derived from the merge clauses and the
// OUTER pathkey that selected each group.
//
// Two things it does that a naive "one inner key per group" does not, and both
// are the difference between a valid merge and a wrong one:
//
//   - It emits one key per DISTINCT inner operand, not one per group. A group is
//     one outer sort key, and PG is explicit that several clauses on one outer
//     key may carry different inner operands ("multiple matching clauses might
//     have different ECs on the other side", `find_mergeclauses_for_outer_pathkeys`,
//     pathkeys.c:1670-1674) — `a.x = c.x AND a.x = c.y` is one outer key `a.x`
//     and two inner keys. Both clauses stay merge clauses, so the merge compares
//     on both; an inner sorted only by `c.x` would then be fed to an operator
//     that expects `(c.x, c.y)` order. Sorting the outer by `a.x` orders it by
//     `(a.x, a.x)` for free, which is why the two lists legitimately differ in
//     LENGTH — PG carries `outersortkeys` and `innersortkeys` as independent
//     lists for exactly this reason.
//   - It copies the direction and null placement from the OUTER pathkey
//     (:1911-1915) rather than assuming ascending/nulls-last. A merge join needs
//     only that the two sides AGREE, so when the outer's ordering is given —
//     P5.4c-ii-c's already-ordered outer, which may be any direction the index
//     provides — the inner must be sorted to match it, not to a default.
//
// `outerKeys[i]` supplies that direction for `groups[i]`; a short list falls back
// to the group's own default, which is what `sort_inner_and_outer` uses (it
// chooses both orderings itself, so they are ascending by construction).
//
// The dedupe is PG's `pathkey_is_redundant` (:1922) reached through pathkey
// identity rather than equivalence-class identity, the same one-level-down
// substitution `mergeKeyGroups` makes.
func mergeInnerSortKeys(groups []mergeKeyGroup, outerKeys []PathKey, outer RelSet) []PathKey {
	var keys []PathKey
	for i, g := range groups {
		dir := g.outerKey
		if i < len(outerKeys) {
			dir = outerKeys[i]
		}
		for _, ri := range g.clauses {
			e := mergeInnerExpr(ri, outer)
			if e == nil {
				continue
			}
			pk := PathKey{Expr: e, SortAsc: dir.SortAsc, NullsFirst: dir.NullsFirst}
			redundant := false
			for _, have := range keys {
				if pathKeyEqual(have, pk) {
					redundant = true
					break
				}
			}
			if !redundant {
				keys = append(keys, pk)
			}
		}
	}
	return keys
}

// sortInnerAndOuter is `sort_inner_and_outer` (joinpath.c:1357): one merge path
// per available sort ordering, each sorting both inputs explicitly.
//
// The loop over orderings is the part that looks like waste and is not. Every
// permutation of the merge keys yields a differently-sorted RESULT at
// essentially the same cost, and this join's result ordering is what decides
// whether a merge one level up needs a sort at all. PG has no basis for choosing
// here, so rather than guess it generates one path per key — that key first, the
// rest in their existing order — which guarantees a one-key merge above can find
// a partner path already sorted the way it needs (:1447-1466). `addPath` keeps
// them all only because their pathkeys are mutually incomparable; on cost alone
// all but one would be pruned.
//
// selectOuterPathkeys orders the base list, so that the first ordering is the most
// promising one.
func sortInnerAndOuter(s *searchCtx, joinrel, outer, inner *RelOptInfo, cp costParams, jt parser.JoinType, innerUnique bool, keys, residual []*restrictInfo, mergeTuplesFor func([]*restrictInfo) float64, scanSelFor func([]*restrictInfo) mergeScanSel, paramSrc RelSet, mu mergeUnique) {
	// "If unique-ification is requested, do it and then handle as a plain
	// inner join" (joinpath.c:1402-1418).
	o, i := outer.CheapestTotal, inner.CheapestTotal
	switch mu.side {
	case uniqueSideOuter:
		o = mu.path
	case uniqueSideInner:
		i = mu.path
	}
	// The partial merge's inner (:1423-1445): never for a unique-ified outer,
	// whose uniqueness a partial outer could not guarantee; for a
	// unique-ified inner, only the unique path itself and only if it is
	// parallel-safe. Nil asks addPartialMergeJoinPath for its own choice.
	partialOK := mu.side != uniqueSideOuter
	var partialInner *Path
	if mu.side == uniqueSideInner {
		partialOK = i != nil && i.ParallelSafe
		partialInner = i
	}
	groups := mergeKeyGroups(keys, outer.Relids)
	if len(groups) == 0 {
		// PG's `if (extra->mergeclause_list == NIL) return` (:1372). A pair
		// with no mergeable equality has no merge path, which is why the
		// unconditional nested loop of `addPathsToJoinrel` is what keeps the
		// pathlist non-empty.
		return
	}
	groups = s.selectOuterPathkeys(groups, joinrel, jt)
	for front := range groups {
		ordered := rotateToFront(groups, front)
		matched := make([]mergeOuterMatch, len(ordered))
		outerKeys := make([]PathKey, len(ordered))
		var mergeClauses []*restrictInfo
		for i, g := range ordered {
			outerKeys[i] = g.outerKey
			mergeClauses = append(mergeClauses, g.clauses...)
			matched[i] = mergeOuterMatch{group: g, outerKey: g.outerKey}
		}
		mergeDesc := mergeDescFor(matched)
		// `make_inner_pathkeys_for_merge` rather than one key per group: a
		// group that serves several clauses with DIFFERENT inner operands owes
		// the inner an ordering on each of them, or the merge compares on a
		// column the inner is not sorted by. See mergeInnerSortKeys.
		innerKeys := mergeInnerSortKeys(ordered, outerKeys, outer.Relids)
		// PG asserts here that the reordering used every mergeclause
		// (`find_mergeclauses_for_outer_pathkeys`, :1500-1501). Building the
		// clause list BY the groups rather than re-deriving it from the
		// pathkeys makes that a property of the construction instead of a
		// check — the groups partition `keys`, so the concatenation is a
		// permutation of it.
		addMergeJoinPath(s, joinrel, o, i, outer, inner, cp, jt, innerUnique, outerKeys, innerKeys, mergeClauses, mergeDesc, residual, mergeTuplesFor, scanSelFor, paramSrc)
		// E-20 Cut 3: PG's `sort_inner_and_outer` loop offers a partial
		// mergejoin per ordering (`cheapest_partial_outer` +
		// `cheapest_safe_inner`, joinpath.c:1535-1545), beside the serial
		// offer above. The delivered ordering here IS the loop's ordering
		// (resultKeys == outerKeys), exactly as the serial call passes.
		if partialOK {
			addPartialMergeJoinPath(s, joinrel, outer, inner, cp, jt, innerUnique, outerKeys, outerKeys, innerKeys, mergeClauses, mergeDesc, residual, mergeTuplesFor, scanSelFor, paramSrc, partialInner)
		}
	}
}

// selectOuterPathkeys is select_outer_pathkeys_for_merge: first the order of the
// query, if the keys have all of it or are all in its beginning, then the keys by
// the number of relations still to be joined on them.
func (s *searchCtx) selectOuterPathkeys(groups []mergeKeyGroup, joinrel *RelOptInfo, jt parser.JoinType) []mergeKeyGroup {
	if s == nil || s.clauses == nil {
		return groups
	}
	u := s.pathkeyUsefulnessFor(joinrel.Relids)
	var out []mergeKeyGroup
	used := make([]bool, len(groups))
	nclauses := 0
	for _, g := range groups {
		nclauses += len(g.clauses)
	}
	complete := true
	for _, pk := range s.queryPathkeys {
		at := slices.IndexFunc(groups, func(g mergeKeyGroup) bool {
			return exprEqual(g.outerKey.Expr, pk.Expr) || u.sameClass(g.outerKey.Expr, pk.Expr)
		})
		if at < 0 || used[at] || pk.NullsFirst && !mergeNullsFirstDeliverable(jt) {
			complete = false
			break
		}
		used[at] = true
		g := groups[at]
		g.outerKey.SortAsc, g.outerKey.NullsFirst = pk.SortAsc, pk.NullsFirst
		g.innerKey.SortAsc, g.innerKey.NullsFirst = pk.SortAsc, pk.NullsFirst
		out = append(out, g)
	}
	if !complete || s.queryPathkeysCut {
		if len(out) == nclauses {
			return out
		}
		out, used = nil, make([]bool, len(groups))
	}
	scores := make([]int, len(groups))
	for i, g := range groups {
		class := u.ecClassOf(g.outerKey.Expr)
		if class < 0 {
			continue
		}
		seen := map[string]bool{}
		for _, m := range u.ecMembers {
			if m.id == class && !relsOverlap(m.relids, joinrel.Relids) && !seen[m.key] {
				seen[m.key] = true
				scores[i]++
			}
		}
	}
	for len(out) < len(groups) {
		best := -1
		for i := range groups {
			if !used[i] && (best < 0 || scores[i] > scores[best]) {
				best = i
			}
		}
		used[best] = true
		out = append(out, groups[best])
	}
	return out
}

// rotateToFront returns `groups` with element `front` moved to the head and the
// rest left in their relative order — PG's `lcons(front_pathkey,
// list_delete_nth_cell(list_copy(all_pathkeys), i))` (joinpath.c:1486-1489).
func rotateToFront(groups []mergeKeyGroup, front int) []mergeKeyGroup {
	out := make([]mergeKeyGroup, 0, len(groups))
	out = append(out, groups[front])
	for i, g := range groups {
		if i != front {
			out = append(out, g)
		}
	}
	return out
}

// addMergeJoinPath is `try_mergejoin_path` (joinpath.c:1029) for one ordering:
// sort whichever inputs are not already ordered, cost the merge, and offer it to
// `addPath`.
//
// Three things it does that are easy to leave out and expensive to leave out:
//
//   - The sort is SKIPPED when the input already delivers the ordering
//     (:1091-1097). Today no path carries pathkeys so the branch never fires,
//     but it is what makes P5.4c-ii's ordered index paths worth anything, and
//     writing it now means that slice adds a producer rather than also having to
//     add the consumer.
//   - A still-parameterised result is refused (:1073-1081) unless this
//     joinrel's `param_source_rels` wants it (C-08 derivation, threaded
//     as `paramSrc`). No goopg-only gate is needed here, unlike the NLI
//     arm, because merge has no `allow_star_schema_join` escape. The two
//     `PATH_PARAM_BY_REL` refusals `sort_inner_and_outer` makes first
//     (:1397-1399) are the caller's: `addPathsToJoinrel` already made
//     them, for both directions, before reaching this arm.
//   - The join's output ordering is the OUTER's ordering (`build_join_pathkeys`,
//     pathkeys.c:1295 — "normally the same as the outer path's keys"). For a
//     merge join over sorted inputs that is exact, and it is the whole reason
//     the ordering loop above exists. PG additionally truncates the list to the
//     pathkeys higher levels could still use (`truncate_useless_pathkeys`);
//     goopg keeps it whole, which can only leave `addPath` distinguishing two
//     paths PG would have merged — more paths considered, never fewer, and
//     never a different winner on cost. Ledgered.
func addMergeJoinPath(s *searchCtx, joinrel *RelOptInfo, o, i *Path, outer, inner *RelOptInfo, cp costParams, jt parser.JoinType, innerUnique bool, outerKeys, innerKeys []PathKey, mergeClauses []*restrictInfo, mergeDesc []bool, residual []*restrictInfo, mergeTuplesFor func([]*restrictInfo) float64, scanSelFor func([]*restrictInfo) mergeScanSel, paramSrc RelSet) {
	if o == nil || i == nil {
		return
	}
	if inc := mergeOuterIncrementalSort(s, o, outerKeys, cp); inc != nil {
		o = inc
	}
	// `sort_inner_and_outer` chooses the result ordering itself, so the outer
	// sort keys ARE the result's pathkeys. The arm that consumes an ordering it
	// did not choose (P5.4c-ii-c) passes a different pair, which is why
	// `tryMergeJoinPath` takes the two separately.
	tryMergeJoinPath(joinrel, o, i, outer.Relids, inner.Relids, cp, jt, innerUnique, outerKeys, outerKeys, innerKeys, mergeClauses, mergeDesc, residual, mergeTuplesFor, scanSelFor, paramSrc)
}

// buildJoinPathkeys is the ONE rule of `build_join_pathkeys` (pathkeys.c:1295)
// that is not "return the outer's keys unchanged": a FULL or RIGHT join
// delivers NO ordering.
//
// The reason is the null-extended rows. A merge join streams the outer in
// order, so an INNER or LEFT join's output is in the outer's order — but a
// FULL or RIGHT join must also emit the inner rows that matched nothing, and
// those are injected wherever the merge happens to reach them, not at the
// position the outer ordering would put them. PG returns NIL and so does this.
//
// Added 2026-09-07 with C-07's seam half, and the timing is the point. Until
// then a merge path's `Pathkeys` were read only INSIDE the search, by another
// merge's sort-skip branch, where an over-claim costs a wrong cost at worst.
// Now the ordering escapes to the ORDERED upper rel and can DELETE the ORDER BY
// Sort, so the same over-claim would be a WRONG ANSWER — rows returned out of
// order with a correct row count, the class that no row-count gate can see.
func buildJoinPathkeys(jt parser.JoinType, outerKeys []PathKey) []PathKey {
	return buildJoinPathkeysFor(nil, jt, outerKeys)
}

// buildJoinPathkeysFor is build_join_pathkeys proper: the rule above, then
// truncate_useless_pathkeys against the joinrel (M0146-0005n).
func buildJoinPathkeysFor(joinrel *RelOptInfo, jt parser.JoinType, outerKeys []PathKey) []PathKey {
	if joinrel != nil {
		return truncateUselessPathkeys(joinrel.usefulKeys, buildJoinPathkeysRule(jt, outerKeys))
	}
	return buildJoinPathkeysRule(jt, outerKeys)
}

// buildJoinPathkeysRule is the FULL/RIGHT rule alone.
func buildJoinPathkeysRule(jt parser.JoinType, outerKeys []PathKey) []PathKey {
	switch jt {
	case parser.JoinFull, parser.JoinRight:
		return nil
	}
	return outerKeys
}

// tryMergeJoinPath is `try_mergejoin_path` proper (joinpath.c:1029) over two
// chosen PATHS, split out of `addMergeJoinPath` by P5.4c-ii-c.
//
// `resultKeys` is `merge_pathkeys` — the ordering the JOIN delivers, which is
// `build_join_pathkeys` of the outer PATH's ordering. It is separate from
// `outerSortKeys` because the two arms disagree about it: `sort_inner_and_outer`
// sorts the outer to an ordering of its own choosing, so they coincide, while
// `generate_mergejoin_paths` takes an outer that is already ordered and merges on
// a PREFIX of that ordering — the result keeps the outer's full, longer ordering,
// which is what lets a merge one level up skip its own sort.
//
// `outerSortKeys` / `innerSortKeys` are PG's `outersortkeys` / `innersortkeys`
// with PG's NIL convention: an empty list means "this side needs no sort". The
// explicit re-check below (:1091-1097) makes passing them harmless either way.
func tryMergeJoinPath(joinrel *RelOptInfo, o, i *Path, outerRelids, innerRelids RelSet, cp costParams, jt parser.JoinType, innerUnique bool, resultKeys, outerSortKeys, innerSortKeys []PathKey, mergeClauses []*restrictInfo, mergeDesc []bool, residual []*restrictInfo, mergeTuplesFor func([]*restrictInfo) float64, scanSelFor func([]*restrictInfo) mergeScanSel, paramSrc RelSet) {
	if o == nil || i == nil {
		return
	}
	// `calc_non_nestloop_required_outer` (:1071): a merge join discharges
	// nothing, so the result is parameterised by the union of its inputs'
	// requirements. Acceptable iff empty or wanted by this joinrel's
	// `param_source_rels` (C-08 derivation, computed once per
	// addPathsToJoinrel call).
	req := calcNonNestloopRequiredOuter(o, i)
	if req != 0 && (!relsOverlap(req, paramSrc) || !paramJoinLeafOK(o) || !paramJoinLeafOK(i)) {
		return
	}

	op, ip := o, i
	if len(outerSortKeys) > 0 && !pathkeysContainedInRel(o.Rel, o.Pathkeys, outerSortKeys) {
		op = sortPathFor(o, outerSortKeys, cp)
	}
	if len(innerSortKeys) > 0 && !pathkeysContainedInRel(i.Rel, i.Pathkeys, innerSortKeys) {
		ip = sortPathFor(i, innerSortKeys, cp)
	}

	// Row counts from the CHILD PATHS (03 §9 rule 3), as everywhere else in
	// path generation. A Sort propagates its subpath's count unchanged, so for
	// a parameterised input this is still the per-parameterisation count —
	// which the refusal above has ruled out UNLESS this joinrel's
	// param_source_rels wants it (C-08). An admitted parameterised merge
	// therefore carries the full `joinrel.Rows` with no `ppi_rows` sizer
	// (an overestimate; ledgered as the merge half of the NLI P5.6
	// deferral).
	// `mergejointuples` (costsize.c:3960-4045), NOT joinrel.Rows.
	//
	// joinrel.Rows is what survives EVERY join clause. The merge operator emits
	// what survives only the MERGE clauses; the `residual` filters the rest
	// afterwards. When the merge uses a strict subset of the equi-clauses the
	// two differ, and charging the smaller under-prices the operator by exactly
	// the residual's selectivity. PG charges the larger:
	//
	//     run_cost += cpu_per_tuple * mergejointuples;   costsize.c:4045
	//
	// TPC-H Q9's `lineitem x partsupp` has two equi-clauses and goopg's merge
	// uses one: it emits 24,989,610 tuples and used to be charged for
	// 6,001,255 — 0.0031 per tuple against a cpu_tuple_cost of 0.01. Since the
	// merge cost is work_mem-independent and the hash cost is not, that
	// undercharge made the merge path win at PostgreSQL's work_mem and lose at
	// goopg's inflated default, which is what made that default load-bearing.
	// impl/FINDING-mergejoin-costed-on-postfilter-rows.md.
	mergeTuples := mergeTuplesFor(mergeClauses)
	scanSel := scanSelFor(mergeClauses)
	// try_mergejoin_path's add_path_precheck on the initial cost
	// (M0146-0231): a path a complete path already dominates on pathkeys and
	// both costs is never built — parallel safety is not consulted, so a
	// parallel-safe loser does not survive to add_path's parallel_safe rule.
	init := mergeJoinInitialCost(op.Cost, ip.Cost, op.Rows, ip.Rows, scanSel)
	if !addPathPrecheck(joinrel, disabledNodesFor(!cp.enableMergeJoin, op, ip), init.Startup, init.Total,
		buildJoinPathkeysFor(joinrel, jt, resultKeys), req) {
		return
	}
	cost, matInner := mergeJoinCost(cp, op.Cost, ip.Cost, op.Rows, ip.Rows, mergeTuples, scanSel,
		mergeInnerFor(ip, ip != i, jt, innerUnique, mergeClauses, residual))
	if matInner && req != 0 {
		return // the Material would keep the rows of the first parameter
	}
	if matInner && ip == i {
		// create_mergejoin_plan's Material above the inner (createplan.c:4659).
		// An explicitly sorted inner PG would also shield (sorted and over
		// work_mem) keeps its re-emitted Sort bare (restoreMergeSort) —
		// ledgered.
		ip = mergeMaterialInner(ip, cp)
	}
	// The residual is evaluated on the tuples that already matched on the
	// merge keys — that is `mergeTuples`, which is what the comment here always
	// said and what the code now passes.
	cost.Total += joinQualEvalCost(cp, residual, mergeTuples)

	addPath(joinrel, &Path{
		Kind:          PathMergeJoin,
		InnerUnique:   cp.innerUnique,
		Jointype:      jt, // C-03b; see addHashJoinPath.
		DisabledNodes: disabledNodesFor(!cp.enableMergeJoin, op, ip),
		Rel:           joinrel,
		Rows:          joinrel.Rows,
		Cost:          cost,
		Pathkeys:      buildJoinPathkeysFor(joinrel, jt, resultKeys),
		// Children[0] is the outer (streaming left) side, Children[1] the
		// inner — the same convention the hash and nested-loop arms use, so
		// P5.5's createPlan reads one layout for every join kind. When a side
		// needed sorting the child IS the Sort path, so the Sort is a node in
		// the tree rather than a flag on the join.
		Children: []*Path{op, ip},
		// R53 slice 1: the partition, in Children order (relsets ride the
		// caller's parameters — the candidate paths carry none).
		OuterRelids:   outerRelids,
		InnerRelids:   innerRelids,
		HashKeys:      mergeClauses,
		MergeDesc:     mergeDesc,
		Residual:      residual,
		RequiredOuter: req,
			// create_mergejoin_path (pathnode.c:2660). C-19a.
		ParallelSafe: parallelSafeWith(joinrel, op, ip),
	}, "mergejoin")
}

// mergeOuterIncrementalSort is PG 18's incremental arm of try_mergejoin_path /
// try_partial_mergejoin_path (joinpath.c): when the outer must be sorted to
// `keys` but its path already delivers a leading prefix of them
// (`pathkeys_count_contained_in` → outer_presorted_keys > 0) and
// enable_incremental_sort is on, the outer is sorted by an Incremental Sort
// over that prefix (initial_cost_mergejoin prices cost_incremental_sort,
// create_mergejoin_plan builds the node). aggregates.out's btg merge join:
// the `x`-first merge ordering sorts t1's (x, y) index scan as
// `Incremental Sort (Presorted Key: t1.x)` and wins. The inner never gets one
// — incremental sort does not support mark/restore.
//
// Nil when a plain Sort applies: the outer is already ordered, nothing is
// presorted, the GUC is off, or the presorted group count cannot be estimated
// (searchRelNumGroups' column-only rule; no search context in unit callers).
func mergeOuterIncrementalSort(s *searchCtx, o *Path, keys []PathKey, cp costParams) *Path {
	if s == nil || o == nil || len(keys) == 0 || !cp.enableIncrementalSort {
		return nil
	}
	var u *pathkeyUsefulness
	if o.Rel != nil {
		u = o.Rel.usefulKeys
	}
	contained, presorted := u.countContainedIn(o.Pathkeys, keys)
	if contained || presorted == 0 {
		return nil
	}
	groups, ok := s.searchRelNumGroups(o.Rel, o.Pathkeys[:presorted], o.Rows)
	if !ok {
		return nil
	}
	return incrementalSortPathWithGroups(o.Rel, o, keys, presorted, groups, cp, -1)
}

// sortPathFor wraps `sub` in an explicit Sort delivering `keys` — PG's
// `create_sort_path` (pathnode.c) over `cost_sort` (costsize.c:2144).
//
// PG does not build a SortPath here at all: `MergePath` carries
// `outersortkeys`/`innersortkeys` and `create_mergejoin_plan` materialises the
// Sort at plan time. goopg makes the Sort a real child path instead, which 03
// §5.3 asks for by name ("explicit Sort paths"). The two are the same plan at
// the same cost — a Sort's cost is added to the merge's input cost either way —
// and the difference is representational: a child path means P5.5's `createPlan`
// walks `Children` uniformly instead of learning a merge-only field, and it means
// `PathSort` (path.go) finally has a producer. Ledgered as a representational
// divergence.
//
// The Sort is deliberately NOT offered to `addPath` by the merge caller: it
// belongs to this merge candidate, not to the input relation's pathlist, and
// adding it there would let a sort generated for one pair change another pair's
// `CheapestTotal`. PG's equivalent paths are likewise private to the MergePath.
// The ORDERED upper rel (`addOrderedPaths`, upperordered.go, C-12) is the one
// caller that DOES offer the result to `addPath` — there the Sort is the rel's
// own candidate, which is `create_ordered_paths`' use of `create_sort_path`.
func sortPathFor(sub *Path, keys []PathKey, cp costParams) *Path {
	return sortPathForBounded(sub, keys, cp, -1)
}

// sortPathForBounded is `sortPathFor` with `cost_tuplesort`'s `limit_tuples`
// (C-13b): the absolute count+offset bound, or <= 0 for none. The merge-join
// side has no LIMIT context above an input sort and always passes -1, so its
// number is unchanged; the ORDERED upper rel (`addOrderedPaths`) passes the
// statement's bound. Split rather than re-signed so the merge callers — and
// the concurrent work above them — do not move.
func sortPathForBounded(sub *Path, keys []PathKey, cp costParams, limitTuples float64) *Path {
	// `cost_sort` charges the comparison work as STARTUP — nothing emerges
	// until the sort is complete — on top of the subpath's total, and the
	// per-row emit at run.
	//
	// The column count is what decides whether this sort spills (M0127-P5.9-k):
	// `costSortRun` sizes the input through the same `hashsize.EntryBytes` model
	// `hashJoinCost` prices its batch files with, so the merge candidate and the
	// hash candidate for one joinrel are charged for the same bytes at the same
	// rate. Passing `relNCols(sub.Rel)` rather than the SORT path's own width is
	// exact: a Sort projects nothing, so its output rows are its input's. The
	// rel's `AvgVarBytes` rides along for the same reason (spill-calibration
	// Cut 1): it is the statistic `hashJoinCost` sizes the rival's build with.
	s := costSortRunWithWidth(cp, sub.Rows, pathNCols(sub), pathAvgVarBytes(sub), limitTuples, pathWidth(sub), "sortpath")
	sp := &Path{
		Kind: PathSort,
		// B-17a: `cost_sort`'s own flag on top of the input's count
		// (costsize.c:2144). The producer is not skipped when off.
		DisabledNodes: disabledNodesFor(!cp.enableSort, sub),
		Rel:           sub.Rel,
		Rows:          sub.Rows,
		Cost:          Cost{Startup: sub.Cost.Total + s.Startup, Total: sub.Cost.Total + s.Total},
		Pathkeys:      keys,
		Children:      []*Path{sub},
		RequiredOuter: sub.RequiredOuter,
		// create_sort_path (pathnode.c:3065): `rel->consider_parallel &&
		// subpath->parallel_safe`. C-19a.
		ParallelSafe: parallelSafeWith(sub.Rel, sub),
		// M0146-0027: `pathnode->path.parallel_workers =
		// subpath->parallel_workers` — a Sort over a partial path is itself
		// per-worker (each worker sorts its own partition), which is the
		// stamp `gatherSubpathIsRunnable` and `gatherChildPlan` read when the
		// sort is the Gather Merge's child. Serial inputs carry 0, so the
		// merge-join and ordered-rel callers are unchanged.
		ParallelWorkers: sub.ParallelWorkers,
	}
	// R121 Slice A(ii): a Sort reorders rows, it does not project them. NOTE
	// goopg's Sort genuinely runs at the full row width -- this makes the
	// PATH's declared width consistent with its child so `addPath` compares
	// like with like; it does not claim the executor sorts narrower rows.
	inheritNarrowedWidths(sp, sub)
	return sp
}

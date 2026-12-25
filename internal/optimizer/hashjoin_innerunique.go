package optimizer

import (
	"math"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// hashJoinFinalCostInput is the narrow part of final_cost_hashjoin that is
// decided while the join clause and base-relation provenance are still in
// scope.  Its zero value deliberately selects the old non-unique bucket walk.
//
// Goopg covers SEMI / ANTI and every join type innerUniqueJoinType admits.
type hashJoinFinalCostInput struct {
	innerUnique bool
	// earlyExit is PG's `jointype == JOIN_SEMI || jointype == JOIN_ANTI` half
	// of final_cost_hashjoin's early-exit branch: the executor stops a probe at
	// its first match, so the bucket walk is priced with the semi factors as
	// for an inner-unique join. anti makes hashjointuples the unmatched outer
	// rows (M0146-0005dj).
	earlyExit bool
	anti      bool
	// uniquePathInner is final_cost_hashjoin's `IsA(inner_path, UniquePath)`
	// arm: a unique-ified inner (JOIN_UNIQUE_INNER, NOOP included) has
	// distinct keys, so its bucket fraction is 1 / virtualbuckets rather
	// than the per-clause statistics' estimate (M0146-0005dk).
	uniquePathInner bool
	outerMatchFrac  float64
	matchCount      float64
	// hashClauseSel is approx_tuple_count's selectivity: the product of the
	// hash clauses' plain inner-join selectivities.  PG's non-unique arm
	// charges cpu_tuple_cost on sel * outer path rows * inner path rows, not
	// on the joinrel's rows, so a Parallel Hash candidate (whose inner path
	// rows are per worker too) is charged far fewer tuples (M0146-0005e).
	// Zero means unknown and falls back to the join's output rows.
	hashClauseSel float64
}

// hashJoinFinalCostInputFor returns the fail-closed Inner Unique evidence for
// one hash orientation.  The inner-side columns of the join clauses must
// collectively cover one complete non-partial bare unique index of a sole,
// complete base relation.  `innerRelProvenUnique` implements that coverage; a
// foreign key can establish selectivity but does not make this build side
// unique.
//
// The factors are PG's compute_semi_anti_join_factors for an INNER join, over
// the pair's whole restriction list (`clauses`), not just the hash keys.  For
// an inner join PG passes JOIN_SEMI but an INNER SpecialJoinInfo, and eqjoinsel
// switches on sjinfo->jointype, so jselec is the plain inner-join selectivity:
// outer_match_frac is that selectivity (not joinrel rows / outer rows), and
// match_count = nselec * inner rows / jselec is the inner rel's row count.
// PG 18.3's final_cost_hashjoin trace on TPC-DS Q31 (web_sales ⋈ date_dim,
// hashjointuples = 2 of 179956 outer rows) shows it (M0146-0005e).  Serial
// and partial candidates share the factors; hashJoinCost applies them to each
// candidate path's own outer rows.
func (s *searchCtx) hashJoinFinalCostInputFor(joinrel, outer, inner *RelOptInfo,
	jt parser.JoinType, keys, clauses []*restrictInfo) hashJoinFinalCostInput {
	if s == nil || len(keys) == 0 {
		return hashJoinFinalCostInput{}
	}
	if jt == parser.JoinSemi || jt == parser.JoinAnti {
		// The pair's compute_semi_anti_join_factors, the same factors the
		// nested-loop arm reads. JOIN_RIGHT_SEMI / RIGHT_ANTI are not in the
		// branch: PG prices them by the generic bucket walk.
		f := s.semiAntiJoinFactorsFor(outer, inner, jt, clauses)
		return hashJoinFinalCostInput{earlyExit: f.apply, anti: jt == parser.JoinAnti,
			outerMatchFrac: f.outerMatchFrac, matchCount: f.matchCount}
	}
	approx := 1.0
	for _, ri := range keys {
		cs, _ := s.joinClauseSelectivityExt(ri)
		approx *= cs
	}
	base := hashJoinFinalCostInput{hashClauseSel: clampSelectivity(approx)}
	if !innerUniqueJoinType(jt) || joinrel == nil || outer == nil || outer.Rows <= 0 ||
		!s.innerRelProvenUnique(outer, inner, joinQualsOnly(clauses), true) {
		return base
	}
	base.innerUnique = true
	base.outerMatchFrac, base.matchCount = s.innerUniqueMatchFactors(inner, joinQualsOnly(clauses))
	return base
}

// innerUniqueJoinType reports whether add_paths_to_joinrel (joinpath.c)
// asks innerrel_is_unique for jt: every join type its switch sends to the
// default arm — INNER and the outer joins, LEFT / RIGHT / FULL — where the
// proof runs over the join's own (not pushed-down) clauses. SEMI and ANTI
// take the early-exit branch by join type instead; RIGHT_SEMI and RIGHT_ANTI
// have their own arm (addRightSemiAntiHashPath).
//
// M0146-0183: the outer joins were missing, so TPC-DS Q5's `web_returns LEFT
// JOIN web_sales` on (item_sk, order_number) — a Hash Right Join building the
// unique web_returns — was priced by the generic walk: about 4049 above its
// inputs where PG's inner-unique branch adds 945 (its unmatched-probe term,
// 0.005 x 179956 x 0.05, is 44.99 of that).
func innerUniqueJoinType(jt parser.JoinType) bool {
	switch jt {
	case parser.JoinInner, parser.JoinLeft, parser.JoinRight, parser.JoinFull:
		return true
	}
	return false
}

// innerRelProvenUnique is the fail-closed half of PG's innerrel_is_unique
// that goopg can prove: the inner-side columns of `keys` collectively cover
// one unique index (provesUnique) of a sole base relation. A foreign key
// establishes selectivity, never uniqueness.  A
// set-operation subquery leaf is proven by setOpLeafDistinctFor.  With
// `skipNonKeys` a clause that is not an outer=inner equi-pair is ignored (a
// nested loop's whole restriction list); otherwise it declines (a hash
// join's key list).
func (s *searchCtx) innerRelProvenUnique(outer, inner *RelOptInfo, keys []*restrictInfo, skipNonKeys bool) bool {
	if s == nil || s.cat == nil || outer == nil || inner == nil || len(keys) == 0 ||
		relLevel(inner.Relids) != 1 ||
		inner.CheapestTotal == nil || inner.CheapestTotal.RequiredOuter != 0 {
		return false
	}
	// The proof reads only the inner base rel, the outer relids and which
	// clauses are in keys — restrictInfos from the search's clause list,
	// stable for the whole search — so a verdict is reusable. A hit compares
	// the key slice element by element: the hash only buckets.
	k := innerUniqueKey{outer: outer.Relids, inner: inner.Relids, skipNonKeys: skipNonKeys, n: len(keys)}
	for _, ri := range keys {
		k.h = k.h*1099511628211 ^ uint64(uintptr(unsafe.Pointer(ri)))
	}
	for _, e := range s.innerUniqueMemo[k] {
		if slices.Equal(e.keys, keys) {
			return e.unique
		}
	}
	unique := s.innerRelProvenUniqueUncached(outer, inner, keys, skipNonKeys)
	if s.innerUniqueMemo == nil {
		s.innerUniqueMemo = make(map[innerUniqueKey][]innerUniqueEntry)
	}
	s.innerUniqueMemo[k] = append(s.innerUniqueMemo[k], innerUniqueEntry{keys: slices.Clone(keys), unique: unique})
	return unique
}

// innerUniqueKey buckets innerUniqueMemo; innerUniqueEntry holds the exact
// key slice a verdict was proven for.
type innerUniqueKey struct {
	outer, inner RelSet
	skipNonKeys  bool
	n            int
	h            uint64
}

type innerUniqueEntry struct {
	keys   []*restrictInfo
	unique bool
}

// innerRelProvenUniqueUncached is the proof itself; the caller has checked
// the inner rel is a parameter-free base rel.
func (s *searchCtx) innerRelProvenUniqueUncached(outer, inner *RelOptInfo, keys []*restrictInfo, skipNonKeys bool) bool {
	innerRel := bits.TrailingZeros32(uint32(inner.Relids))
	if innerRel < 0 || innerRel >= len(s.relInfos) || inner.Relids != RelSet(1)<<uint(innerRel) {
		return false
	}
	info := s.relInfos[innerRel]
	pairs := make([]joinKeyPair, 0, len(keys))
	equated := make(map[string]bool, len(keys))
	for _, ri := range keys {
		pair, ok := s.uniqueKeyPairOf(ri, outer.Relids, inner.Relids)
		if !ok {
			if name := s.uniqueExprKeyOf(ri, outer.Relids, inner); name != "" {
				equated[name] = true
				continue
			}
			if skipNonKeys {
				continue
			}
			return false
		}
		in := 0
		if pair.rel[1] == innerRel {
			in = 1
		}
		if !sameBtreeFamily(s.joinKeyType(ri.leftKey, pair, 0), s.joinKeyType(ri.rightKey, pair, 1)) {
			// Distinct index keys can be equal under another family's
			// operator, so this clause proves nothing.
			continue
		}
		equated[pair.col[in]] = true
		pairs = append(pairs, pair)
	}
	// `inner.key = constant` counts as well (relation_has_unique_index_for adds
	// the restrictions of the relation).
	exprKeys := scanExprKeys(belowFilters(inner.baseLeaf))
	for _, c := range extractFilterConjuncts(inner.baseLeaf) {
		if len(exprKeys) > 0 {
			c, _ = replaceExprKeys(c, exprKeys, len(info.table.Columns), func(int) bool { return true })
		}
		if cr, value, ok := isColumnRefConstEquality(c); ok && sameBtreeFamily(exprType(cr), exprType(value)) {
			equated[cr.Name] = true
		}
	}
	for _, key := range provenUniqueKeys(s.cat, info.table, info.inhParent) {
		if columnsSubset(key, equated) {
			return true
		}
	}
	if len(exprKeys) > 0 {
		for _, idx := range plannerIndexes(s.cat, info.table) {
			if slices.Contains(idx.Columns, "") && provesUniqueExprs(idx, info.inhParent) &&
				columnsSubset(exprKeyNames(s.cat, idx, info.table, exprKeys), equated) {
				return true
			}
		}
	}
	return setOpLeafDistinctFor(inner.baseLeaf, innerRel, pairs) ||
		groupedLeafDistinctFor(inner.baseLeaf, innerRel, pairs)
}

// uniqueExprKeyOf is the name of the expression key of inner that the clause equates
// with something of outer.
func (s *searchCtx) uniqueExprKeyOf(ri *restrictInfo, outer RelSet, inner *RelOptInfo) string {
	exprKeyOf := leafExprKeyOf(inner.baseLeaf)
	if exprKeyOf == nil || ri == nil || !ri.isEquijoin {
		return ""
	}
	own, other, rels := ri.leftKey, ri.rightKey, ri.rightRelids
	if ri.leftRelids != inner.Relids {
		own, other, rels = ri.rightKey, ri.leftKey, ri.leftRelids
		if ri.rightRelids != inner.Relids {
			return ""
		}
	}
	k := exprKeyOf(own)
	if k == nil || !relsSubset(rels, outer) || !sameBtreeFamily(k.typ, exprType(own)) || !sameBtreeFamily(k.typ, exprType(other)) {
		return ""
	}
	return k.name
}

// uniqueKeyPairOf is joinKeyPairOf whose outer operand may be any expression, as
// in relation_has_unique_index_for: `f(outer) = inner.key` finds one row. The
// pair has relation -1 for it.
func (s *searchCtx) uniqueKeyPairOf(ri *restrictInfo, outer, inner RelSet) (joinKeyPair, bool) {
	if p, ok := s.joinKeyPairOf(ri, outer, inner); ok || ri == nil || !ri.isEquijoin {
		return p, ok
	}
	// The body of a pulled-up IN has no table whose columns the operand could be
	// looked up in; its name is all that the proof needs.
	column := func(key Expr) string {
		if c, ok := BelowComparedCast(key).(*ColumnRef); ok {
			return c.Name
		}
		return ""
	}
	at := bits.TrailingZeros32(uint32(inner))
	if name := column(ri.rightKey); name != "" && relsSubset(ri.rightRelids, inner) && relsSubset(ri.leftRelids, outer) {
		return joinKeyPair{rel: [2]int{-1, at}, col: [2]string{"", name}, usable: true}, true
	}
	if name := column(ri.leftKey); name != "" && relsSubset(ri.leftRelids, inner) && relsSubset(ri.rightRelids, outer) {
		return joinKeyPair{rel: [2]int{at, -1}, col: [2]string{name, ""}, usable: true}, true
	}
	return joinKeyPair{}, false
}

// joinKeyType is the type of the pair's operand on side k: the column
// reference's own, or the table column's where the reference carries none.
func (s *searchCtx) joinKeyType(key Expr, pair joinKeyPair, k int) catalog.Type {
	if t := exprType(key); t.Name != "" {
		return t
	}
	if pair.rel[k] < 0 {
		return catalog.Type{}
	}
	if tbl := s.relInfos[pair.rel[k]].table; tbl != nil {
		for i := range tbl.Columns {
			if tbl.Columns[i].Name == pair.col[k] {
				return tbl.Columns[i].Type
			}
		}
	}
	return catalog.Type{}
}

// setOpLeafDistinctFor is the set-operation arm of PG's rel_is_distinct_for
// → query_is_distinct_for (postgres/src/backend/optimizer/plan/
// analyzejoins.c) for a subquery leaf: when the TOP set operation is not ALL,
// its output rows are distinct, so the leaf is unique for any clause set that
// equates every output column. TPC-DS Q14's cross_items joins item to an
// INTERSECT on all three of its columns, and PG costs that hash join as
// inner-unique (M0146-0005g).
//
// The DISTINCT and GROUP BY arms are groupedLeafDistinctFor. The proof only
// moves costs: goopg's executor does not stop at the first match on
// inner_unique.
func setOpLeafDistinctFor(leaf Node, innerRel int, pairs []joinKeyPair) bool {
	so, ok := leafBaseScan(leaf).(*SetOp)
	if !ok || so.All {
		return false
	}
	equated := make(map[string]bool)
	for _, p := range pairs {
		for k := 0; k < 2; k++ {
			if p.rel[k] == innerRel {
				equated[p.col[k]] = true
			}
		}
	}
	out := so.Output()
	if len(out) == 0 {
		return false
	}
	seen := make(map[string]bool, len(out))
	for _, c := range out {
		// A repeated output name could not tell which column a clause
		// equates; refuse rather than guess.
		if c.Name == "" || seen[c.Name] || !equated[c.Name] {
			return false
		}
		seen[c.Name] = true
	}
	return true
}

// innerUniqueMatchFactors is compute_semi_anti_join_factors for an INNER
// pair with a unique inner: outer_match_frac is the inner-join selectivity of
// the pair's restriction list (one clause per EC) and match_count is the
// inner rel's row count (nselec * rows / jselec with jselec == nselec).
func (s *searchCtx) innerUniqueMatchFactors(inner *RelOptInfo, clauses []*restrictInfo) (float64, float64) {
	sel := 1.0
	for _, ri := range oneClausePerEquivClass(clauses) {
		if ri == nil {
			continue
		}
		cs, _ := s.joinClauseSelectivityExt(ri)
		sel *= cs
	}
	sel = clampSelectivity(sel)
	matchCount := 1.0
	if sel > 0 {
		matchCount = math.Max(1.0, inner.Rows)
	}
	return sel, matchCount
}

// groupedLeafDistinctFor is the DISTINCT / GROUP BY arm of PG's
// query_is_distinct_for (analyzejoins.c) for a subquery leaf: a grouped
// body emits one row per group, so the leaf is unique for any clause set
// that equates every grouping column; an aggregate with no GROUP BY emits
// one row; a DISTINCT emits distinct rows over its whole target list.
// TPC-DS Q83's per-channel `GROUP BY i_item_id` CTEs join on item_id, and PG
// costs those merge joins as inner-unique — skip_mark_restore, so no
// Material above the inner (M0146-0005bd).
//
// The equated columns are tracked by output position from the leaf's top
// down to the grouping node: wrappers that keep rows and positions
// (Filter, Sort, Limit, Materialize, subquery and inlined CTE scans, a
// WindowAgg's input columns) pass them through, and a Project maps a bare
// column reference to its input position. Anything else declines.
func groupedLeafDistinctFor(leaf Node, innerRel int, pairs []joinKeyPair) bool {
	if leaf == nil {
		return false
	}
	names := make(map[string]bool)
	for _, p := range pairs {
		for k := 0; k < 2; k++ {
			if p.rel[k] == innerRel {
				names[p.col[k]] = true
			}
		}
	}
	top := leaf.Output()
	equated := make(map[int]bool)
	seen := make(map[string]bool, len(top))
	for i, c := range top {
		if seen[c.Name] {
			// A repeated name could not tell which column a clause equates.
			if names[c.Name] {
				return false
			}
			continue
		}
		seen[c.Name] = true
		if c.Name != "" && names[c.Name] {
			equated[i] = true
		}
	}
	n := leaf
	for depth := 0; depth < 32 && n != nil; depth++ {
		switch x := n.(type) {
		case *Filter:
			n = x.Child
		case *Sort:
			n = x.Child
		case *Limit:
			n = x.Child
		case *Materialize:
			n = x.Child
		case *SubqueryScan:
			if x.Child == nil || len(x.Child.Output()) != len(x.Output()) {
				return false
			}
			n = x.Child
		case *CTEScan:
			if !x.Inlined() || x.Child == nil || len(x.Child.Output()) != len(x.Output()) {
				return false
			}
			n = x.Child
		case *WindowAgg:
			if x.Child == nil {
				return false
			}
			w := len(x.Child.Output())
			for i := range equated {
				if i >= w {
					delete(equated, i)
				}
			}
			n = x.Child
		case *Project:
			next := make(map[int]bool, len(equated))
			for i := range equated {
				if i >= len(x.Targets) {
					continue
				}
				if cr, ok := x.Targets[i].(*ColumnRef); ok && cr.Index >= 0 {
					next[cr.Index] = true
				}
			}
			equated = next
			n = x.Child
		case *Aggregate:
			return groupsEquated(x, equated)
		case *SetOp:
			return x.grouping != nil && groupsEquated(x.grouping, equated)
		case *Distinct:
			for i := range x.Output() {
				if !equated[i] {
					return false
				}
			}
			return true
		case *ForeignScan:
			return foreignGroupsEquated(x, equated)
		default:
			return false
		}
	}
	return false
}

func groupsEquated(agg *Aggregate, equated map[int]bool) bool {
	if agg.GroupingSets != nil || agg.Mode == AggModePartial {
		return false
	}
	for i := range agg.GroupExprs {
		if !equated[i] {
			return false
		}
	}
	return prunedGroupKeysEquated(agg, equated)
}

// foreignGroupsEquated is the test of an Aggregate for a grouping that a foreign
// server does.
func foreignGroupsEquated(scan *ForeignScan, equated map[int]bool) bool {
	u, agg := scan.Grouping()
	if u == nil || agg.GroupingSets != nil {
		return false
	}
	keys := make(map[int]bool)
	for i, c := range u.Out {
		if cr, ok := c.Expr.(*ColumnRef); ok && equated[i] {
			keys[cr.Index] = true
		}
	}
	for i := range u.GroupBy {
		if !keys[i] {
			return false
		}
	}
	for i := range u.Pinned {
		if !keys[len(u.GroupBy)+len(u.Aggs)+i] {
			return false
		}
	}
	return true
}

// prunedGroupKeysEquated reports whether every GROUP BY item the planner
// pruned from agg's keys (Aggregate.PrunedGroupInputs) is equated too.
// query_is_distinct_for (analyzejoins.c) tests the subquery's ORIGINAL
// groupClause — rel_is_distinct_for reads the range table's subquery, not
// the planned copy that remove_useless_groupby_columns and
// processed_groupClause trimmed — so a key dropped as constant-pinned (TPC-DS
// Q78's d_year, fixed to 1998) or as functionally dependent still has to
// appear in the join clauses. A pruned column reaches the output only as a
// Passthrough, which the executor appends at the row's tail; a pruned column
// the query never reads cannot be equated, and the proof fails, as in PG.
func prunedGroupKeysEquated(agg *Aggregate, equated map[int]bool) bool {
	if len(agg.PrunedGroupInputs) == 0 {
		return true
	}
	base := len(agg.Output()) - len(agg.Passthrough)
	if base < 0 {
		return false
	}
	for _, in := range agg.PrunedGroupInputs {
		found := false
		for k, pe := range agg.Passthrough {
			if cr, ok := pe.(*ColumnRef); ok && cr.Index == in && equated[base+k] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// extraInnerUnique is add_paths_to_joinrel's extra->inner_unique
// (joinpath.c:152-179) for one ordered pair:
//   - false for SEMI and ANTI joins;
//   - for JOIN_UNIQUE_INNER, true when the semijoin's min_lefthand lies
//     inside the outer rel;
//   - otherwise innerrel_is_unique over the pair's join clauses. jt is
//     already INNER when a side is unique-ified, as JOIN_UNIQUE_OUTER passes
//     JOIN_INNER.
//
// get_memoize_path reads it (M0146-0222). The cost paths read their own
// fail-closed variant (innerUniqueMatchFactors' caller in joinpaths.go).
func (s *searchCtx) extraInnerUnique(outer, inner *RelOptInfo, jt parser.JoinType, clauses []*restrictInfo,
	uniq uniqueSide, sjinfo *SpecialJoinInfo) bool {
	if uniq == uniqueSideInner {
		return sjinfo != nil && relsSubset(sjinfo.MinLefthand, outer.Relids)
	}
	if !innerUniqueJoinType(jt) {
		return false
	}
	return s.innerRelProvenUnique(outer, inner, clauses, true)
}

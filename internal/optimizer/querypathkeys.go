package optimizer

// C-07 / P3-06 — `standard_qp_callback` (planner.c:3453): the ordering the
// QUERY wants, derived once, before the search builds its first rel.
//
// PG oracle: `standard_qp_callback` (plan/planner.c:3453) for the derivation
// and its precedence; `has_useful_pathkeys` (path/pathkeys.c:2319) for the
// generation gate it feeds. Design: take3 01 §4.4, take3 08 §6.3, take3 04 §9.
//
// # What this file lands, and what it deliberately does not
//
// C-07 has two halves. The first is this file: `query_pathkeys` on the planner
// context, in upstream's precedence order
//
//	group ?: window ?: longer(distinct, sort) ?: setop ?: NIL
//
// plus `hasUsefulPathkeys`, complete, as `addOrderedIndexPaths`' gate.
//
// The second half — "so ORDER BY / GROUP BY MOTIVATE index paths", i.e.
// widening `addOrderedIndexPaths`' useful-column set from the merge-clause
// columns to the query-pathkey columns — LANDED 2026-09-07 as
// `addQueryPathkeyColumnExprs` (pathindexordered.go). It was held back here
// because goopg had no consumer that could collect the ordering:
//
//   - the search commits to ONE path at its root, `finalPath`
//     (joinsearch.go:298) = `get_cheapest_fractional_path`, chosen on cost
//     alone; there was no `create_ordered_paths` asking the final rel for a
//     path that already delivers `query_pathkeys`;
//   - the search boundary publishes a NODE, not a path
//     (`planJoinlistSearch`, relfromjoinlist.go:218), so the chosen path's
//     `Pathkeys` were dropped at the seam and nothing above could read them;
//   - the ORDER BY `*Sort` was wrapped on unconditionally, far above that seam
//     and in a different coordinate space.
//
// # Re-adjudicated 2026-09-07, after C-11 and C-12 landed — then UNBLOCKED
//
// C-11 (P4-02 upper `RelOptInfo`s, incl. `ORDERED`) and C-12 (P4-03 a real
// upper-rel `PathSort`) were filed as the consumer that would make the
// widening motivated. Both landed on 2026-09-06 and NEITHER did, and the
// re-adjudication was a measurement rather than a re-reading:
//
//   - the widening itself is exactly the one-line map union this comment
//     always described, and it WORKS. Unioning the query-pathkey columns into
//     `colExprs` takes `btg`'s useful set from `[w]` to `[w x]` on
//     `… WHERE btg.w = oth.k ORDER BY btg.x` and `addOneOrderedIndexPath`
//     then adds a real `index.ordered` path on the (x, y) index;
//   - and no plan moved — not on cost, and not with `enable_seqscan = off`.
//     `finalPath` returned a path whose `Pathkeys` `planJoinlistSearch` then
//     DROPPED, publishing `r.node`; and `createOrderedPaths` (upperordered.go)
//     is a Node consumer whose only Node→Path bridge, `newPrebuiltPath`,
//     leaves `Pathkeys` nil. Its `upper.ordered.input` arm was therefore
//     unreachable from production and its Sort unconditional in fact.
//
// That re-adjudication named the unblocker precisely — "a search boundary that
// publishes the chosen PATH (or at least its `Pathkeys`) rather than a bare
// Node" — and `upperorderedinput.go` is that boundary, landed 2026-09-07. The
// FIRST and THIRD objections above are gone with it: C-11/C-12 made the ORDER
// BY Sort a path on the ORDERED upper rel, and the seam half made that rel's
// input path CARRY an ordering, so `addOrderedPaths` takes its input arm and
// stacks no Sort when the input already delivers the order. The SECOND is
// answered WITHOUT translating: the winning path's pathkeys are stamped on the
// published search root and VALIDATED against the schema that root publishes,
// truncating at the first key the schema cannot confirm.
//
// The blocker the re-adjudication found that is INDEPENDENT of the seam
// survives, and this cut does not touch it: `addOrderedIndexPaths` runs only
// inside the PG-shaped join search, and `tryPGShapedJoinSearch` declines at
// `nrels < 2` (joinsearchseam.go). A single-table `SELECT … FROM t ORDER BY
// t.pk` — the canonical shape the widening is meant to serve — never reaches
// the producer at all. Ledger
// `c07-single-rel-never-reaches-ordered-index-producer`.
//
// The remaining objection in the original note — that an ordering-only index
// path could "win `CheapestStartup` under a LIMIT while the redundant Sort
// above it still runs" — is exactly what no longer happens: the Sort is not
// redundant, it is absent.
//
// What still does NOT reach the widened producer is the one-relation shape:
// `addOrderedIndexPaths` runs only inside the PG-shaped join search and
// `tryPGShapedJoinSearch` declines at `nrels < 2` (joinsearchseam.go:228), so
// `SELECT ... FROM t ORDER BY t.pk` never gets there. Ledger row
// `c07-single-rel-never-reaches-ordered-index-producer`.
//
// So: derivation live and tested, gate complete, generation WIDENED.

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// queryPathkeySets is `PlannerInfo`'s five pathkey lists that
// `standard_qp_callback` fills before it picks one
// (`group_pathkeys`, `window_pathkeys`, `distinct_pathkeys`, `sort_pathkeys`,
// `setop_pathkeys`). They are kept as a struct rather than five returns so the
// precedence rule below can be tested independently of the derivation, which
// is where every goopg-specific decline lives.
type queryPathkeySets struct {
	group    []PathKey
	window   []PathKey
	distinct []PathKey
	sort     []PathKey
	setop    []PathKey
	// cut says that the statement orders by more than the chosen list, whose next
	// key the search does not know.
	cut bool
}

// chooseQueryPathkeys is the tail of `standard_qp_callback` (planner.c:3600):
// which of the five lists the query actually asks the scan/join level to
// deliver.
//
// The order is upstream's and each step is load-bearing:
//
//   - GROUP BY first, because a sorted grouping input is the largest single
//     win and upstream's own comment refuses to prefer a superset ORDER BY
//     over it ("that might just leave us failing to exploit an available sort
//     order at all");
//   - then the FIRST (bottom) window, since that is the one whose sort the
//     scan level could remove;
//   - then DISTINCT, but only when it is STRICTLY more rigorous than ORDER BY.
//     The comparison is by length and it is sound rather than approximate: the
//     parser guarantees one of the two lists is a prefix of the other
//     (`transformDistinctClause` rejects anything else), so the longer list is
//     the stronger requirement;
//   - then ORDER BY;
//   - then the set-operation child's grouping order.
func chooseQueryPathkeys(sets queryPathkeySets) []PathKey {
	switch {
	case len(sets.group) > 0:
		return sets.group
	case len(sets.window) > 0:
		return sets.window
	case len(sets.distinct) > len(sets.sort):
		return sets.distinct
	case len(sets.sort) > 0:
		return sets.sort
	default:
		return sets.setop
	}
}

// deriveQueryPathkeys is `standard_qp_callback` as a whole: build the five
// lists from the statement and return the chosen one, in the SEARCH's binding
// coordinates.
//
// `ctx` is the FROM-level resolve context — the same one the WHERE predicate
// the search consumes is resolved against (planner.go:1305) — so a pathkey
// built here names a column with the very `Index`/`SourceTableIdx` a clause
// operand carries, which is what goopg's syntactic pathkeys require
// (pathkeys.go's file header; the P5.4c-ii-a finding).
//
// Called from `planSelect` at the two points that already fix the other
// query-level facts the search reads (`searchTupleFraction`,
// `neededColumnNames`), for the same reason: the ORDER BY / GROUP BY clauses
// are not resolved into `SortKey`s until hundreds of lines below the search.
func deriveQueryPathkeys(s *parser.SelectStmt, ctx *resolveContext) []PathKey {
	return chooseQueryPathkeys(deriveQueryPathkeySets(s, ctx))
}

// setQueryPathkeys stamps ctx with `query_pathkeys` and the two lists
// truncate_useless_pathkeys reads beside it, `group_pathkeys` and
// `distinct_pathkeys` (M0146-0223).
func (ctx *resolveContext) setQueryPathkeys(s *parser.SelectStmt) {
	sets := deriveQueryPathkeySets(s, ctx)
	ctx.queryPathkeys, ctx.queryPathkeysCut = chooseQueryPathkeys(sets), sets.cut
	ctx.groupPathkeys, ctx.distinctPathkeys = sets.group, sets.distinct
}

// deriveQueryPathkeySets fills the five lists. Every goopg-specific decline is
// here, and each one is an EMPTY list rather than a partial one wherever a
// partial answer would claim an ordering the query does not want.
func deriveQueryPathkeySets(s *parser.SelectStmt, ctx *resolveContext) queryPathkeySets {
	if s == nil || ctx == nil {
		return queryPathkeySets{}
	}
	sets := queryPathkeySets{}
	var cutSort, cutGroup, cutWindow, cutDistinct bool
	sets.sort, cutSort = presearchPathkeys(sortClauseItems(s), s, ctx)
	sets.group, cutGroup = presearchPathkeys(groupClauseItems(s), s, ctx)
	if s.GroupingSets == nil {
		// remove_useless_groupby_columns returns early for grouping sets.
		sets.group = pruneUselessGroupPathkeys(sets.group, ctx)
		sets.group = adjustGroupPathkeysForGroupAgg(s, ctx, sets.group)
	}
	sets.window, cutWindow = presearchPathkeys(windowClauseItems(s, ctx), s, ctx)
	sets.distinct, cutDistinct = presearchPathkeys(distinctClauseItems(s), s, ctx)
	switch {
	case len(sets.group) > 0:
		sets.cut = cutGroup
	case len(sets.window) > 0:
		sets.cut = cutGroup || cutWindow
	default:
		sets.cut = cutGroup || cutWindow || cutDistinct || cutSort
	}
	// `setop_pathkeys` is upstream's `qp_extra->setop`: the grouping order a
	// subquery being planned AS A SET-OPERATION CHILD could usefully deliver
	// to its parent's merge/unique step. goopg plans a set-op operand through
	// `planSelectWithSettings(s.SetOpOperand, …)` (planner.go:1114), which
	// hands the operand no notion of the parent it feeds, so there is nothing
	// here to derive it from — the fact lives one frame up and is not passed
	// down. Left empty rather than approximated from the operand's own target
	// list, which would claim an ordering the parent may not want at all.
	// `chooseQueryPathkeys` still implements the arm, so the precedence is
	// complete the day a producer exists.
	return sets
}

// pruneUselessGroupPathkeys drops the group keys remove_useless_groupby_columns
// (initsplan.c) removes from the processed group clause before
// standard_qp_callback builds group_pathkeys from it: a relation's grouped
// columns beyond one of its unique keys are functionally determined by that
// key. M0146-0134: Q64's `GROUP BY i_product_name, i_item_sk, ...` groups on
// `i_item_sk, ...` (item_pkey), so the query pathkeys lead with i_item_sk,
// which an input ordered on the equated cs_item_sk delivers. The same pruning
// shapes the aggregate's own group keys (pruneUselessGroupByColumns).
func pruneUselessGroupPathkeys(keys []PathKey, ctx *resolveContext) []PathKey {
	if len(keys) < 2 || ctx == nil || ctx.cat == nil {
		return keys
	}
	exprs := make([]Expr, len(keys))
	for i, k := range keys {
		exprs[i] = k.Expr
	}
	keep, _ := pruneUselessGroupByColumns(exprs, ctx, ctx.cat)
	if keep == nil {
		return keys
	}
	out := make([]PathKey, 0, len(keys))
	for i, k := range keys {
		if keep[i] {
			out = append(out, k)
		}
	}
	return out
}

// adjustGroupPathkeysForGroupAgg is adjust_group_pathkeys_for_groupagg
// (planner.c), which standard_qp_callback runs whenever the query has
// ORDER BY / DISTINCT aggregates — with or without a GROUP BY. It appends the
// best-covering aggregate's sort keys to the group pathkeys, and those become
// the query pathkeys, so the search files paths sorted for the aggregate.
// M0146-0142: TPC-DS Q95's `count(DISTINCT ws1.ws_order_number)` has no
// GROUP BY; PG feeds it from a Gather Merge sorted on ws_order_number, and
// goopg asked the search for no order at all.
//
// The candidate rules are presortedAggKeysOrAbsent's (the aggregate stage's
// twin): no ordered-set aggregates, a FILTER only over plain column/constant
// arguments, constants dropped, and the selection is the shared
// bestCoveringAggPathkeys. Goopg-specific declines, each leaving the group
// pathkeys as they were rather than claiming a partial order:
//   - a GROUP BY item that does not resolve to a searched column (the group
//     list was truncated, so nothing may follow it);
//   - an ordered aggregate whose sort key is neither a column nor a constant
//     (goopg's pre-search pathkeys name columns only, and dropping that
//     aggregate would change which set PG's selection elects).
func adjustGroupPathkeysForGroupAgg(s *parser.SelectStmt, ctx *resolveContext, group []PathKey) []PathKey {
	if !ctx.settings.EnablePresortedAggregate || ctx.cat == nil {
		return group
	}
	for _, it := range groupClauseItems(s) {
		if _, ok := resolvePresearchSortExpr(it.expr, s, ctx); !ok {
			return group
		}
	}
	calls, _, err := ownAggCalls(s, ctx, ctx.cat)
	if err != nil {
		return group
	}
	var candidates [][]PathKey
	for _, fc := range calls {
		if len(fc.WithinGroup) > 0 || (!fc.Distinct && len(fc.OrderBy) == 0) {
			continue
		}
		if fc.Filter != nil && !parserArgsAllColumnOrConst(fc.Args) {
			continue
		}
		pks, ok := orderedAggPresearchPathkeys(fc, s, ctx)
		if !ok {
			return group
		}
		if len(pks) > 0 {
			candidates = append(candidates, pks)
		}
	}
	if len(candidates) == 0 {
		return group
	}
	if best := bestCoveringAggPathkeys(group, candidates); best != nil {
		return best
	}
	return group
}

// orderedAggPresearchPathkeys is make_pathkeys_for_sortclauses over one
// aggregate's sort list: aggdistinct for a DISTINCT aggregate (its ORDER BY
// items, then the remaining arguments ascending, as aggregateSortlist builds
// it), aggorder otherwise. Constant keys are dropped (pathkey_is_redundant
// case 1); any other key that is not a searched column declines (false).
func orderedAggPresearchPathkeys(fc *parser.FuncCall, s *parser.SelectStmt, ctx *resolveContext) ([]PathKey, bool) {
	items := make([]presearchSortItem, 0, len(fc.OrderBy)+len(fc.Args))
	for _, sb := range fc.OrderBy {
		items = append(items, presearchSortItem{expr: sb.Expr, desc: sb.Desc, nullsFirst: sortByNullsFirst(sb), using: usingOf(sb)})
	}
	if fc.Distinct {
		for _, a := range fc.Args {
			items = append(items, defaultSortItem(a))
		}
	}
	var keys []PathKey
	for _, it := range items {
		if parserIsPlainConst(it.expr) {
			continue
		}
		// Columns only: the aggregate stage's twin (presortedAggKeysOrAbsent)
		// names columns only, and the two must elect the same set.
		if _, isCol := resolveOrderBySubstitution(it.expr, s.Targets).(*parser.ColumnRef); !isCol {
			return nil, false
		}
		col, ok := resolvePresearchSortExpr(it.expr, s, ctx)
		if !ok {
			return nil, false
		}
		pk, ok := it.pathKey(col, ctx)
		if !ok {
			return nil, false
		}
		if pathkeyRedundantIn(pk, keys) {
			continue
		}
		keys = append(keys, pk)
	}
	return keys, true
}

// parserIsPlainConst is isPlainConst on the written form: a literal.
func parserIsPlainConst(e parser.Expr) bool {
	switch e.(type) {
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.TypedStringLit, *parser.NullConst, *parser.BooleanConst:
		return true
	}
	return false
}

// parserArgsAllColumnOrConst is aggArgsAllVarConst on the written form: PG
// presorts a FILTERed aggregate only when every argument is a Var or a Const.
func parserArgsAllColumnOrConst(args []parser.Expr) bool {
	for _, a := range args {
		if _, ok := a.(*parser.ColumnRef); ok {
			continue
		}
		if !parserIsPlainConst(a) {
			return false
		}
	}
	return true
}

// presearchSortItem is one clause item on its way to a pathkey: the written
// expression plus the direction the clause asks for. It is goopg's stand-in
// for a `SortGroupClause`, minus the operator OIDs goopg has no catalogue of.
type presearchSortItem struct {
	expr       parser.Expr
	desc       bool
	nullsFirst bool
	using      *parser.SortBy // the item, if it has USING
}

func usingOf(sb parser.SortBy) *parser.SortBy {
	if sb.UsingOp == "" {
		return nil
	}
	return &sb
}

// pathKey is the item as a pathkey; col is its column. An operator that is no
// ordering operator is reported when the ORDER BY is planned.
func (it presearchSortItem) pathKey(col Expr, ctx *resolveContext) (PathKey, bool) {
	if it.using == nil {
		return PathKey{Expr: col, SortAsc: !it.desc, NullsFirst: it.nullsFirst}, true
	}
	k, err := sortKey(ctx.cat, *it.using, col)
	return PathKey{Expr: k.Expr, SortAsc: !k.Desc, NullsFirst: k.NullsFirst}, err == nil
}

// defaultSortItem is a clause item with no direction of its own — a GROUP BY
// or PARTITION BY entry, or a DISTINCT target that no ORDER BY names.
//
// Upstream gives such an item the default btree ordering operator (`<`) and
// `nulls_first = false` (`make_group_clause` / `addTargetToGroupList`,
// parse_clause.c), which is ASC NULLS LAST — the same default an index column
// carries when `pg_index.indoption` says nothing (`buildIndexPathkeys`,
// pathkeysindex.go), so the two sides agree by construction rather than by
// coincidence.
func defaultSortItem(e parser.Expr) presearchSortItem {
	return presearchSortItem{expr: e}
}

// sortClauseItems is `parse->sortClause`.
func sortClauseItems(s *parser.SelectStmt) []presearchSortItem {
	items := make([]presearchSortItem, 0, len(s.OrderBy))
	for _, sb := range s.OrderBy {
		items = append(items, presearchSortItem{
			expr:       sb.Expr,
			desc:       sb.Desc,
			nullsFirst: sortByNullsFirst(sb),
			using:      usingOf(sb),
		})
	}
	return items
}

// groupClauseItems is `root->processed_groupClause` reduced to what goopg can
// see: `transformGroupClause` (parse_clause.c) walks the sortClause first,
// emitting every leading sort item that is ALSO a grouping item — so the group
// list inherits both the ORDER BY's order and its directions for that prefix —
// and then appends the remaining grouping items with default ordering.
//
// The prefix reuse matters and is not cosmetic: `GROUP BY a ORDER BY a DESC`
// gives group pathkeys DESC, and an ASC-only derivation would claim the query
// wants an ascending grouping input it will immediately re-sort.
//
// Grouping SETS are excluded entirely. Upstream uses the FIRST rollup's
// groupClause there and explicitly declines to optimise across sets
// (planner.c:3462-3468); goopg carries grouping sets as a flat
// `Aggregate.GroupingSets` with no rollup list at all (C-10a's open scope
// question), so there is no "first rollup" to read and claiming the union's
// ordering would over-state what any one set delivers.
func groupClauseItems(s *parser.SelectStmt) []presearchSortItem {
	if len(s.GroupBy) == 0 {
		return nil
	}
	if s.GroupingSets != nil {
		return groupingSetsClauseItems(s)
	}
	// M0145-0008d: processedGroupOrder is the one derivation of the processed
	// group clause, shared with Aggregate.GroupClause (groupclause.go). Besides
	// the prefix, it gives a non-prefix GROUP BY item ORDER BY's direction
	// when ORDER BY names it anywhere (`ORDER BY count(*) DESC, g DESC` groups
	// on g DESC), as transformGroupClauseExpr does.
	order := processedGroupOrder(s.GroupBy, s)
	items := make([]presearchSortItem, 0, len(s.GroupBy))
	if order == nil {
		for _, g := range s.GroupBy {
			items = append(items, defaultSortItem(g))
		}
		return items
	}
	for _, it := range order {
		items = append(items, presearchSortItem{expr: s.GroupBy[it.idx], desc: it.desc, nullsFirst: it.nullsFirst})
	}
	return items
}

// groupingSetsClauseItems is standard_qp_callback's grouping-sets arm
// (planner.c): "with grouping sets, just use the first RollupData's
// groupClause" as group_pathkeys. The first rollup is the one the aggregate
// builder elects (ExtractGroupingRollups over the sets as GROUP BY slots,
// steered by ORDER BY through groupingSetsSortSlots), so the search is asked
// for the order the sorted rollup sorts its input on. M0146-0138: TPC-DS
// Q67's ROLLUP is fed by a worker-sorted Gather Merge in PG; without these
// pathkeys goopg filed no sorted partial path and sorted above a Gather.
// A set member that names no GROUP BY item, or a first rollup with no
// columns (only the grand total), gives no pathkeys.
func groupingSetsClauseItems(s *parser.SelectStmt) []presearchSortItem {
	gs := s.GroupingSets
	if gs == nil || len(gs.Sets) == 0 {
		return nil
	}
	sets := make([][]int, 0, len(gs.Sets))
	for _, set := range gs.Sets {
		idxs := make([]int, 0, len(set))
		seen := map[int]bool{}
		for _, e := range set {
			hit := -1
			for i, g := range s.GroupBy {
				if parserSortExprEqual(g, e, s) {
					hit = i
					break
				}
			}
			if hit < 0 {
				return nil
			}
			if !seen[hit] {
				seen[hit] = true
				idxs = append(idxs, hit)
			}
		}
		sortIntsAscending(idxs)
		sets = append(sets, idxs)
	}
	ident := make([]int, len(s.GroupBy))
	for i := range ident {
		ident[i] = i
	}
	rollups := ExtractGroupingRollups(sets, groupingSetsSortSlots(s, ident, len(s.GroupBy)))
	if len(rollups) == 0 || len(rollups[0].Order) == 0 {
		return nil
	}
	items := make([]presearchSortItem, 0, len(rollups[0].Order))
	for _, gi := range rollups[0].Order {
		if gi < 0 || gi >= len(s.GroupBy) {
			return nil
		}
		items = append(items, defaultSortItem(s.GroupBy[gi]))
	}
	return items
}

// distinctClauseItems is `parse->distinctClause`.
//
// For `DISTINCT ON (…)` see distinctOnClause. Plain `DISTINCT` is `transformDistinctClause`: every
// ORDER BY item first, in ORDER BY order and with ORDER BY's directions, then
// the remaining target-list entries with default ordering — which is why
// `SELECT DISTINCT a, b … ORDER BY b` distinguishes on (b, a).
func distinctClauseItems(s *parser.SelectStmt) []presearchSortItem {
	if len(s.DistinctOn) > 0 {
		// The matching items of the ORDER BY first, with their directions
		// (transformDistinctOnClause).
		var items []presearchSortItem
		has := func(list []presearchSortItem, e parser.Expr) bool {
			return slices.ContainsFunc(list, func(it presearchSortItem) bool { return parserSortExprEqual(it.expr, e, s) })
		}
		for _, it := range sortClauseItems(s) {
			if slices.ContainsFunc(s.DistinctOn, func(e parser.Expr) bool { return parserSortExprEqual(it.expr, e, s) }) {
				items = append(items, it)
			}
		}
		for _, e := range s.DistinctOn {
			if !has(items, e) {
				items = append(items, defaultSortItem(e))
			}
		}
		return items
	}
	if !s.Distinct {
		return nil
	}
	items := sortClauseItems(s)
	for _, t := range s.Targets {
		if _, isStar := t.Expr.(*parser.StarExpr); isStar {
			// A star target stands for a column list this seam has not
			// expanded. Stop: the pathkey list is a prefix contract.
			break
		}
		dup := false
		for _, it := range items {
			if parserSortExprEqual(it.expr, t.Expr, s) {
				dup = true
				break
			}
		}
		if !dup {
			items = append(items, defaultSortItem(t.Expr))
		}
	}
	return items
}

// windowClauseItems is `make_pathkeys_for_window` for the FIRST (bottom)
// window: its PARTITION BY keys, which the executor needs grouped and which
// therefore carry the default ordering, followed by its ORDER BY keys.
//
// "First" is upstream's `linitial(activeWindows)`, in the order that
// buildWindowStage stacks the windows in (orderWindowDefsLikePG).
func windowClauseItems(s *parser.SelectStmt, ctx *resolveContext) []presearchSortItem {
	calls, err := collectWindowCalls(s)
	if err != nil || len(calls) == 0 || calls[0].Over == nil {
		return nil
	}
	defs := make([]*parser.WindowDef, 0, len(calls))
	for _, c := range calls {
		if c.Over != nil {
			defs = append(defs, c.Over)
		}
	}
	w := defs[orderWindowDefsLikePG(s, defs, ctx)[0]]
	items := make([]presearchSortItem, 0, len(w.PartitionBy)+len(w.OrderBy))
	for _, p := range w.PartitionBy {
		items = append(items, defaultSortItem(p))
	}
	for _, ob := range w.OrderBy {
		items = append(items, presearchSortItem{expr: ob.Expr, desc: ob.Desc, nullsFirst: sortByNullsFirst(ob), using: usingOf(ob)})
	}
	return items
}

// presearchPathkeys is `make_pathkeys_for_sortclauses` (pathkeys.c:1381) at a
// seam that has no EquivalenceClasses: turn clause items into PathKeys against
// the FROM-level context, dropping redundant ones and STOPPING at the first
// item that cannot be expressed as a column of the searched relations.
//
// STOP, not skip, for the reason `buildIndexPathkeys` stops
// (pathkeysindex.go): pathkeys are a prefix contract. If a query wants
// `(a, f(b), c)` and `f(b)` cannot be named here, the query still wants `a`
// first — but it does NOT want `(a, c)`, because rows are ordered by `c` only
// within equal `f(b)`. Claiming `(a, c)` would let a consumer skip a sort the
// query genuinely needs.
//
// Only a plain column reference survives. goopg's pathkeys are syntactic, so
// the only thing a pathkey can usefully match is an index key column, and
// `buildIndexPathkeys` compares `*ColumnRef`s by `exprEqual`; an expression
// key would build a pathkey nothing can ever satisfy. Restricting the shape
// BEFORE resolution is also what keeps this derivation free of side effects:
// `resolveColumnRef` is a lexical-scope lookup, while the general
// `resolveExpr` plans subqueries.
func presearchPathkeys(items []presearchSortItem, s *parser.SelectStmt, ctx *resolveContext) (_ []PathKey, cut bool) {
	var keys []PathKey
	var classes *columnClasses
	if len(items) > 0 && s.GroupingSets == nil && s.SetOp == nil && s.SetOpOperand == nil {
		classes = newColumnClasses(s, ctx)
	}
	for _, it := range items {
		if parserIsPlainConst(resolveOrderBySubstitution(it.expr, s.Targets)) {
			continue // orders nothing
		}
		col, ok := resolvePresearchSortExpr(it.expr, s, ctx)
		if !ok {
			return keys, true
		}
		if cr, ok := col.(*ColumnRef); ok && classes.isConstant(cr.Index) {
			continue
		}
		pk, ok := it.pathKey(col, ctx)
		if !ok {
			break
		}
		// `make_pathkeys_for_sortclauses` appends only a non-redundant key.
		// The search drops the keys that its equivalence classes make redundant.
		if pathkeyRedundantIn(pk, keys) {
			continue
		}
		keys = append(keys, pk)
	}
	return keys, false
}

// resolvePresearchSortExpr resolves one clause item to a column of the
// searched relations, or declines.
//
// Alias and positional references are substituted first
// (`resolveOrderBySubstitution`), which is what lets `ORDER BY 1` and
// `GROUP BY item_id` reach the underlying column; a substitution that lands on
// an aggregate, a window call or any other expression then fails the shape
// test and truncates the list, which is correct — the search cannot deliver an
// ordering on a value computed above it.
//
// An `OuterColumnRef` is declined too: it names a column of an ENCLOSING
// query's scope, which no path of this search orders by.
func resolvePresearchSortExpr(e parser.Expr, s *parser.SelectStmt, ctx *resolveContext) (Expr, bool) {
	if e == nil {
		return nil, false
	}
	e = resolveOrderBySubstitution(e, s.Targets)
	cr, ok := e.(*parser.ColumnRef)
	if !ok {
		return resolvePresearchSortExprTree(e, ctx)
	}
	resolved, err := resolveColumnRef(cr, ctx)
	if err != nil || resolved == nil {
		return nil, false
	}
	col, ok := resolved.(*ColumnRef)
	if !ok || col.Name == "" {
		return nil, false
	}
	return col, true
}

// parserSortExprEqual reports whether two written clause expressions name the
// same thing, for the prefix-matching `transformGroupClause` and
// `transformDistinctClause` do. Both sides are substituted first so
// `GROUP BY x` matches `ORDER BY 1` when target 1 is `x`.
//
// Comparison is on the written form, not the resolved one, because these
// prefix rules are a PARSE-time notion: upstream matches `SortGroupClause`
// entries by `tleSortGroupRef` into one shared target list, and both of
// goopg's inputs here are that same target list's expressions.
func parserSortExprEqual(a, b parser.Expr, s *parser.SelectStmt) bool {
	if a == nil || b == nil {
		return false
	}
	a = resolveOrderBySubstitution(a, s.Targets)
	b = resolveOrderBySubstitution(b, s.Targets)
	if a == b {
		return true
	}
	ac, aok := a.(*parser.ColumnRef)
	bc, bok := b.(*parser.ColumnRef)
	if !aok || !bok {
		return false
	}
	return ac.Column == bc.Column &&
		ac.Table == bc.Table &&
		ac.Schema == bc.Schema
}

// hasUsefulPathkeys is `has_useful_pathkeys` (pathkeys.c:2319), complete: is
// there any reason at all to build an ordered path for this relation?
//
// Upstream's three arms reduce to two here, and the reduction is a PROOF, not
// a simplification. Its arms are, in order, `rel->joininfo != NIL ||
// rel->has_eclass_joins`, `root->group_pathkeys != NIL`, and
// `root->query_pathkeys != NIL` — but `standard_qp_callback` assigns
// `query_pathkeys = group_pathkeys` whenever the group list is non-empty
// (`chooseQueryPathkeys`' first case), so a non-empty `group_pathkeys` implies
// a non-empty `query_pathkeys` and the middle arm can never be the one that
// answers. Writing it out would suggest goopg had a group list the query list
// does not cover.
//
// The merging arm is per-relation, as upstream's is: `joininfo` is the rel's
// OWN join-clause list, so a relation no join clause mentions gets no ordered
// path on its account even when the query is full of them. goopg keeps the
// clause list flat on the search context (joinrestrict.go:93) rather than
// per-rel, so the membership test is written out here.
//
// It is the GATE, not the answer: a rel that passes still produces nothing
// unless some index's leading columns are usable, which is
// `truncate_useless_pathkeys`' job and is where goopg stops at the merging
// half (see this file's header).
func (s *searchCtx) hasUsefulPathkeys(rel *RelOptInfo) bool {
	if rel == nil {
		return false
	}
	if s.relHasJoinClause(rel.Relids) {
		return true // might be able to use pathkeys for merging
	}
	return len(s.queryPathkeys) > 0 // might be able to use them for ordering
}

// clausesAll is the search's flat join-clause list, nil-safe. The list is
// legitimately absent — a one-relation problem has no join clause at all
// (relfromjoinlist.go:209) — and every reader has to say so; this is the one
// place that says it.
func (s *searchCtx) clausesAll() []*restrictInfo {
	if s == nil || s.clauses == nil {
		return nil
	}
	return s.clauses.all
}

// relHasJoinClause is `rel->joininfo != NIL || rel->has_eclass_joins` read off
// the flat clause list: does any join clause of this search have `relids` as
// one of its two sides?
//
// Both spellings of "mentions the rel" are checked, and they differ. A
// two-sided equijoin records `leftRelids`/`rightRelids`, which is what an
// ordering could serve; a non-equality join clause (`a.x < b.y`) records
// neither and is visible only through `relids`. Upstream's `joininfo` holds
// both kinds, so both count here — the gate asks whether a join clause exists,
// not whether it is mergeable.
func (s *searchCtx) relHasJoinClause(relids RelSet) bool {
	if relids == 0 {
		return false
	}
	for _, ri := range s.clausesAll() {
		if ri == nil {
			continue
		}
		if relsOverlap(ri.relids, relids) {
			return true
		}
	}
	return false
}

// resolvePresearchSortExprTree admits a sort item that is an expression over
// the searched relations' columns — `ORDER BY a, abs(b), c` — as a pathkey.
// PG's make_pathkeys_for_sortclauses builds a pathkey for any sort
// expression; a path can deliver it when an expression index computes it
// (build_index_pathkeys matches the index tlist expression,
// M0148-0001c3a8). The shapes admitted are the ones an index expression can
// take: function calls, operators, CASE, tests, casts and COLLATE over columns and
// literals. Aggregates, window calls, sublinks and anything else decline, as
// do volatile functions (an expression index cannot hold one, and a volatile
// sort key is never equal to a stored value).
func resolvePresearchSortExprTree(e parser.Expr, ctx *resolveContext) (Expr, bool) {
	hasCol := false
	if !presearchSortExprShape(e, &hasCol) || !hasCol {
		return nil, false
	}
	resolved, err := resolveExpr(e, ctx)
	if err != nil || resolved == nil {
		return nil, false
	}
	ok := true
	visitColumnRefNodes(resolved, func(cr *ColumnRef) {
		if cr.Name == "" {
			ok = false
		}
	}, func() { ok = false })
	if !ok || exprListHasVolatileBuiltin([]Expr{resolved}, ctx.cat) {
		return nil, false
	}
	return resolved, true
}

// presearchSortExprShape is the written-form allowlist for
// resolvePresearchSortExprTree; hasCol records whether a column was seen.
func presearchSortExprShape(e parser.Expr, hasCol *bool) bool {
	switch x := e.(type) {
	case *parser.ColumnRef:
		*hasCol = true
		return x.Column != "" && x.Column != "*"
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.TypedStringLit, *parser.BooleanConst:
		return true
	case *parser.BinaryOp:
		return presearchSortExprShape(x.Left, hasCol) && presearchSortExprShape(x.Right, hasCol)
	case *parser.UnaryOp:
		return presearchSortExprShape(x.Operand, hasCol)
	case *parser.CastExpr:
		return presearchSortExprShape(x.Operand, hasCol)
	case *parser.CollateExpr:
		return presearchSortExprShape(x.Operand, hasCol)
	case *parser.NullConst, nil:
		return true
	case *parser.IsNullExpr:
		return presearchSortExprShape(x.Operand, hasCol)
	case *parser.IsBoolExpr:
		return presearchSortExprShape(x.Operand, hasCol)
	case *parser.IsDistinctFromExpr:
		return presearchSortExprShape(x.Left, hasCol) && presearchSortExprShape(x.Right, hasCol)
	case *parser.ExtractExpr:
		return presearchSortExprShape(x.Source, hasCol)
	case *parser.InExpr:
		if x.Subquery != nil || !presearchSortExprShape(x.Operand, hasCol) {
			return false
		}
		return !slices.ContainsFunc(x.List, func(v parser.Expr) bool { return !presearchSortExprShape(v, hasCol) })
	case *parser.CaseExpr:
		for _, w := range x.Whens {
			if !presearchSortExprShape(w.When, hasCol) || !presearchSortExprShape(w.Then, hasCol) {
				return false
			}
		}
		return presearchSortExprShape(x.Operand, hasCol) && presearchSortExprShape(x.Else, hasCol)
	case *parser.FuncCall:
		if x.Star || x.Distinct || x.Over != nil || x.Filter != nil || len(x.OrderBy) > 0 ||
			len(x.WithinGroup) > 0 || exprHasAggregate(x) {
			return false
		}
		for _, v := range x.Variadic {
			if v {
				return false
			}
		}
		for _, a := range x.Args {
			if !presearchSortExprShape(a, hasCol) {
				return false
			}
		}
		return true
	}
	return false
}

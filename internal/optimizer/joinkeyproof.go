package optimizer

// M0127-P5.6-f — `get_foreign_key_join_selectivity` (costsize.c:5651) for the
// LEGACY estimator, and the base-column resolver it needs.
//
// Design: leftdeep-joins
// [04](../../docs/design/leftdeep-joins/04-cost-and-cardinality.md) §3.1 (the
// FK/unique-superkey generalisation) and §3.3 (the key-implied row bound);
// [09](../../docs/design/leftdeep-joins/09-verification-and-acceptance.md) §5.4
// (the measurement that made it mandatory).
//
// WHY THIS FILE EXISTS SEPARATELY FROM joinrelsize.go. The same mechanism is
// already implemented, reviewed and unit-tested on the PG-shaped DP path
// (`superkeyJoinSelectivity`, joinrelsize.go). That path is no longer inert —
// P5.9 flipped `GOOPG_PGSHAPED_DP` ON by default on 2026-08-06, so BOTH arms
// now run in production and the sibling-paths rule below binds harder than when
// this file was written, not more weakly. Its inputs are `RelOptInfo`s and
// `restrictInfo`s — a coordinate space the production planner's finished plan
// tree does not have. The production estimator is `estimateJoin`
// (cardinality.go), which sees `*Join` nodes, merged left‖right ColumnRef
// indices, and no catalog at all. The ALGORITHM below is deliberately the same
// one, arm for arm, with joinrelsize.go's comments as its specification: what
// differs is only how the evidence is reached. Both must move together (the
// sibling-paths rule); the pointers between them are in each file's header.
//
// WHY IT MATTERS. Q9 equates `l_suppkey = ps_suppkey AND l_partkey =
// ps_partkey`. `estimateJoin` priced ONE of those pairs while
// `joinResidualSelectivity` excluded BOTH, so the joinrel read
// `6M · 800k / 10 000 = 481M` against an actual `5 997 241` and the search put
// it below the `part` filter instead of above it (09 §5.4). Pricing every pair
// the way `clauselist_selectivity` does instead gives the ordinary marginal
// estimate; R88 keeps that selectivity even when a bare composite unique key
// proves a no-fan-out ceiling. Only a declared FK may remove the equality
// pairs and substitute `1/ref_tuples`.

import (
	"slices"
	"math"

	"github.com/goopg/goopg/internal/catalog"
)

// uniqueKeyColumnSets is the plan-build-time stamp behind `SeqScan.UniqueKeys`
// / `IndexScan.UniqueKeys`: the column list of every UNIQUE index on tbl, read
// through the planner's OWN catalog so the active database's index set is used
// (the dbOid hazard, cost-model/14 §2).
//
// A composite unique index is accepted as the evidence upstream accepts a
// composite FK for. PG derives no-fan-out from `root->fkey_list` and — for
// SINGLE-column keys only (`has_unique_index`, plancat.c:2244 requires
// `nkeycolumns == 1`) — from `vardata->isunique`; neither reaches Q9's
// two-column `partsupp` PK. The substitution reproduces
// `get_variable_numdistinct`'s `isunique ⇒ nd = ntuples` on the key as a whole
// and is the one cost-model/14 §2 argued for.
//
// It is evidence for ESTIMATES only: a deferrable index counts, as it does for
// PG's isunique. A rewrite or an executor that relies on uniqueness must ask
// provenUniqueKeys.
func uniqueKeyColumnSets(cat catalog.Catalog, tbl *catalog.Table) [][]string {
	if cat == nil || tbl == nil {
		return nil
	}
	var out [][]string
	for _, idx := range plannerIndexes(cat, tbl) {
		// Without predicate implication, a partial unique index does not
		// prove that the whole scan output is unique.
		if idx == nil || !idx.Unique || idx.HasPredicate || len(idx.Columns) == 0 {
			continue
		}
		cols := make([]string, len(idx.Columns))
		copy(cols, idx.Columns)
		out = append(out, cols)
	}
	return out
}

// provesUnique reports whether idx proves that a scan of its table returns no
// two rows with equal keys: the index tests of relation_has_unique_index_for
// (indxpath.c). A deferrable constraint may be violated until the end of the
// transaction (indimmediate); without predicate implication a partial index
// says nothing about the other rows; expression keys are not matched here.
//
// inhParent marks the parent of an inheritance tree read with its children.
// Its indexes hold for its own rows only, so get_relation_info (plancat.c)
// lists none. A partitioned table is not one: its unique indexes span all
// partitions.
//
// The caller compares keys with an operator of the index's family
// (sameBtreeFamily). An operator class other than the type's default may
// define another equality; the pattern classes do not.
func provesUnique(idx *catalog.Index, inhParent bool) bool {
	return provesUniqueExprs(idx, inhParent) && !slices.Contains(idx.Columns, "")
}

// provesUniqueExprs is provesUnique for a caller that matches the expressions of
// the index too.
func provesUniqueExprs(idx *catalog.Index, inhParent bool) bool {
	if idx == nil || inhParent || !idx.Unique || !idx.IsImmediate() || idx.HasPredicate || len(idx.Columns) == 0 {
		return false
	}
	for _, opc := range idx.ColOpClasses {
		switch opc {
		case "", "text_pattern_ops", "varchar_pattern_ops", "bpchar_pattern_ops":
		default:
			return false
		}
	}
	return true
}

// provenUniqueKeys lists the column sets whose equality leaves at most one row
// of tbl. inhParent as in provesUnique.
func provenUniqueKeys(cat catalog.Catalog, tbl *catalog.Table, inhParent bool) [][]string {
	if cat == nil || tbl == nil || inhParent {
		return nil
	}
	var out [][]string
	for _, idx := range plannerIndexes(cat, tbl) {
		if provesUnique(idx, false) {
			out = append(out, idx.Columns)
		}
	}
	return out
}

// isInheritanceParentBinding reports whether b reads the parent of an
// inheritance tree together with its children. planFromTable gives only
// appended relations a tableoid column.
func isInheritanceParentBinding(b *rangeBinding) bool {
	return b.table != nil && b.tableOidColIdx > 0 && len(b.table.PartitionKey) == 0
}

// hasInheritanceChildren is the same question before the FROM clause is
// planned.
func hasInheritanceChildren(cat catalog.Catalog, tbl *catalog.Table) bool {
	im := inMemoryCat(cat)
	return im != nil && len(tbl.PartitionKey) == 0 &&
		len(catalog.AccessibleInheritanceChildren(im.InheritanceChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)), currentTempOwner(cat))) > 0
}

// sameBtreeFamily reports whether `a = b` is an operator of the default btree
// family of both types, as mergeopfamilies says. int = numeric and int8 =
// float8 are not: they compare after a conversion, under which distinct keys
// can be equal.
func sameBtreeFamily(a, b catalog.Type) bool {
	if a.Name == "" || b.Name == "" || a.IsArray != b.IsArray {
		return false
	}
	an, bn := a.Name, b.Name
	if an == bn {
		return true
	}
	if a.IsArray {
		return false
	}
	fa := btreeFamilyOf(an)
	return fa != "" && fa == btreeFamilyOf(bn)
}

// btreeFamilyOf names the built-in families with members of several types, or
// of one type under several names.
func btreeFamilyOf(name string) string {
	if isIntegerLikeType(name) {
		return "integer_ops"
	}
	switch name {
	case "float4", "real", "float8", "double precision":
		return "float_ops"
	case "text", "varchar", "character varying", "name":
		return "text_ops"
	case "bpchar", "character", "char":
		return "bpchar_ops"
	case "numeric", "decimal":
		return "numeric_ops"
	case "date", "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone":
		return "datetime_ops"
	case "bool", "boolean":
		return "bool_ops"
	case "inet", "cidr":
		return "network_ops"
	}
	return ""
}

// baseColumnRef is one join-key operand resolved all the way down to the leaf
// scan it comes from.
//
// `scan` is the leaf `Node` itself and is what identifies the RELATION
// INSTANCE — not `table`. A self-join (`nation n1, nation n2`, Q8) puts the
// SAME `*catalog.Table` pointer behind two scans, and keying the superkey
// bookkeeping on the table would let `n1.a = x AND n2.b = y` look like a
// two-column key of one relation. Pointer identity of the scan node is the
// cheapest thing that cannot make that mistake.
type baseColumnRef struct {
	scan  Node
	table *catalog.Table
	col   string
	// uniqueKeys is the scan's stamped evidence, carried here so the prover
	// does not have to re-switch on the node type.
	uniqueKeys [][]string
	// rawRows is the relation's RAW, unfiltered tuple count — the divisor
	// upstream insists on ("we should use the raw table tuple count, not any
	// estimate of its filtered or joined size", costsize.c:5852). Dividing by
	// the filtered count instead would claim every surviving row still finds a
	// partner. 0 when unknown, which disqualifies the relation as evidence.
	rawRows float64
	// ndistinct is the column's ANALYZE distinct count, 0 when unavailable —
	// what `columnNDistinctForChild` publishes.
	ndistinct int64
	// stats is the column's whole pg_statistic-equivalent row (nil when the
	// relation was never ANALYZEd), carried so a caller that needs a slot
	// this struct does not flatten — the MCV list and the null fraction,
	// which M0127-P5.6-g's `eqjoinsel_semi` MCV arm reads — does not have to
	// go through `columnStatsForChild` to get it.
	//
	// That distinction is the point: `columnStatsForChild` is the third
	// member of the resolver family described on `resolveBaseColumn`, and it
	// is the one still missing the `*IndexScan` arm. Reading MCVs through it
	// would make a semi-join's match fraction depend on whether the planner
	// happened to pick an index scan for the input. Reading them here cannot.
	stats *catalog.ColumnStats
}

// resolveBaseColumn walks a child plan tree to the base relation behind the
// column at logical index `idx`.
//
// It is the arm list the resolver FAMILY shares. The family's other question
// forms — `columnNDistinctForChild` (cardinality.go), `columnStatsForChild`
// (selectivity.go) and `columnRawRowsForChild` (selectivity.go) — all delegate
// here now, so those three can no longer drift from each other: same arm list,
// same coordinate rule, one answer about the same column. That is the fix for
// the sibling-path shape hard-won rule #2 is about — the `*Project` remap and
// the `*Join` arm each went in to ONE resolver first and the divergence was a
// live defect both times (M0125-0038, M0127-P5.6-e-ii/-e-iii), and take2 P1-26
// collapsed the duplicate walkers to end it.
//
// Delegation did NOT end the class, because a fifth walker over the same plan
// shapes survives outside the family: `relFilteredRowsWalk` (cardinality.go)
// asks a different question ("which relation is this subtree about") over the
// same arm list, so it cannot delegate — and it is where the divergence went
// next. It had the `*NestedLoopIndexJoin` arm; this function did not, for the
// whole life of the NLI node, and every column above an NLI resolved to
// nothing (see that arm below for what it cost). Third instance.
//
// `TestResolverFamilyArmListsAgree` (joinkeyproof_arms_test.go) now pins the
// two arm lists against each other by parsing both type switches, so a fourth
// instance fails a test instead of being found by a benchmark census. Adding a
// node type to either walker without the other is the failure it catches.
//
// Coordinate rule, identical to both twins: a `*Join`'s Predicate and key
// coordinates count from the start of the merged left‖right schema, so an index
// at or past the left input's width belongs to the right child, shifted down.
func resolveBaseColumn(idx int, child Node) (baseColumnRef, bool) {
	switch x := child.(type) {
	case *SeqScan:
		return baseColumnOfTable(x, x.Table, x.UniqueKeys, idx)
	case *ForeignScan:
		rel, col := x.RelColumn(idx)
		if rel == nil {
			return baseColumnRef{}, false
		}
		return baseColumnOfTable(rel, rel.Table, nil, col)
	case *IndexScan:
		// Heap-fetching probe: output schema is the table's column order,
		// same as *SeqScan.
		return baseColumnOfTable(x, x.Table, x.UniqueKeys, idx)
	case *BitmapHeapScan:
		// The table's column order, too. Without this arm a grouping or join
		// column fell back to the default distinct count as soon as its
		// relation was read through a bitmap.
		return baseColumnOfTable(x, x.Table, nil, idx)
	case *TidScan:
		return baseColumnOfTable(x, x.Table, nil, idx)
	// R63 (M1-display): unlike *IndexScan, the IOS leaf's output schema is
	// the narrowed `Covered` projection (plan.go), not the table's column
	// order, so `idx` must be remapped through `Covered[idx].Name` first —
	// the *Project rule for a fixed projection. IOS carries no UniqueKeys.
	// Empty/mismatched `Covered` misses exactly as today. A leaf arm (no
	// recursion into resolveBaseColumn), like *SeqScan/*IndexScan.
	case *IndexOnlyScan:
		if x.Table == nil || idx < 0 || idx >= len(x.Covered) {
			return baseColumnRef{}, false
		}
		tableIdx := -1
		for i := range x.Table.Columns {
			if x.Table.Columns[i].Name == x.Covered[idx].Name {
				tableIdx = i
				break
			}
		}
		if tableIdx < 0 {
			return baseColumnRef{}, false
		}
		return baseColumnOfTable(x, x.Table, nil, tableIdx)
	case *Filter:
		return resolveBaseColumn(idx, x.Child)
	case *Sort:
		return resolveBaseColumn(idx, x.Child)
	case *IncrementalSort:
		return resolveBaseColumn(idx, x.Child)

	// M0125-0038 (C5): a join input is routinely Project-wrapped, and this
	// lookup returning nothing through the wrapper is what made every such
	// equi-join fall back to defaultEqSelectivity — the "equi-join key
	// contributes no selectivity" symptom (Q10's rows=131280740 is exactly
	// l·r·0.005). The remap through `Targets` is also what P5.6-e-ii had to
	// add to `columnStatsForChild`, whose arm passed `idx` straight through:
	// a reordering or narrowing Project then answered for ANOTHER column,
	// which is worse than answering for none.
	case *Project:
		if idx >= 0 && idx < len(x.Targets) {
			if cr, ok := x.Targets[idx].(*ColumnRef); ok {
				return resolveBaseColumn(cr.Index, x.Child)
			}
		}
	case *Limit:
		return resolveBaseColumn(idx, x.Child)
	case *LockRows:
		return resolveBaseColumn(idx, x.Child)
	case *Gather:
		return resolveBaseColumn(idx, x.Child)
	case *GatherMerge:
		return resolveBaseColumn(idx, x.Child)
	case *Memoize:
		// Memoize changes neither its child's row shape nor the values in a
		// cached tuple.  Its typed IndexScan child is still the base-relation
		// path behind a grouping or selectivity Var; stopping here instead
		// silently drops the key's distinct contribution (TPC-DS Q39).
		if x.Child == nil {
			return baseColumnRef{}, false
		}
		return resolveBaseColumn(idx, x.Child)
	case *CTEScan:
		// The scan's schema is the body's output schema, position for
		// position.
		return resolveBaseColumn(idx, x.Child)
	case *SubqueryScan:
		// M0146-0005w: same position-for-position contract — the
		// wrapper's schema is the subplan's output, alias-renamed.
		return resolveBaseColumn(idx, x.Child)
	case *Materialize:
		// M0146-0010: same pass-through — buffering changes neither the
		// child's row shape nor the values in a tuple.
		return resolveBaseColumn(idx, x.Child)

	// M0127-P5.6-e-iii added this arm to the ndistinct lookup (P5.6-e-ii to
	// the stats twin). Upstream resolves a join-level Var straight to its
	// base relation's pg_statistic row (`examine_variable`, selfuncs.c) and
	// so does this, by walking down the side the merged coordinate lands in.
	// It is what makes a multi-level PK-FK chain size correctly rather than
	// compounding: `(lineitem ⋈ orders) ⋈ customer` on custkey needs
	// `orders.custkey`'s ndistinct from BELOW the first join, and resolving
	// nothing there made the whole chain fall through to
	// defaultEqSelectivity. A SEMI/ANTI join's Output() is left-only, so its
	// indices never reach the shift.
	case *Join:
		if x.Left == nil || x.Right == nil {
			return baseColumnRef{}, false
		}
		if len(x.Left.Output()) == 0 {
			return baseColumnRef{}, false
		}
		if lw := x.leftOutputWidth(); idx >= lw {
			return resolveBaseColumn(idx-lw, x.Right)
		}
		return resolveBaseColumn(idx, x.Left)

	// The `*Join` arm above and this one are the SAME rule over a second node
	// type: `*NestedLoopIndexJoin` is not a `*Join`, it carries `Outer`/`Inner`
	// (plan.go), and until this arm existed EVERY column read above an NLI
	// resolved to nothing. The consequences were not confined to join sizing:
	// `examineGroupVar` then priced each grouping variable at
	// `defaultNumDistinct`, the independence product saturated the closing
	// `numdistinct > rows` clamp in `estimateNumGroups`, and the aggregate's
	// output estimate became its INPUT row count (TPC-DS Q99 estimated 720657
	// against an actual 90 — 8007x — and reverted to 90 exactly with this arm;
	// Q62 359432 -> 150, exact). Because `columnStatsForChild` and
	// `columnRawRowsForChild` also delegate here, every `clauseSelectivity`
	// call above an NLI was reading defaults too. Diagnosis and the probe
	// measurements: docs/design/planner-rowest-collapse/DESIGN.md §3.
	//
	// This was the THIRD time an arm went into one member of the family and
	// not the others (see the doc comment above), which is why
	// `TestResolverFamilyArmListsAgree` now pins the two remaining arm lists
	// against each other mechanically instead of by comment.
	//
	// SEMI/ANTI needs no special case for the same reason it does not on
	// `*Join`: such a join's `Output()` is outer-only, so `idx >= ow` cannot
	// occur. A LEFT NLI resolves an inner column to its base relation exactly
	// as upstream's `examine_variable` does through an outer join.
	case *NestedLoopIndexJoin:
		if x.Outer == nil {
			return baseColumnRef{}, false
		}
		ow := len(x.Outer.Output())
		if ow == 0 {
			return baseColumnRef{}, false
		}
		if idx >= ow {
			if x.Inner == nil {
				return baseColumnRef{}, false
			}
			return resolveBaseColumn(idx-ow, x.Inner)
		}
		return resolveBaseColumn(idx, x.Outer)

	// R63 (M1-display): partial-mode ONLY. A partial aggregate's output
	// layout is [group exprs…, agg calls…, passthrough…], so a bare
	// *ColumnRef group expr is an identity remap one level down — the
	// *Project rule. Whole-mode aggs MUST miss here: `groupUniqueNDistinct`
	// answers them exactly (PG's isunique branch: grouped output IS unique)
	// and resolveBaseColumn is tried FIRST in `examineGroupVar`, so a
	// general arm would SHADOW exact agg-rows answers with base-nd
	// overestimates. `groupUniqueNDistinct` refuses partials (per-worker
	// rows are not the group count), so this arm converts only today's
	// misses; whole aggs keep today's behavior bit-identically.
	// Expressions, agg-call columns, and grouping-sets exoticism beyond
	// bare refs miss exactly as today. Exempted (not twinned) in
	// `resolverArmExemptions`: an aggregate's output is groups, not
	// base-rel rows, so the Yao walk must not descend through it.
	case *Aggregate:
		if x.Mode != AggModePartial {
			return baseColumnRef{}, false
		}
		if x.Child == nil || idx < 0 || idx >= len(x.GroupExprs) {
			return baseColumnRef{}, false
		}
		if cr, ok := x.GroupExprs[idx].(*ColumnRef); ok {
			return resolveBaseColumn(cr.Index, x.Child)
		}

	// M0145-0009 slice 4 (B-06 gap G1). A `*WindowAgg` publishes
	// `child row ++ func outputs` and is ROW-PRESERVING — one output row per
	// input row, values unchanged — so a coordinate landing in the
	// pass-through region describes exactly the child's column: same values,
	// same distinct count, same raw relation beneath it. Everything
	// `baseColumnRef` carries survives the crossing, which is what makes this
	// arm sound where the `*Aggregate` arm above is deliberately restricted:
	// an Aggregate's output rows are GROUPS, so its row set is not its
	// child's, and M0127-P5.6-g-ii MEASURED the unrestricted version worse.
	//
	// Upstream needs no such arm because its resolution happens at the parse
	// level: `examine_simple_variable` (selfuncs.c) walks into a subquery RTE
	// and reads the targetlist entry, and a window query's pass-through column
	// IS a plain `Var` of the underlying relation there — the WindowAgg is a
	// plan node that never stands between them. goopg resolves over the PLAN
	// tree, so the node has to be crossed explicitly.
	//
	// Fail-closed: a coordinate at or past the child's width is a window
	// function's own output — `rank()`, `sum() OVER (...)` — a computed value
	// with no base column, and it resolves to nothing.
	case *WindowAgg:
		if x.Child == nil || idx < 0 || idx >= len(x.Child.Output()) {
			return baseColumnRef{}, false
		}
		return resolveBaseColumn(idx, x.Child)
	case *SetOp:
		return inheritedColumn(x, idx)
	}
	return baseColumnRef{}, false
}

// groupUniqueNDistinct is `examine_simple_variable`'s GROUP-BY / DISTINCT arm
// (selfuncs.c) followed by `get_variable_numdistinct`'s `isunique` branch
// (selfuncs.c:6338) — the ONLY thing upstream is willing to learn about a
// column that comes out of a grouped subquery.
//
// M0127-P5.6-g-ii. The item was filed as "the `*HashAggregate` arm for
// `resolveBaseColumn`", and the reason the arm as filed measured WORSE is that
// upstream does not have it. `examine_simple_variable`, having walked into a
// subquery RTE, reaches:
//
//	/* The same idea as with DISTINCT clause works for a GROUP-BY too */
//	if (subquery->groupClause)
//	{
//	    if (list_length(subquery->groupClause) == 1 &&
//	        targetIsInSortList(ste, InvalidOid, subquery->groupClause))
//	        vardata->isunique = true;
//	    /* cannot go further */
//	    return;
//	}
//
// — it propagates UNIQUENESS and refuses to propagate STATISTICS. Grouping
// mashes the underlying column's distribution beyond recognition (the MCV list
// and the histogram describe the pre-grouping multiset), but it cannot destroy
// the fact that one row survives per distinct group value. A resolver arm that
// handed the base column's `ndistinct` and `stats` up through the aggregate
// would be answering with the wrong relation's distribution, which is the
// P5.6-e-ii defect class in a new place. This function therefore does not
// return a `baseColumnRef` at all: there is no base column to return.
//
// What upstream then does with `isunique` is the second half:
//
//	if (vardata->isunique)
//	    stadistinct = -1.0 * (1.0 - stanullfrac);
//
// A negative `stadistinct` is a FRACTION of the relation's rows, so the answer
// is `rel->tuples · (1 - nullfrac)`, and `stanullfrac` is 0 here because there
// is no statistics tuple (upstream returned before finding one). The distinct
// count of the grouped output is therefore exactly its row count — which is the
// truth, not a heuristic: `GROUP BY c` emits one row per distinct `c`.
//
// The row count is this subtree's own `EstimateRows`, which is upstream's
// `vardata->rel->tuples` — the SUBQUERY relation's size,
// i.e. after its HAVING qual. That is what makes this arm carry a restriction
// on the inner side into a semi-join estimate: Q18's inner is
// `lineitem GROUP BY l_orderkey HAVING sum(l_quantity) > 313`, whose HAVING is
// a `*Filter` above the `*Aggregate`, and the filter's selectivity reaches the
// join only through this number.
//
// The single-grouping-column restriction is upstream's and is load-bearing, not
// conservatism: with two grouping columns neither one is unique on its own
// (Q20's `GROUP BY ps_partkey, ps_suppkey` is exactly that shape), so the
// counting argument does not exist.
// The structural walk runs BEFORE `EstimateRows`, not after: this is called
// from `columnNDistinctForChild`, which the join search runs on every candidate
// pair, and an unconditional `EstimateRows` would re-walk the whole child
// subtree on every coordinate that resolves to no base column at all.
func groupUniqueNDistinct(idx int, child Node) (int64, bool) {
	if !resolvesToGroupUniqueColumn(idx, child) {
		return 0, false
	}
	rows := EstimateRows(child)
	if rows <= 0 {
		return 0, false
	}
	return rows, true
}

// resolvesToGroupUniqueColumn walks the same wrapper arms `resolveBaseColumn`
// walks — the two must agree about which node a coordinate lands on, or they
// would be describing different columns (hard-won rule #2) — and reports
// whether the coordinate lands on the sole grouping/DISTINCT key of a node that
// makes it unique.
//
// It deliberately does NOT recurse through `*Join`: upstream's comment on the
// recursive call says so ("even if the underlying column is unique, the
// subquery may have joined to other tables in a way that creates duplicates"),
// and a join below a grouping node is on the far side of the grouping anyway.
func resolvesToGroupUniqueColumn(idx int, child Node) bool {
	switch x := child.(type) {
	case *Filter:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *Sort:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *Limit:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *LockRows:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *Gather:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *GatherMerge:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *CTEScan:
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *SubqueryScan:
		// M0146-0005w: same contract as CTEScan — a coordinate crossing
		// the label must cross here exactly as it does in
		// resolveBaseColumn, or the pair describe different columns.
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *Materialize:
		// M0146-0010: transparent — same contract.
		return resolvesToGroupUniqueColumn(idx, x.Child)
	// The `*WindowAgg` twin of `resolveBaseColumn`'s arm. This function's own
	// contract says the two walkers must agree about which node a coordinate
	// lands on, so the arm is added here in the same change — a coordinate
	// that crosses the window there must cross it here too, or the pair would
	// be describing different columns.
	case *WindowAgg:
		if x.Child == nil || idx < 0 || idx >= len(x.Child.Output()) {
			return false
		}
		return resolvesToGroupUniqueColumn(idx, x.Child)
	case *Project:
		if idx >= 0 && idx < len(x.Targets) {
			if cr, ok := x.Targets[idx].(*ColumnRef); ok {
				return resolvesToGroupUniqueColumn(cr.Index, x.Child)
			}
		}
	case *Aggregate:
		// `Aggregate`'s output is [group exprs..., aggregate calls...,
		// passthrough...], so the sole grouping column is output index 0 —
		// `targetIsInSortList(ste, InvalidOid, subquery->groupClause)` with a
		// one-element groupClause. A partial/final split does not change which
		// output column the grouping key is, but a PARTIAL node's rows are one
		// worker's share rather than the group count, so only a whole-input
		// aggregate can answer.
		return x.Mode != AggModePartial && len(x.GroupExprs) == 1 && idx == 0
	case *Distinct:
		// The DISTINCT half of the same upstream test: `list_length(
		// subquery->distinctClause) == 1`. goopg's `*Distinct` is whole-row
		// over its output schema, so "exactly one DISTINCT column" is a
		// one-column output.
		return len(x.Output()) == 1 && idx == 0
	case *DistinctOn:
		// "We do the test this way so that it works for cases involving
		// DISTINCT ON" — `SELECT DISTINCT ON (a) a, b` has a one-element
		// distinctClause naming `a`, so `a` is unique in the output while `b`
		// is not. `KeyCols` is that clause in goopg's coordinates.
		return len(x.KeyCols) == 1 && x.KeyCols[0] == idx
	}
	return false
}

// baseColumnOfTable is the leaf arm shared by the two scan node types.
func baseColumnOfTable(scan Node, tbl *catalog.Table, uniq [][]string, idx int) (baseColumnRef, bool) {
	if tbl == nil || idx < 0 || idx >= len(tbl.Columns) {
		return baseColumnRef{}, false
	}
	ref := baseColumnRef{scan: scan, table: tbl, col: tbl.Columns[idx].Name, uniqueKeys: uniq}
	if tbl.Stats != nil {
		if rows := tableRows(tbl); rows > 0 {
			ref.rawRows = float64(rows)
		}
		if idx < len(tbl.Stats.Columns) {
			// take2 P2-09: resolve BOTH ndistinct forms. Reading
			// `.NDistinct` alone saw zero for every column whose distinct
			// count scales with the table — most keys — and every consumer
			// then fell to a default.
			ref.ndistinct = int64(tbl.Stats.Columns[idx].ResolvedNDistinct(ref.rawRows))
			ref.stats = &tbl.Stats.Columns[idx]
		}
	}
	// Without ANALYZE, PG's divisor is still `vardata->rel->tuples`: the
	// estimate_rel_size row count get_relation_info stamped on the rel
	// (plancat.c), never zero for a relation with a live block count. goopg
	// stamps the same estimate on the scan as EstRelRows.
	if ref.rawRows == 0 {
		if ss, ok := scan.(*SeqScan); ok && ss.EstRelRows > 0 {
			ref.rawRows = float64(ss.EstRelRows)
		}
		if fs, ok := scan.(*ForeignScan); ok {
			ref.rawRows = float64(foreignRowsGuess(fs.Table))
			if fs.ctx != nil && fs.ctx.Tuples > 0 {
				ref.rawRows = fs.ctx.Tuples // what the wrapper assumed
			}
		}
	}
	if fs, ok := scan.(*ForeignScan); ok && fs.sized != nil {
		ref.rawRows = fs.sized.Tuples
		if ref.stats != nil {
			ref.ndistinct = int64(ref.stats.ResolvedNDistinct(ref.rawRows))
		}
	}
	// take2 P1-19: `get_variable_numdistinct`'s isunique branch
	// (selfuncs.c:6332) — "assume it is unique no matter what pg_statistic
	// says". `examine_variable` sets `vardata->isunique` from
	// `has_unique_index`, which plancat.c:2244 restricts to SINGLE-column
	// unique indexes, and the override then reports the relation's tuple count
	// as the distinct count.
	//
	// It matters because goopg's per-column statistics come from a CAPPED
	// RESERVOIR even though the row count is an exact full-scan figure
	// (operators_analyze.go): a unique column whose sample happens to
	// understate its distinct count would otherwise have every equality
	// against it over-estimated, and every join on it under-divided. On the
	// TPC-H corpus Haas-Stokes already reaches the right answer for the PKs
	// probed (`o_orderkey` reports -1 on both engines), so this is a safety
	// net rather than a measured win — recorded as such rather than claimed
	// as one.
	if uniqueSingleColumnKey(uniq, tbl.Columns[idx].Name) && ref.rawRows > 0 {
		ref.ndistinct = int64(ref.rawRows)
	}
	return ref, true
}

// uniqueSingleColumnKey reports whether the named column is a unique key ON ITS
// OWN, which is `has_unique_index`'s condition (plancat.c:2244 requires
// `nkeycolumns == 1`). A multi-column unique key says nothing about any one of
// its columns — Q9's two-column `partsupp` PK is the standing example.
//
// It reads the scan's STAMPED uniqueness evidence rather than looking up
// indexes in the catalog, because that evidence is already what every other
// uniqueness argument in this file consumes and `baseColumnOfTable` has no
// catalog handle. One source, one answer.
func uniqueSingleColumnKey(uniq [][]string, col string) bool {
	if col == "" {
		return false
	}
	for _, k := range uniq {
		if len(k) == 1 && k[0] == col {
			return true
		}
	}
	return false
}

// soleBaseScan returns the ONE leaf scan a join input reduces to, or nil when
// the input is a join (or anything else) over more than one relation.
//
// It is the precondition of the key-implied row bound below: the counting
// argument needs the key relation to BE the whole side. If a join below has
// already duplicated the key relation's rows, an outer row matching a single
// key row can match several rows of the side and the bound gives nothing.
func soleBaseScan(n Node) Node {
	switch x := n.(type) {
	case *SeqScan:
		return x
	case *ForeignScan:
		if x.Rels != nil {
			return nil
		}
		return x
	case *IndexScan:
		return x
	case *TidScan:
		return x
	case *Filter:
		return soleBaseScan(x.Child)
	case *Sort:
		return soleBaseScan(x.Child)
	case *Project:
		return soleBaseScan(x.Child)
	case *Limit:
		return soleBaseScan(x.Child)
	case *LockRows:
		return soleBaseScan(x.Child)
	case *Gather:
		return soleBaseScan(x.Child)
	case *GatherMerge:
		return soleBaseScan(x.Child)
	}
	return nil
}

// joinSuperkeyEstimate is what the superkey pass tells `estimateJoin`. The
// field meanings are `superkeyEstimate`'s (joinrelsize.go) — see there for why
// `fired` cannot be recovered from `sel` after the fact.
type joinSuperkeyEstimate struct {
	sel     float64
	covered []bool
	// fired means a declared-FK selectivity substitution consumed clauses.
	fired bool
	// boundProven is independent: a bare unique key can establish a sound
	// ceiling while leaving its equality in ordinary selectivity accounting.
	boundProven bool
	// rowsBound is the tightest STRUCTURAL upper bound on the join's output
	// implied by the proven keys, or +Inf when none is provable.
	rowsBound float64
}

// resolvedPair is one equi-pair with each end resolved to a base column
// INDEPENDENTLY of the other.
//
// Requiring BOTH ends was this mechanism's first shape and it was measured
// wrong (Q20's `partsupp ⋈ (SELECT … GROUP BY ps_partkey, ps_suppkey)`, whose
// right side is a HashAggregate no resolver can see through: the proof went
// unmade and the joinrel read 283 against 236 624 actual). The uniqueness
// argument only ever concerns the KEY side — `partsupp` is unique over
// `(ps_partkey, ps_suppkey)`, so each row of the other side matches at most one
// of its rows whatever that other side IS, and the pairs being join clauses of
// THIS join is already the guarantee that the other end lives on the other
// side. Only the declared-FK arm genuinely needs the far end's identity, since
// it has to find the referenced PARENT relation; that arm still demands it.
type resolvedPair struct {
	left, right     baseColumnRef
	leftOK, rightOK bool
}

// superkeyJoinEstimate applies FK selectivity over a finished `*Join` and
// separately discovers bare-unique structural bounds. Only a declared FK
// removes its covered pairs and contributes 1/(referenced RAW tuple count);
// a bare unique key leaves its equality pairs for ordinary selectivity.
//
// The three properties reproduced from upstream are spelled out in
// joinrelsize.go's `superkeyJoinSelectivity` header and hold identically here:
// the FK divisor is the RAW count; the WHOLE key must be covered ("if we
// failed to remove all the matching clauses we expected to find, chicken out",
// costsize.c:5760) while the CLAUSE list may be partial; and an FK pair is
// consumed once. Bare-unique candidates are all inspected because their bounds
// depend on opposite-side post-filter rows rather than divisor order.
func superkeyJoinEstimate(j *Join, pairs []JoinKeyPair) joinSuperkeyEstimate {
	est := joinSuperkeyEstimate{sel: 1.0, covered: make([]bool, len(pairs)), rowsBound: math.Inf(1)}
	if j == nil || j.Left == nil || j.Right == nil || len(pairs) == 0 {
		return est
	}
	leftWidth := len(j.Left.Output())
	if leftWidth == 0 {
		return est
	}

	resolved := make([]resolvedPair, len(pairs))
	live := false
	for i, p := range pairs {
		lcr, lok := p.Left.(*ColumnRef)
		rcr, rok := p.Right.(*ColumnRef)
		if !lok || !rok {
			continue
		}
		// A key column equated to an EXPRESSION rather than to a stored
		// column constrains nothing about fan-out, which is why only bare
		// ColumnRefs get this far (joinrelsize.go's `joinKeyPairOf` makes
		// the same test).
		l, okL := resolveBaseColumn(lcr.Index, j.Left)
		ridx := rcr.Index
		if ridx >= leftWidth {
			ridx -= leftWidth
		}
		r, okR := resolveBaseColumn(ridx, j.Right)
		if !okL && !okR {
			continue
		}
		resolved[i] = resolvedPair{left: l, right: r, leftOK: okL, rightOK: okR}
		live = true
	}
	if !live {
		return est
	}

	// The sides the bound may be taken against, resolved once.
	leftSole := soleBaseScan(j.Left)
	rightSole := soleBaseScan(j.Right)

	// Bare UNIQUE evidence is bound-only. Examine every candidate over the
	// intact pairs: shared pairs can establish distinct post-filter bounds, and
	// the FK pass below must see the original pair set as well.
	for _, key := range provableJoinKeys(resolved, make([]bool, len(pairs)), func(k provenJoinKey) bool { return !k.fromFK }) {
		if b, ok := joinKeyRowsBound(key, leftSole, rightSole, j); ok && b < est.rowsBound {
			est.rowsBound, est.boundProven = b, true
		}
	}

	for {
		key, ok := bestProvableJoinKey(resolved, est.covered, func(k provenJoinKey) bool { return k.fromFK })
		if !ok {
			break
		}
		for _, i := range key.pairs {
			est.covered[i] = true
		}
		est.sel *= 1.0 / key.rawTuples
		est.fired = true
		if b, ok := joinKeyRowsBound(key, leftSole, rightSole, j); ok && b < est.rowsBound {
			est.rowsBound, est.boundProven = b, true
		}
	}
	est.sel = clampSelectivity(est.sel)
	return est
}

// provenJoinKey is one applicable key: which pairs it covers, what to divide
// by, and which SCAN the key makes unique.
//
// `keyScan` is not always the scan the constraint was declared on — for a
// declared FK it is the referenced PARENT, since that is the side the key makes
// unique — and it is the field the row bound reads, so the same asymmetry
// `rawTuples` encodes has to be encoded here too.
type provenJoinKey struct {
	pairs     []int
	rawTuples float64
	keyScan   Node
	fromFK    bool
}

// joinKeyRowsBound is the plan-node counterpart of keyImpliedRowsBound. A key
// bounds a join only when its scan is the whole input side; a join below it may
// otherwise already have duplicated its key rows.
func joinKeyRowsBound(key provenJoinKey, leftSole, rightSole Node, j *Join) (float64, bool) {
	if j == nil {
		return 0, false
	}
	switch {
	case key.keyScan != nil && key.keyScan == leftSole:
		return float64(EstimateRows(j.Right)), true
	case key.keyScan != nil && key.keyScan == rightSole:
		return float64(EstimateRows(j.Left)), true
	}
	return 0, false
}

// bestProvableJoinKey finds the key with the largest divisor over the pairs not
// yet consumed. Scans are visited in pair order and each scan's candidate keys
// in stamped (catalog) order, so the answer does not move between runs.
func bestProvableJoinKey(resolved []resolvedPair, covered []bool, admit func(provenJoinKey) bool) (provenJoinKey, bool) {
	candidates := provableJoinKeys(resolved, covered, admit)
	var best provenJoinKey
	found := false
	for _, cand := range candidates {
		if !found || cand.rawTuples > best.rawTuples {
			best, found = cand, true
		}
	}
	return best, found
}

// provableJoinKeys enumerates the candidate evidence over the currently
// available pairs. The FK pass chooses its largest raw-tuple divisor; bare
// unique bounds instead inspect every candidate because their tightness comes
// from the opposite side's post-filter rows.
func provableJoinKeys(resolved []resolvedPair, covered []bool, admit func(provenJoinKey) bool) []provenJoinKey {
	// equated[scan] = the columns of that relation instance which a still
	// available pair equates to something on the other side of this join.
	type scanState struct {
		ref  baseColumnRef
		cols map[string]bool
	}
	order := make([]Node, 0, 2*len(resolved))
	state := make(map[Node]*scanState, 2*len(resolved))
	note := func(ref baseColumnRef) {
		st := state[ref.scan]
		if st == nil {
			st = &scanState{ref: ref, cols: make(map[string]bool)}
			state[ref.scan] = st
			order = append(order, ref.scan)
		}
		st.cols[ref.col] = true
	}
	for i, rp := range resolved {
		if covered[i] {
			continue
		}
		if rp.leftOK {
			note(rp.left)
		}
		if rp.rightOK {
			note(rp.right)
		}
	}

	var out []provenJoinKey
	consider := func(cand provenJoinKey) {
		if cand.rawTuples < 1 || len(cand.pairs) == 0 {
			return
		}
		if admit != nil && !admit(cand) {
			return
		}
		out = append(out, cand)
	}
	for _, scan := range order {
		st := state[scan]
		// A UNIQUE index on this relation makes the relation itself the key
		// side: each row of the other side matches at most one of its rows,
		// so the divisor is its OWN raw count.
		if st.ref.rawRows >= 1 {
			for _, key := range st.ref.uniqueKeys {
				if !columnsSubset(key, st.cols) {
					continue
				}
				consider(provenJoinKey{
					pairs:     coveringJoinPairs(resolved, covered, scan, key),
					rawTuples: st.ref.rawRows,
					keyScan:   scan,
				})
			}
		}
		// A FOREIGN KEY declared ON this relation makes it the CHILD side.
		// Each child row matches exactly one PARENT row, so the divisor is
		// the PARENT's raw count (`1.0 / ref_tuples`, costsize.c:5847) —
		// dividing by the child's instead would divide the fact table's
		// cardinality out of the join, the defect ledgered against
		// `uniqueNoFanoutRawCount` (bushy.go).
		if st.ref.table == nil {
			continue
		}
		for _, fk := range st.ref.table.ForeignKeys {
			// R125: `NotValid` is not a filter — see the long note in
			// joinrelsize.go's twin loop. PG gates on `conenforced` only
			// (plancat.c:642-644). This site can set `rowsBound`, but every
			// consumer of it is a clamp on a row ESTIMATE, so an unvalidated
			// constraint costs optimism, never correctness.
			if fk.NotEnforced || !columnsSubset(fk.Columns, st.cols) {
				continue
			}
			parent, ok := fkParentScan(resolved, covered, scan, fk)
			if !ok {
				continue
			}
			consider(provenJoinKey{
				pairs:     coveringJoinPairs(resolved, covered, scan, fk.Columns),
				rawTuples: parent.rawRows,
				keyScan:   parent.scan,
				fromFK:    true,
			})
		}
	}
	return out
}

// coveringJoinPairs returns the indexes of the still-available pairs that
// equate relation instance `scan`'s column set `key` to the other side, or nil
// unless EVERY key column has such a pair behind it — PG's chicken-out branch
// (costsize.c:5760), which is what makes a partial cover prove nothing.
func coveringJoinPairs(resolved []resolvedPair, covered []bool, scan Node, key []string) []int {
	want := make(map[string]bool, len(key))
	for _, c := range key {
		want[c] = true
	}
	var out []int
	seen := make(map[string]bool, len(key))
	for i, rp := range resolved {
		if covered[i] {
			continue
		}
		ends := make([]baseColumnRef, 0, 2)
		if rp.leftOK {
			ends = append(ends, rp.left)
		}
		if rp.rightOK {
			ends = append(ends, rp.right)
		}
		for _, end := range ends {
			if end.scan != scan || !want[end.col] {
				continue
			}
			out = append(out, i)
			seen[end.col] = true
			break
		}
	}
	if len(seen) != len(want) {
		return nil
	}
	return out
}

// fkParentScan resolves a declared FK's referenced side to a relation instance
// this join actually equates the child against.
//
// Matching through the pairs rather than through `fk.RefTable` alone is what
// keeps the proof tied to the join in front of us: a query may join the child
// to a DIFFERENT table of the same name in another schema, or not to the parent
// at all.
func fkParentScan(resolved []resolvedPair, covered []bool, child Node, fk catalog.ForeignKey) (baseColumnRef, bool) {
	for i, rp := range resolved {
		if covered[i] {
			continue
		}
		// Both ends must resolve here: this arm has to name the referenced
		// PARENT relation, which the unique-index arm never needs to.
		if !rp.leftOK || !rp.rightOK {
			continue
		}
		var other baseColumnRef
		switch {
		case rp.left.scan == child:
			other = rp.right
		case rp.right.scan == child:
			other = rp.left
		default:
			continue
		}
		if other.table == nil || !fk.References(other.table) || other.rawRows < 1 {
			continue
		}
		return other, true
	}
	return baseColumnRef{}, false
}

// ---------------------------------------------------------------------------
// The join-GRAPH sibling of the proof above (`graphEndOf`,
// `graphJoinKeyDivisor`, `bestProvableGraphKey`, `coveringGraphEdges`,
// `graphFKParentRaw`) lived here from M0127-P5.6-f-ii until M0127-P6.3.
//
// It existed for ONE consumer: `estimateJoinCost` (bushy.go) priced a
// candidate join DURING subset enumeration, over `joinEdge`s and bitmasks,
// with no `*Join` node to prove a key over — so the same superkey/FK proof had
// to be written a second time in the graph's coordinate space. P6.3 deleted
// that enumerator (08 §4), and with it the only caller. The `*Join`-space
// prover above is the survivor and is now the sole implementation, which
// retires the sibling-paths obligation (rule #2) the pair carried.
//
// Nothing is lost by the deletion: the two deliberate weaknesses of the graph
// version — no `covered` list, so edges left uncovered by a proven key
// contributed no selectivity of their own, and no 04 §3.3 `rowsBound` — were
// consequences of the integer DP's table-wide-maximum pricing, and the search
// that replaced it prices clauses individually through `joinrelsize.go`.

// columnsSubset moved here from `bushy.go` at M0127-P6.3: its last two
// consumers are this file's `*Join`-space superkey proof and `joinrelsize.go`,
// both of which outlived the DP that first needed it (08 §4).
// columnsSubset reports whether every name in want is present in have.
func columnsSubset(want []string, have map[string]bool) bool {
	if len(want) == 0 {
		return false
	}
	for _, c := range want {
		if !have[c] {
			return false
		}
	}
	return true
}

package optimizer

// M0127-P5.6-a — the join-selectivity substrate: PG's `examine_variable`,
// `get_variable_numdistinct` and `eqjoinsel`'s no-MCV arm, expressed over the
// join search's own `restrictInfo` operands.
//
// PG oracle: `eqjoinsel_inner` (both branches since M0146-0230) and `neqjoinsel`
// (utils/adt/selfuncs.c), `get_variable_numdistinct` (same file),
// `clause_selectivity_ext`'s `s1 = 0.5` fall-through
// (optimizer/path/clausesel.c:691), and the DEFAULT_* constants in
// include/utils/selfuncs.h. Design: leftdeep-joins
// [04](../../docs/design/leftdeep-joins/04-cost-and-cardinality.md) §3.2.
//
// WHY THIS IS THE FIRST SLICE OF P5.6. The Q9 estimate chain
// (1,250 → 37M → 1.5e11 → 1.1e15 → 5.9e15 against an actual 175) is compounding
// ndistinct error, and the compounding has a specific source: the legacy DP
// divides |L|·|R| by the PRODUCT of every spanning edge's per-side NDV
// (`estimateJoinCost`, bushy.go:1266-1301), where PG divides by ONE ndistinct —
// the larger of the two sides' — per clause. Two clauses of the same
// equivalence class therefore charge twice in the old model and once in PG's;
// that is the same double-count 04 §5 says the ×2.0 `inferredEdgePenalty` was
// papering over, in the cost dimension instead of the cardinality one where the
// error lives. `selectivityClauses` (joinrestrict.go) already picks the one
// member per class; this file is what prices the members it hands back.
//
// The estimator is deliberately NOT the whole `calcJoinrelSize`: the sizer also
// owns the FK-superkey override, the FK clamp and the fallback caps (04 §3.1,
// §3.3), each of which decides which clauses ever reach these functions. Those
// are P5.6-b's and P5.6-c's; landing the per-clause primitive first means the
// override can be tested against a general path that already works, rather than
// against nothing.
//
// SIBLING NOTE (hard-won rule #2). The legacy `sideKeyDistinct` /
// `uniqueNoFanoutRawCount` family in bushy.go is NOT a sibling of this one that
// must be kept in sync: it serves the subset-bitmask DP that P6.3 deletes, it
// answers in int64 saturating arithmetic, and its fallback (the table's largest
// per-column sample NDistinct) is not a PG behaviour at all. The two coexist
// because they belong to two different cost models, which 04 §1 forbids mixing
// inside one comparison — not because either is a copy of the other.
//
// No longer inert (M0127-P5.9, 2026-08-06): `GOOPG_PGSHAPED_DP` is ON by
// default, `sizeJoinRel` landed at P5.6-b, and `planSelect` calls the search —
// these estimates price production joins. Validated in isolation by
// `joinselectivity_test.go`.

import (
	"math"
	"math/bits"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

const (
	// defaultNumDistinct is DEFAULT_NUM_DISTINCT (selfuncs.h): the ndistinct
	// assumed for a column with no usable statistics. It is deliberately a
	// small number — PG's comment calls it "a plausible value for a column with
	// no stats" — and its effect on a join is a selectivity of 1/200, i.e.
	// DEFAULT_EQ_SEL, which is why an equality between two unanalysed columns
	// lands on exactly PG's default rather than on a second, differently-chosen
	// constant.
	defaultNumDistinct = 200.0

	// defaultIneqJoinSel is DEFAULT_INEQ_SEL (selfuncs.h), the value PG's
	// `scalarltjoinsel` and its siblings return unconditionally: upstream has
	// no join-selectivity model for an ordering comparison at all
	// (selfuncs.c:2908 is a one-line `PG_RETURN_FLOAT8(DEFAULT_INEQ_SEL)`).
	defaultIneqJoinSel = 0.3333333333333333

	// defaultUnhandledClauseSel is `clause_selectivity_ext`'s initialiser
	// (clausesel.c:691, "default for any unhandled clause type"). It is 0.5,
	// NOT the 1/3 `defaultGenericSelectivity` the pre-search estimator uses for
	// a baserel qual (cardinality.go:31) — the two are different constants in
	// upstream too, and mixing them here would import a goopg-only number into
	// the currency 04 §1 defines as PG's.
	defaultUnhandledClauseSel = 0.5
)

// joinVarStats is `VariableStatData` (selfuncs.h) reduced to the fields these
// two estimators actually read: the column's ANALYZE statistics, the RAW row
// count of the relation it belongs to, and whether it is a boolean column.
//
// The zero value is the "could not resolve this operand" case, and it is a
// legitimate answer rather than a failure — PG reaches the same state whenever
// `examine_variable` is handed a non-Var expression, and every field below is
// read defensively so the estimate degrades to DEFAULT_NUM_DISTINCT instead of
// to a wrong number.
//
// `tuples` is the relation's raw (pre-filter) row count, PG's
// `vardata->rel->tuples`, and NOT the joinrel's or even the baserel's
// post-filter `rows`. That is upstream's choice and it is load-bearing: the
// distinct-value count of a column is a property of the stored column, so
// scaling a stored fraction by a FILTERED row count would report fewer distinct
// values merely because a WHERE clause removed rows the fraction was measured
// over, and a join's selectivity would then improve every time an unrelated
// qual was added.
type joinVarStats struct {
	stats  *catalog.ColumnStats
	tuples float64
	// rows is the relation's FILTERED (post-qual) row count, PG's
	// `vardata->rel->rows`. The bucket scaler (B-16) prices the rows actually
	// hashed, while `tuples` stays raw. Zero when the context was hand-built
	// without it; the scaler reads that as "no filter info" and skips.
	rows   float64
	isBool bool

	// typeName is the column's catalog type. Histogram bounds are stored as
	// STRINGS, so every comparison against them needs the type to know whether
	// to compare numerically or byte-wise — `histCmp` falls back to
	// strings.Compare without it, which orders "10" before "9". take2 P2-12.
	typeName string

	// isUnique is PG's `vardata->isunique` for the one case goopg sets it:
	// the output column of a derived ANY_subquery leaf that is the
	// sub-select's lone DISTINCT/GROUP BY column (baseRelInfo.
	// subqueryUniqueOutput). `getVariableNumDistinct` then treats the column
	// as unique over the relation's rows, as upstream does.
	isUnique bool

	// probe is get_actual_variable_range for a Var of a base relation (nil
	// for a derived leaf, whose rel has no indexes) — what
	// ineq_histogram_selectivity consults at the histogram's ends when
	// mergejoinscansel calls scalarineqsel (M0146-0233).
	probe endpointProbe
}

// examineJoinVar resolves ONE operand of a join clause to its base relation's
// statistics — PG's `examine_variable` (selfuncs.c) at goopg's fidelity level.
//
// `relids` is the operand's own relset, which for a canonical equijoin is the
// `leftRelids`/`rightRelids` split `restrictInfo` already carries. The operand
// resolves only when that set names exactly ONE base relation and the
// expression is a bare column of it; both halves are required and neither is a
// formality:
//
//   - a multi-rel operand (`b.y + c.z` in `a.x = b.y + c.z`) has no single
//     relation whose statistics could describe it, which is exactly the case
//     upstream leaves `vardata->rel` NULL for;
//   - an expression operand over one relation (`upper(b.y)`) could in principle
//     be described by an expression index's statistics, which goopg's catalog
//     does not have.
//
// Resolution is by column NAME, not by `ColumnRef.Index`. The search's clauses
// are written in the pre-search CONCATENATION's coordinate space (03 §10), so
// `Index` is a global offset into `Left ++ Right ++ …` and indexing
// `Stats.Columns` — which is positional over the base table's own columns —
// with it would silently read a different column's statistics whenever the
// relation is not the first one in the FROM list. `columnStatsByName`
// (pathparamindex.go) is the same door the parameterised index paths resolve
// through, for the same reason.
func (s *searchCtx) examineJoinVar(key Expr, relids RelSet) joinVarStats {
	var v joinVarStats
	i, cr, ok := s.resolveJoinVarColumn(key, relids)
	if ok && i >= 0 && i < len(s.relInfos) && s.relInfos[i].table != nil && cr != nil {
		for _, c := range s.relInfos[i].table.Columns {
			if c.Name == cr.Name {
				v.typeName = c.Type.Name
				break
			}
		}
	}
	if cr != nil {
		// PG's BOOLOID arm of `get_variable_numdistinct`: a boolean column has
		// two values whether or not anyone has analysed it. Recorded even for
		// an operand that did NOT resolve to a relation, because the type is on
		// the operand rather than on the statistics.
		v.isBool = cr.Type.Name == "bool"
	}
	if s != nil && cr == nil {
		if j, k := s.joinExprKey(key, relids); k != nil {
			info := &s.relInfos[j]
			v.tuples, v.rows = float64(info.baseRows), float64(info.filteredRows)
			v.typeName, v.isBool, v.isUnique = k.typ.Name, k.typ.Name == "bool", k.unique
			if !info.inhParent {
				v.stats = k.stats
				v.probe = actualRangeProbe(exprKeyTable(info.table, []exprKey{*k}), k.name)
			}
			return v
		}
	}
	if s != nil && cr == nil && relids != 0 && relids&(relids-1) == 0 {
		// An expression over one relation has no statistics unless it is the
		// key of an index, but examine_variable knows the relation and so its size.
		if j := bits.TrailingZeros32(uint32(relids)); j < len(s.relInfos) {
			info := &s.relInfos[j]
			v.tuples, v.rows = float64(info.baseRows), float64(info.filteredRows)
			if info.leafTuples > 0 {
				v.tuples, v.rows = info.leafTuples, info.leafRows
			}
		}
		v.isBool = exprType(key).Name == "bool"
		return v
	}
	if !ok {
		// M0145-0008ab: `examine_simple_variable`'s RTE_SUBQUERY arm. A
		// derived leaf has no catalog table to read statistics from, but PG
		// still learns one fact from the sub-select: its lone DISTINCT or
		// GROUP BY output column is unique. vardata->rel is the subquery rel,
		// so `tuples`/`rows` are the leaf's own.
		if relids = s.columnRelids(cr, relids); cr != nil && relids != 0 && relids&(relids-1) == 0 {
			j := bits.TrailingZeros32(uint32(relids))
			if j < len(s.relInfos) {
				info := &s.relInfos[j]
				// M0146-0227: a Var of a base relation inside a searched
				// sub-problem leaf is still that relation's Var to
				// examine_variable (find_base_rel), with its statistics,
				// tuples and rows — not the sub-problem's.
				if bv, found := info.subproblemBaseVars[cr.SourceTableIdx]; found && bv.table != nil {
					for _, c := range bv.table.Columns {
						if c.Name == cr.Name {
							v.typeName = c.Type.Name
							break
						}
					}
					v.tuples = bv.tuples
					v.rows = bv.rows
					v.stats = columnStatsByName(bv.table, cr.Name)
					v.probe = actualRangeProbe(bv.table, cr.Name)
					return v
				}
				// M0146-0009e: vardata->rel = find_base_rel(varno) is
				// unconditional for a Var operand, so the leaf's own row
				// estimates stand in even when no column statistics
				// resolve — prefix derived leaves carry them in
				// leafTuples/leafRows, pulled/synthetic derived leaves
				// (table == nil) already carry EstimateRows in baseRows.
				if info.leafTuples > 0 {
					v.tuples = info.leafTuples
					v.rows = info.leafRows
				} else if info.table == nil {
					v.tuples = float64(info.baseRows)
					v.rows = float64(info.filteredRows)
				}
				if info.subqueryUniqueOutput || info.uniqueOutCols[cr.Name] {
					v.isUnique = true
				}
				v.stats = s.derivedLeafColumnStats(j, cr.Name)
			}
		}
		return v
	}
	info := s.relInfos[i]
	v.tuples = float64(info.baseRows)
	v.rows = float64(info.filteredRows)
	v.stats = columnStatsByName(info.statistics(), cr.Name)
	v.probe = s.relProbe(i, cr.Name)
	// M0146-0009e: a derived leaf resolves `ok` through its binding's
	// synthetic catalog.Table, but that table carries no statistics —
	// columnStatsByName already returns nil for it. What the catalog path
	// cannot supply is vardata->rel: PG's leaf is the derived rel itself,
	// so its tuples are the leaf's own estimate, and the body's lone
	// GROUP BY / DISTINCT key is isunique.
	if info.leafTuples > 0 {
		v.tuples = info.leafTuples
		v.rows = info.leafRows
		if info.uniqueOutCols[cr.Name] {
			v.isUnique = true
		}
	}
	if v.stats == nil {
		v.stats = s.derivedLeafColumnStats(i, cr.Name)
	}
	return v
}

// derivedLeafColumnStats is `examine_simple_variable`'s RTE_SUBQUERY /
// RTE_CTE recursion (selfuncs.c): a column of a derived leaf — a subquery or
// a non-recursive CTE — takes the statistics of the base column the
// sub-select's targetlist entry is a plain Var of. vardata->rel stays the
// derived rel, so the caller keeps the leaf's own tuples and rows; only the
// statistics tuple comes from below.
//
// goopg resolves over the planned body rather than the parse tree, through
// resolveBaseColumn — whose arm list carries upstream's punts by
// construction: no arm for set operations or DISTINCT, a GROUP BY
// Aggregate refused, a Project crossed only for a bare column (an
// expression target is not a Var). TPC-DS Q95's `ws_wh.ws_order_number`
// resolves to web_sales.ws_order_number this way; without it the semi join
// over the CTE punted to 0.5 and priced its nested loop as scanning the
// whole CTE per outer row (M0146-0005dq).
func (s *searchCtx) derivedLeafColumnStats(j int, name string) *catalog.ColumnStats {
	rels := s.levelRels(1)
	if j < 0 || j >= len(rels) || rels[j] == nil || rels[j].baseLeaf == nil || name == "" {
		return nil
	}
	leaf := rels[j].baseLeaf
	inner := leaf
	for {
		if f, isF := inner.(*Filter); isF && f.Child != nil {
			inner = f.Child
			continue
		}
		break
	}
	switch inner.(type) {
	case *CTEScan, *SubqueryScan:
	default:
		return nil
	}
	pos := -1
	for k, c := range leaf.Output() {
		if c.Name == name {
			if pos >= 0 {
				return nil // ambiguous output name
			}
			pos = k
		}
	}
	if pos < 0 {
		return nil
	}
	ref, ok := resolveBaseColumn(pos, leaf)
	if !ok || ref.table == nil {
		return nil
	}
	return columnStatsByName(ref.table, ref.col)
}

// derivedLeafUniqueCols names the leaf output columns PG's
// `examine_simple_variable` marks isunique for a FROM-clause derived leaf:
// the leaf body's lone GROUP BY or DISTINCT(ON) key (selfuncs.c:5865-5883),
// generalized to per-column form (M0146-0009e). Column names are read in the
// leaf's own output schema so they match the probed ColumnRef.Name. Every
// other shape — base scans, VALUES, function scans, set-ops, multi-key or
// unkeyed bodies — returns nil, upstream's punting behavior.
func derivedLeafUniqueCols(scan Node) map[string]bool {
	// leaf-local *Filter wrappers do not reach uniqueness classification
	// (a filter shrinks the leaf's rows but cannot change which of its
	// output columns are unique). *SubqueryScan is deliberately NOT
	// stripped here — it is a labeling wrapper whose schema carries the
	// leaf's output names, which is the naming space the probed
	// ColumnRef.Name lives in.
	for {
		if f, ok := scan.(*Filter); ok && f.Child != nil {
			scan = f.Child
			continue
		}
		break
	}
	var body Node
	var out Schema
	var st *cteOutputStats
	switch x := scan.(type) {
	case *CTEScan:
		if x.cte == nil {
			return nil
		}
		st = x.cte.outputStats()
		out = x.Output()
	case *SubqueryScan:
		body = x.Child
		out = x.Output()
	case *Materialize:
		// M0146-0010: transparent wrapper — analyse the child.
		body = x.Child
		out = x.Output()
	case *Project:
		// M0146-0120: a derived leaf whose trivial Subquery Scan was
		// stripped reaches the search as the sub-select's own top Project;
		// its output is the leaf's output, position for position. Over a
		// base scan the walk below finds no grouping and answers nil.
		body = x
		out = x.Output()
	default:
		return nil
	}
	var uniq map[int]bool
	if st != nil {
		uniq = make(map[int]bool)
		for i := range st.cols {
			if st.cols[i].unique {
				uniq[i] = true
			}
		}
	} else {
		uniq = loneKeyPositions(body, len(out))
		// M0146-0120: examine_simple_variable recurses through a
		// sub-select level that neither groups nor de-duplicates, into the
		// sub-select its target Var reads, and marks isunique at the first
		// level that has a lone GROUP BY / DISTINCT key on it (TPC-DS Q44:
		// `asceding.item_sk` → v11 (a window) → v1's `GROUP BY ss_item_sk`).
		for i := range out {
			if !uniq[i] && derivedColumnIsUnique(i, body, 0) {
				if uniq == nil {
					uniq = map[int]bool{}
				}
				uniq[i] = true
			}
		}
	}
	if len(uniq) == 0 {
		return nil
	}
	names := make(map[string]bool, len(uniq))
	for i := range uniq {
		if i < len(out) && out[i].Name != "" {
			names[out[i].Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// derivedColumnIsUnique is `examine_simple_variable`'s recursion for the
// isunique flag (selfuncs.c, RTE_SUBQUERY arm), over the planned body: the
// column at output position idx of n is unique when the walk reaches a lone
// GROUP BY key or the only DISTINCT / DISTINCT ON column. The walk crosses
// what PG's recursion crosses — a level with no grouping and no DISTINCT,
// whose target is a plain Var of a lower relation (a bare-column Project
// target, the pass-through region of a WindowAgg, filters, sorts, limits,
// gathers and scan wrappers, and either side of a join, as
// resolveBaseColumn's coordinate rule maps it) — and stops, false, at
// whatever PG stops at: any other grouping or DISTINCT, a set operation, an
// expression target, or a base relation (a base column is never isunique
// here: the recursion leaves the flag unset above a plain table).
func derivedColumnIsUnique(idx int, n Node, depth int) bool {
	if n == nil || idx < 0 || depth > 64 {
		return false
	}
	switch x := n.(type) {
	case *Aggregate:
		return x.Mode != AggModePartial && len(x.GroupingSets) == 0 &&
			len(x.GroupExprs) == 1 && idx == 0
	case *Distinct:
		return idx == 0 && len(x.Output()) == 1
	case *DistinctOn:
		return len(x.KeyCols) == 1 && idx == x.KeyCols[0]
	case *Project:
		if idx < len(x.Targets) {
			if cr, ok := x.Targets[idx].(*ColumnRef); ok {
				return derivedColumnIsUnique(cr.Index, x.Child, depth+1)
			}
		}
		return false
	case *WindowAgg:
		if x.Child == nil || idx >= len(x.Child.Output()) {
			return false
		}
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Filter:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Sort:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *IncrementalSort:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Limit:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Gather:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *GatherMerge:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Materialize:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *SubqueryScan:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *CTEScan:
		return derivedColumnIsUnique(idx, x.Child, depth+1)
	case *Join:
		if x.Left == nil || x.Right == nil {
			return false
		}
		if lw := x.leftOutputWidth(); idx >= lw {
			return derivedColumnIsUnique(idx-lw, x.Right, depth+1)
		}
		return derivedColumnIsUnique(idx, x.Left, depth+1)
	case *NestedLoopIndexJoin:
		if x.Outer == nil {
			return false
		}
		ow := len(x.Outer.Output())
		if idx >= ow {
			return derivedColumnIsUnique(idx-ow, x.Inner, depth+1)
		}
		return derivedColumnIsUnique(idx, x.Outer, depth+1)
	}
	return false
}

// resolveJoinVarColumn is the operand-RESOLUTION half of `examine_variable`:
// which base relation of the search an operand belongs to, and which column of
// it. Split out from `examineJoinVar` because the sizer's superkey test
// (joinrelsize.go, P5.6-b) needs the same answer in the (relation, column)
// form rather than as statistics, and two resolutions that could disagree
// about which relation an operand belongs to would let a uniqueness proof fire
// against a different relation's statistics (hard-won rule #2).
//
// It answers `ok` only when the relset names exactly ONE base relation, that
// relation has a catalog table, and the expression is a bare named column.
// Every requirement is a real case rather than a formality:
//
//   - a multi-rel operand (`b.y + c.z` in `a.x = b.y + c.z`) has no single
//     relation whose statistics could describe it, which is exactly the case
//     upstream leaves `vardata->rel` NULL for; a zero relset (a Const, or an
//     operand the clause builder could not attribute) takes the same door;
//   - a subquery / CTE / VALUES leaf IS a relation of the search
//     (`buildInitialRels` admits every FROM item) but has no catalog table
//     behind it, so there is no per-column statistic to read. PG digs into the
//     subquery's own targetlist here (`examine_simple_variable`'s RTE_SUBQUERY
//     arm); goopg's leaf is an already-planned opaque subtree. Ledgered.
//   - an expression operand over one relation (`upper(b.y)`) could in
//     principle be described by an expression index's statistics, which
//     goopg's catalog does not have.
//
// The `*ColumnRef` is returned even when resolution fails, because the caller
// may still want the operand's TYPE (the boolean arm above) — a fact that does
// not depend on which relation the column came from.
func (s *searchCtx) resolveJoinVarColumn(key Expr, relids RelSet) (int, *ColumnRef, bool) {
	if s == nil || key == nil {
		return -1, nil, false
	}
	cr, ok := BelowComparedCast(key).(*ColumnRef)
	if !ok {
		return -1, nil, false
	}
	relids = s.columnRelids(cr, relids)
	// Exactly one base relation, i.e. a power of two.
	if relids == 0 || relids&(relids-1) != 0 {
		return -1, cr, false
	}
	i := bits.TrailingZeros32(uint32(relids))
	if i >= len(s.relInfos) {
		return -1, cr, false
	}
	if s.relInfos[i].table == nil || cr.Name == "" {
		return -1, cr, false
	}
	return i, cr, true
}

// columnRelids is the relation of the column cr when the operand it is needs more
// than that: above an outer join the join's other relations as well
// (delayedquals.go).
func (s *searchCtx) columnRelids(cr *ColumnRef, relids RelSet) RelSet {
	if cr == nil || relLevel(relids) < 2 || len(s.itemSpans) == 0 {
		return relids
	}
	if own, ok := relidsOfExpr(cr, s.itemSpans); ok {
		return own
	}
	return relids
}

// getVariableNumDistinct is `get_variable_numdistinct` (selfuncs.c), including
// the order of its branches, which is the part that matters: an ABSOLUTE
// statistic wins outright, a RELATIVE one is scaled by the relation's raw row
// count, and only a relation whose size is unknown falls to the default.
//
// goopg stores upstream's one signed `stadistinct` as two fields; the reduction
// back to PG's convention is `ColumnStats.StaDistinct` (internal/catalog), so
// this estimator and the two catalog paths that publish `stadistinct` /
// `pg_stats.n_distinct` to the user cannot disagree about which field wins.
//
// The second return value is PG's `*isdefault` — "this is a guess, not a
// measurement". Nothing in this slice branches on it; `calcJoinrelSize`
// (P5.6-b) is where it earns its keep, because PG's `set_joinrel_size_estimates`
// caller chain uses it to decide whether an estimate may be trusted enough to
// skip a clamp.
func getVariableNumDistinct(v joinVarStats) (float64, bool) {
	stadistinct := 0.0
	switch {
	case v.stats != nil:
		stadistinct = v.stats.StaDistinct()
	case v.isBool:
		stadistinct = 2.0
	}
	// "If there is a unique index or DISTINCT clause for the variable, assume
	// it is unique no matter what pg_statistic says" — upstream overrides
	// whatever the branches above found.
	if v.isUnique {
		nullfrac := 0.0
		if v.stats != nil {
			nullfrac = v.stats.NullFrac
		}
		stadistinct = -1.0 * (1.0 - nullfrac)
	}

	// An absolute estimate is used as-is, whatever the relation's size.
	if stadistinct > 0 {
		return clampRowEst(stadistinct), false
	}
	// PG punts when `vardata->rel == NULL` or the relation has no known size;
	// both reach here as a non-positive `tuples`.
	if v.tuples <= 0 {
		return defaultNumDistinct, true
	}
	// A relative estimate scales with the relation.
	if stadistinct < 0 {
		return clampRowEst(-stadistinct * v.tuples), false
	}
	// No statistic at all: for a small relation PG assumes every row is
	// distinct, which cannot be off by more than the relation's own size, and
	// only for a large one does it fall back to the constant.
	if v.tuples < defaultNumDistinct {
		return clampRowEst(v.tuples), false
	}
	return defaultNumDistinct, true
}

// eqJoinSelectivity is `eqjoinsel_inner`'s no-MCV branch (selfuncs.c):
//
//	selectivity = (1 - nullfrac_l) · (1 - nullfrac_r) / max(nd_l, nd_r)
//
// Upstream's derivation, reproduced because the MAX reads backwards until it is
// spelled out: a non-null tuple of rel1 joins either zero rows of rel2 or
// N2·(1-nullfrac2)/nd2 of them, so the join cannot produce more than
// N1·N2·(1-nullfrac1)·(1-nullfrac2)/nd2 rows — a selectivity bound of
// (1-nf1)(1-nf2)/nd2. The symmetric argument bounds it by the same expression
// over nd1. Both are upper bounds, so the tighter one — the one with the LARGER
// nd in the denominator — is the estimate. Dividing by the larger nd is
// therefore not "picking the pessimistic side"; it is taking the MINIMUM of two
// bounds, and PG's own comment describes it as estimating from the point of
// view of the relation with the SMALLER nd.
//
// This is the single most consequential difference from the legacy DP, which
// divides by the PRODUCT of every spanning clause's per-side NDV: over a chain
// of correlated equalities the product compounds one restriction several times,
// which is the mechanism behind Q9's 13-order-of-magnitude estimate error.
func eqJoinSelectivity(v1, v2 joinVarStats) float64 {
	sel, _ := eqJoinSelectivityExt(v1, v2)
	return sel
}

// eqJoinSelectivityExt is the same estimate with PG's `*isdefault` carried out
// to the caller (P5.6-c): "the number in the denominator was a guess, not a
// measurement".
//
// The flag reported is the one belonging to the side whose ndistinct ACTUALLY
// ended up in the denominator, not the disjunction of the two. That is the only
// reading that matches what the flag is used for: an equality between a column
// with 1,000,000 measured distinct values and an unanalysed one divides by
// 1,000,000 — a measured number — and the presence of the unanalysed operand
// changed nothing about the answer. Reporting "default" there would make
// `calcJoinrelSize` clamp an estimate it has every reason to trust.
//
// Upstream computes both flags in `eqjoinsel` and uses them in the MCV and semi
// arms rather than in this one; carrying it out of the no-MCV branch is goopg's
// own, and exists because 04 §3.3's fallback cap has to know whether the
// estimate it is about to cap was derived from statistics at all.
func eqJoinSelectivityExt(v1, v2 joinVarStats) (float64, bool) {
	nd1, isdefault1 := getVariableNumDistinct(v1)
	nd2, isdefault2 := getVariableNumDistinct(v2)
	// M0146-0230: eqjoinsel_inner's MCV branch, taken first whenever BOTH
	// operands carry an MCV list (selfuncs.c: "We have most-common-value lists
	// for both relations"). It is the plan-node estimator's own implementation
	// (eqjoinselInnerMCVCore), so the search and the node price a join alike.
	// A matched-MCV estimate is a measurement, not a guess.
	if v1.stats != nil && v2.stats != nil && len(v1.stats.MCV) > 0 && len(v2.stats.MCV) > 0 {
		bp := isBpcharTypeName(v1.typeName) && isBpcharTypeName(v2.typeName)
		if sel, ok := eqjoinselInnerMCVCore(v1.stats, v2.stats, nd1, nd2, bp); ok {
			return clampSelectivity(sel), false
		}
	}
	nullfrac1, nullfrac2 := 0.0, 0.0
	if v1.stats != nil {
		nullfrac1 = v1.stats.NullFrac
	}
	if v2.stats != nil {
		nullfrac2 = v2.stats.NullFrac
	}
	selec := (1.0 - nullfrac1) * (1.0 - nullfrac2)
	isdefault := isdefault2
	if nd1 > nd2 {
		selec /= nd1
		isdefault = isdefault1
	} else {
		selec /= nd2
	}
	return clampSelectivity(selec), isdefault
}

// joinClauseSelectivity is `clause_selectivity_ext`'s join arm for the clause
// shapes the search can produce: the per-clause factor `calcJoinrelSize`
// (P5.6-b) multiplies into a joinrel's row estimate.
//
// The dispatch is on the clause's OPERATOR, not on `restrictInfo.isEquijoin`,
// and the distinction is the kind of thing that silently under-counts if it is
// got wrong. `isEquijoin` answers "does this equality split into two one-sided
// operands a hash join could key on" — `a.x = b.y + c.z` is an equality that
// answers NO, because no single column of `b` is being equated to anything. PG
// nonetheless prices it with `eqjoinsel`, since it is still an equality and
// still restrictive; treating it as an unhandled clause would charge it 0.5
// where upstream charges 0.005, a 100× over-estimate of every joinrel above it.
// What the flag does govern is where the OPERANDS come from: an equijoin has a
// canonical, relset-attributed split to examine, and any other clause has only
// the raw operand expressions, which resolve to the unknown-variable case — and
// two unknown variables give 1/DEFAULT_NUM_DISTINCT, PG's DEFAULT_EQ_SEL.
//
// `<>` is `neqjoinsel`'s inner-join arm (selfuncs.c): the negator's selectivity
// subtracted from one. Its semi/anti arm (`1 - nullfrac`) is not reachable
// while 03 §4.4's pin keeps special joins out of the search.
func (s *searchCtx) joinClauseSelectivity(ri *restrictInfo) float64 {
	sel, _ := s.joinClauseSelectivityExt(ri)
	return sel
}

// joinClauseSelectivityExt is the same dispatch with the "this factor is a
// guess" bit `calcJoinrelSize`'s fallback cap reads (04 §3.3).
//
// Every arm that returns a CONSTANT is a guess by construction: DEFAULT_INEQ_SEL
// is what upstream returns unconditionally for an ordering comparison
// (selfuncs.c:2908 has no model at all), and the unhandled-clause 0.5 is a
// literal in `clause_selectivity_ext`. Only the equality arms can be
// measurements, and only when the ndistinct they divided by came from ANALYZE.
//
// `<>` inherits its operand's flag rather than being called a guess outright:
// `1 - eqjoinsel` over two measured ndistincts is as measured as the equality
// it negates.
//
// P6-08 (take3 08 §9): the result is memoised on the `restrictInfo` as PG's
// `norm_selec`. The DP asks for the same clause's selectivity once per joinrel
// pair that can evaluate it — O(2^n) times for a clause low in the tree — and
// the answer moves with neither the pair nor anything else that changes during
// a search (see the cache contract on `restrictInfo`). Planning-speed only:
// the cached value is bit-identical to the computed one, so plans do not move.
func (s *searchCtx) joinClauseSelectivityExt(ri *restrictInfo) (float64, bool) {
	if ri != nil && ri.normSelecValid {
		return ri.normSelec, ri.normSelecDefault
	}
	sel, isdefault := s.joinClauseSelectivityExtUncached(ri)
	// M0146-0005 slice 4: consider_new_or_clause's "hack cached selectivity
	// so join size remains the same" — the redundant restrictions derived from
	// this OR clause already reduced its relations' rows.
	if ri != nil && s != nil && s.orClauseSelDivisor != nil {
		if d, ok := s.orClauseSelDivisor[ri.clause]; ok && d > 0 {
			sel /= d
			if sel > 1 {
				sel = 1
			}
		}
	}
	if ri != nil && s != nil {
		ri.normSelec, ri.normSelecDefault, ri.normSelecValid = sel, isdefault, true
	}
	return sel, isdefault
}

// restrictionSelectivity is clause_selectivity of a condition that reads the one
// relation of reads, estimated on that relation.
func (s *searchCtx) restrictionSelectivity(clause Expr, reads RelSet) (float64, bool) {
	rel := s.findRel(reads)
	if rel == nil || rel.baseLeaf == nil {
		return 0, false
	}
	c, ok := cloneExprRefs(clause, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		if cr, isCol := n.(*ColumnRef); isCol {
			cr.Index -= rel.baseOffset
		}
		return n
	}})
	if !ok {
		return 0, false
	}
	return clauseSelectivity(c, rel.baseLeaf), true
}

// joinClauseSelectivityExtUncached is the body `joinClauseSelectivityExt`
// memoises; every caller should go through the memo.
func (s *searchCtx) joinClauseSelectivityExtUncached(ri *restrictInfo) (float64, bool) {
	if ri == nil || ri.clause == nil {
		return defaultUnhandledClauseSel, true
	}
	// M0147-0053: an outer join's held preserved-side conjunct references one
	// relation, so PG's clause_selectivity prices it as a restriction
	// (restriction_selectivity), not as a join clause.
	if ri.delayed && relLevel(ri.reads) == 1 {
		if sel, ok := s.restrictionSelectivity(ri.clause, ri.reads); ok {
			return sel, false
		}
	}
	if ri.ojHeld || ri.delayed && relLevel(ri.reads) == 1 {
		return s.orConjunctSelectivity(ri.clause)
	}
	if d, ok := ri.clause.(*IsDistinctFromExpr); ok {
		return s.orConjunctSelectivity(d)
	}
	if in, ok := ri.clause.(*InExpr); ok {
		return s.anyJoinSelectivity(in, parser.JoinInner, nil, nil)
	}
	bo, ok := ri.clause.(*BinaryOp)
	if !ok {
		return defaultUnhandledClauseSel, true
	}
	// R54 (ii): a whole-OR join clause is estimated arm-by-arm, as PG's
	// `clause_selectivity_ext` does (clausesel.c:810-824,
	// `clauselist_selectivity_or`) — even when the OR spans relations and is
	// therefore a JOIN clause. The old `default` arm below charged every such
	// OR the unhandled-clause 0.5, which on TPC-H Q7's nation-cross OR (625
	// rows, no equijoin for the superkey pass to consume) priced the cross at
	// 312.5 and left the M0126-0010 `max(l,r)` clamp to cut it to 25 — an
	// effective 0.04 that read as a measured selectivity but was the clamp
	// (25/625), masking a 12.5x overestimate of PG's 2.
	if bo.Op == parser.OpOr {
		return s.orJoinSelectivity(bo)
	}
	switch bo.Op {
	case parser.OpEq:
		return eqJoinSelectivityExt(s.joinClauseOperands(ri, bo))
	case parser.OpNe:
		sel, isdefault := eqJoinSelectivityExt(s.joinClauseOperands(ri, bo))
		return clampSelectivity(1.0 - sel), isdefault
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return defaultIneqJoinSel, true
	default:
		return defaultUnhandledClauseSel, true
	}
}

// orJoinSelectivity estimates a whole-OR join clause PG's way
// (`clauselist_selectivity_or`, clausesel.c): inclusion-exclusion over the
// arms, folded pairwise the way `clauseSelectivity`'s own OR arm folds its two
// sides (`a + b - a*b`). Each arm is an AND of conjuncts priced by
// `orArmSelectivity`.
//
// The result is reported as measured (`isdefault=false`) only when EVERY arm
// was; one guessed conjunct anywhere marks the OR a guess, which is what keeps
// `calcJoinrelSize`'s all-default `max(l,r)` clamp protecting a partially
// measured OR. SEMI/ANTI jointypes do NOT reach this function —
// `joinClauseSelectivityForJoin` gives them their own arms, whose OR default
// (0.5) is a residual divergence, ledgered below at `orConjunctSelectivity`.
func (s *searchCtx) orJoinSelectivity(bo *BinaryOp) (float64, bool) {
	sel := 0.0
	isdefault := false
	// `flattenPlannerOr` (joinrestrict.go) is the package's OR-chain
	// flattener; reused rather than re-flattened here.
	for _, arm := range flattenPlannerOr(bo) {
		asel, adef := s.orArmSelectivity(arm)
		sel = sel + asel - sel*asel
		isdefault = isdefault || adef
	}
	return clampSelectivity(sel), isdefault
}

// orArmSelectivity prices one OR arm — an AND of conjuncts — as PG's
// clause_selectivity_ext does: through clauselist_selectivity_ext, which
// multiplies unrelated conjuncts but pairs the bounds of one variable into a
// range (addRangeClause, clausesel.c). Each bound is a single-relation
// restriction even when the OR is a join clause, so `ss_net_profit >= 100 AND
// ss_net_profit <= 200` inside an arm is the band `hibound + lobound - 1`,
// not the product of the two halves (M0146-0241:
// TPC-DS Q13's three-arm OR was 2.85x PG's estimate).
func (s *searchCtx) orArmSelectivity(arm Expr) (float64, bool) {
	sel := 1.0
	isdefault := false
	var groups []*orArmRange
	for _, c := range splitAnd(arm) {
		if g, isLo, bsel, bdef, ok := s.orArmRangeBound(c, &groups); ok {
			// Keep the more restrictive of two similar bounds, as
			// clausesel.c's addRangeClause does (conjunctionSelectivity).
			if isLo {
				if !g.haveLo || g.lo > bsel {
					g.haveLo, g.lo = true, bsel
				}
			} else if !g.haveHi || g.hi > bsel {
				g.haveHi, g.hi = true, bsel
			}
			isdefault = isdefault || bdef
			continue
		}
		csel, cdef := s.orConjunctSelectivity(c)
		sel *= csel
		isdefault = isdefault || cdef
	}
	for _, g := range groups {
		sel *= s.orArmRangeSelectivity(g)
	}
	return clampSelectivity(sel), isdefault
}

// orArmRange is clausesel.c's RangeQueryClause for one variable of an OR arm.
type orArmRange struct {
	col            *ColumnRef
	haveLo, haveHi bool
	lo, hi         float64
}

// orArmRangeBound reports whether c is a single-side inequality bound
// `col <op> const` on an attributable column, and files it under its
// variable's group. The bound's own selectivity is orRangeSelectivity's, the
// estimate the unpaired conjunct would have had.
func (s *searchCtx) orArmRangeBound(c Expr, groups *[]*orArmRange) (g *orArmRange, isLo bool, sel float64, isdefault, ok bool) {
	bo, isBin := c.(*BinaryOp)
	if !isBin {
		return nil, false, 0, false, false
	}
	switch bo.Op {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return nil, false, 0, false, false
	}
	col, _, swapped, isRange := normalizeColumnConstRange(bo.Left, bo.Right)
	if !isRange || col.Name == "" || col.SourceTableIdx == 0 {
		return nil, false, 0, false, false
	}
	op := bo.Op
	if swapped {
		op = swapInequalityOp(op)
	}
	sel, isdefault = s.orRangeSelectivity(bo)
	for _, x := range *groups {
		if x.col.SourceTableIdx == col.SourceTableIdx && x.col.Name == col.Name {
			g = x
			break
		}
	}
	if g == nil {
		g = &orArmRange{col: col}
		*groups = append(*groups, g)
	}
	return g, op == parser.OpGt || op == parser.OpGe, sel, isdefault, true
}

// orArmRangeSelectivity completes one variable's bounds as clausesel.c does
// after its pairing loop: a lone bound is its own selectivity; a pair is
// `hibound + lobound - 1` plus the column's null fraction (both bounds
// exclude NULLs, so the subtraction removes them twice), DEFAULT_RANGE_INEQ_SEL
// when either bound is the DEFAULT_INEQ_SEL guess, and the roundoff clamps.
// conjunctionSelectivity (rangequery.go) is the restriction path's twin.
func (s *searchCtx) orArmRangeSelectivity(g *orArmRange) float64 {
	if !g.haveLo || !g.haveHi {
		if g.haveLo {
			return g.lo
		}
		return g.hi
	}
	if g.hi == defaultIneqSelectivity || g.lo == defaultIneqSelectivity {
		return defaultRangeIneqSel
	}
	s2 := g.hi + g.lo - 1.0
	if i, ok := s.relPosForSource(g.col.SourceTableIdx); ok && s.relInfos[i].table != nil {
		if stats := columnStatsByName(s.relInfos[i].statistics(), g.col.Name); stats != nil {
			s2 += stats.NullFrac
		}
	}
	switch {
	case s2 < -0.01:
		return defaultRangeIneqSel
	case s2 <= 0.0:
		return 1.0e-10
	}
	return s2
}

// orConjunctSelectivity prices one conjunct of an OR arm as a RESTRICTION, as
// PG does when `treat_as_join_clause` declines it (clausesel.c): a single-side
// `col = const` reads that column's own statistics through
// `eqSelectivityForColumn`, the same primitive the restriction path uses.
//
// Attribution is positional, never by name: the column's `SourceTableIdx`
// translates back to the search rel through `relInfos[].sourceIdx` (the
// `inferAnchoredEqualities` translation, cardinality.go:411), and the table
// whose statistics are read is that rel's own. Name matching would confuse
// two aliases of one table — Q7's `n1.n_name`/`n2.n_name` case exactly —
// while the index the clause builder resolved at build time does not.
//
// Other shapes go to the restriction path if they read one relation, and to
// eqjoinsel if they compare two. What remains is `defaultUnhandledClauseSel`, a
// guess.
func (s *searchCtx) orConjunctSelectivity(c Expr) (float64, bool) {
	sel, isdefault := s.orConstConjunctSelectivity(c)
	if !isdefault || sel != defaultUnhandledClauseSel || len(s.itemSpans) == 0 {
		return sel, isdefault
	}
	rels, ok := relidsOfExpr(c, s.itemSpans)
	if !ok {
		return sel, true
	}
	if relLevel(rels) == 1 {
		if one, ok := s.restrictionSelectivity(c, rels); ok {
			return one, true
		}
		return sel, true
	}
	bo, isBin := c.(*BinaryOp)
	if d, ok := c.(*IsDistinctFromExpr); ok { // clause_selectivity: the negation of its operator =
		bo, isBin = &BinaryOp{Op: parser.OpNe, Left: d.Left, Right: d.Right}, true
		if d.Negated {
			bo.Op = parser.OpEq
		}
	}
	if !isBin || bo.Op != parser.OpEq && bo.Op != parser.OpNe {
		return sel, true
	}
	l, okL := relidsOfExpr(bo.Left, s.itemSpans)
	r, okR := relidsOfExpr(bo.Right, s.itemSpans)
	if !okL || !okR || l == 0 || r == 0 {
		return sel, true
	}
	eq, isdefault := eqJoinSelectivityExt(s.examineJoinVar(bo.Left, l), s.examineJoinVar(bo.Right, r))
	if bo.Op == parser.OpNe {
		eq = clampSelectivity(1 - eq)
	}
	return eq, isdefault
}

func (s *searchCtx) orConstConjunctSelectivity(c Expr) (float64, bool) {
	if bc, ok := c.(*BooleanConst); ok {
		if bc.Value {
			return 1.0, false
		}
		return 0.0, false
	}
	if ie, ok := c.(*InExpr); ok {
		return s.orInListSelectivity(ie)
	}
	bo, ok := c.(*BinaryOp)
	if !ok {
		return defaultUnhandledClauseSel, true
	}
	switch bo.Op {
	case parser.OpEq, parser.OpNe:
		return s.orEqualitySelectivity(bo)
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return s.orRangeSelectivity(bo)
	default:
		return defaultUnhandledClauseSel, true
	}
}

// orEqualitySelectivity is the R54 equality arm, extracted unchanged: a
// single-side `col = const` reads that column's own statistics through
// `eqSelectivityForColumn`, the same primitive the restriction path uses.
func (s *searchCtx) orEqualitySelectivity(bo *BinaryOp) (float64, bool) {
	col, val, ok := normalizeColumnConst(bo.Left, bo.Right)
	if !ok && (constOperand(bo.Left) || constOperand(bo.Right)) {
		// var_eq_const without statistics: one of DEFAULT_NUM_DISTINCT values.
		if bo.Op == parser.OpNe {
			return 1 - 1/defaultNumDistinct, true
		}
		return 1 / defaultNumDistinct, true
	}
	if !ok || col.Name == "" {
		return defaultUnhandledClauseSel, true
	}
	// `normalizeColumnConst` fires only for column-vs-literal, so `col` is
	// the conjunct's sole ColumnRef; no same-rel check is needed beyond the
	// attribution below (`isConstExpr` admits no subquery).
	i, ok := s.relPosForSource(col.SourceTableIdx)
	if !ok || s.relInfos[i].table == nil {
		return defaultUnhandledClauseSel, true
	}
	stats := columnStatsByName(s.relInfos[i].statistics(), col.Name)
	sel := eqSelectivityForColumn(stats, val, float64(s.relInfos[i].baseRows), statTypeName(col.Type))
	if bo.Op == parser.OpNe {
		// `1 - eq` inherits the equality's flag, as the `OpNe` arm of
		// `joinClauseSelectivityExtUncached` does for the join form.
		sel = clampSelectivity(1.0 - sel)
	}
	return sel, stats == nil
}

// orRangeSelectivity prices one single-side `col <op> const` OR-arm
// conjunct (`< <= > >=`) as a restriction — PG's `scalarineqsel`
// (selfuncs.c:588) through `restriction_selectivity`, which is where a
// single-side member of an OR lands when `treat_as_join_clause`
// declines it. Attribution is the same positional `SourceTableIdx` →
// `relInfos[].sourceIdx` translation the equality arm uses; the
// measurement itself is `rangeOpSelectivityStats`, the stats-first
// core of the restriction path's inequality estimator, so the two
// paths price one shape with one arithmetic. A shape with no
// measurement is DEFAULT_INEQ_SEL when no statistics exist — scalarineqsel
// with no stats tuple (an expression, a derived column, an unanalyzed one),
// and scalarltjoinsel for a join inequality (M0146-0224: TPC-DS Q78's
// `coalesce(ws_qty, 0) > 0` arm was priced at the unhandled-clause 0.5).
// Statistics without a histogram keep 0.5: scalarineqsel's "assume half of
// them will match" over the non-null, non-MCV fraction.
func (s *searchCtx) orRangeSelectivity(bo *BinaryOp) (float64, bool) {
	col, val, swapped, ok := normalizeColumnConstRange(bo.Left, bo.Right)
	if !ok || col.Name == "" {
		return defaultIneqJoinSel, true
	}
	op := bo.Op
	if swapped {
		op = swapInequalityOp(op)
	}
	i, ok := s.relPosForSource(col.SourceTableIdx)
	if !ok || s.relInfos[i].table == nil {
		return defaultIneqJoinSel, true
	}
	stats := columnStatsByName(s.relInfos[i].statistics(), col.Name)
	if sel, measured := rangeOpSelectivityStats(op, col, val, stats, float64(s.relInfos[i].baseRows), s.relProbe(i, col.Name)); measured {
		return sel, false
	}
	// Statistics without a histogram: scalarineqsel assumes half of the
	// non-null, non-MCV values match.
	if stats != nil {
		return defaultUnhandledClauseSel, true
	}
	return defaultIneqJoinSel, true
}

// orInListSelectivity prices one single-side `col IN (consts)` OR-arm
// conjunct as a restriction — PG's `scalararraysel`
// (selfuncs.c:1824) with `is_join_clause=false`: the element
// operator's own estimator per element, merged OR-wise with the
// disjoint-sum refinement for equality. The merge loop mirrors
// `inListSelectivity` element for element (sibling-paths rule: the
// two loops price one shape and change together); only the inputs
// differ, stats-first here versus child-indexed there. Accepted:
// plain IN / `= ANY` over an all-constant list, plus range-`ANY`
// over constants through the same inequality core. Declined as a
// guess: NOT IN (`Negated`), `ALL`, `!= ANY`, `<> ANY`, LIKE
// elements, subquery `Plan` sources, and any non-constant element —
// the general-ANY shapes where goopg's `InExpr` diverges most from
// PG's Const-array deconstruction (R55 scope §2, ledgered
// follow-up).
func (s *searchCtx) orInListSelectivity(e *InExpr) (float64, bool) {
	decline := func() (float64, bool) { return defaultUnhandledClauseSel, true }
	if e.Negated || e.AllOp || e.NotEqualAny || e.Plan != nil {
		return decline()
	}
	cr, ok := BelowComparedCast(e.Operand).(*ColumnRef)
	if !ok {
		return s.orInListExprSelectivity(e)
	}
	if cr.Name == "" {
		return decline()
	}
	isEquality := e.AnyOp == 0 || e.AnyOp == parser.OpEq
	isRange := e.AnyOp == parser.OpLt || e.AnyOp == parser.OpLe ||
		e.AnyOp == parser.OpGt || e.AnyOp == parser.OpGe
	if !isEquality && !isRange {
		return decline()
	}
	i, ok := s.relPosForSource(cr.SourceTableIdx)
	if !ok || s.relInfos[i].table == nil {
		return decline()
	}
	stats := columnStatsByName(s.relInfos[i].statistics(), cr.Name)
	if stats == nil {
		return decline()
	}
	tuples := float64(s.relInfos[i].baseRows)
	s1 := 0.0
	s1disjoint := 0.0
	for _, elem := range estimatedElements(e) {
		if _, isNull := elem.(*NullConst); isNull {
			continue // matches nothing
		}
		if !isConstExpr(elem) {
			return decline()
		}
		var s2 float64
		if isEquality {
			s2 = eqSelectivityForColumn(stats, elem, tuples, statTypeName(cr.Type))
		} else {
			var measured bool
			if s2, measured = rangeOpSelectivityStats(e.AnyOp, cr, elem, stats, tuples, s.relProbe(i, cr.Name)); !measured {
				return decline()
			}
		}
		s1 = s1 + s2 - s1*s2
		if isEquality {
			s1disjoint += s2
		}
	}
	// The equality-ANY disjoint sum, accepted exactly when
	// `inListSelectivity` accepts it (in [0,1]). The final clamp is
	// `clampProbability`, not `clampSelectivity`, so the mirror is
	// exact down to the NaN policy (NaN→0, as in `inListSelectivity`).
	if isEquality && s1disjoint >= 0.0 && s1disjoint <= 1.0 {
		s1 = s1disjoint
	}
	return clampProbability(s1), false
}

// orInListExprSelectivity is orInListSelectivity for an operand that is an
// expression over ONE relation rather than a bare column, as in TPC-DS Q45's
// `substr(ca_zip, 1, 5) IN ('85669', …)` (M0146-0208). PG's OR arm is a
// restriction clause there (treat_as_join_clause declines it). It is priced by
// scalararraysel, which runs eqsel → var_eq_const per element. An expression
// has no statistics, so each element is 1/get_variable_numdistinct, the
// DEFAULT_NUM_DISTINCT 1/200 (selfuncs.c), and the disjoint sum gives 9 × 0.005
// for Q45's list. The value is the restriction path's own
// `inListExprSelectivity`, so the two siblings cannot disagree. Equality only;
// an operand that spans relations, or a non-constant element, still declines.
func (s *searchCtx) orInListExprSelectivity(e *InExpr) (float64, bool) {
	decline := func() (float64, bool) { return defaultUnhandledClauseSel, true }
	if e.AnyOp != 0 && e.AnyOp != parser.OpEq {
		return decline()
	}
	rel, refs := -1, 0
	single := true
	visitColumnRefs(e.Operand, func(x Expr) {
		cr := x.(*ColumnRef)
		i, ok := s.relPosForSource(cr.SourceTableIdx)
		if !ok || (rel >= 0 && i != rel) {
			single = false
			return
		}
		rel = i
		refs++
	})
	if !single || refs == 0 {
		return decline()
	}
	for _, elem := range e.List {
		if !isConstExpr(elem) {
			return decline()
		}
	}
	// var_eq_const's no-statistics branch is a guess (isdefault).
	return inListExprSelectivity(e, nil), true
}

// relPosForSource is the `ColumnRef.SourceTableIdx` → search-rel translation
// `orConjunctSelectivity` attributes single-side conjuncts by: position i in
// `relInfos` (FROM order, hence relid `1<<i`). A source claimed by zero rels
// (a column the search never bound) or by more than one (a remapped
// subproblem sharing one identity) declines rather than guesses.
func (s *searchCtx) relPosForSource(src int16) (int, bool) {
	if s == nil || src <= 0 {
		return -1, false
	}
	found := -1
	for i := range s.relInfos {
		if s.relInfos[i].sourceIdx == src {
			if found >= 0 {
				return -1, false
			}
			found = i
		}
	}
	if found < 0 {
		return -1, false
	}
	return found, true
}

// joinClauseOperands examines both sides of an equality clause, preferring the
// `restrictInfo`'s canonical operand split when it has one.
//
// Pairing an operand with the WRONG relset is the failure this exists to
// prevent: `restrictInfo.leftKey` is the canonical LEFT of the equijoin split,
// which the clause builder is free to have taken from the clause's RIGHT-hand
// side, so reading `bo.Left` with `ri.leftRelids` would attribute one
// relation's column to another relation's statistics. Reading the split as a
// pair, or the raw operands with no relset at all, are the only two safe
// combinations.
func (s *searchCtx) joinClauseOperands(ri *restrictInfo, bo *BinaryOp) (joinVarStats, joinVarStats) {
	if ri.isEquijoin {
		return s.examineJoinVar(ri.leftKey, ri.leftRelids), s.examineJoinVar(ri.rightKey, ri.rightRelids)
	}
	if bo == ri.clause {
		// M0146-0005bo: get_join_variables examines each operand against its
		// own relation for every operator, so `a.x <> b.y` (neqjoinsel) reads
		// both columns' statistics as `a.x = b.y` would. Before this the
		// non-equijoin operands resolved to no relation and `<>` came out as
		// 1 - DEFAULT_EQ_SEL (TPC-DS Q95's ws_wh: 0.995 where PG has 0.8).
		return s.examineJoinVar(bo.Left, ri.opLeftRelids), s.examineJoinVar(bo.Right, ri.opRightRelids)
	}
	return s.examineJoinVar(bo.Left, 0), s.examineJoinVar(bo.Right, 0)
}

// joinClauseSelectivityForJoin is `clause_selectivity_ext`'s join arm WITH the
// jointype PG threads through it (`clauselist_selectivity(root, clauses, 0,
// jointype, sjinfo)`, costsize.c:5555-5580): the per-clause factor C-05's
// `calcJoinrelSize` multiplies into `jselec`.
//
// INNER, LEFT, RIGHT and FULL dispatch to the inner-join arms above —
// `eqjoinsel` (selfuncs.c:2280) takes `eqjoinsel_inner` for every jointype
// except SEMI and ANTI, and `scalarltjoinsel` and the unhandled-clause default
// have no jointype at all. SEMI and ANTI are the jointypes whose selectivity is
// DEFINED differently ("the fraction of LHS rows that have matches",
// costsize.c:5592-5593), and for them:
//
//   - `=` is `eqjoinsel_semi`, over operands ORIENTED so that v1 is the outer
//     (preserved) side. Upstream does that swap through `get_join_variables`'
//     `join_is_reversed` (selfuncs.c:2312); goopg's `leftKey`/`rightKey` split
//     is canonical rather than oriented (joinrestrict.go:54), so the sizer
//     orients by which side `leftRelids` falls in. An operand that resolves to
//     neither side (a three-relation equality keyed across the pair) keeps
//     list order — the same "no rel" degradation `examineJoinVar` already
//     yields.
//   - `<>` is `neqjoinsel`'s semi arm (selfuncs.c:2843-2861): `1 - nullfrac`
//     of the OUTER variable, on the argument that with more than one distinct
//     value on the inside every non-null outer row finds a non-equal partner.
//     Reported as measured when the outer operand resolved to statistics —
//     the number is then the column's own null fraction, not a constant.
//   - everything else is the same selfuncs.h constant as for INNER.
//
// `outer`/`inner` are the sizer's post-swap inputs (`makeJoinRel`, C-03b:
// `outer` covers the SJI's LHS), and `inner.Rows` is `eqjoinsel_semi`'s
// `inner_rel->rows` clamp on nd2 — the only pathway by which a restriction on
// the inner side reaches a SEMI/ANTI estimate, since the inner's row count is
// otherwise unused by the SEMI/ANTI arms.
func (s *searchCtx) joinClauseSelectivityForJoin(ri *restrictInfo, jt parser.JoinType, outer, inner *RelOptInfo) (float64, bool) {
	if jt != parser.JoinSemi && jt != parser.JoinAnti {
		return s.joinClauseSelectivityExt(ri)
	}
	if ri == nil || ri.clause == nil {
		return defaultUnhandledClauseSel, true
	}
	if in, ok := ri.clause.(*InExpr); ok {
		return s.anyJoinSelectivity(in, jt, outer, inner)
	}
	bo, ok := ri.clause.(*BinaryOp)
	if !ok {
		return defaultUnhandledClauseSel, true
	}
	switch bo.Op {
	case parser.OpOr:
		return s.orSemiJoinSelectivity(bo, jt, outer, inner)
	case parser.OpEq:
		v1, v2 := s.semiJoinOperands(ri, bo, outer)
		sel, isdefault := eqJoinSelectivitySemi(v1, v2, relRows(inner))
		// M0146-0009g: eqjoinsel's SEMI/ANTI arm (selfuncs.c:2417), after
		// eqjoinsel_semi — a semijoin cannot yield more rows than the inner
		// join of the same inputs, N1*Ssemi <= N1*N2*Sinner, so
		// Ssemi <= N2*Sinner, with Sinner eqjoinsel_inner over the unclamped
		// nds (computed "in all cases" before the jointype switch). TPC-DS
		// Q23: a HAVING shrinks the grouped CTE to 4582 rows, and PG's 0.5
		// punt becomes 4582/15993 = 0.2865.
		if n2 := relRows(inner); n2 > 0 {
			if selInner, _ := eqJoinSelectivityExt(v1, v2); n2*selInner < sel {
				sel = n2 * selInner
			}
		}
		return sel, isdefault
	case parser.OpNe:
		v1, _ := s.semiJoinOperands(ri, bo, outer)
		nullfrac1 := 0.0
		if v1.stats != nil {
			nullfrac1 = v1.stats.NullFrac
		}
		return clampSelectivity(1.0 - nullfrac1), v1.stats == nil
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return defaultIneqJoinSel, true
	default:
		return defaultUnhandledClauseSel, true
	}
}

// comparisonOf is a part of a join clause, a comparison, as a clause of its own.
func (s *searchCtx) comparisonOf(op parser.OpCode, left, right Expr) *restrictInfo {
	relids := func(e Expr) RelSet {
		if cr, ok := BelowComparedCast(e).(*ColumnRef); ok {
			if i, ok := s.relPosForSource(cr.SourceTableIdx); ok {
				return RelSet(1) << uint(i)
			}
		}
		return 0
	}
	return &restrictInfo{clause: &BinaryOp{Op: op, Left: left, Right: right}, opLeftRelids: relids(left), opRightRelids: relids(right)}
}

// orSemiJoinSelectivity is orJoinSelectivity for SEMI and ANTI, if all arms are
// equalities.
func (s *searchCtx) orSemiJoinSelectivity(bo *BinaryOp, jt parser.JoinType, outer, inner *RelOptInfo) (float64, bool) {
	sel, isdefault := 0.0, false
	for _, arm := range flattenPlannerOr(bo) {
		eq, ok := arm.(*BinaryOp)
		if !ok || eq.Op != parser.OpEq {
			return defaultUnhandledClauseSel, true
		}
		var one float64
		var guess bool
		if constOperand(eq.Left) || constOperand(eq.Right) {
			one, guess = s.orEqualitySelectivity(eq) // a restriction, not a join clause
		} else {
			one, guess = s.joinClauseSelectivityForJoin(s.comparisonOf(eq.Op, eq.Left, eq.Right), jt, outer, inner)
		}
		sel += one - sel*one
		isdefault = isdefault || guess
	}
	return clampSelectivity(sel), isdefault
}

// anyJoinSelectivity is scalararraysel for `x = ANY (ARRAY[...])` as a join clause:
// the elements are join clauses each, constants too, and disjoint. `<> ALL` in an
// inner join is the complement. Another
// operator, an array that is not written out and a subquery have the default.
func (s *searchCtx) anyJoinSelectivity(in *InExpr, jt parser.JoinType, outer, inner *RelOptInfo) (float64, bool) {
	differs := in.Negated && !in.AllOp && in.AnyOp == 0 || !in.Negated && in.AllOp && in.AnyOp == parser.OpNe // from all
	equals := !in.Negated && !in.AllOp && (in.AnyOp == 0 || in.AnyOp == parser.OpEq)
	if in.Plan != nil || in.NotEqualAny || !equals && (!differs || jt == parser.JoinSemi || jt == parser.JoinAnti) || runtimeArrayOperand(in) {
		return defaultUnhandledClauseSel, true
	}
	sel, disjoint, isdefault := 0.0, 0.0, false
	for _, elem := range estimatedElements(in) {
		one, guess := s.joinClauseSelectivityForJoin(s.comparisonOf(parser.OpEq, in.Operand, elem), jt, outer, inner)
		sel += one - sel*one
		disjoint += one
		isdefault = isdefault || guess
	}
	if disjoint <= 1 {
		sel = disjoint
	}
	if differs {
		sel = 1 - sel
	}
	return clampProbability(sel), isdefault
}

// semiJoinOperands is `joinClauseOperands` oriented for the semi arms: the
// first result is the operand on the OUTER side of the join whenever the
// clause's canonical split lets that be decided.
func (s *searchCtx) semiJoinOperands(ri *restrictInfo, bo *BinaryOp, outer *RelOptInfo) (joinVarStats, joinVarStats) {
	v1, v2 := s.joinClauseOperands(ri, bo)
	if ri.isEquijoin && outer != nil && !relsSubset(ri.leftRelids, outer.Relids) && relsSubset(ri.rightRelids, outer.Relids) {
		return v2, v1
	}
	if !ri.isEquijoin && bo == ri.clause && outer != nil && ri.opLeftRelids != 0 && ri.opRightRelids != 0 &&
		!relsSubset(ri.opLeftRelids, outer.Relids) && relsSubset(ri.opRightRelids, outer.Relids) {
		return v2, v1
	}
	return v1, v2
}

// relRows is a nil-tolerant `rel.Rows`, zero meaning "no clamp".
func relRows(r *RelOptInfo) float64 {
	if r == nil {
		return 0
	}
	return r.Rows
}

// eqJoinSelectivitySemi is `eqjoinsel_semi` (selfuncs.c:2642) over the
// search's statistics: the fraction of OUTER rows (v1's side) that have at
// least one partner on the inner side, with `*isdefault` carried out as
// `eqJoinSelectivityExt` does for the inner arm.
//
// The two nd2 clamps are BOTH ported (selfuncs.c:2668-2681):
//
//	if (nd2 >= vardata2->rel->rows) nd2 = vardata2->rel->rows;   // the base rel's post-filter rows
//	if (nd2 >= inner_rel->rows)     nd2 = inner_rel->rows;       // the whole inner side's rows
//
// and each turns `isdefault2` OFF — a clamped nd2 is a measurement of the
// relation's size, not a guess about its column. Upstream's reason for
// clamping nd2 and NOT nd1 is load-bearing and asymmetric: this is the only
// pathway by which a restriction on the inner relation reaches a SEMI/ANTI
// estimate, while clamping nd1 as well would double-count the outer's own
// restrictions, which are already in `outer_rows`. `joinVarStats.rows` is the
// first clamp's operand (the same post-filter count B-16's bucket scaler
// reads); `innerRows` is the second's.
//
// The arithmetic after the clamps is `eqjoinselSemiCore` (cardinality.go),
// shared with the plan-node estimator's `semiPairMatchFraction` — one body,
// two callers that differ only in where their nd and clamps come from.
func eqJoinSelectivitySemi(v1, v2 joinVarStats, innerRows float64) (float64, bool) {
	nd1, isdefault1 := getVariableNumDistinct(v1)
	nd2, isdefault2 := getVariableNumDistinct(v2)
	if v2.rows > 0 && nd2 >= v2.rows {
		nd2 = v2.rows
		isdefault2 = false
	}
	if innerRows > 0 && nd2 >= innerRows {
		nd2 = innerRows
		isdefault2 = false
	}
	nullfrac1 := 0.0
	if v1.stats != nil {
		nullfrac1 = v1.stats.NullFrac
	}
	sel := eqjoinselSemiCore(v1.stats, v2.stats, nd1, nd2, !isdefault1, !isdefault2, nullfrac1, v1.typeName, v2.typeName)
	// The nd arms are a guess when EITHER nd was (upstream's
	// `!isdefault1 && !isdefault2` gate picks the 0.5 branch otherwise); the
	// MCV arm is a measurement whatever the nds were, because the matched
	// frequency mass is measured.
	haveMCVs := v1.stats != nil && v2.stats != nil && len(v1.stats.MCV) > 0 && len(v2.stats.MCV) > 0
	return clampSelectivity(sel), !haveMCVs && (isdefault1 || isdefault2)
}

// clampSelectivity holds a selectivity inside [0, 1] and maps NaN to the
// unhandled-clause default. PG's `CLAMP_PROBABILITY` (selfuncs.h) does the
// range half; the NaN half is goopg's, because a NaN selectivity would
// propagate through every joinrel above it and compare false against every
// cost, silently disabling `add_path`'s pruning rather than producing a visibly
// wrong plan.
func clampSelectivity(s float64) float64 {
	if math.IsNaN(s) {
		return defaultUnhandledClauseSel
	}
	if s < 0 {
		return 0
	}
	if s > 1 {
		return 1
	}
	return s
}

// residualSelectivity is the combined selectivity of the join clauses a merge
// join CANNOT use as merge clauses — PG's qpquals for that path.
//
// It exists so the merge arm can recover `mergejointuples`: the joinrel's row
// count is what survives EVERY clause, while the merge operator emits what
// survives only the MERGE clauses and lets the residual filter the rest. The
// two differ exactly by this factor, and costing the operator on the smaller of
// them is the mispricing recorded in
// impl/FINDING-mergejoin-costed-on-postfilter-rows.md.
//
// Clauses are combined as independent conjuncts, the same assumption
// clauselist_selectivity makes and the same one calcJoinrelSize already makes
// for the join as a whole, so this cannot disagree with the row estimate it is
// dividing into.
func (s *searchCtx) residualSelectivity(residual []*restrictInfo) float64 {
	sel := 1.0
	for _, ri := range residual {
		sel *= s.joinClauseSelectivity(ri)
	}
	return clampSelectivity(sel)
}

// mergeJoinTuples is `final_cost_mergejoin`'s `mergejointuples`
// (costsize.c:3960): `approx_tuple_count` over the path's MERGE clauses — the
// cross product of the two input paths' rows times each merge clause's
// selectivity, taken independently with inner-join semantics
// (costsize.c:5300-5340). It is what the merge operator emits before the
// residual quals filter it.
//
// It is computed from the clauses, not recovered from the joinrel's row
// count: that count is clamped to at least one row, so dividing a clamped
// estimate by the residual's selectivity inflated a one-row join's merge
// output to 1/sel (TPC-DS Q47's `v1_lag ⋈ v1`: 200 where PG counts 1),
// which then priced 199 phantom inner rescans (M0146-0005bd).
func (s *searchCtx) mergeJoinTuples(mergeClauses []*restrictInfo, outerRows, innerRows float64) float64 {
	sel := 1.0
	for _, ri := range mergeClauses {
		sel *= s.joinClauseSelectivity(ri)
	}
	return clampRowEst(outerRows * innerRows * sel)
}

// hashKeyBucket is what estimate_hash_bucket_stats knows of a hash key before it
// is told the number of buckets.
type hashKeyBucket struct {
	distinct float64 // of the rows that pass the restrictions; 0 if not known
	skew     float64 // the most common value against the average one, at least 1
	mcvFreq  float64
}

// hashKeyBuckets are the keys of a hash join on its inner side. Without any, the
// walk through the buckets is not priced.
type hashKeyBuckets []hashKeyBucket

// fraction is innerbucketsize of final_cost_hashjoin: the share of the inner
// relation in the bucket that an average outer row reads, for the key that
// spreads the rows best.
func (keys hashKeyBuckets) fraction(nbuckets float64) float64 {
	best := 0.0
	for i, k := range keys {
		// "If ndistinct isn't real, punt": also for a key without statistics,
		// such as the output of a subquery (M0146-0005 slice 5).
		frac := math.Max(0.1, k.mcvFreq)
		if k.distinct > 0 {
			frac = 1 / math.Min(k.distinct, nbuckets) * k.skew
			frac = math.Min(math.Max(frac, 1e-6), 1)
		}
		if i == 0 || frac < best {
			best = frac
		}
	}
	return best
}

// mcvFreq is innermcvfreq of final_cost_hashjoin.
func (keys hashKeyBuckets) mcvFreq() float64 {
	least := 0.0
	for i, k := range keys {
		if i == 0 || k.mcvFreq < least {
			least = k.mcvFreq
		}
	}
	return least
}

// hashKeyBucketsOf is estimate_hash_bucket_stats (selfuncs.c) for the operands of
// the clauses that belong to innerRelids, but for what depends on the number of
// buckets: that is another one for every path.
func (s *searchCtx) hashKeyBucketsOf(clauses []*restrictInfo, innerRelids RelSet) hashKeyBuckets {
	// No search context (a hand-built unit-test pair) has no planner state
	// to examine a key against: report "no information".
	if s == nil {
		return nil
	}
	var out hashKeyBuckets
	for _, ri := range clauses {
		if ri == nil {
			continue
		}
		// The operand on the INNER side is the one that was hashed.
		key, relids := ri.rightKey, ri.rightRelids
		if !relsSubset(ri.rightRelids, innerRelids) {
			key, relids = ri.leftKey, ri.leftRelids
		}
		if key == nil || !relsSubset(relids, innerRelids) {
			continue
		}
		v := s.examineJoinVar(key, relids)
		var k hashKeyBucket
		nullFrac := 0.0
		if v.stats != nil {
			nullFrac = v.stats.NullFrac
			if len(v.stats.MCV) > 0 {
				k.mcvFreq = v.stats.MCV[0].Frequency // the most common one is the first
			}
		}
		if nd, isDefault := getVariableNumDistinct(v); !isDefault && nd > 0 {
			k.distinct, k.skew = nd, 1
			// The average frequency in the raw relation, before the
			// restrictions are taken into account.
			if avgFreq := (1 - nullFrac) / nd; avgFreq > 0 && k.mcvFreq > avgFreq {
				k.skew = k.mcvFreq / avgFreq
			}
			if v.rows > 0 && v.tuples > 0 {
				k.distinct = clampRowEst(nd * v.rows / v.tuples)
			}
		}
		out = append(out, k)
	}
	return out
}

// mergeScanSel is what a merge join reads of each input, in the join's own
// outer/inner orientation: the fraction scanned before the first join pair
// (start) and the fraction scanned before the other side's range is exhausted
// (end) — initial_cost_mergejoin's outerstartsel / outerendsel /
// innerstartsel / innerendsel.
type mergeScanSel struct {
	outerStart, outerEnd, innerStart, innerEnd float64
}

// fullMergeScan is mergejoinscansel's default: read every row of both inputs.
var fullMergeScan = mergeScanSel{outerStart: 0, outerEnd: 1, innerStart: 0, innerEnd: 1}

// clauseScanSel is mergejoinscansel's result in the clause's own left/right
// orientation.
type clauseScanSel struct {
	leftStart, leftEnd, rightStart, rightEnd float64
}

// mergeJoinScanSel is `cached_scansel` + `mergejoinscansel` (costsize.c,
// selfuncs.c) for a merge join's FIRST merge clause — the leading sort column,
// which alone decides where each scan can start and stop (take2 P2-12; start
// fractions M0146-0214).
//
// A merge join over `a.k = b.k` skips each input's rows below the other
// side's minimum before the first pair is found, and stops as soon as one
// side passes the other's maximum. initial_cost_mergejoin charges the skipped
// prefix to startup and the scanned window to the run; the unread suffix is
// never charged.
//
// P6-08 (take3 08 §9): the estimate is memoised on the clause, which is
// upstream's own arrangement — `cached_scansel`'s `MergeScanSelCache` list
// hangs off the `RestrictInfo` — because it is re-asked once per merge path
// considered and the histogram walk behind it dominated planning CPU
// (`histCmp` 43.7% over TPC-H before the cache). The memo is stored in the
// clause's own orientation and rotated here: the question is symmetric, and
// which member is the outer is decided by `outerRelids` at the return.
// forJoin is initial_cost_mergejoin's correction: a join reads all of a side
// whose unmatched rows it emits.
func (m mergeScanSel) forJoin(jt parser.JoinType) mergeScanSel {
	switch jt {
	case parser.JoinFull:
		return fullMergeScan
	case parser.JoinLeft, parser.JoinAnti:
		m.outerStart, m.outerEnd = 0, 1
	case parser.JoinRight, parser.JoinRightAnti:
		m.innerStart, m.innerEnd = 0, 1
	}
	return m
}

func (s *searchCtx) mergeJoinScanSel(clauses []*restrictInfo, outerRelids RelSet) mergeScanSel {
	if len(clauses) == 0 {
		return fullMergeScan
	}
	ri := clauses[0]
	if ri == nil || ri.leftKey == nil || ri.rightKey == nil {
		return fullMergeScan
	}
	leftIsOuter := relsSubset(ri.leftRelids, outerRelids)
	if !leftIsOuter && !relsSubset(ri.rightRelids, outerRelids) {
		return fullMergeScan
	}
	c := s.mergeScanSelForClause(ri)
	if leftIsOuter {
		return mergeScanSel{outerStart: c.leftStart, outerEnd: c.leftEnd, innerStart: c.rightStart, innerEnd: c.rightEnd}
	}
	return mergeScanSel{outerStart: c.rightStart, outerEnd: c.rightEnd, innerStart: c.leftStart, innerEnd: c.leftEnd}
}

// mergeScanSelForClause is `mergejoinscansel` (selfuncs.c) in the clause's own
// orientation, for goopg's one merge ordering (ascending, nulls last):
//
//   - each side's range comes from get_variable_range (histogram endpoints,
//     widened by the MCV extremes);
//   - leftend = scalarineqsel(left <= right max), rightend likewise; only the
//     smaller end is believed and the other reset to 1 (both, when equal);
//   - leftstart = scalarineqsel(left < right min), rightstart likewise; only
//     the larger start is believed and the other reset to 0 (both, when equal);
//   - a DEFAULT_INEQ_SEL answer is not believed, and start >= end is
//     disbelieved as (0, 1).
//
// The nulls-first adjustment does not arise: goopg's merge sorts nulls last.
// Any side without a range keeps the defaults (0, 1) for both.
func (s *searchCtx) mergeScanSelForClause(ri *restrictInfo) clauseScanSel {
	if ri.scanSelValid {
		return ri.scanSel
	}
	out := clauseScanSel{leftStart: 0, leftEnd: 1, rightStart: 0, rightEnd: 1}
	lv := s.examineJoinVar(ri.leftKey, ri.leftRelids)
	rv := s.examineJoinVar(ri.rightKey, ri.rightRelids)
	lMin, lMax, lOK := variableRange(lv.stats, lv.typeName)
	rMin, rMax, rOK := variableRange(rv.stats, rv.typeName)
	if lOK && rOK {
		believe := func(op parser.OpCode, v joinVarStats, bound string, def float64) float64 {
			if sel, ok := scalarIneqSelStats(op, v.stats, bound, v.typeName, v.tuples, v.probe); ok && sel != defaultIneqSelectivity {
				return sel
			}
			return def
		}
		out.leftEnd = believe(parser.OpLe, lv, rMax, 1)
		out.rightEnd = believe(parser.OpLe, rv, lMax, 1)
		switch {
		case out.leftEnd > out.rightEnd:
			out.leftEnd = 1
		case out.leftEnd < out.rightEnd:
			out.rightEnd = 1
		default:
			out.leftEnd, out.rightEnd = 1, 1
		}
		out.leftStart = believe(parser.OpLt, lv, rMin, 0)
		out.rightStart = believe(parser.OpLt, rv, lMin, 0)
		switch {
		case out.leftStart < out.rightStart:
			out.leftStart = 0
		case out.leftStart > out.rightStart:
			out.rightStart = 0
		default:
			out.leftStart, out.rightStart = 0, 0
		}
		if out.leftStart >= out.leftEnd {
			out.leftStart, out.leftEnd = 0, 1
		}
		if out.rightStart >= out.rightEnd {
			out.rightStart, out.rightEnd = 0, 1
		}
	}
	if s != nil {
		ri.scanSel, ri.scanSelValid = out, true
	}
	return out
}

// variableRange is `get_variable_range` (selfuncs.c): the histogram's first
// and last bounds, widened by the most common values — "needed even if we
// also have a histogram, since the histogram excludes the MCVs". With no
// histogram the MCVs are trusted only when they (with the nulls) cover the
// whole table to within roundoff.
func variableRange(cs *catalog.ColumnStats, typeName string) (min, max string, ok bool) {
	if cs == nil || typeName == "" {
		// No type means histCmp would compare byte-wise, which misorders
		// every numeric column. Refuse rather than guess.
		return "", "", false
	}
	if len(cs.Histogram) > 0 {
		min, max, ok = cs.Histogram[0], cs.Histogram[len(cs.Histogram)-1], true
	}
	if len(cs.MCV) == 0 {
		return min, max, ok
	}
	useMCVs := ok
	if !ok {
		sum := cs.NullFrac
		for _, m := range cs.MCV {
			sum += m.Frequency
		}
		useMCVs = sum > 0.99999
	}
	if !useMCVs {
		return min, max, ok
	}
	for _, m := range cs.MCV {
		if !ok {
			min, max, ok = m.Value, m.Value, true
			continue
		}
		if histCmp(m.Value, min, typeName) < 0 {
			min = m.Value
		}
		if histCmp(m.Value, max, typeName) > 0 {
			max = m.Value
		}
	}
	return min, max, ok
}

// relProbe is actualRangeProbe for column col of search rel i when that rel is
// a base relation; a derived leaf (its own row estimate in leafTuples, or no
// catalog table) has no indexes in PG's sense, so it gets none.
func (s *searchCtx) relProbe(i int, col string) endpointProbe {
	if i < 0 || i >= len(s.relInfos) {
		return nil
	}
	info := &s.relInfos[i]
	if info.table == nil || info.leafTuples > 0 {
		return nil
	}
	return actualRangeProbe(info.statistics(), col)
}

package optimizer

// M0134-0187 — the index-only PATH: `check_index_only` (indxpath.c:1010) plus
// `create_index_path(..., indexonly=true)`. DESIGN §15/§21.
//
// Until this file, goopg reached an index-only scan ONLY through
// `tryPromoteIndexOnlyScan`, a post-planning peephole over a `*Project`.
// Inside a join tree the join reads the scan directly, so the promotion fired
// zero times across all 22 TPC-H queries and the index-only scans PG chooses
// for Q13/Q16 (both HASH-JOIN INPUTS) were unreachable. A path fixes that:
// `addPath` decides on cost, alongside the seq scan and every other access
// method. Nothing here prefers the shape — the saving comes entirely from
// `cost_index`'s `allvisfrac` term (`heapPagesAfterVM`, costindex.go), so on
// a cold visibility map the path is generated, priced exactly as a plain
// index scan, and loses. That is PG's behaviour.
//
// Two narrowings, stated as refusals:
//
//   - A leaf's local quals are either consumed as index quals (M0145-0029
//     slice 3: `restrictionEqualityPrefix`, PG's `build_index_paths` with
//     `index_clauses` and `indexonly = true`) or kept as the Index Only
//     Scan's Filter (M0146-0019a), re-based by createPlan from the full leaf
//     schema onto the covered columns. A residual that reads an uncovered
//     column or holds a correlated sublink is refused
//     (indexOnlyResidualAdmissible).
//   - Only when the needed set is KNOWN (`neededColumnNames`): an index-only
//     scan that drops a column the query reads returns wrong rows.

import (
	"slices"
	"sort"
	"math"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// addIndexOnlyPaths generates, for every base relation, the index-only paths
// whose index covers everything the statement reads from that relation.
func (s *searchCtx) addIndexOnlyPaths(cat catalog.Catalog) {
	if s == nil || cat == nil || !s.neededColsKnown {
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
		// A leaf's local quals are index quals or the scan's Filter — see the
		// file header.
		bare := scanLeafIsBare(rel.baseLeaf)
		var conjuncts []Expr
		if !bare {
			if _, _, ok := scanLeafFor(rel.baseLeaf); !ok {
				continue
			}
			conjuncts = withPatternQuals(extractFilterConjuncts(rel.baseLeaf))
			if len(conjuncts) == 0 {
				continue
			}
		}
		needed := s.neededColumnsOfRel(rel, tbl)
		if len(needed) == 0 {
			// Nothing read from this relation at all — the walker and the
			// plan disagree about what this rel is for; a scan emitting no
			// columns is not a shape to invent from an approximation.
			continue
		}
		relTuples := float64(s.relInfos[i].baseRows)
		if relTuples < 1 {
			relTuples = 1
		}
		relPages := baseRelPages(tbl, relTuples)
		// M0146-0061: the columns a useful ordering could name, for a range
		// probe's pathkeys (the plain restriction producer's colExprs).
		// M0146-0188: the full-index shape needs them too, for its ordering.
		var colExprs map[string]Expr
		if s.hasUsefulPathkeys(rel) {
			colExprs = mergeableColumnExprsFor(rel.Relids, s.clausesAll(), leafExprKeyOf(rel.baseLeaf))
			addQueryPathkeyColumnExprs(colExprs, s.queryPathkeys, s.relInfos[i].sourceIdx)
			addConstEquatedColumns(colExprs, rel)
		}
		added := false
		for _, idx := range plannerIndexes(cat, tbl) {
			// A catalog-only index (gist/spgist/gin/brin) has nothing to scan (M0146-0069).
			if !idx.HasStorage() {
				continue
			}
			var clauses []indexPathClause
			needed := needed
			if !bare {
				var ok bool
				needed = s.neededColumnsForIndex(cat, rel, tbl, idx, conjuncts)
				clauses, ok = s.indexOnlyLeafClauses(cat, rel, tbl, idx, needed, conjuncts)
				if !ok {
					continue
				}
			} else if idx.HasPredicate || !indexUnboundKeysNotNull(tbl, idx, 0) {
				// A full scan leaves every key column unbound, so it needs the
				// same NULL-key rule as indexOnlyLeafClauses: an index without
				// NULL-keyed entries would drop those rows.
				continue
			}
			if s.addOneIndexOnlyPath(cat, rel, tbl, idx, needed, clauses, colExprs, relPages, relTuples, totalPages) {
				added = true
			}
		}
		if added {
			// An unparameterised path can change CheapestTotal/CheapestStartup
			// — the same re-run `addOrderedIndexPaths` does.
			setCheapest(rel)
		}
	}
}

// orderedFullIndexOnlyCovers reports whether addIndexOnlyPaths will file the
// full-index index-only path for idx on rel — the conditions of its bare arm:
// enable_indexonlyscan on, the statement's needed columns known and covered
// by idx, a bare leaf, and no nullable unbound key column. When it will, that
// path carries the index's useful ordering (M0146-0188), so it IS PG's one
// build_index_paths path for the index (index-only because check_index_only
// allows it) and addOrderedIndexPaths files no plain twin beside it.
func (s *searchCtx) orderedFullIndexOnlyCovers(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index) bool {
	if s == nil || cat == nil || rel == nil || tbl == nil || idx == nil || !s.neededColsKnown ||
		idx.HasPredicate || indexOnlyHardDisabled(cat) || !scanLeafIsBare(rel.baseLeaf) || !indexUnboundKeysNotNull(tbl, idx, 0) {
		return false
	}
	needed := s.neededColumnsOfRel(rel, tbl)
	if len(needed) == 0 {
		return false
	}
	_, ok := indexCoversColumns(cat, idx, needed)
	return ok
}

// neededColumnsOf is the per-relation half of `check_index_only`'s question:
// which of THIS table's columns does the statement read? Name-matched against
// the statement-wide set, which over-states rather than under-states — see
// pathindexonlyneed.go.
// neededColumnsOfRel is neededColumnsOf for the relation `rel` reads
// `tbl` as: a column only another alias of the same table reads by
// qualified name is not needed here (M0146-0005bq-b, pathindexonlyneed.go).
func (s *searchCtx) neededColumnsOfRel(rel *RelOptInfo, tbl *catalog.Table) []catalog.Column {
	return neededColumnsIn(s.neededCols, rel, tbl)
}

// neededColumnsForIndex is neededColumnsOfRel without the columns that only conditions
// read which the predicate of idx implies: check_index_only looks at indrestrictinfo.
func (s *searchCtx) neededColumnsForIndex(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr) []catalog.Column {
	if !idx.HasPredicate || s.neededWithout == nil {
		return s.neededColumnsOfRel(rel, tbl)
	}
	rest := conjunctsNotImplied(cat, tbl, idx, conjuncts)
	if len(rest) == len(conjuncts) {
		return s.neededColumnsOfRel(rel, tbl)
	}
	key := func(c Expr) string {
		var names []string
		visitColumnRefsByName(c, func(name string) { names = append(names, name) })
		return conditionKey(c.Pos(), names)
	}
	implied := map[string]bool{}
	for _, c := range conjuncts {
		implied[key(c)] = true
	}
	for _, c := range rest {
		delete(implied, key(c))
	}
	names := s.neededWithout(implied)
	if names == nil {
		return s.neededColumnsOfRel(rel, tbl)
	}
	needed := neededColumnsIn(names, rel, tbl)
	if !s.leafIsSemiAntiRHS(rel) {
		// The rows above the search must not have a column that is left out.
		if !s.outputColsKnown {
			return s.neededColumnsOfRel(rel, tbl)
		}
		output := neededColumnsIn(s.outputCols, rel, tbl)
		for _, c := range s.neededColumnsOfRel(rel, tbl) {
			same := func(o catalog.Column) bool { return o.Name == c.Name }
			if slices.ContainsFunc(output, same) && !slices.ContainsFunc(needed, same) {
				return s.neededColumnsOfRel(rel, tbl)
			}
		}
	}
	if len(needed) == 0 { // count(*); a scan has at least one column
		for _, c := range tbl.Columns {
			if c.Name == idx.Columns[0] {
				needed = append(needed, c)
			}
		}
	}
	return needed
}

func (s *searchCtx) leafIsSemiAntiRHS(rel *RelOptInfo) bool {
	for i, r := range s.levelRels(1) {
		if r == rel {
			return i < len(s.relInfos) && s.relInfos[i].isSemiAntiSyntheticLeaf
		}
	}
	return false
}

func neededColumnsIn(names map[string]bool, rel *RelOptInfo, tbl *catalog.Table) []catalog.Column {
	qual := ""
	if rel != nil {
		if id, _, ok := scanLeafFor(rel.baseLeaf); ok && id != nil {
			qual = id.alias
			if qual == "" {
				qual = tbl.Name
			}
		}
	}
	out := make([]catalog.Column, 0, len(tbl.Columns))
	for _, c := range tbl.Columns {
		if neededColumnNamedFor(names, qual, c.Name) {
			out = append(out, c)
		}
	}
	// M0146-0046: check_index_only's attrs_used includes system columns,
	// which no index stores — a statement reading this relation's `ctid`
	// (or another heap system column) can never be answered from the index.
	// The synthetic entry is never covered, so every index-only producer
	// declines; a column of the table cannot carry a system column's name.
	for _, sys := range heapSystemColumnNames {
		if neededColumnNamedFor(names, qual, sys) {
			out = append(out, catalog.Column{Name: sys})
		}
	}
	return out
}

// heapSystemColumnNames are the system columns a heap scan supplies and an
// index-only scan cannot (PG's SelfItemPointer through TableOid).
var heapSystemColumnNames = []string{"ctid", "xmin", "xmax", "cmin", "cmax", "tableoid"}

func (s *searchCtx) neededColumnsOf(tbl *catalog.Table) []catalog.Column {
	out := make([]catalog.Column, 0, len(tbl.Columns))
	for _, c := range tbl.Columns {
		if s.neededCols[c.Name] {
			out = append(out, c)
		}
	}
	return out
}

// restrictionPathIsIndexOnly reports whether addIndexOnlyPaths builds the
// index-only path over `idx` with the equality-prefix clauses of the leaf's
// `conjuncts` — the same three conditions it applies (enable_indexonlyscan,
// a covering index, every local qual consumed). The plain restriction
// producer asks it so that exactly one of the two builds the path, as
// build_index_paths' single `index_only_scan` flag does.
func (s *searchCtx) restrictionPathIsIndexOnly(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr) bool {
	if !s.neededColsKnown || indexOnlyHardDisabled(cat) {
		return false
	}
	needed := s.neededColumnsForIndex(cat, rel, tbl, idx, conjuncts)
	if len(needed) == 0 {
		return false
	}
	_, ok := s.indexOnlyLeafClauses(cat, rel, tbl, idx, needed, conjuncts)
	return ok
}

// indexOnlyLeafClauses is build_index_paths' index-only arm for a leaf with
// local quals (M0146-0019a): the equality-prefix index clauses `idx` can bind
// (possibly none — a full index-only scan), with every other local qual kept
// as the Index Only Scan's Filter, as PG keeps them in the scan's qpqual. It
// declines when the index does not cover what the statement reads, when an
// unbound key column may hold NULLs (those entries are absent), or when a
// residual qual cannot be evaluated over the narrowed row
// (indexOnlyResidualAdmissible).
func (s *searchCtx) indexOnlyLeafClauses(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index,
	needed []catalog.Column, conjuncts []Expr) ([]indexPathClause, bool) {
	// PG's hash AM cannot return index tuples (amcanreturn is NULL,
	// hashhandler in hash.c), so a `USING hash` index never drives an Index
	// Only Scan (M0146-0060).
	if idx == nil || idx.DeclaredHash || hasExprKeyColumn(idx) || !partialIndexUsable(cat, tbl, idx, conjuncts) {
		return nil, false
	}
	covered, ok := indexCoversColumns(cat, idx, needed)
	if !ok {
		return nil, false
	}
	all := conjuncts
	conjuncts = conjunctsNotImplied(cat, tbl, idx, conjuncts)
	clauses := restrictionEqualityPrefix(cat, tbl, idx, conjuncts)
	if equalityMergedIntoLeadingSAOP(cat, tbl, idx, conjuncts, clauses) {
		clauses = nil
	}
	bound := len(clauses)
	// M0148-0001c3a10 slice 4: a NullTest on the column behind the equality
	// prefix — build_minmax_path's `a IS NOT NULL` under `WHERE c = 3` over
	// (c, a), PG's `Index Cond: ((c = 3) AND (a IS NOT NULL))`. The prefix
	// lowers onto Keys and the NullTest onto IndexOnlyScan.Cond, checked per
	// entry (createplanindex.go). IS NOT NULL also excludes the column's
	// NULL-keyed entries, so the column counts as bound for the NULL-key rule.
	if n := len(clauses); n > 0 && n < len(idx.Columns) && columnCovered(covered, idx.Columns[n]) &&
		len(restrictionRangeOnColumn(cat, tbl, idx, n, conjuncts)) == 0 &&
		(idx.DeclaredHash || len(restrictionSAOPOnColumn(cat, tbl, idx, n, conjuncts)) == 0) {
		if nt := restrictionNullTestOnColumn(idx, n, conjuncts); nt != nil {
			clauses = append(clauses, *nt)
			if nt.nullTest == IndexNullTestIsNotNull {
				bound = n + 1
			}
		}
	}
	var saop []indexPathClause
	if len(clauses) == 0 {
		saop = restrictionLeadingSAOP(cat, tbl, idx, conjuncts)
	} else if n := len(clauses); n < len(idx.Columns) && !idx.DeclaredHash && (prefixEqualitySAOP(cat, tbl, idx, n, conjuncts) ||
		(len(restrictionRangeOnColumn(cat, tbl, idx, n, conjuncts)) == 0 && restrictionNullTestOnColumn(idx, n, conjuncts) == nil)) {
		// M0148-0001c3a4 (i): an array behind the equality prefix, as the
		// plain producer files it (addOneRestrictionIndexPath) — PG's Index
		// Only Scan with `((hundred = 42) AND (unique1 = ANY (…)))`.
		if sa := restrictionSAOPOnColumn(cat, tbl, idx, n, conjuncts); len(sa) > 0 {
			clauses = append(clauses, sa...)
			if n+1 < len(idx.Columns) && sa[0].saopOp == parser.OpUnknown {
				clauses = append(clauses, restrictionRangeBehindPrefix(cat, tbl, idx, n+1, conjuncts)...)
			}
			bound = boundIndexColumns(clauses)
		}
	}
	switch {
	case indexClausesSAOPAt(clauses) > 0:
		// The prefix-SAOP clauses above.
	case len(saop) > 0:
		// M0148-0001c3a4 (h): a leading-column ScalarArrayOp, bounded on the
		// second column, in the plain producer's precedence (ahead of a
		// leading range) — PG's Index Only Scan with
		// `((thousand = ANY (…)) AND (tenthous > 7550))`.
		clauses = saop
		if len(idx.Columns) > 1 && saop[0].saopOp == parser.OpUnknown {
			clauses = append(clauses, restrictionRangeBehindPrefix(cat, tbl, idx, 1, conjuncts)...)
		}
		bound = boundIndexColumns(clauses)
	case !plainRestrictionBindsOnlyPrefix(cat, tbl, idx, conjuncts, len(clauses)):
		// M0146-0061: with no equality on the leading column, the plain
		// producer binds a leading range when there is no leading SAOP
		// (addOneRestrictionIndexPath's order) — the same clauses the
		// index-only scan carries as LowKey/HighKey.
		rng := restrictionLeadingRange(cat, tbl, idx, conjuncts)
		// M0148-0001c3a: with the leading column's NullTest index qual, as
		// the plain producer files it.
		if nts := restrictionNullTestsOnColumn(idx, 0, conjuncts); len(nts) > 0 && len(clauses) == 0 {
			rng = withNullTestsInConjunctOrder(rng, nts, conjuncts)
		}
		// M0148-0001c3a12: a row comparison over the leading columns.
		rc := restrictionRowCompare(cat, tbl, idx, conjuncts, rng)
		if rc != nil {
			rng = withRowCompareInConjunctOrder(rng, *rc, conjuncts)
		}
		if len(clauses) > 0 || len(rng) == 0 {
			return nil, false
		}
		// bound stays 1 with a row comparison too: a later column decides
		// only on a tie, so a NULL there still needs its entry stored.
		clauses, bound = rng, 1
		if rc != nil {
			break
		}
		// M0148-0001c3a4 (i): an `= ANY` array on the second column behind
		// the leading range is an index qual too (PG's `((thousand < 2) AND
		// (tenthous = ANY (…)))`); the scan checks it per entry
		// (IndexOnlyScan.TrailingSAOP), so its column must be covered.
		if len(idx.Columns) > 1 && columnCovered(covered, idx.Columns[1]) {
			if sa := trailingSAOPOnRange(cat, tbl, idx, conjuncts); len(sa) > 0 {
				clauses = append(clauses, sa...)
				bound = 2
			}
		}
	}
	if len(clauses) == 0 {
		// M0148-0001c3a4 (j): nothing binds the leading column, but a range
		// on a later column is an index qual of PG 18's skip scan.
		if rng, skip := restrictionSkipRange(cat, tbl, idx, conjuncts); len(rng) > 0 {
			clauses, bound = rng, skip+1
		}
	}
	if !indexUnboundKeysNotNull(tbl, idx, bound) && !predicateExcludesNulls(cat, tbl, idx, bound) {
		return nil, false
	}
	used := make(map[Expr]bool, len(clauses))
	for _, c := range clauses {
		if c.local != nil {
			used[c.local] = true
			if t := testedByIndex(c.local); t != nil {
				used[t] = true
			}
		}
	}
	var residual []Expr
	implied := impliedUncovered(cat, tbl, idx, covered, all)
	for _, conj := range all { // dropPartialIndexImpliedQuals removes the other implied ones
		if !used[conj] && !isPatternQual(conj) && !implied[conj] {
			residual = append(residual, conj)
		}
	}
	if len(residual) > 0 {
		id, _, ok := scanLeafFor(rel.baseLeaf)
		if !ok || !indexOnlyResidualAdmissible(residual, id.schema, covered) {
			return nil, false
		}
	}
	return clauses, true
}

// conjunctsNotImplied is the indrestrictinfo of a partial index
// (check_index_predicates): the conditions its predicate does not imply.
func conjunctsNotImplied(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr) []Expr {
	if !idx.HasPredicate {
		return conjuncts
	}
	pred, err := ResolveIndexPredicateOf(cat, idx, tbl)
	if err != nil || pred == nil {
		return conjuncts
	}
	var out []Expr
	for _, c := range conjuncts {
		if !predicateImpliedBy(pred, c) {
			out = append(out, c)
		}
	}
	return out
}

// impliedUncovered are the conditions that an index-only scan of a partial index leaves
// out, since they are implied and read a column that it does not have.
func impliedUncovered(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, covered []catalog.Column, conjuncts []Expr) map[Expr]bool {
	out := map[Expr]bool{}
	if !idx.HasPredicate {
		return out
	}
	rest := conjunctsNotImplied(cat, tbl, idx, conjuncts)
	for _, c := range conjuncts {
		if slices.Contains(rest, c) {
			continue
		}
		visitColumnRefsByName(c, func(name string) {
			if !columnCovered(covered, name) {
				out[c] = true
			}
		})
	}
	return out
}

// predicateExcludesNulls reports whether the predicate of a partial index implies
// that its columns from bound on are not NULL: then it lacks no entry of a row
// that the predicate admits.
func predicateExcludesNulls(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, bound int) bool {
	if !idx.HasPredicate {
		return false
	}
	pred, err := ResolveIndexPredicateOf(cat, idx, tbl)
	if err != nil || pred == nil {
		return false
	}
	for _, name := range idx.Columns[bound:] {
		at := slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == name })
		if at < 0 {
			return false
		}
		col := tbl.Columns[at]
		if !col.NotNull && !predicateImpliedBy(pred, &IsNullExpr{Operand: &ColumnRef{Index: at, Name: name, Type: col.Type}, Negated: true}) {
			return false
		}
	}
	return true
}

// partialIndexOnlyInputs corrects the selectivity and the number of filter
// operators of a scan of a partial index: the predicate is an index condition for
// the estimate (add_predicate_to_index_quals), and implied conditions are not
// tested.
func partialIndexOnlyInputs(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index,
	clauses []indexPathClause, sel, qpquals float64) (float64, float64) {
	pred, err := ResolveIndexPredicateOf(cat, idx, tbl)
	if err != nil || pred == nil {
		return sel, qpquals
	}
	var bound []Expr
	for _, c := range clauses {
		if c.local != nil {
			bound = append(bound, c.local)
		}
	}
	for _, p := range splitAnd(pred) {
		if !partialPredicateProvenBy(p, bound) {
			sel = clampSelectivity(sel * clauseSelectivity(p, rel.baseLeaf))
		}
	}
	for _, c := range extractFilterConjuncts(rel.baseLeaf) {
		if predicateImpliedBy(pred, c) {
			_, ops := qualEvalOps(c)
			qpquals -= ops
		}
	}
	return sel, qpquals
}

// plainRestrictionBindsOnlyPrefix reports whether the plain restriction
// producer (addOneRestrictionIndexPath) would bind exactly the leaf's
// equality prefix of length n on idx — none when n is 0. PG builds ONE path
// per index with one clause set and makes it index-only when it can
// (build_index_paths), so the index-only path may stand in for the plain one
// only when their clauses agree. A prefix followed by a range on the next
// column, a leading SAOP or range, or a skip run are clauses the index-only
// lowering does not carry yet (ledgered); the plain path keeps those.
func plainRestrictionBindsOnlyPrefix(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr, n int) bool {
	if n > 0 {
		// M0148-0001c3a4 (b): an array on column n is a clause the plain
		// producer binds behind the prefix; the index-only lowering does not
		// carry it yet (ledgered), so the plain path keeps it.
		return n >= len(idx.Columns) || (len(restrictionRangeOnColumn(cat, tbl, idx, n, conjuncts)) == 0 &&
			restrictionNullTestOnColumn(idx, n, conjuncts) == nil &&
			(idx.DeclaredHash || len(restrictionSAOPOnColumn(cat, tbl, idx, n, conjuncts)) == 0))
	}
	if len(restrictionLeadingSAOP(cat, tbl, idx, conjuncts)) > 0 || len(restrictionLeadingRange(cat, tbl, idx, conjuncts)) > 0 ||
		restrictionLeadingNullTest(idx, conjuncts) != nil || restrictionRowCompare(cat, tbl, idx, conjuncts, nil) != nil {
		return false
	}
	skipClauses, _ := restrictionSkipRun(cat, tbl, idx, conjuncts)
	return len(skipClauses) == 0
}

// indexOnlyResidualAdmissible reports whether every residual qual can stay as
// an Index Only Scan Filter over the covered columns: each column it reads
// (in the leaf's own schema) is covered, and no sublink in it is correlated —
// a correlated sublink's PARAM_EXEC args address the leaf row, which the
// narrowed scan no longer emits. Uncorrelated sublinks (TPC-H Q16's hashed
// `NOT (ps_suppkey = ANY (SubPlan))`) read only their operand.
func indexOnlyResidualAdmissible(residual []Expr, leafSchema Schema, covered []catalog.Column) bool {
	in := make(map[string]bool, len(covered))
	for _, c := range covered {
		in[c.Name] = true
	}
	good := true
	for _, e := range residual {
		walked := walkExprRefs(e, scopeIgnore, exprVisitor{
			Visit: func(n Expr) bool {
				if cr, isCol := n.(*ColumnRef); isCol {
					if cr.Index < 0 || cr.Index >= len(leafSchema) || !in[leafSchema[cr.Index].Name] {
						good = false
					}
				}
				if plans := ExprSubplans(n); len(plans) > 0 {
					h := handleFor(n)
					if h == nil || len(h.params()) > 0 {
						good = false
					}
					for _, p := range plans {
						if planHasOuterRef(p) {
							good = false
						}
					}
				}
				return good
			},
			OnUnknown: func(Expr) { good = false },
		})
		if !walked || !good {
			return false
		}
	}
	return true
}

// addOneIndexOnlyPath builds the index-only path for one index, or declines.
// `clauses` is empty for the full-index-scan shape over a bare leaf, or the
// index quals that consume all of the leaf's local quals.
func (s *searchCtx) addOneIndexOnlyPath(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index,
	needed []catalog.Column, clauses []indexPathClause, colExprs map[string]Expr, relPages int64, relTuples, totalPages float64) bool {
	covered, ok := indexCoversColumns(cat, idx, needed)
	if !ok {
		return false
	}
	// A full index scan: no bound quals, so every entry is read. PG's
	// selectivity for an index path with no indexclauses is 1.0 ("An empty
	// indexclauses list implies a full index scan", pathnodes.h:1817).
	sel, unique := 1.0, false
	numSAScans := 0.0
	// boundSel, when set, is btcostestimate's indexBoundQuals selectivity
	// where it differs from sel (the trailing-array arm below).
	boundSel := 0.0
	saopAt := indexClausesSAOPAt(clauses)
	isSAOP := saopAt >= 0
	trailingAt, trailing := clausesTrailingSAOP(clauses)
	switch {
	case trailing:
		sel, boundSel, numSAScans = trailingSAOPSelectivity(cat, rel, tbl, idx, clauses, trailingAt, relTuples, extractFilterConjuncts(rel.baseLeaf))
	case isSAOP:
		// M0148-0001c3a4 (h): scalararraysel over the array, times the
		// equality prefix ahead of it ((i)) and the bounds on the column
		// after it, one descent per element — the plain producer's SAOP
		// pricing.
		sel = clampSelectivity(clauseSelectivity(saopPricedClause(cat, tbl, idx, clauses[saopAt]), rel.baseLeaf))
		if saopAt > 0 {
			eqSel, _ := restrictionIndexSelectivity(tbl, idx, clauses[:saopAt], relTuples)
			sel = clampSelectivity(sel * eqSel)
		}
		if len(clauses) > saopAt+1 {
			sel = clampSelectivity(sel * rangeIndexSelectivity(rel.baseLeaf, extractFilterConjuncts(rel.baseLeaf), clauses[saopAt+1:]))
		}
		numSAScans = saopDescents(clauses[saopAt])
		for _, q := range clauses[saopAt].saopColQuals {
			sel = clampSelectivity(sel * clauseSelectivity(q.local, rel.baseLeaf))
		}
	case clausesSkipRange(clauses) > 0:
		// M0148-0001c3a4 (j): a skip scan's range on a later column —
		// btcostestimate's skip arrays over the skipped prefix (one descent
		// per distinct value plus one); a reverted estimate prices the index
		// side over the whole index (boundSelectivity 1).
		sel = rangeIndexSelectivity(rel.baseLeaf, extractFilterConjuncts(rel.baseLeaf), clauses)
		pages, _, _ := estimateIndexGeometry(cat, idx, tbl, relTuples)
		var boundCounted bool
		numSAScans, boundCounted = skipScanDescents(tbl, idx, clausesSkipRange(clauses), relTuples, pages)
		if !boundCounted {
			boundSel = 1
		}
	case hasRangeClause(clauses):
		// M0146-0061: leading-column bounds (and M0148-0001c3a's NullTest),
		// priced as the plain range path prices them.
		sel = rangeIndexSelectivity(rel.baseLeaf, extractFilterConjuncts(rel.baseLeaf), clauses)
	case len(clauses) > 0:
		sel, unique = restrictionIndexSelectivity(tbl, idx, clauses, relTuples)
	}
	qpquals := localQualOpCount(rel.baseLeaf) - indexClausesEvalOps(clauses)
	if idx.HasPredicate {
		sel, qpquals = partialIndexOnlyInputs(cat, rel, tbl, idx, clauses, sel, qpquals)
	}
	if qpquals < 0 {
		qpquals = 0
	}
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	in := indexScanInputs{
		relPages:                relPages,
		relTuples:               relTuples,
		indexPages:              indexPages,
		indexTuples:             indexTuples,
		treeHeight:              treeHeight,
		selectivity:             sel,
		uniqueEqualityOnAllKeys: unique,
		correlation:             indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages:         totalPages,
		loopCount:               1,
		indexOnly:               true,
		allVisFrac:              relAllVisibleFraction(cat, tbl, relPages),
		// R1 (plan-parity-fix-take2): every local conjunct not consumed as an
		// index qual is a qpqual, as the seq rival counts them
		// (costsize.c:806-820).
		numQualOps:       qpquals,
		numIndexQuals:    indexQualCount(clauses),
		numSAScans:       numSAScans,
		boundSelectivity: boundSel,
	}
	cost := costIndexScan(s.cp, in)
	// take2 P4-01 Slice 1: the scan Target, computed from NeededCols at
	// path-creation time (see the Target comment on the literal below).
	tgt, tgtKnown := scanPathTarget(rel)
	serial := &Path{
		Kind:             PathIndexScan,
		Rel:              rel,
		Rows:             rel.Rows,
		Cost:             cost,
		// create_index_path (pathnode.c:1078): `rel->consider_parallel`. C-19a.
		ParallelSafe:     rel.ParallelSafeForPath(),
		// B-17d: an index-only path is costed by cost_index too, so
		// enable_indexscan = off counts here as well (planner.go's
		// indexOnlyScanRejected documents the OR). enable_indexonlyscan =
		// off stays a generation gate at the caller (check_index_only).
		DisabledNodes:    disabledNodesFor(!s.cp.enableIndexScan),
		IndexInfo:        idx,
		IndexScanDir:     ForwardScanDirection,
		IndexOnly:        true,
		IndexOnlyCovered: covered,
		IndexOnlyImplied: impliedUncovered(cat, tbl, idx, covered, extractFilterConjuncts(rel.baseLeaf)),
		// take2 P4-01: this path emits only the covered columns, so it must
		// carry its own width. Without it the hash geometry was solved for the
		// relation's FULL column count while the executor measured this
		// narrowed node's schema — the planner/executor divergence the shared
		// hashsize.Choose exists to prevent.
		NCols:       len(covered),
		AvgVarBytes: coveredAvgVarBytes(tbl, covered),
		// R91: virtual-bucket geometry consumes the emitted packed-tuple
		// width, never the Goopg map-footprint fields. TupleWidth is the
		// existing PG-style source over exactly this covered schema.
		OutputWidth: indexOnlyOutputWidth(covered),
		// take2 P4-01 Slice 1: the scan Target, computed from NeededCols at
		// path-creation time. Assert-only — never applied, never costed; the
		// NCols/AvgVarBytes pair above is unchanged.
		Target:      tgt,
		TargetKnown: tgtKnown,
		// Empty: the full-index-scan shape, and `createPlan` reads the empty
		// list as exactly that. Non-empty: the probe, whose conjuncts
		// createPlan drops from the leaf (they were all of them).
		IndexClauses: clauses,
	}
	// M0146-0061: a range probe stands in for the plain range path, which
	// carries the index's ordering (addOneRestrictionIndexPath), so it carries
	// it too — PG's build_index_paths computes one useful_pathkeys for the
	// index whether the path is index-only or not.
	// M0148-0001c3a10: and so does an equality probe — build_index_paths'
	// useful_pathkeys do not depend on the clause kinds, and an index whose
	// leading columns are equated to constants delivers its next column in
	// order (`WHERE c = 3 ORDER BY a` over (c, a): PG's `Index Only Scan
	// [Backward] … Index Cond: (c = 3)`), exactly as the plain restriction
	// path already carries it (addOneRestrictionIndexPath).
	if len(clauses) > 0 && len(colExprs) > 0 && indexIsOrderable(idx) {
		// M0148-0001c3a4 (h): a SAOP probe delivers index order too (its
		// elements descend sorted).
		serial.Pathkeys, _ = indexPathOrdering(idx, colExprs, false)
	}
	// M0146-0188: the full-index shape carries the index's useful ordering as
	// well. PG's build_index_paths builds ONE path per index and makes it
	// index-only when check_index_only allows, so the ordered full scan IS the
	// Index Only Scan (TPC-DS Q77's web_page_pkey driving its nested loops);
	// goopg filed it keyless and lost it to the ordered plain Index Scan
	// (addOneOrderedIndexPath), whose guards are repeated here — the caller
	// already applied the unbound-key NULL rule.
	if len(clauses) == 0 && len(colExprs) > 0 && indexIsOrderable(idx) {
		if keys, dir := indexPathOrdering(idx, colExprs, false); len(keys) > 0 {
			serial.Pathkeys, serial.IndexScanDir = keys, dir
		}
	}
	addPath(rel, serial, "indexonly")
	// M0148-0001c3a3 slice 4: build_index_paths step 5 for the index-only
	// path — its backward twin when the reversed pathkeys are useful, at the
	// same cost (cost_index is direction-blind). Only an ordered shape (a
	// range probe or the full scan) carries pathkeys to reverse.
	if len(serial.Pathkeys) > 0 {
		if bkeys := s.usefulBackwardIndexPathkeys(rel, idx, colExprs); len(bkeys) > 0 {
			back := *serial
			back.Pathkeys, back.IndexScanDir = bkeys, BackwardScanDirection
			addPath(rel, &back, "indexonly.backward")
			s.addPartialIndexPath(rel, tbl, &back, in, "indexonly.backward.partial")
		}
	}
	// C-19c: the partial twin, `create_index_path(..., index_only_scan,
	// ..., partial_path = true)` — the same build_index_paths arm as the
	// plain scan's; cost_index sizes it on index pages alone
	// (`rand_heap_pages = -1` when indexonly). Executor counterpart exists
	// since M0134-0189 (Parallel Index Only Scan).
	s.addPartialIndexPath(rel, tbl, serial, in, "indexonly.partial")
	return true
}

// indexOnlyOutputWidth constructs the same SchemaColumn view a plan node emits
// before asking the one PG-style byte-width authority, TupleWidth. It is not a
// map-footprint proxy: catalog columns carry their real planner type widths.
func indexOnlyOutputWidth(covered []catalog.Column) int {
	schema := make([]SchemaColumn, len(covered))
	for i, col := range covered {
		schema[i] = SchemaColumn{Name: col.Name, Type: col.Type}
	}
	return TupleWidth(schema)
}

// indexCoversColumns is `check_index_only`'s coverage test: every needed column
// must be an index KEY column. Returns the covered list in INDEX-COLUMN order —
// the order the scan emits them and therefore the order `baseRelLayout`
// re-bases. Index order rather than table order is not cosmetic: the executor's
// `IndexOnlyScan.Covered` names what the index tuple supplies position by
// position.
//
// A composite (row) key column is never covered: goopg's record_ops key is
// keyed field by field and the executor's key decoders cannot rebuild the
// record without the type's field list, so the heap must supply it
// (M0149-0046b; PG's record_ops can return the value — deferral ledger).
func indexCoversColumns(cat catalog.Catalog, idx *catalog.Index, needed []catalog.Column) ([]catalog.Column, bool) {
	if idx == nil || len(idx.Columns) == 0 || !isBTreeIndex(idx) {
		return nil, false
	}
	if cf, ok := cat.(interface {
		LookupCompositeTypeFields(name string, dbOid ...uint32) []catalog.CompositeField
	}); ok {
		// Every KEY column, not just the needed ones: a decoder reaching a
		// later column walks past the earlier ones.
		keyCols := needed
		if idx.Table != nil {
			inKey := make(map[string]bool, len(idx.Columns))
			for _, c := range idx.Columns {
				inKey[c] = true
			}
			keyCols = make([]catalog.Column, 0, len(idx.Columns))
			for _, c := range idx.Table.Columns {
				if inKey[c.Name] {
					keyCols = append(keyCols, c)
				}
			}
		}
		for _, c := range keyCols {
			if !c.Type.IsArray && !isBuiltinKeyTypeName(c.Type.Name) && len(cf.LookupCompositeTypeFields(c.Type.Name)) > 0 {
				return nil, false
			}
		}
	}
	inIndex := make(map[string]bool, len(idx.Columns))
	for _, c := range idx.Columns {
		inIndex[c] = true
	}
	for _, c := range needed {
		if !inIndex[c.Name] {
			return nil, false
		}
	}
	wanted := make(map[string]catalog.Column, len(needed))
	for _, c := range needed {
		wanted[c.Name] = c
	}
	covered := make([]catalog.Column, 0, len(needed))
	for _, name := range idx.Columns {
		if c, want := wanted[name]; want {
			covered = append(covered, c)
		}
	}
	return covered, len(covered) == len(needed)
}

// isBuiltinKeyTypeName short-cuts the composite lookup for the common
// built-in key types.
func isBuiltinKeyTypeName(name string) bool {
	switch name {
	case "int4", "integer", "int", "int8", "bigint", "int2", "smallint", "text", "varchar",
		"character varying", "numeric", "decimal", "date", "timestamp", "timestamptz",
		"float8", "float4", "bool", "boolean", "oid", "uuid", "bpchar", "char", "name":
		return true
	}
	return false
}

// relAllVisibleFraction is PG's `baserel->allvisfrac` (`estimate_rel_size`,
// plancat.c:1050): the fraction of the heap the visibility map marks
// all-visible — the ONLY thing that makes an index-only scan cheaper than an
// index scan. goopg's VM is readable through the catalog (wired by initdb),
// so this is the real figure: a never-vacuumed table returns 0 and the path
// loses on cost. The block count is resolved as the pg_class view resolves it
// (`InMemory.RelAllVisibleBlocks`) — the package-level `catalog.RelAllVisible`
// is only the fallback for a catalog that is not an InMemory, since it keys a
// DBOid-less table under the wrong database.
func relAllVisibleFraction(cat catalog.Catalog, tbl *catalog.Table, relPages int64) float64 {
	if tbl == nil || relPages <= 0 {
		return 0
	}
	var visible int32
	if im := inMemoryCat(cat); im != nil {
		visible = im.RelAllVisibleBlocks(tbl)
	} else {
		visible = catalog.RelAllVisible(tbl)
	}
	if visible <= 0 {
		return 0
	}
	frac := float64(visible) / float64(relPages)
	if frac > 1 {
		return 1
	}
	return frac
}

// coveredAvgVarBytes is the variable-width payload of just the columns an
// index-only path emits — the AvgVarBytes twin of its NCols.
//
// `RelOptInfo.AvgVarBytes` sums every column of the relation (joinsearch.go),
// which is the right figure for a scan that returns every column and an
// over-count for one that does not.
func coveredAvgVarBytes(tbl *catalog.Table, covered []catalog.Column) float64 {
	if tbl == nil || tbl.Stats == nil {
		return 0
	}
	var sum float64
	for _, c := range covered {
		for i := range tbl.Columns {
			if tbl.Columns[i].Name != c.Name {
				continue
			}
			if i < len(tbl.Stats.Columns) {
				sum += tbl.Stats.Columns[i].AvgWidth
			}
			break
		}
	}
	return sum
}

// columnCovered reports whether name is one of an index-only scan's covered
// columns.
func columnCovered(covered []catalog.Column, name string) bool {
	for _, c := range covered {
		if c.Name == name {
			return true
		}
	}
	return false
}

// isInequalityOp reports a btree range operator (`<` `<=` `>` `>=`).
func isInequalityOp(op parser.OpCode) bool {
	switch op {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return true
	}
	return false
}

// trailingSAOPSelectivity prices a leading range followed by an `= ANY`
// array on the second column (M0148-0001c3a4 (i)): btcostestimate's
// skip-array arm (selfuncs.c:7399-7590). The range column becomes a skip
// array, its ndistinct scaled by the range's own selectivity multiplying
// num_sa_scans. When that fraction is under DEFAULT_RANGE_INEQ_SEL, the
// ndistinct is a default, or the descents would exceed the index's pages,
// PG stops building indexBoundQuals there: the array then neither narrows
// numIndexTuples (boundSel = the range alone) nor adds descents, while it
// still narrows indexSelectivity (sel, genericcostestimate's heap side).
// Shared by the plain and index-only producers.
func trailingSAOPSelectivity(cat catalog.Catalog, rel *RelOptInfo, tbl *catalog.Table, idx *catalog.Index, clauses []indexPathClause,
	saopAt int, relTuples float64, conjuncts []Expr) (sel, boundSel, numSAScans float64) {
	frac := rangeIndexSelectivity(rel.baseLeaf, conjuncts, clauses[:saopAt])
	c := clauses[saopAt]
	sel = clampSelectivity(frac * clauseSelectivity(saopPricedClause(cat, tbl, idx, c), rel.baseLeaf))
	for _, q := range c.saopColQuals {
		sel = clampSelectivity(sel * clauseSelectivity(q.local, rel.baseLeaf))
	}
	boundSel = frac
	pages, _, _ := estimateIndexGeometry(cat, idx, tbl, relTuples)
	nd, isDefault := getVariableNumDistinct(joinVarStats{stats: columnStatsByName(tbl, idx.Columns[0]), tuples: relTuples})
	if !isDefault && frac >= defaultRangeIneqSel {
		nd = math.Max(math.RoundToEven(nd*frac), 1)
		if nd <= pages {
			numSAScans = nd * saopDescents(c)
			boundSel = sel
		}
	}
	return sel, boundSel, numSAScans
}

// trailingSAOPOnRange is the `= ANY` array on the second column the
// producers file behind a leading range (M0148-0001c3a4 (i)): none when the
// range column carries a NullTest, the index is a hash, or the array is an
// inequality one.
func trailingSAOPOnRange(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr) []indexPathClause {
	if len(idx.Columns) < 2 || idx.DeclaredHash {
		return nil
	}
	nullLead := len(restrictionNullTestsOnColumn(idx, 0, conjuncts)) > 0
	// The scan decodes the two leading key columns from each entry; an
	// interval key (a lossy comparison span) cannot be decoded.
	for _, name := range idx.Columns[:2] {
		col, ok := tableColumnByName(tbl, name)
		if !ok || lossyKeyType(col.Type.Name) {
			return nil
		}
	}
	sa := restrictionSAOPOnColumn(cat, tbl, idx, 1, conjuncts)
	if len(sa) > 0 {
		if nullLead || sa[0].saopOp != parser.OpUnknown {
			return nil
		}
		return sa
	}
	// M0148-0001c3a5 (a): no array — the column's plain comparisons are
	// index quals all the same, checked per entry like the array.
	if tc := trailingColumnQuals(cat, tbl, idx, conjuncts); tc != nil {
		return []indexPathClause{*tc}
	}
	return nil
}

// trailingColumnQuals is the plain constant comparisons (`=` `<` `<=` `>`
// `>=`) on index column 1, in restriction order, as one trailingQuals
// clause; nil when there are none.
func trailingColumnQuals(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr) *indexPathClause {
	colName := idx.Columns[1]
	if colName == "" {
		return nil
	}
	var quals []saopColQual
	for _, conj := range conjuncts {
		bin, ok := conj.(*BinaryOp)
		if !ok {
			continue
		}
		switch bin.Op {
		case parser.OpEq, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		default:
			continue
		}
		cr, val, colOnRight, ok := normalizeColumnIndexKey(bin.Left, bin.Right)
		if !ok || cr.Index < 0 || cr.Index >= len(tbl.Columns) || tbl.Columns[cr.Index].Name != colName ||
			!bitmapConstKey(val) || !restrictionKeyUsable(cat, tbl.Columns[cr.Index], val) || keyChangesOperator(tbl.Columns[cr.Index], val) {
			continue
		}
		op := bin.Op
		if colOnRight {
			op = swapInequalityOp(op)
		}
		quals = append(quals, saopColQual{op: op, key: val, local: conj})
	}
	if len(quals) == 0 {
		return nil
	}
	sort.SliceStable(quals, func(i, j int) bool { return quals[i].local.Pos() < quals[j].local.Pos() })
	return &indexPathClause{indexCol: 1, op: quals[0].op, key: quals[0].key, local: quals[0].local,
		saopColQuals: quals[1:], trailingQuals: true}
}

// clausesTrailingSAOP reports the trailing-array shape: a leading range
// followed by the array (saopAt > 0 behind an inequality on column 0).
func clausesTrailingSAOP(clauses []indexPathClause) (saopAt int, ok bool) {
	at := indexClausesSAOPAt(clauses)
	if at < 0 {
		// M0148-0001c3a5 (a): plain comparisons on column 1 (trailingQuals).
		for i, c := range clauses {
			if c.trailingQuals {
				at = i
				break
			}
		}
	}
	return at, at > 0 && (isInequalityOp(clauses[0].op) || clauses[0].nullTest != IndexNullTestNone)
}

// trailingClauseColQuals is a trailing clause's column quals as lowered:
// a trailingQuals clause's own first comparison ahead of the rest.
func trailingClauseColQuals(c indexPathClause, drop map[Expr]bool) []SAOPColQual {
	rest := lowerSAOPColQuals(c, drop)
	if !c.trailingQuals {
		return rest
	}
	return append([]SAOPColQual{{Op: c.op, Key: c.key}}, rest...)
}

// clausesSkipRange is the skip-range shape's range column (M0148-0001c3a4
// (j)): every clause a bound on one column after the leading one. 0 when the
// clauses are any other shape.
func clausesSkipRange(clauses []indexPathClause) int {
	if len(clauses) == 0 {
		return 0
	}
	col := clauses[0].indexCol
	if col < 1 {
		return 0
	}
	for _, c := range clauses {
		if c.indexCol != col || !isInequalityOp(c.op) || len(c.saop) > 0 || c.nullTest != IndexNullTestNone {
			return 0
		}
	}
	return col
}


package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// paramIndexClauses is the clause list of build_index_paths for a parameterised scan
// of idx: for each column the join clause in bound, else an equality of the leaf
// itself, and behind these the constant bounds of the leaf on the next column. It is
// nil if no join clause takes part, or if the index has not all rows for the clauses.
func paramIndexClauses(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, leaf Node, bound []paramIndexClause) []indexPathClause {
	if idx == nil || idx.HasPredicate || !isBTreeIndex(idx) {
		return nil
	}
	conjuncts := extractFilterConjuncts(leaf)
	out := indexPathClauses(idx, bound, func(pos int) *indexPathClause {
		return restrictionEqualityOn(cat, tbl, idx, pos, conjuncts)
	})
	if out == nil {
		return nil
	}
	if n := len(out); n < len(idx.Columns) {
		var rng []indexPathClause
		for _, c := range restrictionRangeBehindPrefix(cat, tbl, idx, n, conjuncts) {
			if bitmapConstKey(c.key) && !c.redundantBound {
				rng = append(rng, c)
			}
		}
		if nts := restrictionNullTestsOnColumn(idx, n, conjuncts); len(nts) > 0 {
			rng = withNullTestsInConjunctOrder(rng, nts, conjuncts)
		}
		out = append(out, rng...)
	}
	if !indexUnboundKeysNotNull(tbl, idx, boundIndexColumns(out)) {
		return nil
	}
	return out
}

// equalityClauses is the part of clauses that the keys of a probe bind: the
// equalities before the bounds of a range.
func equalityClauses(clauses []indexPathClause) []indexPathClause {
	for i, c := range clauses {
		if c.op != parser.OpUnknown || c.nullTest != IndexNullTestNone {
			return clauses[:i]
		}
	}
	return clauses
}

// localClauseSelectivity is the selectivity of the clauses that come from the leaf.
func localClauseSelectivity(clauses []indexPathClause, leaf Node) float64 {
	eq := equalityClauses(clauses)
	sel := 1.0
	for _, c := range eq {
		if c.ri == nil && c.local != nil {
			sel *= clauseSelectivity(c.local, leaf)
		}
	}
	if len(eq) < len(clauses) {
		sel *= rangeIndexSelectivity(leaf, extractFilterConjuncts(leaf), clauses[len(eq):])
	}
	return clampSelectivity(sel)
}

// clausesTakeAllQuals tells whether clauses, all equalities, leave nothing of the
// leaf's conditions for a Filter.
func clausesTakeAllQuals(clauses []indexPathClause, leaf Node) bool {
	if len(equalityClauses(clauses)) < len(clauses) {
		return false
	}
	taken := map[Expr]bool{}
	for _, c := range clauses {
		if c.local != nil {
			taken[c.local] = true
		}
	}
	for _, q := range extractFilterConjuncts(leaf) {
		if !taken[q] {
			return false
		}
	}
	return true
}

package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// paramIndexClauses is the clause list of build_index_paths for a parameterised scan
// of idx: for each column the join clause in bound, else an equality or an array of the
// leaf itself, and behind these the constant bounds of the leaf on the next column. It is
// nil if no join clause takes part, or if the index has not all rows for the clauses.
func paramIndexClauses(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, leaf Node, bound []paramIndexClause) []indexPathClause {
	conjuncts := extractFilterConjuncts(leaf)
	if idx == nil || !isBTreeIndex(idx) || !partialIndexProbeable(cat, tbl, idx, conjuncts, bound) {
		return nil
	}
	var arrays saopLimit
	out := indexPathClauses(idx, bound, func(pos int) *indexPathClause {
		if eq := restrictionEqualityOn(cat, tbl, idx, pos, conjuncts); eq != nil {
			return eq
		}
		return arrays.arrayOn(cat, tbl, idx, pos, conjuncts)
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
		if nts := restrictionNullTestsOnColumn(idx, n, conjuncts); len(nts) > 0 && !indexClausesHaveSAOP(out) {
			rng = withNullTestsInConjunctOrder(rng, nts, conjuncts)
		}
		out = append(out, rng...)
	}
	if n := boundIndexColumns(out); !indexUnboundKeysNotNull(tbl, idx, n) && !predicateExcludesNulls(cat, tbl, idx, n) {
		return nil
	}
	return out
}

// partialIndexProbeable is partialIndexUsable for a scan with join clauses: these
// prove that their columns are not NULL.
func partialIndexProbeable(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, conjuncts []Expr, bound []paramIndexClause) bool {
	if !idx.HasPredicate {
		return true
	}
	all := slices.Clone(conjuncts)
	for _, c := range bound {
		at := slices.IndexFunc(tbl.Columns, func(col catalog.Column) bool { return col.Name == c.innerCol })
		if at >= 0 {
			all = append(all, &IsNullExpr{Operand: &ColumnRef{Index: at, Name: c.innerCol, Type: tbl.Columns[at].Type}, Negated: true})
		}
	}
	return partialIndexUsable(cat, tbl, idx, all)
}

// equalityClauses is the part of clauses that the keys of a probe bind: the
// equalities before an array or the bounds of a range.
func equalityClauses(clauses []indexPathClause) []indexPathClause {
	for i, c := range clauses {
		if c.op != parser.OpUnknown || c.nullTest != IndexNullTestNone || len(c.saop) > 0 {
			return clauses[:i]
		}
	}
	return clauses
}

// localClauseSelectivity is the selectivity of the clauses that come from the leaf, and
// the number of descents for the arrays among them (0 if there is none).
func localClauseSelectivity(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, clauses []indexPathClause, leaf Node) (sel, descents float64) {
	sel = 1.0
	for i, c := range clauses {
		switch {
		case len(c.saop) > 0:
			sel *= clauseSelectivity(saopPricedClause(cat, tbl, idx, c), leaf)
			descents = max(descents, 1) * saopDescents(c)
			for _, q := range c.saopColQuals {
				sel *= clauseSelectivity(q.local, leaf)
			}
		case c.op == parser.OpUnknown && c.nullTest == IndexNullTestNone:
			if c.ri == nil && c.local != nil {
				sel *= clauseSelectivity(c.local, leaf)
			}
		default: // the rest are bounds of one column
			return clampSelectivity(sel * rangeIndexSelectivity(leaf, extractFilterConjuncts(leaf), clauses[i:])), descents
		}
	}
	return clampSelectivity(sel), descents
}

// boundProbeKeys are the keys of a parameterised probe with the clauses of p, each put
// through bind: those of the equalities, and with an array those of the columns behind
// it. params are the ones that come from the outer row.
func boundProbeKeys(p *Path, what string, bind func(Expr) Expr) (keys []Expr, tail []SAOPTailKey, params []Expr) {
	one := func(c indexPathClause, col int) Expr {
		if c.indexCol != col {
			panic(fmt.Sprintf("createPlan: %s: a clause of %s is on index column %d, not %d", what, p.IndexInfo.Name, c.indexCol, col))
		}
		if c.key == nil {
			panic(fmt.Sprintf("createPlan: %s: the clause on column %d of %s has no key", what, col, p.IndexInfo.Name))
		}
		k := bind(c.key)
		if c.ri != nil {
			params = append(params, k)
		}
		return k
	}
	eq := equalityClauses(p.IndexClauses)
	for i, c := range eq {
		keys = append(keys, one(c, p.IndexSkipPrefix+i))
	}
	if at := len(eq); at < len(p.IndexClauses) && len(p.IndexClauses[at].saop) > 0 {
		probe, problem := lowerSAOPClauses(p.IndexClauses, at, map[Expr]bool{})
		if problem != "" {
			panic(fmt.Sprintf("createPlan: %s of %s: %s", what, p.IndexInfo.Name, problem))
		}
		tail = probe.tail
		for i := range tail {
			if !tail[i].Array {
				tail[i].Keys = []Expr{one(p.IndexClauses[at+1+i], at+1+i)}
			}
		}
	}
	if len(params) == 0 && len(p.IndexClauses) > 0 {
		panic(fmt.Sprintf("createPlan: %s of %s binds no key to the outer row", what, p.IndexInfo.Name))
	}
	return keys, tail, params
}

// clausesTakeAllQuals tells whether clauses leave nothing of the
// leaf's conditions for a Filter.
func clausesTakeAllQuals(clauses []indexPathClause, conjuncts []Expr) bool {
	taken := map[Expr]bool{}
	for _, c := range clauses {
		if c.local != nil {
			taken[c.local] = true
		}
		for _, q := range c.saopColQuals {
			taken[q.local] = true
		}
	}
	for _, q := range conjuncts {
		if !taken[q] {
			return false
		}
	}
	return true
}

package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// SAOPTailKey is the condition on one index column behind the array of a
// ScalarArrayOp probe: an equality with the only one of Keys, or `= ANY` with all of
// them if Array is set. The probe goes to each combination of the values.
type SAOPTailKey struct {
	Keys     []Expr
	Array    bool
	ColQuals []SAOPColQual // as IndexScan.SAOPColQuals, for an array
}

// SAOPProbeExprs are the values of a ScalarArrayOp probe: those of the array and of
// the columns behind it.
func SAOPProbeExprs(keys []Expr, tail []SAOPTailKey) []Expr {
	if len(tail) == 0 {
		return keys
	}
	out := append([]Expr(nil), keys...)
	for _, t := range tail {
		out = append(out, t.Keys...)
	}
	return out
}

// tailHasEquality tells whether a column behind the array of a probe has an equality.
func tailHasEquality(tail []SAOPTailKey) bool {
	return slices.ContainsFunc(tail, func(t SAOPTailKey) bool { return !t.Array })
}

// maxSAOPProbes limits the combinations of the values of several arrays. The executor
// makes the keys of all of them before the scan, where nbtree goes from one to the
// next; behind the limit an array stays in the Filter.
const maxSAOPProbes = 10000

// saopLimit counts the combinations of the arrays of one scan; open is set if one has a
// length that is known at run time only.
type saopLimit struct {
	probes int
	open   bool
}

// arrayOn is the `= ANY` of the conjuncts on column pos of idx, if the scan can have it
// beside the arrays that it has.
func (l *saopLimit) arrayOn(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, pos int, conjuncts []Expr) *indexPathClause {
	if idx.DeclaredHash {
		return nil
	}
	arr := restrictionSAOPOnColumn(cat, tbl, idx, pos, conjuncts)
	if len(arr) == 0 || arr[0].saopOp != parser.OpUnknown {
		return nil
	}
	n, open := max(l.probes, 1)*len(arr[0].saop), SAOPArrayKey(arr[0].saop)
	if n > maxSAOPProbes || l.open && open {
		return nil
	}
	l.probes, l.open = n, l.open || open
	return &arr[0]
}

// clausesBehindSAOP are the index clauses on the columns behind sa, an array, as
// build_index_paths collects them: an equality or a further array for each column, and
// the bounds of the column where these end.
func clausesBehindSAOP(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, sa indexPathClause, conjuncts []Expr) []indexPathClause {
	if sa.saopOp != parser.OpUnknown || idx.DeclaredHash {
		return nil // an inequality array is a range on its column
	}
	limit := saopLimit{probes: len(sa.saop), open: SAOPArrayKey(sa.saop)}
	var out []indexPathClause
	for pos := sa.indexCol + 1; pos < len(idx.Columns); pos++ {
		if arr := limit.arrayOn(cat, tbl, idx, pos, conjuncts); arr != nil {
			out = append(out, *arr)
			continue
		}
		if eq := restrictionEqualityOn(cat, tbl, idx, pos, conjuncts); eq != nil {
			out = append(out, *eq)
			continue
		}
		return append(out, restrictionRangeBehindPrefix(cat, tbl, idx, pos, conjuncts)...)
	}
	return out
}

// saopClausesSelectivity is the selectivity of clauses, equalities up to position at
// and then arrays, equalities and bounds, and the number of descents for the arrays
// (btcostestimate's num_sa_scans).
func saopClausesSelectivity(cat catalog.Catalog, leaf Node, tbl *catalog.Table, idx *catalog.Index, clauses []indexPathClause,
	at int, relTuples float64, conjuncts []Expr) (sel, descents float64) {
	sel, descents = 1, 1
	if at > 0 {
		// clauselist_selectivity multiplies the independent quals.
		sel, _ = restrictionIndexSelectivity(tbl, idx, clauses[:at], relTuples)
	}
	for i := at; i < len(clauses); i++ {
		c := clauses[i]
		switch {
		case len(c.saop) > 0:
			sel = clampSelectivity(sel * clauseSelectivity(saopPricedClause(cat, tbl, idx, c), leaf))
			descents *= saopDescents(c)
			for _, q := range c.saopColQuals {
				sel = clampSelectivity(sel * clauseSelectivity(q.local, leaf))
			}
		case c.op == parser.OpUnknown && c.nullTest == IndexNullTestNone:
			eqSel, _ := restrictionIndexSelectivity(tbl, idx, clauses[i:i+1], relTuples)
			sel = clampSelectivity(sel * eqSel)
		default: // the rest are bounds of one column
			return clampSelectivity(sel * rangeIndexSelectivity(leaf, conjuncts, clauses[i:])), descents
		}
	}
	return sel, descents
}

// saopProbe is what the three index scan nodes have for clauses with an array.
type saopProbe struct {
	prefix        []Expr
	keys          []Expr
	op            parser.OpCode
	colQuals      []SAOPColQual
	tail          []SAOPTailKey
	low, high     Expr
	lowOp, highOp parser.OpCode
}

// lowerSAOPClauses makes the probe of clauses with an array at position at: equalities
// before it, equalities and arrays behind it, one for each column, and then the bounds
// of one column. The conditions that the probe checks go to drop. problem tells what is
// wrong with other clauses.
func lowerSAOPClauses(clauses []indexPathClause, at int, drop map[Expr]bool) (p saopProbe, problem string) {
	take := func(c indexPathClause) {
		if c.local != nil {
			drop[c.local] = true
		}
	}
	isEquality := func(c indexPathClause) bool {
		return c.key != nil && len(c.saop) == 0 && c.nullTest == IndexNullTestNone && (c.op == parser.OpUnknown || c.op == parser.OpEq)
	}
	for i, c := range clauses {
		switch {
		case i < at:
			if !isEquality(c) || c.indexCol != i {
				return p, "a clause before the array is no equality on its column"
			}
			p.prefix = append(p.prefix, c.key)
		case i == at:
			if c.indexCol != i || len(c.saop) == 0 || c.key != nil || c.op != parser.OpUnknown {
				return p, "the array is not behind the equalities"
			}
			p.keys, p.op, p.colQuals = append([]Expr(nil), c.saop...), c.saopOp, lowerSAOPColQuals(c, drop)
		case p.op != parser.OpUnknown:
			return p, "a clause behind an inequality array"
		case len(c.saop) > 0:
			if c.indexCol != i || c.saopOp != parser.OpUnknown || p.low != nil || p.high != nil {
				return p, "a further array is not on the next column"
			}
			p.tail = append(p.tail, SAOPTailKey{Keys: append([]Expr(nil), c.saop...), Array: true, ColQuals: lowerSAOPColQuals(c, drop)})
		case isEquality(c):
			if c.indexCol != i || p.low != nil || p.high != nil {
				return p, "an equality is not on the next column"
			}
			p.tail = append(p.tail, SAOPTailKey{Keys: []Expr{c.key}})
		default:
			if c.indexCol != at+1+len(p.tail) || c.key == nil {
				return p, "a bound is not on the column behind the others"
			}
			if c.redundantBound {
				break // the tighter bound implies it
			}
			switch c.op {
			case parser.OpGt, parser.OpGe:
				if p.low != nil {
					return p, "two lower bounds"
				}
				p.low, p.lowOp = c.key, c.op
			case parser.OpLt, parser.OpLe:
				if p.high != nil {
					return p, "two upper bounds"
				}
				p.high, p.highOp = c.key, c.op
			default:
				return p, "a clause is no bound"
			}
		}
		take(c)
	}
	return p, ""
}

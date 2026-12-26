package optimizer

import (
	"math/bits"
	"slices"
)

// qualPlaces has the relations of the FROM item that a condition belongs to: those
// of the join for an ON clause, those of a pulled-up subquery for its WHERE clause
// and the sublinks in it. The conditions of the statement itself are not there.
type qualPlaces map[Expr]RelSet

func (p qualPlaces) add(e Expr, items RelSet) {
	if items != 0 {
		p[e] = items
	}
}

// inOrder sorts quals as deconstruct_distribute finds them: a FROM item after
// those in it and those to the left. That is the order of the members of the
// equivalence classes, and of the clauses of a join.
func (p qualPlaces) inOrder(quals []Expr) []Expr {
	if len(p) == 0 {
		return quals
	}
	out := slices.Clone(quals)
	slices.SortStableFunc(out, func(a, b Expr) int {
		x, inX := p[a]
		y, inY := p[b]
		switch {
		case !inX || !inY:
			if inX == inY {
				return 0
			}
			if inX {
				return -1
			}
			return 1
		case bits.Len64(uint64(x)) != bits.Len64(uint64(y)):
			return bits.Len64(uint64(x)) - bits.Len64(uint64(y))
		}
		return bits.TrailingZeros64(uint64(y)) - bits.TrailingZeros64(uint64(x))
	})
	return out
}

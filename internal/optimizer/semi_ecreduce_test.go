package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestSemiOnlyProblemReducesEquivalenceClauses: above a unique-ified RHS r, PG
// joins s with one clause of the class {a.x, s.y, r.k} (M0146-0128). TPC-DS Q14
// printed a redundant `Join Filter: (store_sales.ss_item_sk =
// cross_items.ss_item_sk)` beside the probe's `ss_item_sk = item.i_item_sk`.
func TestSemiOnlyProblemReducesEquivalenceClauses(t *testing.T) {
	int4 := catalog.Type{Name: "int4"}
	ax := &ColumnRef{Name: "x", Index: 0, Type: int4} // item
	rk := &ColumnRef{Name: "k", Index: 1, Type: int4} // cross_items (unique-ified)
	sy := &ColumnRef{Name: "y", Index: 2, Type: int4} // store_sales
	spans := []leafSpan{{0, 1}, {1, 2}, {2, 3}}
	where := &BinaryOp{Op: parser.OpEq, Left: sy, Right: ax}
	semiQual := &BinaryOp{Op: parser.OpEq, Left: sy, Right: rk}
	derived := &BinaryOp{Op: parser.OpEq, Left: ax, Right: rk}
	l := buildRestrictInfos([]Expr{where, semiQual, derived}, 0, spans)
	got := l.buildJoinRelRestrictList(RelSet(1)|RelSet(2), RelSet(4), nil)
	if len(got) != 1 {
		t.Fatalf("{a r} | {s}: %d clauses, want one per class", len(got))
	}
}

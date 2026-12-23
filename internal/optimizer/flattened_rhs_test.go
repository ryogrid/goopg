package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// flatScan builds a bare *SeqScan fixture with the given column names.
func flatScan(names ...string) *SeqScan {
	s := &SeqScan{}
	for _, n := range names {
		s.schema = append(s.schema, SchemaColumn{Name: n})
	}
	return s
}

// flatJoin builds an inner Join fixture whose schema is its inputs'
// concatenation (the leaf-concat shape decomposeFlatBodyTree expects).
func flatJoin(left, right Node, pred Expr) *Join {
	return &Join{
		Type:      JoinTypeInner,
		Left:      left,
		Right:     right,
		Predicate: pred,
		schema:    append(append(Schema(nil), left.Output()...), right.Output()...),
	}
}

func flatGt(idx int, v int64) *BinaryOp {
	return &BinaryOp{Op: parser.OpGt, Left: &ColumnRef{Index: idx}, Right: &IntegerConst{Value: v}}
}

func flatEq(a, b int) *BinaryOp {
	return &BinaryOp{Op: parser.OpEq, Left: &ColumnRef{Index: a}, Right: &ColumnRef{Index: b}}
}

// colIndex extracts the first ColumnRef index found in e (test helper for
// coordinate assertions on pooled quals).
func colIndex(e Expr) (int, bool) {
	switch x := e.(type) {
	case *ColumnRef:
		return x.Index, true
	case *BinaryOp:
		if i, ok := colIndex(x.Left); ok {
			return i, true
		}
		return colIndex(x.Right)
	}
	return 0, false
}

func TestLeafSpanWindow(t *testing.T) {
	spans := []leafSpan{{0, 1}, {1, 3}, {3, 5}}
	check := func(lo, hi int, want leafSpan, wantOK bool) {
		got, ok := leafSpanWindow(spans, lo, hi)
		if ok != wantOK || (ok && got != want) {
			t.Errorf("window(%d,%d) = %v,%v; want %v,%v", lo, hi, got, ok, want, wantOK)
		}
	}
	check(0, 1, leafSpan{0, 1}, true)
	check(1, 3, leafSpan{1, 5}, true)
	check(0, 3, leafSpan{0, 5}, true)
	check(0, 0, leafSpan{}, false)
	check(-1, 2, leafSpan{}, false)
	check(0, 4, leafSpan{}, false)
	// A gap inside the window cannot tile.
	gapped := []leafSpan{{0, 1}, {3, 5}}
	if _, ok := leafSpanWindow(gapped, 0, 2); ok {
		t.Error("gapped window accepted")
	}
	// Overlapping spans cover more than [base,end).
	overlapping := []leafSpan{{0, 2}, {1, 3}}
	if _, ok := leafSpanWindow(overlapping, 0, 2); ok {
		t.Error("overlapping window accepted")
	}
}

// A demoted LEFT->ANTI link sits INSIDE the FROM chain, so a real leaf
// (date_dim/t3) can follow its synthetic RHS leaf in walk order — the
// mid-chain shape c2's tail-slot construction contract cannot express
// (`scans[nprefix:]` must BE the synthetic set). The seam declines it and
// the chain stays on the marker-join fallback; Q78 (TPC-DS) pinned this
// when a spurious offset-check pass let construction proceed and a join
// clause reached createPlan on a real-only layout. Unnest-produced
// Semi/Anti links are always chain-top, so their synthetic leaves are
// always the tail and this declines nothing the splice emits.
func TestSeamDeclinesRealLeafAfterSyntheticLeaf(t *testing.T) {
	cat := analyzedThreeTablesCatalog(t)
	sql := "SELECT x FROM t1 LEFT JOIN t2 ON t2.z = t1.x " +
		"JOIN t3 ON t3.a = t1.x WHERE t2.z IS NULL"
	node, err := Plan(parseOne(t, sql), cat)
	if err != nil {
		t.Fatal(err)
	}
	// The fallback keeps the anti join nested under the trailing inner
	// join — no searched splice of the synthetic leaf.
	j := findFirstJoinByType(node, JoinTypeAnti)
	if j == nil {
		t.Fatalf("no anti join (the LEFT+IS NULL demote is missing): %s", planString(node))
	}
	inner := findFirstJoinByType(node, JoinTypeInner)
	if inner == nil {
		t.Fatalf("no inner join over the anti: %s", planString(node))
	}
}

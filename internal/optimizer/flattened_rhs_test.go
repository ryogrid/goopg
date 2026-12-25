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

// An outer join under IS NULL inside the FROM chain is an anti join of the search,
// which returns the columns of its nullable side.
func TestAntiJoinOfOuterJoinInsideChain(t *testing.T) {
	cat := analyzedThreeTablesCatalog(t)
	for _, sql := range []string{
		"SELECT x, t2.y FROM t1 LEFT JOIN t2 ON t2.z = t1.x JOIN t3 ON t3.a = t1.x WHERE t2.z IS NULL",
		"SELECT x, t2.y FROM t2 RIGHT JOIN t1 ON t2.z = t1.x JOIN t3 ON t3.a = t1.x WHERE t2.z IS NULL",
		"SELECT x, t2.y FROM t2 FULL JOIN t1 ON t2.z = t1.x JOIN t3 ON t3.a = t1.x WHERE t2.z IS NULL",
		"SELECT x, t2.y FROM t1 LEFT JOIN (t2 JOIN t3 ON t3.a = t2.y) ON t2.z = t1.x WHERE t2.z IS NULL",
	} {
		node, err := Plan(parseOne(t, sql), cat)
		if err != nil {
			t.Fatal(err)
		}
		j := findNoMatchJoin(node)
		if j == nil || !treeHasSearched(node) {
			t.Fatalf("%s: no anti join of the search: %s", sql, planString(node))
		}
		if got, want := len(j.Output()), len(j.Left.Output())+len(j.Right.Output()); got != want {
			t.Errorf("%s: the anti join returns %d columns, want %d", sql, got, want)
		}
	}
	// Another column than that of the join condition says nothing about a match.
	node, err := Plan(parseOne(t, "SELECT x FROM t1 LEFT JOIN t2 ON t2.z = t1.x WHERE t2.y IS NULL"), cat)
	if err != nil {
		t.Fatal(err)
	}
	if findNoMatchJoin(node) != nil {
		t.Errorf("an anti join: %s", planString(node))
	}
}

func findNoMatchJoin(n Node) *Join {
	if j, ok := n.(*Join); ok && j.NoMatch {
		return j
	}
	for _, c := range PlanChildren(n) {
		if j := findNoMatchJoin(c); j != nil {
			return j
		}
	}
	return nil
}

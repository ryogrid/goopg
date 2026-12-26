package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// openedOp counts how often it was opened.
type openedOp struct {
	rowsOp
	opened int
}

func (o *openedOp) Open(ctx *Context) error {
	o.opened++
	return o.rowsOp.Open(ctx)
}

// TestSetOpGroups: the hash table of INTERSECT and EXCEPT has a group for each
// distinct row of the left input only, where 1 and 1.00, a char(n) with and without its
// padding, and two nulls are the same (M0122-0012 slice 81). The right input is not
// opened if the left one is empty.
func TestSetOpGroups(t *testing.T) {
	left := []Row{
		{NewIntDatum(1), NewStringDatum("a  ")},
		{Datum{Kind: KindNumeric, Int: 100, Scale: 2}, NewStringDatum("a")},
		{NewIntDatum(2), NullDatum},
		{NewIntDatum(2), NullDatum},
		{NullDatum, NewStringDatum("b")},
		{NewIntDatum(1), NewStringDatum("a")},
	}
	right := []Row{{NewIntDatum(1), NewStringDatum("a ")}, {NewIntDatum(2), NullDatum}, {NewIntDatum(3), NewStringDatum("c")}}
	in := optimizer.SeqScanWithSchemaForTest(deformTable(2), optimizer.Schema{
		{Name: "n", Type: catalog.Type{Name: "numeric"}}, {Name: "c", Type: catalog.Type{Name: "bpchar"}}})
	r := &openedOp{rowsOp: rowsOp{rows: right}}
	op := newSetOp(&optimizer.SetOp{Left: in, Right: in, Op: parser.SetOpExcept, All: true}, &rowsOp{rows: left}, r)
	if err := op.Open(&Context{}); err != nil {
		t.Fatal(err)
	}
	want := [][2]int{{3, 1}, {2, 1}, {1, 0}}
	if len(op.groups) != len(want) {
		t.Fatalf("%d groups, want %d", len(op.groups), len(want))
	}
	for i, g := range op.groups {
		if g.left != want[i][0] || g.right != want[i][1] {
			t.Errorf("group %d: %d and %d rows, want %v", i, g.left, g.right, want[i])
		}
	}
	n := 0
	for ; ; n++ {
		if _, err := op.Next(); err == EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if n != 4 {
		t.Errorf("EXCEPT ALL returned %d rows, want 4", n)
	}
	r.opened = 0
	op = newSetOp(op.plan, &rowsOp{}, r)
	if err := op.Open(&Context{}); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Next(); err != EOF || r.opened != 0 {
		t.Errorf("empty left input: %v, right opened %d times", err, r.opened)
	}
}

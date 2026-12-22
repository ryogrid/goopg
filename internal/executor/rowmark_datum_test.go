package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// A row mark goes through a plan for every row of the table, also of one that is
// not locked, so it must not cost an allocation. The ctid column of a query is
// text.
func TestScanCtidDatum(t *testing.T) {
	mark := optimizer.SchemaColumn{Name: "ctid1", Type: catalog.Type{Name: "tid"}, Resjunk: true}
	column := optimizer.SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}}
	for _, tid := range []storage.ItemPointer{{Block: 0, Offset: 1}, {Block: 43, Offset: 17}, {Block: 0xFFFFFFFE, Offset: 0xFFFF}} {
		for _, c := range []*optimizer.SchemaColumn{&mark, &column} {
			if got, ok := parseRowCTID(scanCtidDatum(c, tid)); !ok || got != tid {
				t.Errorf("%s: %v came back as %v, %v", c.Name, tid, got, ok)
			}
		}
	}
	tid := storage.ItemPointer{Block: 43, Offset: 17}
	if d := scanCtidDatum(&column, tid); d.Kind != KindString || d.StringValue() != "(43,17)" {
		t.Errorf("the ctid column is %v", d)
	}
	var d Datum
	if n := testing.AllocsPerRun(100, func() { d = scanCtidDatum(&mark, tid) }); n != 0 || d.IsNull() {
		t.Errorf("a row mark takes %v allocations", n)
	}
	if _, ok := parseRowCTID(NullDatum); ok {
		t.Error("NULL is taken for a ctid")
	}
}

// The room for row marks must not show in the row, nor be shared by two rows.
func TestCloneRowOwnedPrefixRoom(t *testing.T) {
	src := Row{NewIntDatum(1), NewIntDatum(2)}
	a, b := cloneRowOwnedPrefixRoom(src, 2, 1), cloneRowOwnedPrefixRoom(src, 1, 1)
	if len(a) != 2 || cap(a) != 3 || len(b) != 2 || !b[1].IsNull() {
		t.Fatalf("rows are %v (room for %d) and %v", a, cap(a), b)
	}
	a, b = append(a, NewIntDatum(3)), append(b, NewIntDatum(4))
	if a[2].Int != 3 || b[2].Int != 4 || src[1].Int != 2 {
		t.Errorf("rows are %v, %v, source %v", a, b, src)
	}
}

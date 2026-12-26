package nodes

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestTriggerQualRoundTrip: OLD is range table entry 1 and NEW is 2, as
// PostgreSQL stores tgqual; a condition kept as text comes back with its text.
func TestTriggerQualRoundTrip(t *testing.T) {
	rel := RelationInfo{Relid: 16384, Relname: "t", Relkind: 'r', Columns: []ColumnInfo{
		{Name: "a", TypeOID: 23, Attno: 1, Typmod: -1}, {Name: "b", TypeOID: 23, Attno: 2, Typmod: -1}}}
	e, err := parser.ParseExpr("old.b < new.a")
	if err != nil {
		t.Fatal(err)
	}
	tree, ok := EncodeTriggerQual(e, &rel)
	if !ok {
		t.Fatal("no node tree for old.b < new.a")
	}
	// The names of today, not those of when it was stored.
	back, src, err := DecodeTriggerQual(tree, []string{"x", "y"})
	if err != nil || src != "" {
		t.Fatalf("%v, text %q", err, src)
	}
	b, ok := back.(*parser.BinaryOp)
	if !ok {
		t.Fatalf("got %T", back)
	}
	l, r := b.Left.(*parser.ColumnRef), b.Right.(*parser.ColumnRef)
	if l.Table != "old" || l.Column != "y" || r.Table != "new" || r.Column != "x" {
		t.Errorf("got %s.%s < %s.%s, want old.y < new.x", l.Table, l.Column, r.Table, r.Column)
	}

	const text = "old.* IS DISTINCT FROM new.*"
	if back, src, err = DecodeTriggerQual(EncodeTriggerQualText(text), nil); err != nil || src != text {
		t.Errorf("text form: %v, %q", err, src)
	}
	if _, ok := back.(*parser.IsDistinctFromExpr); !ok {
		t.Errorf("text form: got %T", back)
	}
}

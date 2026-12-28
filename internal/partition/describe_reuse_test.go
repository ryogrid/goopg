package partition

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// A new partition makes only its own bound be read, not those of all others
// again, and a list of the partitions to read marks none of them as changed.
func TestDescribeReadsNewBoundOnly(t *testing.T) {
	key, bound := ResolveKey, ReadBound
	defer func() { ResolveKey, ReadBound = key, bound }()
	ResolveKey = func(_ *catalog.InMemory, _ *catalog.Table, _ bool) (*Key, error) { 
		c := intCol()
		c.Type = catalog.Type{Name: "int4"}
		return &Key{Strategy: List, Cols: []KeyCol{c}}, nil
	}
	reads := 0
	ReadBound = func(_ Env, _ *catalog.InMemory, _ *catalog.Table, _ *Key, b *catalog.PartitionBound) (*Bound, error) {
		reads++
		var v int64
		if _, err := fmt.Sscanf(b.Stored, "{%d}", &v); err != nil {
			return nil, err
		}
		return list(n(v)), nil
	}
	cat := catalog.NewInMemory()
	table := func(name string) *catalog.Table {
		tbl, err := cat.CreateTable(parser.ObjectName{Name: name}, []catalog.Column{{Name: "k", Type: catalog.Type{Name: "int4"}}})
		if err != nil {
			t.Fatal(err)
		}
		return tbl
	}
	p := table("p")
	p.PartitionMethod, p.PartitionKey = "LIST", []string{"k"}
	for i := range 20 {
		c := table(fmt.Sprint("p", i))
		c.PartitionBounds = []catalog.PartitionBound{{Stored: fmt.Sprintf("{%d}", i)}}
		cat.RegisterPartitionChild(p.OID, c.OID)
		d, err := Describe(nil, cat, p)
		if err != nil || len(d.Parts) != i+1 || d.Bounds == nil {
			t.Fatalf("partition %d: %v %+v", i, err, d)
		}
	}
	if reads != 20 {
		t.Errorf("%d bounds read for 20 partitions", reads)
	}
	// The key has the base type of a domain, a new name of the column's type counts.
	for i := range 3 {
		p.Columns[0].Type.Name = "dom"
		table(fmt.Sprint("other", i))
		if _, err := Describe(nil, cat, p); err != nil || reads != 40 {
			t.Errorf("%d bounds read, want 40 (%v)", reads, err)
		}
	}
}

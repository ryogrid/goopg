package catalog

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// The key kept for an OID must not outlive the table or its name.
func TestLookupTableByOIDAfterChanges(t *testing.T) {
	c := NewInMemory()
	find := func(oid uint32) string {
		t.Helper()
		tbl, ok := c.LookupTableByOID(oid)
		if !ok {
			return "none"
		}
		if tbl.OID != oid {
			t.Fatalf("asked for %d, got %d", oid, tbl.OID)
		}
		return tbl.Name
	}
	create := func(name string) uint32 {
		t.Helper()
		tbl, err := c.CreateTable(parser.ObjectName{Schema: "public", Name: name}, []Column{{Name: "a", Type: Type{Name: "int4"}}})
		if err != nil {
			t.Fatal(err)
		}
		return tbl.OID
	}
	a, b := create("a"), create("b")
	for range 2 {
		if got := find(a) + find(b) + find(9999999); got != "abnone" {
			t.Fatal(got)
		}
	}
	n := c.ns(DefaultDBOid)
	if _, ok := n.keyOfOID.Load(a); !ok {
		t.Error("the key is not kept")
	}
	// b goes and its name comes back with another table; a gets another name.
	for key, tbl := range n.tables {
		if tbl.OID == b {
			delete(n.tables, key)
		}
	}
	b2 := create("b")
	for key, tbl := range n.tables {
		if tbl.OID == a {
			delete(n.tables, key)
			tbl.Name = "c"
			n.tables["public.c"] = tbl
			break
		}
	}
	if got := fmt.Sprintf("%s %s %s", find(a), find(b), find(b2)); got != "c none b" {
		t.Error(got)
	}
}

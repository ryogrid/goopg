package catalog

import "testing"

// TestSetRelFileNodeDuringRecovery pins M0149-0029g: a running standby's
// catalog refresh applies a replayed pg_class relfilenode to a table it
// already holds (the primary's VACUUM FULL / CLUSTER swapped the files), so
// storage routes to the new file; the TOAST identity follows, and a
// relfilenode equal to the OID clears the override. An unknown OID is
// reported, not created.
func TestSetRelFileNodeDuringRecovery(t *testing.T) {
	c := NewInMemory()
	tbl := &Table{Name: "large", Schema: "public", OID: 16385, Columns: []Column{{Name: "id", Type: Type{Name: "int4"}}}}
	if err := c.TryRegisterUserTable(tbl); err != nil {
		t.Fatal(err)
	}
	got := c.SetRelFileNodeDuringRecovery(16385, 16394, 16390, 16396)
	if got != tbl {
		t.Fatalf("setter returned %p, want the registered table %p", got, tbl)
	}
	if rel := c.RelFileNode(tbl); rel.RelOid != 16394 {
		t.Fatalf("RelFileNode after VACUUM FULL = %d, want 16394", rel.RelOid)
	}
	if tbl.PGToastRelOID != 16390 || tbl.PGToastRelFileNode != 16396 {
		t.Fatalf("TOAST identity = %d/%d, want 16390/16396", tbl.PGToastRelOID, tbl.PGToastRelFileNode)
	}
	c.SetRelFileNodeDuringRecovery(16385, 16385, 0, 0)
	if rel := c.RelFileNode(tbl); rel.RelOid != 16385 || tbl.RelFileNodeOID != 0 {
		t.Fatalf("relfilenode == oid: RelFileNode %d, override %d; want 16385, 0", rel.RelOid, tbl.RelFileNodeOID)
	}
	if c.SetRelFileNodeDuringRecovery(99999, 100000, 0, 0) != nil {
		t.Fatal("unknown OID must not be reported as known")
	}
}

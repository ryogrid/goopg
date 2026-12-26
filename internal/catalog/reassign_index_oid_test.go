package catalog

import "testing"

// TestReassignIndexOIDMovesOIDKeyedStores pins M0095-0004n2d2: REINDEX
// CONCURRENTLY leaves the rebuilt copy, a new index with a new OID, under the
// old name (index_concurrently_swap). The comments on the index and on the
// constraint it backs (goopg gives that constraint the index's OID) and the
// index-partition link must follow the new OID, and the undo must put every
// one of them back.
func TestReassignIndexOIDMovesOIDKeyedStores(t *testing.T) {
	c := NewInMemory()
	const oldOID, newOID, childOID = uint32(16400), uint32(16500), uint32(16300)
	idx := &Index{Schema: "public", Name: "t_x", OID: oldOID, Method: "btree"}
	c.SetComment(RelationRelationId, oldOID, 0, "index comment")
	c.SetComment(2606, oldOID, 0, "constraint comment")
	c.SetComment(1255, oldOID, 0, "unrelated class keeps its key")
	child := &Index{Schema: "public", Name: "p1_x", OID: childOID, PartitionParentOID: oldOID}
	c.ns(DefaultDBOid).indexes["public.p1_x"] = child

	undo := c.ReassignIndexOID(idx, newOID)
	if idx.OID != newOID {
		t.Fatalf("idx.OID = %d, want %d", idx.OID, newOID)
	}
	if v, _ := c.GetComment(RelationRelationId, newOID, 0); v != "index comment" {
		t.Fatalf("index comment not moved: %q", v)
	}
	if v, _ := c.GetComment(2606, newOID, 0); v != "constraint comment" {
		t.Fatalf("constraint comment not moved: %q", v)
	}
	if _, ok := c.GetComment(RelationRelationId, oldOID, 0); ok {
		t.Fatalf("index comment still under the old OID")
	}
	if v, _ := c.GetComment(1255, oldOID, 0); v != "unrelated class keeps its key" {
		t.Fatalf("a comment of another catalog moved with the index")
	}
	if child.PartitionParentOID != newOID {
		t.Fatalf("partition link = %d, want %d", child.PartitionParentOID, newOID)
	}

	undo()
	if idx.OID != oldOID {
		t.Fatalf("undo: idx.OID = %d, want %d", idx.OID, oldOID)
	}
	if v, _ := c.GetComment(RelationRelationId, oldOID, 0); v != "index comment" {
		t.Fatalf("undo: index comment not restored")
	}
	if child.PartitionParentOID != oldOID {
		t.Fatalf("undo: partition link = %d", child.PartitionParentOID)
	}
}

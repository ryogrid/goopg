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
	const oldOID, newOID, parentOID = uint32(16400), uint32(16500), uint32(16300)
	idx := &Index{Schema: "public", Name: "t_x", OID: oldOID, Method: "btree"}
	c.SetComment(RelationRelationId, oldOID, 0, "index comment")
	c.SetComment(2606, oldOID, 0, "constraint comment")
	c.SetComment(1255, oldOID, 0, "unrelated class keeps its key")
	c.RegisterIndexPartitionChild(parentOID, oldOID)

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
	if kids := c.indexPartitionChildren[parentOID]; len(kids) != 1 || kids[0] != newOID {
		t.Fatalf("partition link = %v, want [%d]", kids, newOID)
	}

	undo()
	if idx.OID != oldOID {
		t.Fatalf("undo: idx.OID = %d, want %d", idx.OID, oldOID)
	}
	if v, _ := c.GetComment(RelationRelationId, oldOID, 0); v != "index comment" {
		t.Fatalf("undo: index comment not restored")
	}
	if kids := c.indexPartitionChildren[parentOID]; len(kids) != 1 || kids[0] != oldOID {
		t.Fatalf("undo: partition link = %v", kids)
	}
}

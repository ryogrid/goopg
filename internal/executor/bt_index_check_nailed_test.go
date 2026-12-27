package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// TestNailedIndexKeyShapeOrdersOidKeys pins AI-20261221-001705-001: the
// nailed catalog index stubs (pg_class_oid_index, pg_index_indrelid_index,
// ...) are registered without key columns, so bt_index_check compared their
// pages bytewise — a little-endian oid 256 then sorts below oid 1, and a
// healthy pg_class_oid_index reported "high key invariant violated" from
// pg_amcheck (002_nonesuch). Reshaped to the key columns PG declares, the
// keys order as oids, and a page in the wrong order is still caught.
func TestNailedIndexKeyShapeOrdersOidKeys(t *testing.T) {
	stub := &catalog.Index{Schema: "pg_catalog", Name: "pg_index_indrelid_index", Method: "btree", OID: 2678}
	shaped, shared := nailedIndexKeyShape(stub)
	if shared || shaped == stub || len(shaped.Columns) != 1 || shaped.Table == nil {
		t.Fatalf("2678 not reshaped: shared=%v cols=%v", shared, shaped.Columns)
	}
	if stub.Table != nil || len(stub.Columns) != 0 {
		t.Fatalf("the stub itself must stay table-less (REINDEX no-op guard)")
	}
	ctx := &Context{}
	desc := ctx.pgIndexKeyDesc(shaped)
	if desc == nil {
		t.Fatal("reshaped stub has no tuple key descriptor")
	}
	cols := pgIndexKeyColumns(nil, shaped)
	key := func(oid int64, off uint16) []byte {
		k, _, err := pgIndexTupleKey(&Context{}, desc, cols, []Datum{NewIntDatum(oid)}, storage.ItemPointer{Block: 1, Offset: off})
		if err != nil {
			t.Fatalf("key %d: %v", oid, err)
		}
		return k
	}
	// One heap TID for both, so the bytewise compare reaches the key bytes.
	lo, hi := key(1, 1), key(256, 1)
	if nbtree.IndexFormatFor(desc).Compare(lo, hi) >= 0 {
		t.Fatalf("oid 1 must sort below oid 256 under the reshaped key format")
	}
	if nbtree.IndexFormatFor(nil).Compare(lo, hi) <= 0 {
		t.Fatalf("precondition: the blob (bytewise) format misorders little-endian oids — the bug being fixed")
	}

	if _, shared := nailedIndexKeyShape(&catalog.Index{Method: "btree", OID: 2672}); !shared {
		t.Fatalf("pg_database_oid_index must read its file from global/")
	}
	if got, _ := nailedIndexKeyShape(&catalog.Index{Method: "btree", OID: 2663}); len(got.Columns) != 0 {
		t.Fatalf("pg_class_relname_nsp_index is deliberately left unshaped")
	}
}

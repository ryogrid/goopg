package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestCatalogRelFlagOnPruneAndVisible pins M0149-0039a: at wal_level logical a
// catalog relation's prune and visible records carry XLHP_IS_CATALOG_REL /
// VISIBILITYMAP_XLOG_CATALOG_REL (RelationIsAccessibleInLogicalDecoding), so
// a standby's snapshot conflict on it invalidates logical slots; a user
// relation, or any relation below wal_level logical, carries neither.
func TestCatalogRelFlagOnPruneAndVisible(t *testing.T) {
	t.Cleanup(func() { SetWALLevelLogical(false) })
	pgClass := storage.RelFileNode{DBOid: 5, RelOid: 1259}
	user := storage.RelFileNode{DBOid: 5, RelOid: 16390}
	pruneIsCatalog := func(rel storage.RelFileNode) bool {
		t.Helper()
		framed, err := EncodeHeapPruneOptPG(rel, 0, nil, nil, []uint16{3}, 700)
		if err != nil {
			t.Fatalf("EncodeHeapPruneOptPG: %v", err)
		}
		_, _, isCat, ok := SnapshotConflictOf(decodeFramedForTest(t, framed))
		if !ok {
			t.Fatalf("prune record has no conflict horizon")
		}
		return isCat
	}
	visibleIsCatalog := func(rel storage.RelFileNode) bool {
		t.Helper()
		framed, err := EncodeHeapVisiblePG(rel, 0, 700, 0x03)
		if err != nil {
			t.Fatalf("EncodeHeapVisiblePG: %v", err)
		}
		_, _, isCat, _ := SnapshotConflictOf(decodeFramedForTest(t, framed))
		return isCat
	}
	SetWALLevelLogical(false)
	if pruneIsCatalog(pgClass) || visibleIsCatalog(pgClass) {
		t.Errorf("wal_level replica: pg_class records carry isCatalogRel")
	}
	SetWALLevelLogical(true)
	if !pruneIsCatalog(pgClass) || !visibleIsCatalog(pgClass) {
		t.Errorf("wal_level logical: pg_class records lack isCatalogRel")
	}
	if pruneIsCatalog(user) || visibleIsCatalog(user) {
		t.Errorf("wal_level logical: a user relation's records carry isCatalogRel")
	}
	// A user table with user_catalog_table counts as a catalog
	// (RelationIsUsedAsCatalogTable). M0149-0039.
	t.Cleanup(func() { userCatalogRel.Store(nil) })
	SetUserCatalogRelFunc(func(rel storage.RelFileNode) bool { return rel.RelOid == user.RelOid })
	if !pruneIsCatalog(user) || !visibleIsCatalog(user) {
		t.Errorf("wal_level logical: a user_catalog_table relation's records lack isCatalogRel")
	}
	SetWALLevelLogical(false)
	if pruneIsCatalog(user) {
		t.Errorf("wal_level replica: a user_catalog_table relation's prune carries isCatalogRel")
	}
}

// decodeFramedForTest decodes an encoder's framed record as replay sees it.
func decodeFramedForTest(t *testing.T, framed []byte) Record {
	t.Helper()
	record, _, err := encodeRecordXLog(framed, 0)
	if err != nil {
		t.Fatalf("encodeRecordXLog: %v", err)
	}
	dec, err := decodeRecordXLogDetailed(record)
	if err != nil {
		t.Fatalf("decodeRecordXLogDetailed: %v", err)
	}
	return Record{XLog: dec.XLog, Payload: dec.Payload}
}

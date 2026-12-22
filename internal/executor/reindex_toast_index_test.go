package executor

import (
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestReindexGivesToastIndexNewRelfilenode pins reindex_relation's
// REINDEX_REL_PROCESS_TOAST: REINDEX TABLE (and DATABASE, through the same
// rebuildTableIndexes) rebuilds the TOAST table's index too, so its
// pg_class.relfilenode changes while its OID stays; REINDEX INDEX / TABLE of
// the pg_toast object itself does the same. Upstream scripts/t/090_reindexdb.pl
// test 12 expects "test1|pg_toast.pg_toast_<oid>_index|OID is unchanged|
// relfilenode has changed". M0095-0004n2c. Under CONCURRENTLY the OID
// changes too (test 30). M0095-0004n2d3.
func TestReindexGivesToastIndexNewRelfilenode(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE rti (a text)")
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "rti"})
	if !ok {
		t.Fatal("rti not found")
	}
	if !catalog.TableHasToastRelation(tbl) {
		t.Fatal("rti has no TOAST relation")
	}
	idxOID := tbl.ToastIndexOID()
	classFilenode := func() string {
		im := ctx.Catalog.(*catalog.InMemory)
		for _, r := range im.PGClassRowsForDBOid(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			if r[0] == strconv.Itoa(int(idxOID)) {
				return r[7]
			}
		}
		t.Fatalf("no pg_class row for TOAST index %d", idxOID)
		return ""
	}
	if got := classFilenode(); got != strconv.Itoa(int(idxOID)) {
		t.Fatalf("fresh TOAST index relfilenode = %s, want its OID %d", got, idxOID)
	}
	seen := map[string]bool{classFilenode(): true}
	for _, sql := range []string{
		"REINDEX TABLE rti",
		"REINDEX INDEX pg_toast.pg_toast_" + strconv.Itoa(int(tbl.OID)) + "_index",
		"REINDEX TABLE pg_toast.pg_toast_" + strconv.Itoa(int(tbl.OID)),
	} {
		runSQL(t, ctx, sql)
		got := classFilenode()
		if seen[got] {
			t.Fatalf("%s: TOAST index relfilenode %s did not change", sql, got)
		}
		seen[got] = true
		if tbl.ToastIndexOID() != idxOID {
			t.Fatalf("%s: TOAST index OID changed", sql)
		}
	}
	// CONCURRENTLY replaces the index with a new one: a new OID that is also
	// its relfilenode, under the same name (index_concurrently_create_copy /
	// index_concurrently_swap; 090_reindexdb test 30 "OID has changed|
	// relfilenode has changed"). M0095-0004n2d3.
	im := ctx.Catalog.(*catalog.InMemory)
	name := "pg_toast_" + strconv.Itoa(int(tbl.OID)) + "_index"
	for _, sql := range []string{
		"REINDEX TABLE CONCURRENTLY pg_toast.pg_toast_" + strconv.Itoa(int(tbl.OID)),
		"REINDEX TABLE CONCURRENTLY rti",
	} {
		oldOID := tbl.ToastIndexOID()
		runSQL(t, ctx, sql)
		newOID := tbl.ToastIndexOID()
		if newOID == oldOID {
			t.Fatalf("%s: TOAST index OID unchanged (%d)", sql, oldOID)
		}
		idxOID = newOID
		if got := classFilenode(); got != strconv.Itoa(int(newOID)) {
			t.Fatalf("%s: TOAST index relfilenode %s, want its new OID %d", sql, got, newOID)
		}
		if oid, isIdx, ok := im.LookupToastRel("pg_toast", name); !ok || !isIdx || oid != newOID {
			t.Fatalf("%s: %s resolves to %d (ok=%v), want %d", sql, name, oid, ok, newOID)
		}
		if n, ok := im.ToastRelName(newOID); !ok || n != "pg_toast."+name {
			t.Fatalf("%s: regclassout of %d = %q", sql, newOID, n)
		}
		if _, ok := im.ToastRelName(oldOID); ok {
			t.Fatalf("%s: the replaced OID %d still names the index", sql, oldOID)
		}
	}
}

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
// relfilenode has changed". M0095-0004n2c.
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
	// CONCURRENTLY is M0095-0004n2d: it must not take the plain path.
	before := classFilenode()
	runSQL(t, ctx, "REINDEX TABLE CONCURRENTLY pg_toast.pg_toast_"+strconv.Itoa(int(tbl.OID)))
	if got := classFilenode(); got != before {
		t.Fatalf("REINDEX CONCURRENTLY of the TOAST table moved the relfilenode %s -> %s", before, got)
	}
}

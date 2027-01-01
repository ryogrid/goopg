package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestTempRelationPgClassNamespace: a temporary table's pg_class row, and its
// index's, carry the session's pg_temp_N as relnamespace, as
// heap_create_with_catalog / index_create write them (a reader of the heap —
// a PG standby — sees the temp namespace, not public); and a rewrite's
// remembered rowtype names live on the statement's Context, so a DROP leaves
// nothing behind in the process (M0150-0124).
func TestTempRelationPgClassNamespace(t *testing.T) {
	im := catalog.NewInMemory()
	ns := im.EnsureTempNamespace("s7")
	if ns == 0 {
		t.Fatal("no temp namespace")
	}
	tbl := &catalog.Table{Name: "tt", Schema: "public", OID: 20000, Temp: true, TempOwner: "s7",
		Columns: []catalog.Column{{Name: "a", Type: catalog.Type{Name: "int4"}}}}
	if got := buildUserPGClassRow(im, tbl)[2].Int; uint32(got) != ns {
		t.Errorf("temp table relnamespace %d, want pg_temp %d", got, ns)
	}
	idx := &catalog.Index{Name: "tt_pkey", Schema: "public", OID: 20001, Table: tbl, Columns: []string{"a"}}
	if got := buildUserPGClassRowForIndex(im, idx)[2].Int; uint32(got) != ns {
		t.Errorf("temp index relnamespace %d, want pg_temp %d", got, ns)
	}
	plain := &catalog.Table{Name: "p", Schema: "public", OID: 20002,
		Columns: []catalog.Column{{Name: "a", Type: catalog.Type{Name: "int4"}}}}
	if got := buildUserPGClassRow(im, plain)[2].Int; uint32(got) != catalog.PublicNamespaceOID {
		t.Errorf("plain table relnamespace %d, want public %d", got, catalog.PublicNamespaceOID)
	}

	ctx := &Context{Catalog: im}
	rememberDeletedRowtypeNames(ctx, 5, 20000, deletedRowtypeNames{rowName: "tt", arrayName: "_tt"})
	if _, ok := ctx.deletedRowtypes[rowtypeNamesKey{5, 20000}]; !ok {
		t.Error("the names were not kept on the statement's Context")
	}
}

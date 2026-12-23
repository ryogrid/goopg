package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestAdoptColumnSequences: a directory of an earlier version has only the
// relation of a serial column's sequence outside public.
func TestAdoptColumnSequences(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	for _, ddl := range []string{"CREATE SCHEMA adopt", "CREATE TABLE adopt.t (id serial, x int)"} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	runSQL(t, ctx, "INSERT INTO adopt.t VALUES (41, 1), (7, 1)")
	tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Schema: "adopt", Name: "t"})
	tbl.Columns[0].Type.Name, tbl.Columns[0].LoadedHasDef = "int4", true
	DropSequence("adopt.t_id_seq")
	im, _ := underlyingInMemory(ctx.Catalog)
	if got := AdoptColumnSequences(im, catalog.DefaultDBOid); len(got) != 1 || got[0] != "adopt.t_id_seq" {
		t.Fatalf("adopted %v", got)
	}
	runSQL(t, ctx, "INSERT INTO adopt.t (x) VALUES (2)")
	if got := runSQL(t, ctx, "SELECT id FROM adopt.t WHERE x = 2")[0][0].Int; got != 42 {
		t.Errorf("id = %d, want 42", got)
	}
}

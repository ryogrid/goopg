package executor

import (
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestRegclassInputResolvesToastNames pins regclassin for the TOAST relation
// and its index (M0095-0004n1): regclassout renders the synthetic OIDs as
// pg_toast.pg_toast_<parent>[_index], and scripts/t/090_reindexdb.pl feeds
// that text back through ::regclass ('pg_toast.pg_toast_N'::regclass), which
// must resolve to the same OIDs instead of failing 42P01.
func TestRegclassInputResolvesToastNames(t *testing.T) {
	ctx := regCastTextCat(t)
	if err := runDDL(t, ctx, `CREATE TABLE wide_toast (id int, data text)`); err != nil {
		t.Fatalf("CREATE TABLE wide_toast: %v", err)
	}
	wt, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "wide_toast"},
		catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok {
		t.Fatal("wide_toast not found")
	}
	parent := strconv.Itoa(int(wt.OID))
	for name, want := range map[string]int64{
		"pg_toast.pg_toast_" + parent:            int64(wt.OID) + 100_000_000,
		"pg_toast.pg_toast_" + parent + "_index": int64(wt.OID) + 200_000_000,
	} {
		got, err := regIdentifierInput(NewStringDatum(name), "regclass", ctx, 0)
		if err != nil {
			t.Errorf("%s::regclass: %v", name, err)
			continue
		}
		if got.Int != want {
			t.Errorf("%s::regclass = %d, want %d", name, got.Int, want)
		}
	}
	// A pg_toast name with no such parent still fails as regclassin does.
	if _, err := regIdentifierInput(NewStringDatum("pg_toast.pg_toast_4242424"), "regclass", ctx, 0); err == nil {
		t.Error("pg_toast.pg_toast_4242424::regclass resolved, want relation does not exist")
	}
}

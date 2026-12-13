package initdb

import (
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestUnloggedTableStaysUnloggedAcrossRestart pins M0149-0073a: an UNLOGGED
// table (plain or CREATE UNLOGGED TABLE ... AS) keeps relpersistence 'u'
// across a clean restart. The pg_class heap reload dropped the flag, so the
// table came back permanent — WAL-logged, and published by FOR ALL TABLES
// publications (100_bugs.pl's schema-rename section then failed CREATE
// SUBSCRIPTION on it). A permanent table stays permanent.
func TestUnloggedTableStaysUnloggedAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Init(Options{DataDir: dir, NoSync: true}); err != nil {
		t.Fatal(err)
	}
	rt1, err := Open(OpenOptions{DataDir: dir, PoolSlots: 64})
	if err != nil {
		t.Fatal(err)
	}
	runDDL(t, rt1, "CREATE TABLE keep (k int)")
	runDDL(t, rt1, "CREATE UNLOGGED TABLE tu (k int)")
	runDDL(t, rt1, "CREATE UNLOGGED TABLE tu_ctas AS SELECT 1 AS a")
	if err := rt1.SaveCatalog(); err != nil {
		rt1.Close()
		t.Fatal(err)
	}
	rt1.Close()

	rt2, err := Open(OpenOptions{DataDir: dir, PoolSlots: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Close()
	cat2 := rt2.Catalog.(*catalog.InMemory)
	for name, want := range map[string]bool{"keep": false, "tu": true, "tu_ctas": true} {
		tbl, ok := cat2.LookupTable(parser.ObjectName{Name: name})
		if !ok {
			t.Errorf("%s lost across the restart", name)
			continue
		}
		if tbl.Unlogged != want {
			t.Errorf("%s: Unlogged = %v after the restart, want %v", name, tbl.Unlogged, want)
		}
	}
}

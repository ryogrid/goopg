package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestCurrentAtUsesDefinitionAsOfChange: a change whose record ends before
// a DDL boundary is decoded with the definition the DDL replaced; a later
// change with the live one, and the switch re-sends the Relation message
// (M0149-0073c, 100_bugs schema rename).
func TestCurrentAtUsesDefinitionAsOfChange(t *testing.T) {
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t1"}, []catalog.Column{{Name: "c1", Type: catalog.Type{Name: "int4"}}})
	if err != nil {
		t.Fatal(err)
	}
	db := catalog.NamespaceDBOid(0)
	before := CaptureRelationDefs(c, db)
	if err := c.RenameTable(parser.ObjectName{Name: "t1"}, parser.ObjectName{Name: "t2"}); err != nil {
		t.Fatal(err)
	}
	RecordRelationDefChanges(c, db, before, 1000)

	// An unchanged statement records nothing.
	RecordRelationDefChanges(c, db, CaptureRelationDefs(c, db), 2000)

	snap := BuildCatalogSnapshot(c, nil)
	rel := c.RelFileNode(tbl)
	for _, step := range []struct {
		lsn         uint64
		name        string
		wantChanged bool
	}{
		{900, "t1", true},
		{1000, "t1", false},
		{1001, "t2", true},
		{3000, "t2", false},
	} {
		def, changed, ok := snap.CurrentAt(rel, step.lsn)
		if !ok || def.Name != step.name || changed != step.wantChanged {
			t.Errorf("lsn %d: name=%q changed=%v ok=%v, want %q changed=%v", step.lsn, def.Name, changed, ok, step.name, step.wantChanged)
		}
	}
}

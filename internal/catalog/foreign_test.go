package catalog

import (
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// foreignFixture has two servers of one wrapper, mappings on both, and a
// foreign table on the first.
func foreignFixture(t *testing.T) *InMemory {
	t.Helper()
	c := NewInMemory()
	c.AddForeignDataWrapper(ForeignDataWrapper{Name: "w"})
	c.AddForeignServer(ForeignServer{Name: "s1", FdwName: "w"})
	c.AddForeignServer(ForeignServer{Name: "s2", FdwName: "w"})
	c.AddUserMapping(UserMapping{UserOID: 0, SrvName: "s1", Options: []string{"user=pub"}})
	c.AddUserMapping(UserMapping{UserOID: 16400, SrvName: "s1", Options: []string{"user=me"}})
	c.AddUserMapping(UserMapping{UserOID: 16400, SrvName: "s2"})
	tbl, err := c.CreateTable(parser.ObjectName{Schema: "public", Name: "ft"}, []Column{{Name: "a", Type: Type{Name: "int4"}}})
	if err != nil {
		t.Fatal(err)
	}
	tbl.ForeignServerName = "s1"
	return c
}

func TestRenameForeignServerMovesReferences(t *testing.T) {
	c := foreignFixture(t)
	s1, _ := c.LookupForeignServer("s1")
	if c.RenameForeignServer(s1, "s2") != nil {
		t.Fatalf("renamed onto an existing server")
	}
	n := c.RenameForeignServer(s1, "S1")
	if n == nil || n.OID != s1.OID || s1.Name != "s1" {
		t.Fatalf("renamed %+v from %+v", n, s1)
	}
	if _, ok := c.LookupForeignServer("s1"); ok {
		t.Errorf("the old name still resolves")
	}
	for _, user := range []uint32{0, 16400} {
		if _, ok := c.LookupUserMapping(user, "S1"); !ok {
			t.Errorf("mapping of %d did not move", user)
		}
		if _, ok := c.LookupUserMapping(user, "s1"); ok {
			t.Errorf("mapping of %d is still under the old name", user)
		}
	}
	if fts := c.ListForeignTables("S1"); len(fts) != 1 {
		t.Errorf("foreign tables of the renamed server: %v", fts)
	}
}

func TestRenameForeignDataWrapperMovesServers(t *testing.T) {
	c := foreignFixture(t)
	w, _ := c.LookupForeignDataWrapper("w")
	if c.RenameForeignDataWrapper(w, "w2") == nil {
		t.Fatal("not renamed")
	}
	for _, s := range c.ListForeignServers() {
		if s.FdwName != "w2" {
			t.Errorf("server %s still names %s", s.Name, s.FdwName)
		}
	}
	if c.RenameForeignDataWrapper(w, "w3") != nil {
		t.Errorf("a stale entry was renamed")
	}
}

// TestForeignLookupsAreSnapshots: what a lookup returned does not change when
// the object does.
func TestForeignLookupsAreSnapshots(t *testing.T) {
	c := foreignFixture(t)
	before, _ := c.LookupUserMapping(16400, "s1")
	n := *before
	n.Options = []string{"user=other"}
	if c.UpdateUserMapping(n) == nil {
		t.Fatal("not updated")
	}
	if !reflect.DeepEqual(before.Options, []string{"user=me"}) {
		t.Errorf("the earlier lookup changed to %v", before.Options)
	}
	if now, _ := c.LookupUserMapping(16400, "s1"); now.Options[0] != "user=other" {
		t.Errorf("stored %v", now.Options)
	}
	c.DropUserMapping(16400, "s1")
	if c.UpdateUserMapping(n) != nil {
		t.Errorf("updated a dropped mapping")
	}
}

// TestForeignUndo: a rolled back rename restores the servers, the mappings and
// the foreign tables.
func TestForeignUndo(t *testing.T) {
	c := foreignFixture(t)
	var undo []func()
	view := c.WithUndo(func(f func()) { undo = append(undo, f) })
	s1, _ := view.LookupForeignServer("s1")
	view.RenameForeignServer(s1, "s9")
	w, _ := view.LookupForeignDataWrapper("w")
	view.RenameForeignDataWrapper(w, "w9")
	for i := len(undo) - 1; i >= 0; i-- {
		undo[i]()
	}
	if s, ok := c.LookupForeignServer("s1"); !ok || s.FdwName != "w" {
		t.Errorf("server after undo: %+v", s)
	}
	if _, ok := c.LookupUserMapping(16400, "s1"); !ok {
		t.Errorf("mapping not restored")
	}
	if len(c.ListForeignTables("s1")) != 1 || len(c.ListForeignTables("s9")) != 0 {
		t.Errorf("foreign table not restored")
	}
	if _, ok := c.LookupForeignDataWrapper("w9"); ok {
		t.Errorf("wrapper rename not undone")
	}
}

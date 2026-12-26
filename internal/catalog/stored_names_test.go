package catalog

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

func TestStoredNames(t *testing.T) {
	for _, oid := range []uint32{1, 16384, 4294967295} {
		if got, ok := StoredOID(StoredName(oid)); !ok || got != oid {
			t.Errorf("%d reads back as %d, %v", oid, got, ok)
		}
		if got, ok := StoredOID(StoredNameWithColumns(oid)); !ok || got != oid {
			t.Errorf("%d with columns reads back as %d, %v", oid, got, ok)
		}
	}
	for _, bad := range []string{"public", "\x01", "\x01x", "\x01-1", "\x010", "\x0116384:2", "\x014294967296"} {
		if _, ok := StoredOID(bad); ok {
			t.Errorf("%q is accepted", bad)
		}
	}
	if HasOwnColumns(StoredName(1)) || !HasOwnColumns(StoredNameWithColumns(1)) {
		t.Error("own columns")
	}
	if IsLaterColumn("c3") || !IsLaterColumn(LaterColumn(3, 0)) || LaterColumn(3, 0) == LaterColumn(3, 1) {
		t.Error("later columns")
	}

	im := NewInMemory()
	tbl, err := im.CreateTable(parser.ObjectName{Schema: "s", Name: "t"}, []Column{{Name: "a"}})
	if err != nil {
		t.Fatal(err)
	}
	name := parser.ObjectName{Schema: StoredName(tbl.OID), Name: "t"}
	if err := im.RenameTable(parser.ObjectName{Schema: "s", Name: "t"}, parser.ObjectName{Schema: "s", Name: "t2"}); err != nil {
		t.Fatal(err)
	}
	if got, ok := im.LookupTable(name); !ok || got != tbl {
		t.Errorf("found %p after a rename, want %p", got, tbl)
	}
	name.Schema = StoredName(tbl.OID + 1000)
	if got, ok := im.LookupTable(name); ok {
		t.Errorf("found %+v for the OID of nothing", got)
	}
}

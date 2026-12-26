package catalog

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// The lookups by OID and by name follow the undo of a rolled back statement.
func TestRoutineIndexesFollowUndo(t *testing.T) {
	rs := NewRoutines()
	old, err := rs.Create(&Routine{Name: "f2", Language: "sql", Body: "select 2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var undos []func()
	view := rs.withUndo(func(u func()) { undos = append(undos, u) })
	if err := view.Drop(parser.ObjectName{Name: "f2"}, nil); err != nil {
		t.Fatal(err)
	}
	fresh, err := view.Create(&Routine{Name: "F3", Language: "sql", Body: "select 9"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if rs.LookupByOID(old.OID) != nil || rs.HasName("f2") || rs.LookupByOID(fresh.OID) == nil || !rs.HasName("F3") {
		t.Fatal("the indexes do not follow DROP and CREATE")
	}
	for i := len(undos) - 1; i >= 0; i-- {
		undos[i]()
	}
	if rs.LookupByOID(old.OID) != old || !rs.HasName("f2") || rs.LookupByOID(fresh.OID) != nil || rs.HasName("F3") {
		t.Fatal("the indexes do not follow the undo")
	}
}

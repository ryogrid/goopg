package catalog

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// undoLog collects undo functions and runs them newest first.
type undoLog []func()

func (l *undoLog) record(f func()) { *l = append(*l, f) }

func (l *undoLog) run() {
	for i := len(*l) - 1; i >= 0; i-- {
		(*l)[i]()
	}
	*l = nil
}

// Every map and slice of the catalog is captured, or exempt with a reason.
func TestUndoJournalCoversEveryRegistry(t *testing.T) {
	raw, err := os.ReadFile("undo_journal.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	st := reflect.TypeFor[inMemoryState]()
	for i := range st.NumField() {
		f := st.Field(i)
		if k := f.Type.Kind(); k != reflect.Map && k != reflect.Slice {
			continue
		}
		captured := strings.Contains(src, "(&s."+f.Name+")")
		if _, exempt := undoJournalExempt[f.Name]; captured == exempt {
			t.Errorf("registry %s: captured=%v exempt=%v, want exactly one", f.Name, captured, exempt)
		}
	}
}

func TestUndoRestoresRegistries(t *testing.T) {
	c := NewInMemory()
	if _, err := c.RegisterEnum("e", []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateTable(parser.ObjectName{Name: "t"}, []Column{{Name: "x"}}); err != nil {
		t.Fatal(err)
	}
	tbl, _ := c.LookupTable(parser.ObjectName{Name: "t"})

	var log undoLog
	v := c.WithUndo(log.record)
	v.RegisterSchema("s")
	if err := v.RenameEnumValue("e", "a", "z"); err != nil {
		t.Fatal(err)
	}
	if err := v.RenameEnum("e", "e2"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.AddColumn(tbl, Column{Name: "y"}); err != nil {
		t.Fatal(err)
	}
	if err := v.RenameTable(parser.ObjectName{Name: "t"}, parser.ObjectName{Name: "t2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.CreateTable(parser.ObjectName{Name: "t"}, nil); err != nil {
		t.Fatal(err)
	}
	v.SetComment(1259, tbl.OID, 0, "hello")
	if c.SchemaOID("s") == 0 || len(tbl.Columns) != 2 {
		t.Fatal("the view's changes must be visible through the plain handle")
	}
	log.run()

	if c.SchemaOID("s") != 0 {
		t.Error("schema s survived")
	}
	if e, ok := c.LookupEnum("e"); !ok || e.Values[0].Label != "a" {
		t.Errorf("enum e = %+v, %v", e, ok)
	}
	got, ok := c.LookupTable(parser.ObjectName{Name: "t"})
	if !ok || got != tbl || got.Name != "t" || len(got.Columns) != 1 {
		t.Errorf("table t = %+v, %v", got, ok)
	}
	if _, ok := c.LookupTable(parser.ObjectName{Name: "t2"}); ok {
		t.Error("table t2 survived")
	}
}

// Undo touches only what the recording handle changed.
func TestUndoKeepsOtherSessionsChanges(t *testing.T) {
	c := NewInMemory()
	var log undoLog
	v := c.WithUndo(log.record)
	for i := range 3 {
		v.RegisterSchema(fmt.Sprintf("mine%d", i))
		c.RegisterSchema(fmt.Sprintf("other%d", i))
	}
	log.run()
	for i := range 3 {
		if c.SchemaOID(fmt.Sprintf("mine%d", i)) != 0 || c.SchemaOID(fmt.Sprintf("other%d", i)) == 0 {
			t.Errorf("round %d: own schema kept or other session's lost", i)
		}
	}
}

func TestTrackedUndoRestoresOnlyChangedFields(t *testing.T) {
	c := NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "t"}, []Column{{Name: "x"}}); err != nil {
		t.Fatal(err)
	}
	v := c.WithUndo(func(func()) {})
	v.TrackRelations()
	tbl, _ := v.LookupTable(parser.ObjectName{Name: "t"})
	tbl.Columns[0].NotNull = true
	tbl.RowSecurity = true
	undo := v.TrackedUndo()
	tbl.Owner = "later"
	undo()
	if tbl.Columns[0].NotNull || tbl.RowSecurity || tbl.Owner != "later" {
		t.Errorf("after undo: %+v", tbl)
	}
}

func BenchmarkJournaledMutator(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprint(n, "tables"), func(b *testing.B) {
			c := NewInMemory()
			for i := range n {
				if _, err := c.CreateTable(parser.ObjectName{Name: fmt.Sprint("t", i)}, []Column{{Name: "x"}}); err != nil {
					b.Fatal(err)
				}
			}
			v := c.WithUndo(func(func()) {})
			for b.Loop() {
				v.SetComment(1259, 1, 0, "x")
			}
		})
	}
}

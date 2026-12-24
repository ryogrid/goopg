package catalog

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// ddlTransaction is a session with an open transaction.
type ddlTransaction struct {
	session *InMemory
	undo    undoLog
	atEnd   []func()
}

func beginDDL(c *InMemory, owner string) *ddlTransaction {
	return &ddlTransaction{session: c.ForSession(owner)}
}

func (tx *ddlTransaction) statement() *InMemory {
	v := tx.session.WithUndo(tx.undo.record)
	v.Uncommitted(func(f func()) { tx.atEnd = append(tx.atEnd, f) })
	return v
}

func (tx *ddlTransaction) end(commit bool) {
	if !commit {
		tx.undo.run()
	}
	for _, f := range tx.atEnd {
		f()
	}
	tx.atEnd = nil
}

func name(s string) parser.ObjectName { return parser.ObjectName{Name: s} }

// describe lists what the handle sees of the tables t and n and the enum e. An
// index must belong to the table that the handle sees.
func describe(t *testing.T, c *InMemory) string {
	t.Helper()
	out := ""
	for _, n := range []string{"t", "n"} {
		tbl, ok := c.LookupTable(name(n))
		if !ok {
			continue
		}
		out += n + "("
		for _, col := range tbl.Columns {
			out += col.Name + " "
		}
		out += ")"
		for _, idx := range c.IndexesOnTable(tbl) {
			if byName, ok := c.LookupIndex(name(idx.Name)); !ok || byName != idx || idx.Table != tbl {
				t.Errorf("index %s of %s: not that of the table and name", idx.Name, n)
			}
			out += "+" + idx.Name
		}
		if byOID, ok := c.LookupTableByOID(tbl.OID); !ok || byOID != tbl {
			t.Errorf("table %s has another definition by its OID", n)
		}
	}
	if e, ok := c.LookupEnum("e"); ok {
		out += " e:" + e.Values[0].Label
	}
	return out
}

func TestUncommittedChangesAreHidden(t *testing.T) {
	setup := func(t *testing.T) *InMemory {
		c := NewInMemory()
		tbl, err := c.CreateTable(name("t"), []Column{{Name: "x"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.CreateIndex(name("i"), tbl, []string{"x"}, false, "btree", false); err != nil {
			t.Fatal(err)
		}
		if _, err := c.RegisterEnum("e", []string{"a"}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	change := func(t *testing.T, tx *ddlTransaction) {
		t.Helper()
		tbl, _ := tx.session.LookupTable(name("t"))
		if _, err := tx.statement().AddColumn(tbl, Column{Name: "y"}); err != nil {
			t.Fatal(err)
		}
		if err := tx.statement().DropIndex(name("i")); err != nil {
			t.Fatal(err)
		}
		v := tx.statement()
		n, err := v.CreateTable(name("n"), []Column{{Name: "z"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.CreateIndex(name("j"), n, []string{"z"}, false, "btree", false); err != nil {
			t.Fatal(err)
		}
		if err := tx.statement().RenameEnumValue("e", "a", "b"); err != nil {
			t.Fatal(err)
		}
	}
	const before, after = "t(x )+i e:a", "t(x y )n(z )+j e:b"

	for _, commit := range []bool{true, false} {
		t.Run(fmt.Sprint("commit=", commit), func(t *testing.T) {
			c := setup(t)
			var replans int
			c.SetPlansOutdated(func() { replans++ })
			tx, other := beginDDL(c, "s1"), c.ForSession("s2")
			change(t, tx)
			if got := describe(t, tx.session); got != after {
				t.Errorf("own session sees %q", got)
			}
			if got := describe(t, other); got != before {
				t.Errorf("another session sees %q", got)
			}
			if !tx.session.HasUncommitted() || other.HasUncommitted() {
				t.Error("HasUncommitted must be true for the session of the transaction only")
			}
			replans = 0
			tx.end(commit)
			want := before
			if commit {
				want = after
			}
			for _, h := range []*InMemory{c, tx.session, other} {
				if got := describe(t, h); got != want {
					t.Errorf("after the end a session sees %q, want %q", got, want)
				}
			}
			if replans == 0 {
				t.Error("plans of the old definitions stay")
			}
			if n := c.images.Load(); n != 0 || len(c.writers) != 0 || c.views != nil {
				t.Errorf("%d images, %d writers, %d views left", n, len(c.writers), len(c.views))
			}
		})
	}

	t.Run("prepared", func(t *testing.T) {
		c := setup(t)
		tx := beginDDL(c, "s1")
		change(t, tx)
		tx.session.KeepUncommitted()
		if got := describe(t, tx.session); got != before {
			t.Errorf("after PREPARE TRANSACTION the session sees %q", got)
		}
		tx.end(true)
		if got := describe(t, tx.session); got != after {
			t.Errorf("after COMMIT PREPARED the session sees %q", got)
		}
	})

	t.Run("two transactions", func(t *testing.T) {
		c := setup(t)
		tx, tx2 := beginDDL(c, "s1"), beginDDL(c, "s2")
		change(t, tx)
		if _, err := tx2.statement().RegisterEnum("f", []string{"q"}); err != nil {
			t.Fatal(err)
		}
		if got := describe(t, tx2.session); got != before {
			t.Errorf("the second transaction sees %q", got)
		}
		if _, ok := tx.session.LookupEnum("f"); ok {
			t.Error("the first transaction sees the type of the second")
		}
		v := tx2.statement()
		if err := v.RenameEnumValue("e", "b", "c"); err == nil && !v.ConflictingChange() {
			t.Error("a change of what the other transaction has changed is no conflict")
		}
		if v := tx2.statement(); v.ConflictingChange() {
			t.Error("a statement without a change conflicts")
		}
		tx.end(true)
		if _, ok := tx.session.LookupEnum("f"); ok {
			t.Error("the end of one transaction shows the change of the other")
		}
		tx2.end(false)
	})
}

// One look at the tables shows all of a transaction or nothing of it.
func TestUncommittedChangesConcurrentReaders(t *testing.T) {
	c := NewInMemory()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for r := range 4 {
		wg.Go(func() {
			h := c.ForSession(fmt.Sprint("r", r))
			for {
				select {
				case <-done:
					return
				default:
				}
				pairs := 0
				for _, tbl := range h.AllTables() {
					if strings.HasPrefix(tbl.Name, "pair") {
						pairs++
					}
				}
				if pairs%2 != 0 {
					t.Errorf("a reader sees %d tables: half of a transaction", pairs)
					return
				}
			}
		})
	}
	for i := range 100 {
		tx := beginDDL(c, "w")
		for j := range 2 {
			if _, err := tx.statement().CreateTable(name(fmt.Sprint("pair", i, "_", j)), []Column{{Name: "x"}}); err != nil {
				t.Fatal(err)
			}
		}
		tx.end(i%3 != 0)
	}
	close(done)
	wg.Wait()
}

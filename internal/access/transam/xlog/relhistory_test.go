package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestCurrentAtUsesDefinitionAsOfChange: a change whose record ends before
// a DDL boundary is decoded with the definition the DDL replaced; a later
// change with the live one, and the switch re-sends the Relation message
// (M0149-0073c, 100_bugs schema rename). The definitions come back from the WAL
// after a restart (P14-54).
func TestCurrentAtUsesDefinitionAsOfChange(t *testing.T) {
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t1"}, []catalog.Column{{Name: "c1", Type: catalog.Type{Name: "int4"}}})
	if err != nil {
		t.Fatal(err)
	}
	SetWALLevelLogical(true)
	defer SetWALLevelLogical(false)
	w, dir := newTestWriter(t)
	slots, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	insert := func() uint64 {
		t.Helper()
		framed, err := EncodeLogicalMessagePG(0, LogicalMessage{DBOid: 5, Prefix: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.Append(framed); err != nil {
			t.Fatal(err)
		}
		return w.WrittenLSN()
	}
	start := insert()
	if _, err := slots.CreateLogical("s", "pgoutput", 5, start); err != nil {
		t.Fatal(err)
	}
	pubs := catalog.NewPubSub()
	h := NewDecodingHistory(c, pubs, w, slots)
	h.Start(nil)
	ddl := func(do func() error) {
		t.Helper()
		end := h.BeginDDL(catalog.DefaultDBOid)
		if err := do(); err != nil {
			t.Fatal(err)
		}
		if err := end(); err != nil {
			t.Fatal(err)
		}
	}
	first := insert()
	ddl(func() error { return c.RenameTable(parser.ObjectName{Name: "t1"}, parser.ObjectName{Name: "t2"}) })
	ddl(func() error { return nil }) // stores nothing
	second := insert()
	if _, err := pubs.CreatePublication("p", nil, catalog.PublicationOptions{}); err != nil {
		t.Fatal(err)
	}
	third := insert()

	check := func(when string, h *DecodingHistory, pubs *catalog.PubSub) {
		snap := BuildCatalogSnapshot(c, nil)
		snap.UseHistory(h)
		rel := c.RelFileNode(tbl)
		for _, step := range []struct {
			lsn         uint64
			name        string
			wantChanged bool
			pubs        int
		}{
			{start, "t1", true, 0},
			{first, "t1", false, 0},
			{second, "t2", true, 0},
			{third, "t2", false, 1},
		} {
			def, changed, ok := snap.CurrentAt(rel, step.lsn)
			if !ok || def.Name != step.name || changed != step.wantChanged {
				t.Errorf("%s, lsn %d: name=%q changed=%v ok=%v, want %q changed=%v", when, step.lsn, def.Name, changed, ok, step.name, step.wantChanged)
			}
			if view, _, _ := pubs.PublicationsAt(step.lsn); len(view.Publications()) != step.pubs {
				t.Errorf("%s, lsn %d: publications %v, want %d", when, step.lsn, view.Publications(), step.pubs)
			}
		}
	}
	check("running", h, pubs)

	// The next server has only the WAL.
	again := catalog.NewPubSub()
	if _, err := again.CreatePublication("p", nil, catalog.PublicationOptions{}); err != nil {
		t.Fatal(err)
	}
	h = NewDecodingHistory(c, again, w, slots)
	h.Start(nil)
	for range 2 {
		if err := h.Load(t.Context(), dir, 4096, start); err != nil {
			t.Fatal(err)
		}
		check("restarted", h, again)
	}

	// Without a slot nothing stays in memory, but the WAL has it: a standby
	// may have one.
	if err := slots.Drop("s"); err != nil {
		t.Fatal(err)
	}
	before := w.WrittenLSN()
	ddl(func() error { return c.RenameTable(parser.ObjectName{Name: "t2"}, parser.ObjectName{Name: "t3"}) })
	if len(h.rels) != 0 || w.WrittenLSN() == before {
		t.Errorf("without a slot: %d relations in memory, WAL %d -> %d", len(h.rels), before, w.WrittenLSN())
	}
}

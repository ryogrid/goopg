package executor

import (
	"bytes"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestNewPageFilledByOthers: other sessions can fill a new page before the
// session that extended the relation has locked it. The insert has to look for
// another page; it ended with "not enough free space in page".
func TestNewPageFilledByOthers(t *testing.T) {
	filler := storage.NewHeapTuple(3, 0, make([]byte, 1000))
	fill := func(t *testing.T, ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber) {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			t.Error(err)
			return
		}
		slot.Lock()
		for err == nil {
			_, err = storage.PageAddHeapTuple(slot.Page(), filler)
		}
		slot.Unlock()
		ctx.Pool.MarkDirty(slot)
		ctx.Pool.Unpin(slot)
	}
	pad := catalog.Column{Name: "v", Type: catalog.Type{Name: "text"}}
	row := Row{{Kind: KindString, Buf: bytes.Repeat([]byte("x"), 1500)}}

	var old storage.ItemPointer
	for _, tc := range []struct {
		name   string
		insert func(ctx *Context, rel storage.RelFileNode) error
	}{
		{"insert", func(ctx *Context, rel storage.RelFileNode) error {
			_, err := writeHeapRowReturning(ctx, rel, []catalog.Column{pad}, row)
			return err
		}},
		{"insert while another session extends", func(ctx *Context, rel storage.RelFileNode) error {
			unlock, _ := lockHeapExtend(rel, ctx.ProcNum)
			time.AfterFunc(100*time.Millisecond, unlock)
			_, err := writeHeapRowReturning(ctx, rel, []catalog.Column{pad}, row)
			return err
		}},
		{"copy", func(ctx *Context, rel storage.RelFileNode) error {
			ctx.bulkInsert = newBulkInsertState(rel)
			defer func() { ctx.bulkInsert = nil }()
			_, err := writeHeapRowReturning(ctx, rel, []catalog.Column{pad}, row)
			return err
		}},
		{"catalog", func(ctx *Context, rel storage.RelFileNode) error {
			_, err := writeHeapRowReturningPG(ctx, rel, []catalog.Column{pad}, row)
			return err
		}},
		{"catalog while another session extends", func(ctx *Context, rel storage.RelFileNode) error {
			unlock, _ := lockHeapExtend(rel, ctx.ProcNum)
			time.AfterFunc(100*time.Millisecond, unlock)
			_, err := writeHeapRowReturningPG(ctx, rel, []catalog.Column{pad}, row)
			return err
		}},
		{"catalog update", func(ctx *Context, rel storage.RelFileNode) error {
			tuple, raw, err := buildCatalogPGHeapTuple(ctx, []catalog.Column{pad}, row)
			if err == nil {
				_, err = updateCatalogTuple(ctx, rel, old, tuple, raw)
			}
			return err
		}},
		{"toast", func(ctx *Context, rel storage.RelFileNode) error {
			return writeHeapTupleToRel(ctx, rel, storage.NewHeapTuple(3, 0, make([]byte, 1990)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cleanup := newFSMFixture(t)
			defer cleanup()
			if err := runDDL(t, ctx, "CREATE TABLE t (v text)"); err != nil {
				t.Fatal(err)
			}
			tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "t"})
			rel := ctx.Catalog.RelFileNode(tbl)
			var err error
			if old, err = writeHeapRowReturningPG(ctx, rel, []catalog.Column{pad}, row); err != nil {
				t.Fatal(err)
			}
			fill(t, ctx, rel, 0)

			// The hook runs when the block exists and is not locked yet.
			// It fills the first new page, in two extensions.
			blocks := storage.BlockNumber(1)
			mgr, filled, prev := ctx.Pool.Manager(), 0, ctx.Pool.Manager().OnExtendDone
			mgr.OnExtendDone = func() {
				if filled < 2 {
					filled++
					first := blocks
					blocks, _ = ctx.Pool.NBlocks(rel)
					fill(t, ctx, rel, first)
				}
			}
			defer func() { mgr.OnExtendDone = prev }()
			if err := tc.insert(ctx, rel); err != nil {
				t.Fatal(err)
			}
			if filled == 0 {
				t.Error("the relation was not extended")
			}
		})
	}
}

// TestCopyPagePlanRunsOut: a batch of COPY needs more pages than planned when
// other sessions fill the pages that it found empty. It ended with
// "ExtendRelationBatch: n=0 must be > 0".
func TestCopyPagePlanRunsOut(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, "CREATE TABLE t (v text)"); err != nil {
		t.Fatal(err)
	}
	tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "t"})
	rel := ctx.Catalog.RelFileNode(tbl)
	bs := newBulkInsertState(rel)
	bs.beginBatch([]int{1500, 1500}, 0)
	bs.idx, bs.npages, bs.startingEmpty = 1, 1, true
	placed := false
	err := bs.place(ctx, 1500, func(storage.BlockNumber, int) (bool, error) { placed = true; return true, nil }, func() bool { return true })
	if err != nil || !placed {
		t.Fatalf("placed %v, %v", placed, err)
	}
}

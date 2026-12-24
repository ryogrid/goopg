package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestScanHoldsNoPageLock looks at the locks of the table's pages after each row of a
// scan: a lock that is held then makes the consumer of the row wait for itself if it
// changes the page.
func TestScanHoldsNoPageLock(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE pm (id int, v int, f text)")
	runSQL(t, ctx, "INSERT INTO pm SELECT g, g % 7, 'row-' || g FROM generate_series(1, 600) g")
	runSQL(t, ctx, "CREATE INDEX pm_id ON pm (id)")
	runSQL(t, ctx, "CREATE INDEX pm_v ON pm (v)")
	tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "pm"})
	rel := ctx.Catalog.RelFileNode(tbl)
	pages, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		t.Fatal(err)
	}
	free := func(what string) {
		t.Helper()
		for b := storage.BlockNumber(0); b < pages; b++ {
			slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: b})
			if err != nil {
				t.Fatal(err)
			}
			if !slot.TryLock() {
				t.Fatalf("%s: the scan holds the lock of page %d while it returns a row", what, b)
			}
			slot.Unlock()
			ctx.Pool.Unpin(slot)
		}
	}
	scans := map[string]bool{}
	for sql, want := range map[string]int{
		"SELECT * FROM pm":                             600,
		"SELECT f FROM pm WHERE v = 3 OR id = 5":       87,
		"SELECT f FROM pm WHERE f < 'row-2' AND v < 3": 47,
		"SELECT * FROM pm WHERE id = 5":                1,
		"SELECT id FROM pm WHERE id < 5":               4,
		"SELECT * FROM pm WHERE ctid = '(0,3)'":        1,
	} {
		for _, off := range []string{"", "seq", "seq+index", "seq+bitmap"} {
			settings := optimizer.DefaultPlannerSettings()
			settings.EnableSeqScan = off == ""
			settings.EnableIndexScan = off != "seq+index"
			settings.EnableBitmapScan = off != "seq+bitmap"
			stmts, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := optimizer.PlanWithSettings(stmts[0], ctx.Catalog, settings)
			if err != nil {
				t.Fatal(err)
			}
			what := sql + " without " + off
			var walk func(n optimizer.Node)
			walk = func(n optimizer.Node) {
				switch n.(type) {
				case *optimizer.SeqScan:
					scans["seq"] = true
				case *optimizer.BitmapHeapScan:
					scans["bitmap"] = true
				case *optimizer.IndexScan:
					scans["index"] = true
				}
				for _, c := range optimizer.ParallelChildrenForTest(n) {
					walk(c)
				}
			}
			walk(plan)
			op, err := Build(plan)
			if err != nil {
				t.Fatal(err)
			}
			advanceStmtCounter(ctx)
			if err := op.Open(ctx); err != nil {
				t.Fatal(err)
			}
			rows := 0
			for {
				_, err := op.Next()
				free(what)
				if err == EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				rows++
			}
			if err := op.Close(); err != nil {
				t.Fatal(err)
			}
			if rows != want {
				t.Errorf("%s: %d rows, want %d", what, rows, want)
			}
		}
	}
	for _, kind := range []string{"seq", "bitmap", "index"} {
		if !scans[kind] {
			t.Errorf("no plan has a %s scan", kind)
		}
	}
}

// TestScanSeesItsSnapshot changes rows of the page that a scan is on, and of the
// following ones, with a later command of the same transaction: the scan returns all
// rows as they were when it started.
func TestScanSeesItsSnapshot(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE sn (id int, v int, f text)")
	runSQL(t, ctx, "INSERT INTO sn SELECT g, 0, repeat('x', 50) FROM generate_series(1, 600) g")
	stmts, err := parser.Parse("SELECT id, v FROM sn")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	op, err := Build(plan)
	if err != nil {
		t.Fatal(err)
	}
	advanceStmtCounter(ctx)
	if err := op.Open(ctx); err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for {
		slot, err := op.Next()
		if err == EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		id, v := slot.Get(0).Int, slot.Get(1).Int
		if v != 0 || seen[id] {
			t.Fatalf("row %d: v = %d, seen before: %v", id, v, seen[id])
		}
		if seen[id] = true; len(seen) == 3 {
			// The command counter of ctx stays where these commands leave it.
			runSQL(t, ctx, "UPDATE sn SET v = 1 WHERE id % 2 = 0")
			runSQL(t, ctx, "DELETE FROM sn WHERE id % 3 = 0")
			runSQL(t, ctx, "INSERT INTO sn VALUES (1000, 2, '')")
		}
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 600 {
		t.Errorf("%d rows, want 600", len(seen))
	}
}

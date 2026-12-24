package executor

import (
	"testing"
	"time"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestChangeDuringLargeScan changes a row while a scan is on its page: of a table
// that is so large that the scan has a ring of buffers. The scan kept the lock of
// the page between two rows, so that a loop over a query that changes the table
// waited for itself.
func TestChangeDuringLargeScan(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE large (id int, v text)")
	runSQL(t, ctx, "INSERT INTO large SELECT g, 'row-' || g FROM generate_series(1, 5000) g")
	tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "large"})
	if n, err := ctx.Pool.NBlocks(ctx.Catalog.RelFileNode(tbl)); err != nil || int(n) <= ctx.Pool.Capacity()/4 {
		t.Fatalf("%d pages, %d buffers: the scan has no ring (%v)", n, ctx.Pool.Capacity(), err)
	}
	stmts, err := parser.Parse("SELECT id FROM large")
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
	own := ctx.CmdID
	if err := op.Open(ctx); err != nil {
		t.Fatal(err)
	}
	rows := 0
	for {
		if _, err := op.Next(); err == EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if rows++; rows%1000 == 1 {
			done := make(chan struct{})
			go func() {
				defer close(done)
				runSQL(t, ctx, "DELETE FROM large WHERE id < 5")
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the DELETE waits for the scan")
			}
			ctx.CmdID = own
		}
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	if rows != 5000 {
		t.Errorf("%d rows, want 5000", rows)
	}
}

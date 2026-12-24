package executor

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestBitmapHeapScanHOTVersion: a bitmap scan gives the ctid of the row's own
// version, not that of the root of its HOT chain, which the index has. FOR
// UPDATE found no row to lock there and left it out.
func TestBitmapHeapScanHOTVersion(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE hot (a int, b int)")
	runSQL(t, ctx, "CREATE INDEX hot_a ON hot (a)")
	runSQL(t, ctx, "INSERT INTO hot VALUES (4, 0), (5, 0), (6, 0)")
	runSQL(t, ctx, "UPDATE hot SET b = 1 WHERE a = 5")
	runSQL(t, ctx, "UPDATE hot SET b = 2 WHERE a = 5")
	bitmap, seq := optimizer.DefaultPlannerSettings(), optimizer.DefaultPlannerSettings()
	bitmap.EnableSeqScan, bitmap.EnableIndexScan = false, false
	seq.EnableIndexScan, seq.EnableBitmapScan = false, false
	const sql = "SELECT ctid, b FROM hot WHERE a = 5"
	if op, err := Build(planWithSettings(t, ctx, sql, bitmap)); err != nil || findBitmapHeapScanOp(op) == nil {
		t.Fatalf("no bitmap scan: %v", err)
	}
	want := renderRows(drainPlanRows(t, ctx, planWithSettings(t, ctx, sql, seq)))
	if len(want) != 1 || want[0] == "(0,2)|2" {
		t.Fatalf("the row was not updated in place of another version: %v", want)
	}
	for _, q := range []string{sql, sql + " FOR UPDATE"} {
		if got := renderRows(drainPlanRows(t, ctx, planWithSettings(t, ctx, q, bitmap))); !slices.Equal(got, want) {
			t.Errorf("%s: %v, a sequential scan has %v", q, got, want)
		}
	}
}

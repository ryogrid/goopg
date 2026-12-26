package executor

import "testing"

// An index scan pins a heap page once for the tuples that follow each other on it, and
// holds no pin after its last one.
func TestIndexScanKeepsHeapPin(t *testing.T) {
	ctx := deformW8Fixture(t)
	runSQL(t, ctx, "CREATE TABLE ip (k int PRIMARY KEY, s text)")
	runSQL(t, ctx, "INSERT INTO ip SELECT x, 'row ' || x FROM generate_series(1, 5000) x")
	runSQL(t, ctx, "ANALYZE ip")
	plan, err := testPlanDeform(t, ctx, "SELECT s FROM ip ORDER BY k")
	if err != nil {
		t.Fatal(err)
	}
	op := mustBuildDeform(t, plan)
	if p, ok := op.(*projectOp); ok {
		op = p.child
	}
	if _, ok := op.(*indexScanOp); !ok {
		t.Fatalf("%T instead of an index scan", op)
	}
	pins := func() int64 { hit, read, _, _ := ctx.Pool.BufferCounters(); return hit + read }
	held, _ := ctx.Pool.TotalPinCount()
	before := pins()
	if err := op.Open(ctx); err != nil {
		t.Fatal(err)
	}
	rows := 0
	for ; ; rows++ {
		if _, err := op.Next(); err == EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if n := pins() - before; rows != 5000 || n > 500 {
		t.Errorf("%d rows with %d pages pinned", rows, n)
	}
	if now, _ := ctx.Pool.TotalPinCount(); now != held {
		t.Errorf("%d pins before the scan, %d after it", held, now)
	}
	// A scan closed after its first row.
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	if err := op.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Next(); err != nil {
		t.Fatal(err)
	}
	op.Close()
	if now, _ := ctx.Pool.TotalPinCount(); now != held {
		t.Errorf("%d pins before the scan, %d after its Close", held, now)
	}
}

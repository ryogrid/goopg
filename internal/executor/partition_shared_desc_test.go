package executor

import (
	"fmt"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestPartitionDescSharedBySessions: sessions share the description of a
// table's partitions; for the race detector.
func TestPartitionDescSharedBySessions(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	for _, s := range []string{
		"create table r (a numeric, b text) partition by range (a, lower(b))",
		"create table r1 partition of r for values from (0, 'a') to (10, 'm')",
		"create table r2 partition of r for values from (10, 'm') to (20, 'z') partition by hash (b)",
		"create table r20 partition of r2 for values with (modulus 2, remainder 0)",
		"create table r21 partition of r2 for values with (modulus 2, remainder 1)",
		"create table rd partition of r default",
	} {
		runSQL(t, ctx, s)
	}
	r, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "r"})
	if !ok {
		t.Fatal("no table r")
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	im.PartitionDescCache().Clear()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			own := NewContext()
			own.Catalog = ctx.Catalog
			for i := range 200 {
				want := map[bool]string{true: "r1", false: "r2"}[i%20 < 10]
				leaf, err := findLeafPartition(own, r, Row{NewStringDatum(fmt.Sprint(i % 20)), NewStringDatum("N" + fmt.Sprint(i))})
				if err == nil && leaf.Name[:2] != want {
					err = fmt.Errorf("%d is in %s", i%20, leaf.Name)
				}
				if err != nil {
					t.Errorf("session %d: %v", g, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

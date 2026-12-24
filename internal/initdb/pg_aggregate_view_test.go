package initdb

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestRegisterPgAggregateViewFunctionOIDs: the regproc columns have the OIDs, which
// their output function turns into names.
func TestRegisterPgAggregateViewFunctionOIDs(t *testing.T) {
	cat := catalog.NewInMemory()
	if err := registerPgAggregateView(cat); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_aggregate"})
	if !ok {
		t.Fatal("pg_aggregate not registered")
	}
	rows := tbl.VirtualRows()
	// avg(int8): aggfnoid=2100, aggtransfn=2746 (int8_avg_accum),
	// aggfinalfn=3389 (numeric_poly_avg), aggcombinefn=2785 (int8_avg_combine).
	var found []string
	for _, r := range rows {
		if r[0] == "2100" {
			found = r
			break
		}
	}
	if found == nil {
		t.Fatal("avg(int8) row (aggfnoid=2100) not found in pg_aggregate VirtualRows")
	}
	want := map[int]string{3: "2746", 4: "3389", 5: "2785"}
	for idx, name := range want {
		if found[idx] != name {
			t.Errorf("aggfnoid=2100 column %d = %q, want %q", idx, found[idx], name)
		}
	}
}

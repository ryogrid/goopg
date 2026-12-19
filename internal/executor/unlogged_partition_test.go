package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestUnloggedLeafPartition checks DefineRelation's rule: a leaf partition
// may be UNLOGGED (pgbench -i --unlogged-tables --partitions creates its
// accounts partitions that way), while an UNLOGGED partitioned table, at the
// top level or as a partition, is refused. M0095-0004i2.
func TestUnloggedLeafPartition(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE ulp (a int) PARTITION BY RANGE (a)")
	runSQL(t, ctx, "CREATE UNLOGGED TABLE ulp1 PARTITION OF ulp FOR VALUES FROM (1) TO (10)")
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "ulp1"})
	if !ok || tbl == nil || !tbl.Unlogged {
		t.Fatalf("ulp1 should be an unlogged partition: %+v", tbl)
	}
	for _, q := range []string{
		"CREATE UNLOGGED TABLE ulp2 PARTITION OF ulp FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (a)",
		"CREATE UNLOGGED TABLE ulpt (a int) PARTITION BY RANGE (a)",
	} {
		_, err := runSQLCtxErr(t, ctx, q)
		if err == nil || !strings.Contains(err.Error(), "partitioned tables cannot be unlogged") {
			t.Errorf("%s: err = %v, want partitioned tables cannot be unlogged", q, err)
		}
	}
}

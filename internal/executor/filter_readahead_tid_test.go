package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/storage/lmgr"
)

// TestForUpdateOnPartitionedTableThroughFilter is the unit-level pin of isolation
// spec insert-conflict-do-update-4: LockRows reads the position of the scan after
// each row, so the Filter between them must not pull another one first.
func TestForUpdateOnPartitionedTableThroughFilter(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	ctx.LockMgr = lmgr.New()
	ctx.BackendID = 1
	for _, s := range []string{
		"CREATE TABLE upsert (i int PRIMARY KEY, j int, k int) PARTITION BY RANGE (i)",
		"CREATE TABLE upsert_1 PARTITION OF upsert FOR VALUES FROM (1) TO (100)",
		"CREATE TABLE upsert_2 PARTITION OF upsert FOR VALUES FROM (100) TO (200)",
		"INSERT INTO upsert VALUES (1, 10, 100)",
	} {
		if err := runDDL(t, ctx, s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	rows, err := runForUpdate(t, ctx, "SELECT * FROM upsert WHERE i = 1 FOR UPDATE")
	if err != nil {
		t.Fatalf("FOR UPDATE over a partitioned table: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
}

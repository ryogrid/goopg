package executor

import (
	"github.com/goopg/goopg/internal/parser"
	"testing"
)

// TestDropViewCascadeOnCycle: with two views that read each other, DROP ...
// CASCADE of one names only the other (expected/lock.out).
func TestDropViewCascadeOnCycle(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, `CREATE TABLE lock_tbl1 (a BIGINT)`); err != nil {
		t.Fatalf("CREATE TABLE lock_tbl1: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE TABLE lock_tbl1a (a BIGINT)`); err != nil {
		t.Fatalf("CREATE TABLE lock_tbl1a: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE VIEW lock_view2(a, b) AS SELECT * FROM lock_tbl1, lock_tbl1a`); err != nil {
		t.Fatalf("CREATE VIEW lock_view2: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE VIEW lock_view3 AS SELECT * FROM lock_view2`); err != nil {
		t.Fatalf("CREATE VIEW lock_view3: %v", err)
	}
	// Redefine lock_view2 to depend on lock_view3, closing the cycle:
	// lock_view3 -> lock_view2 -> lock_view3.
	if err := runDDL(t, ctx, `CREATE OR REPLACE VIEW lock_view2 AS SELECT * FROM lock_view3`); err != nil {
		t.Fatalf("CREATE OR REPLACE VIEW lock_view2: %v", err)
	}

	ctx.TakeNotices()
	if err := runDDL(t, ctx, `DROP VIEW lock_view3 CASCADE`); err != nil {
		t.Fatal(err)
	}
	if n := ctx.TakeNotices(); len(n) != 1 || n[0] != "drop cascades to view lock_view2" {
		t.Fatalf("notices %+v", n)
	}
	for _, name := range []string{"lock_view2", "lock_view3"} {
		if _, ok := cat.LookupTable(parser.ObjectName{Name: name}); ok {
			t.Errorf("%s is still there", name)
		}
	}
}

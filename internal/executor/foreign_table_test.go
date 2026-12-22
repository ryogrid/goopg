package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestForeignHeapBackstop: a plan that reaches a foreign table's heap in spite
// of the planner's checks is refused when the operator opens. The table turns
// foreign after planning, which stands for a planner site that forgot to ask.
func TestForeignHeapBackstop(t *testing.T) {
	ctx, cat, cleanup := newStorageFixture(t)
	defer cleanup()
	tbl, _ := cat.LookupTable(parser.ObjectName{Name: "items"})
	seedItems(t, ctx, tbl)
	if err := runDDL(t, ctx, "CREATE UNIQUE INDEX items_id ON items (id)"); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"SELECT * FROM items",
		"SELECT * FROM items WHERE id = 1",
		"SELECT id FROM items WHERE id = 1",
		"INSERT INTO items (id) VALUES (100)",
		"INSERT INTO items (id) VALUES (1) ON CONFLICT (id) DO NOTHING",
		"UPDATE items SET id = id + 100",
		"DELETE FROM items",
		"MERGE INTO items USING (SELECT 1 AS x) q ON items.id = q.x WHEN MATCHED THEN DELETE",
	} {
		stmts, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		tbl.ForeignServerName = ""
		plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		op, err := Build(plan)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		tbl.ForeignServerName = "s"
		err = op.Open(ctx)
		for err == nil {
			_, err = op.Next()
		}
		_ = op.Close()
		if !strings.Contains(err.Error(), "cache lookup failed for foreign server") {
			t.Errorf("%s: %v", sql, err)
		}
	}
}

package executor

import (
	"context"
	"testing"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
)

// The recursive term of q reads q itself without an end (with.sql of the regression
// tests). The LIMIT ends it, because the terms return row by row (M0134-0086).
func TestRecursiveUnionEndsWithLimit(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	ctx.Ctx = context.Background()

	if err := runDDL(t, ctx, "CREATE TABLE m0134_0086_dept(id int, parent_department int, name text)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	runDMLRows(t, ctx, "INSERT INTO m0134_0086_dept VALUES (0, NULL, 'ROOT'), (1, 0, 'A')")

	sql := `with recursive q as (
	      select * from m0134_0086_dept
	    union all
	      (with recursive x as (
	           select * from m0134_0086_dept
	         union all
	           (select * from q union all select * from x)
	        )
	       select * from x)
	    )
	select * from q limit 32`

	ctx.CommandCounterIncrement()
	ctx.CmdID = ctx.GetCurrentCommandId(true)
	ctx.CTERowCache = nil

	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	op, err := Build(plan)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := op.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer op.Close()

	for n := 0; ; n++ {
		_, err := op.Next()
		if err == EOF {
			if n != 32 {
				t.Fatalf("%d rows, want 32", n)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

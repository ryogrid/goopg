package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// The rows of set-returning functions, and those of a statement that ran to its end before
// the first is returned, go to a file beyond work_mem.
func TestSetResultsKeepToWorkMem(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	for _, sql := range []string{
		`CREATE TABLE u (a int UNIQUE DEFERRABLE)`,
		`CREATE FUNCTION pl(n int) RETURNS SETOF int LANGUAGE plpgsql AS $$ begin for i in 1..n loop return next i; end loop; end $$`,
		`CREATE FUNCTION pq(n int) RETURNS SETOF record LANGUAGE plpgsql AS $$ begin return query select g from generate_series(1, n) g; end $$`,
		`CREATE FUNCTION sq(n int) RETURNS SETOF int LANGUAGE sql VOLATILE AS $$ select g from generate_series(1, n) g $$`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	ctx.DataDir, ctx.WorkMem = t.TempDir(), 16*1024
	for _, sql := range []string{
		`SELECT * FROM pl(5000)`,
		`SELECT * FROM pq(5000) AS x(a int)`,
		`SELECT * FROM sq(5000)`,
		`SELECT pl(5000)`,
		`SELECT sq(5000)`,
		`INSERT INTO u SELECT g FROM generate_series(1, 5000) g RETURNING a`,
	} {
		stmts, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planNested(ctx, stmts[0])
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		op, err := buildStatementScoped(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Open(ctx); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		n, sum := 0, int64(0)
		for {
			slot, err := op.Next()
			if err == EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
			if n++; n == 1 && len(countTempFiles(t, ctx.DataDir)) == 0 {
				t.Errorf("%s: all rows are in memory", sql)
			}
			sum += slotRow(slot)[0].Int
		}
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
		if n != 5000 || sum != 5000*5001/2 {
			t.Errorf("%s: %d rows, sum %d", sql, n, sum)
		}
		if left := countTempFiles(t, ctx.DataDir); len(left) != 0 {
			t.Errorf("%s: %v is left", sql, left)
		}
	}
}

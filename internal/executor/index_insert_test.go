package executor

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// The tuples of indexTupleForm are those of the general code.
func TestIndexTupleFormIsTheGeneralTuple(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	run := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	run("CREATE TABLE f (i int, b bigint, d date, ts timestamp, n numeric(9,2), v varchar(20), c char(5), x text, s smallint)")
	for i, cols := range []string{"i", "i, b", "b, i, d", "v, i, ts", "n, c, b", "x, d, b DESC", "c, x, n, i", "s, i"} {
		run(fmt.Sprintf("CREATE INDEX f%d ON f (%s)", i, cols))
	}
	tbl, _ := cat.LookupTable(parser.ObjectName{Name: "f"})
	value := func(expr string) Datum {
		t.Helper()
		stmts, err := parser.Parse("SELECT " + expr)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		plan, err := optimizer.Plan(stmts[0], cat)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		op, err := Build(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Open(ctx); err != nil {
			t.Fatal(err)
		}
		row, err := op.Next()
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		return row.Materialize().Row()[0]
	}
	r := rand.New(rand.NewSource(1))
	usual := map[string]int{}
	for n := range 400 {
		var row Row
		for _, e := range []string{"'%d'::int", "'%d'::bigint * 100000000000", "date '2000-01-01' + '%d'::int", "timestamp '2000-01-01' + '%d min'::interval",
			"'%d'::numeric(9,2) / 100", "repeat('v', abs('%d'::int) %% 21)::varchar(20)", "('%d'::int %% 999)::text::char(5)", "repeat('é', abs('%d'::int) %% 90)", "('%d'::int %% 999)::smallint"} {
			v := NullDatum
			if r.Intn(12) != 0 {
				v = value(fmt.Sprintf(e, r.Intn(4000)-2000))
			}
			row = append(row, v)
		}
		ptr := storage.ItemPointer{Block: storage.BlockNumber(n * 70000), Offset: uint16(n + 1)}
		for _, idx := range ctx.indexesOf(tbl) {
			got, ok := newIndexTupleForm(ctx, idx, tbl.Columns).key(tbl.Columns, row, ptr)
			if !ok {
				continue
			}
			usual[idx.Name]++
			want, err := ctx.indexEntryKey(idx, tbl.Columns, row, ptr)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s, row %v: %x, want %x (%v)", idx.Name, row, got, want, err)
			}
		}
	}
	for i := range 7 {
		if name := fmt.Sprintf("f%d", i); usual[name] < 100 {
			t.Errorf("%s: only %d tuples were made without the general code", name, usual[name])
		}
	}
}

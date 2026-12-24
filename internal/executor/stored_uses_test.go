package executor

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

func TestSearchPathDependents(t *testing.T) {
	cat := catalog.NewInMemory()
	cols := func(c ...catalog.Column) []catalog.Column { return c }
	int4 := catalog.Type{Name: "int4"}
	table := func(name string, columns []catalog.Column) *catalog.Table {
		tbl, err := cat.CreateTable(parser.ObjectName{Name: name}, columns)
		if err != nil {
			t.Fatal(err)
		}
		return tbl
	}
	base := table("t", cols(catalog.Column{Name: "a", Type: int4}))
	view := func(name, def string) {
		table(name, cols(catalog.Column{Name: "a", Type: int4})).View = parseView(def)
	}
	view("old", "select a from t")
	view("new", `select a from "`+catalog.StoredName(base.OID)+`".t as t`)
	view("qualified", "select a from public.t")
	view("cte", "with t as (select 1 as a) select a from t")
	view("other", "select upper('t') as a")
	base.NamedChecks = []catalog.NamedCheckConstraint{{Name: "c1", OID: 1, Expr: "a > 0"},
		{Name: "c2", OID: 2, Expr: "a < (select max(a) from t)"}}

	got := SearchPathDependents(cat, catalog.DefaultDBOid)
	if want := []string{"view old", "constraint c2 on table t"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

package executor

import (
	"bytes"
	"cmp"
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestKeyImageOrder lists values of a type in the order of its btree operator
// class; the values in one line are equal.
func TestKeyImageOrder(t *testing.T) {
	ctx := &Context{Catalog: catalog.NewInMemory()}
	for _, c := range []struct {
		typ  catalog.Type
		rows [][]string
	}{
		{catalog.Type{Name: "numeric", IsArray: true}, [][]string{
			{"{}"}, {"{-1}"}, {"[0:1]={1,2}"}, {"{1,2}", "{1.0,2.00}"}, {"{{1,2}}"}, {"{1,2,0}"}, {"{1,NULL}"}, {"{10}"}, {"{NaN}"}, {"{NULL}"}}},
		{catalog.Type{Name: "text[]"}, [][]string{
			{"{\"\"}"}, {"{1}"}, {"{1.0}"}, {"{10}"}, {"{9}"}, {"{a,b}"}, {"{\"a,b\"}"}, {"{\"null\"}"}, {"{null}"}}},
		{catalog.Type{Name: "interval", IsArray: true}, [][]string{{"{23:00}"}, {"{1 day}", "{24:00}"}, {"{1 mon}", "{30 days}"}}},
		{catalog.Type{Name: "jsonb"}, [][]string{
			{"[]"}, {"null"}, {`""`}, {`"a"`}, {"-1"}, {"1", "1.0", "10e-1"}, {"2"}, {"10"}, {"false"}, {"true"},
			{"[1]", "[1.00]"}, {"[1, 2]"}, {"{}"}, {`{"a": 1}`, `{"a": 1.0}`}, {`{"a": 2}`}, {`{"b": 1}`}, {`{"a": 1, "b": 1}`, `{"b":1,"a":1}`}}},
		{catalog.Type{Name: "numrange"}, [][]string{
			{"empty"}, {"(,1)"}, {"(,1]"}, {"(,)"}, {"[1,2)", "[1.0,2.0)"}, {"[1,2]"}, {"[1,)"}, {"(1,2)"}, {"[2,3)"}, {"[10,11)"}}},
		{catalog.Type{Name: "int4multirange"}, [][]string{{"{}"}, {"{[1,3)}"}, {"{[1,3),[5,6)}"}, {"{[2,3)}"}}},
	} {
		type image struct {
			text string
			row  int
			key  []byte
		}
		var all []image
		for i, row := range c.rows {
			for _, text := range row {
				d := keyImage(ctx, c.typ, NewStringDatum(text))
				if d.Kind != KindBytes {
					t.Fatalf("%v: no image of %s", c.typ, text)
				}
				all = append(all, image{text, i, d.BytesValue()})
			}
		}
		for _, a := range all {
			for _, b := range all {
				if got, want := bytes.Compare(a.key, b.key), cmp.Compare(a.row, b.row); got != want {
					t.Errorf("%v: %s against %s gives %d, want %d", c.typ, a.text, b.text, got, want)
				}
			}
		}
	}
	for _, typ := range []string{"text", "json", "inet", "uuid"} {
		if d := keyImage(ctx, catalog.Type{Name: typ}, NewStringDatum("{1}")); d.Kind != KindString {
			t.Errorf("a value of %s has an image", typ)
		}
	}
}

// Comparisons of the ordinary types are compiled without a catalog too, as for the filter
// of a join, whatever name of the type CREATE TABLE has kept.
func TestCompiledComparisonsOfTypeNames(t *testing.T) {
	ctx := deformW8Fixture(t)
	names := []string{"int", "int2", "int4", "int8", "integer", "bigint", "smallint", "serial", "bigserial", "smallserial", "dec(5,2)", "numeric",
		"float", "real", "double precision", "timestamp with time zone", "timestamp without time zone", "time with time zone", "date",
		"character varying(4)", "character(4)", "text", "boolean", "bit varying(4)", "bit(3)", "oid", "uuid", "name", "bytea"}
	for i, name := range names {
		table := fmt.Sprintf("tn%d", i)
		runSQL(t, ctx, "CREATE TABLE "+table+" (a "+name+", b text)")
		plan := planFor(t, ctx, "SELECT * FROM "+table)
		c := &optimizer.ColumnRef{Type: seqScans(mustBuildDeform(t, plan))[0].cols[0].Type}
		var slab exprTreeSlab
		slab.buildQual(&optimizer.BinaryOp{Op: parser.OpGt, Left: c, Right: c}, nil)
		for _, n := range slab {
			if n.Kind == ExprAdapter {
				t.Errorf("%s: a comparison of two columns is not compiled", name)
			}
		}
	}
}

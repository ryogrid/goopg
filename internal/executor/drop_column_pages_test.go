package executor

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// The tuple that is left after removing a column must be the one the encoder
// makes for a table that never had it.
func TestColumnRemoverLeavesTheOtherColumns(t *testing.T) {
	values := []struct{ typ, val string }{
		{"int2", "7"}, {"int4", "70000"}, {"int8", "5000000000"}, {"bool", "true"},
		{"text", "short"}, {"text", string(bytes.Repeat([]byte("long "), 60))}, {"numeric", "123.45"},
		{"float8", "2.5"}, {"date", "2024-02-29"}, {"timestamp", "2024-02-29 10:11:12"},
		{"uuid", "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}, {"interval", "1 day 02:03:04"},
		{"char", "x"}, {"name", "n"}, {"inet", "10.0.0.1/8"}, {"macaddr", "08:00:2b:01:02:03"},
		{"money", "12.34"}, {"point", "(1,2)"}, {"varchar", ""}, {"jsonb", `{"a": 1}`},
		{"time", "01:02:03"}, {"timetz", "01:02:03+02"}, {"float4", "1.5"}, {"oid", "9"}, {"bytea", `\x00ff`},
	}
	rnd := rand.New(rand.NewSource(1))
	ctx := NewContext()
	for round := 0; round < 3000; round++ {
		n := 2 + rnd.Intn(11)
		cols, row := make([]catalog.Column, n), make(Row, n)
		for i := range cols {
			v := values[rnd.Intn(len(values))]
			cols[i] = catalog.Column{Name: fmt.Sprintf("c%d", i), Type: catalog.Type{Name: v.typ}, Ordinal: i}
			if rnd.Intn(4) == 0 {
				row[i] = NullDatum
				continue
			}
			d, err := evalCast(NewStringDatum(v.val), v.typ, 0, ctx)
			if err != nil {
				t.Fatalf("%s: %v", v.typ, err)
			}
			row[i] = d
		}
		drop, natts := rnd.Intn(n), 1+rnd.Intn(n)
		encode := func(cols []catalog.Column, row Row) storage.HeapTuple {
			data, err := EncodeRowPGCtx(cols, row, ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			tup := storage.NewHeapTuple(77, 0, data)
			if bitmap := NullBitmapPG(row); bitmap != nil {
				tup = storage.NewHeapTupleWithNulls(77, 0, bitmap, data)
			}
			tup.Header.Infomask2 |= uint16(len(cols))
			return tup
		}
		got := encode(cols[:natts], row[:natts])
		if err := newColumnRemover(cols, drop).tuple(&got); err != nil {
			t.Fatal(err)
		}
		wantCols, wantRow := append([]catalog.Column(nil), cols[:natts]...), append(Row(nil), row[:natts]...)
		if drop < natts {
			wantCols = append(wantCols[:drop], wantCols[drop+1:]...)
			wantRow = append(wantRow[:drop], wantRow[drop+1:]...)
		}
		want := encode(wantCols, wantRow)
		g, err := got.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		w, err := want.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(g[18:], w[18:]) {
			t.Fatalf("drop %d of %v (%d stored):\n got %x\nwant %x", drop, cols, natts, g[18:], w[18:])
		}
	}
}

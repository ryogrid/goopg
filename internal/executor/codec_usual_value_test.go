package executor

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// appendUsualValue stores a value as encodeValuePGCtx and the rules of alignment do.
func TestAppendUsualValueAgreesWithEncoder(t *testing.T) {
	texts := []Datum{NewStringDatum(""), NewStringDatum(" "), NewStringDatum("ab  "), NewStringDatum("é日"),
		NewStringDatum(strings.Repeat("x", 126)), NewStringDatum(strings.Repeat("x", 127))}
	ints := []Datum{{Kind: KindInt}, {Kind: KindInt, Int: -7}, {Kind: KindInt, Int: math.MaxInt32}, {Kind: KindInt, Int: 1 << 40}, NewStringDatum("12")}
	times := []Datum{{Kind: KindTime}, {Kind: KindTime, Int: -1}, {Kind: KindTime, Int: 86400000000*9000 + 5},
		NewTimestampInfinity(true), NewTimestampInfinity(false), NewStringDatum("2024-02-03")}
	numerics := append([]Datum{{Kind: KindNumeric, Int: math.MinInt64}, {Kind: KindNumeric, Int: math.MaxInt64, Scale: 18}, {Kind: KindNumeric, Int: -1, Scale: 70},
		{Kind: KindNumeric, Int: 120000, Scale: 5}, {Kind: KindNumeric, Scale: 2}, NewStringDatum("NaN")}, ints...)
	n := func(v int64) []int64 { return []int64{v} }
	usual := 0
	for _, c := range []struct {
		typ    catalog.Type
		values []Datum
	}{
		{catalog.Type{Name: "int4"}, ints[:3]}, {catalog.Type{Name: "integer"}, ints[4:]}, {catalog.Type{Name: "int"}, ints[:3]}, {catalog.Type{Name: "int8"}, ints}, {catalog.Type{Name: "bigint"}, ints},
		{catalog.Type{Name: "date"}, times}, {catalog.Type{Name: "timestamp"}, times}, {catalog.Type{Name: "timestamptz"}, times},
		{catalog.Type{Name: "timestamp", Args: n(0)}, times},
		{catalog.Type{Name: "numeric"}, numerics}, {catalog.Type{Name: "numeric", Args: []int64{30, 2}}, numerics},
		{catalog.Type{Name: "text"}, texts}, {catalog.Type{Name: "varchar"}, texts}, {catalog.Type{Name: "varchar", Args: n(200)}, texts},
		{catalog.Type{Name: "varchar", Args: n(3)}, texts[:4]}, {catalog.Type{Name: "bpchar"}, texts}, {catalog.Type{Name: "bpchar", Args: n(3)}, texts[:4]},
		{catalog.Type{Name: "char", Args: n(5)}, texts[:4]}, {catalog.Type{Name: "character", Args: n(125)}, texts[:4]}, {catalog.Type{Name: "bpchar", Args: n(126)}, texts[:5]},
		{catalog.Type{Name: "char", Args: n(127)}, texts}, {catalog.Type{Name: "text", IsArray: true}, []Datum{NewStringDatum("{a}")}},
	} {
		for _, storageOption := range []string{"", "plain", "external"} {
			col := catalog.Column{Name: "c", Type: c.typ, Storage: storageOption}
			for _, d := range c.values {
				for before := range 9 {
					start := bytes.Repeat([]byte{9}, before)
					buf, err := encodeValuePGCtx(c.typ, d, nil, 0)
					if err != nil {
						t.Fatalf("%v %v: %v", c.typ, d, err)
					}
					want := start
					if !packableShortColumn(&col, buf) {
						want = appendPadding(want, physicalPGTypeAlign(c.typ))
					}
					want = append(want, buf...)
					got, ok := appendUsualValue(bytes.Clone(start), &col, &d)
					if ok {
						usual++
						if !bytes.Equal(got, want) {
							t.Errorf("%v %v after %d bytes: % x, want % x", c.typ, d, before, got, want)
						}
					}
				}
			}
		}
	}
	if usual < 400 {
		t.Errorf("only %d values took the short way", usual)
	}
}

// MarshalInto gives the bytes of MarshalBinary.
func TestMarshalIntoAgreesWithMarshalBinary(t *testing.T) {
	for _, bitmap := range [][]byte{nil, {5}, {1, 2}} {
		data := []byte("the data")
		tup := storage.NewHeapTupleWithNulls(7, 0, bitmap, data)
		want, err := tup.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(want))
		copy(got[tup.Header.Hoff:], data)
		if err := tup.MarshalInto(got); err != nil || !bytes.Equal(got, want) {
			t.Errorf("% x, %v, want % x", got, err, want)
		}
		if err := tup.MarshalInto(got[1:]); err == nil {
			t.Error("a short buffer is accepted")
		}
	}
}

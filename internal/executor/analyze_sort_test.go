package executor

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// The images of values give the same groups, ranks and correlation as the comparison of
// the type.
func TestStatKeysAgreeWithComparison(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	num := func(i int) Datum {
		return Datum{Kind: KindNumeric, Int: rng.Int63n(400) - 200, Scale: int16(i % 4)}
	}
	words := []string{"", " ", "a", "a ", "a  ", "ab", "same start 1", "same start 2", "same start", "zz\x01", "é", "\u65e5\u672c", "12345678", "123456789"}
	word := func(int) Datum { return NewStringDatum(words[rng.Intn(len(words))]) }
	for _, c := range []struct {
		typ   catalog.Type
		value func(i int) Datum
	}{
		{catalog.Type{Name: "int8"}, func(int) Datum { return Datum{Kind: KindInt, Int: rng.Int63n(300) - 150} }},
		{catalog.Type{Name: "date"}, func(int) Datum { return Datum{Kind: KindTime, Int: (rng.Int63n(300) - 150) * 86400e6} }},
		{catalog.Type{Name: "numeric"}, num},
		{catalog.Type{Name: "text"}, word},
		{catalog.Type{Name: "bpchar", Args: []int64{12}}, word},
		{catalog.Type{Name: "bpchar"}, word},
	} {
		t.Run(fmt.Sprint(c.typ.Name, len(c.typ.Args)), func(t *testing.T) {
			values := make([]Datum, 1000)
			for i := range values {
				values[i] = c.value(i)
			}
			keys, texts, ok := statKeys(values, c.typ)
			if !ok {
				t.Fatal("no images")
			}
			groups := sortStatKeys(values, keys, texts)
			compare := statCompare(c.typ, nil)
			order := make([]int, len(values))
			for i := range order {
				order[i] = i
			}
			less := func(a, b int) int {
				x, y := values[a], values[b]
				if bpcharCatalogType(c.typ) { // bpcharcmp
					x, y = trimStringDatum(x), trimStringDatum(y)
				}
				d, err := compare(x, y)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			slices.SortStableFunc(order, less)
			got := make([]int, len(keys))
			for i, k := range keys {
				got[i] = int(k.pos)
			}
			if !slices.Equal(got, order) {
				t.Error("another order than by the comparison")
			}
			var want []statGroup
			for i, p := range order {
				if i == 0 || less(order[i-1], p) != 0 {
					want = append(want, statGroup{val: values[p], rank: i})
				}
				want[len(want)-1].count++
			}
			if !reflect.DeepEqual(groups, want) {
				t.Errorf("groups %v, want %v", groups, want)
			}
		})
	}
}

// Values without an image go through the comparison.
func TestStatKeysRefusal(t *testing.T) {
	numeric := catalog.Type{Name: "numeric"}
	for name, c := range map[string]struct {
		typ    catalog.Type
		values []Datum
	}{
		"overflow":   {numeric, []Datum{{Kind: KindNumeric, Int: 1 << 60}, {Kind: KindNumeric, Int: 1, Scale: 3}}},
		"scale":      {numeric, []Datum{{Kind: KindNumeric, Int: 1, Scale: 19}}},
		"NaN":        {numeric, []Datum{{Kind: KindNumeric, Int: 1}, NewStringDatum("NaN")}},
		"timetz":     {catalog.Type{Name: "timetz"}, []Datum{{Kind: KindTime, Int: 1, Scale: 60}}},
		"other text": {catalog.Type{Name: "inet"}, []Datum{NewStringDatum("10.0.0.1")}},
	} {
		if _, _, ok := statKeys(c.values, c.typ); ok {
			t.Errorf("%s: has images", name)
		}
	}
}

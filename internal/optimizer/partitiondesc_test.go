package optimizer

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
)

func init() {
	// The executor's part, which this package cannot import, for int4 and text.
	partition.ResolveKey = func(_ *catalog.InMemory, parent *catalog.Table, _ bool) (*partition.Key, error) {
		k := &partition.Key{Strategy: map[string]partition.Strategy{"RANGE": partition.Range, "LIST": partition.List, "HASH": partition.Hash}[parent.PartitionMethod]}
		for i, name := range parent.PartitionKey {
			at := slices.IndexFunc(parent.Columns, func(c catalog.Column) bool { return c.Name == name })
			col := partition.KeyCol{AttNum: at, Name: name, Type: parent.Columns[at].Type}
			if col.Type.Name == "text" {
				col.Compare = func(_ partition.Env, a, b any) (int, error) { return strings.Compare(a.(string), b.(string)), nil }
			}
			if i < len(parent.PartitionKeyExprs) && parent.PartitionKeyExprs[i] != nil {
				col.AttNum, col.Expr = -1, parent.PartitionKeyExprs[i]
			}
			k.Cols = append(k.Cols, col)
		}
		return k, nil
	}
	partition.ReadBound = func(_ partition.Env, _ *catalog.InMemory, _ *catalog.Table, key *partition.Key, b *catalog.PartitionBound) (*partition.Bound, error) {
		value := func(s string, unb, max []bool) []partition.Value {
			v := partition.Value{V: s}
			if len(unb) > 0 && unb[0] {
				v.Kind = partition.MinValue
				if max[0] {
					v.Kind = partition.MaxValue
				}
			} else if key.Cols[0].Compare == nil {
				n, err := strconv.ParseInt(s, 10, 64)
				if err != nil {
					panic(err)
				}
				v.Int = n
			}
			return []partition.Value{v}
		}
		out := &partition.Bound{Default: b.IsDefault, Modulus: b.Modulus, Remainder: b.Remainder}
		if len(b.FromValues) > 0 {
			out.Lower, out.Upper = value(b.FromValues[0], b.FromUnbounded, b.FromUnboundMax), value(b.ToValues[0], nil, nil)
		}
		for i, s := range b.InValues {
			v := value(s, nil, nil)[0]
			if b.InValueLiterals[i] == "NULL" {
				v.Kind = partition.Null
			}
			out.Values = append(out.Values, v)
		}
		return out, nil
	}
}

// testPartitionDesc is Describe for tables that are in no catalog.
func testPartitionDesc(t *testing.T, parent *catalog.Table, kids []*catalog.Table) *partition.Desc {
	t.Helper()
	key, _ := partition.ResolveKey(nil, parent, false)
	bounds := make([]*partition.Bound, len(kids))
	for i, k := range kids {
		if k.OID == 0 {
			k.OID = parent.OID*100 + uint32(i) + 1
		}
		if b := partition.OwnBound(k); b != nil {
			bounds[i], _ = partition.ReadBound(nil, nil, parent, key, b)
		}
	}
	d, err := partition.NewDesc(nil, parent, key, kids, bounds, make([]error, len(kids)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestPartitionDescOrder pins partition_bounds_create's canonical order
// (M0148-0001c3a9 slice 1): RANGE by lower bound with MINVALUE first, LIST
// by smallest value with the NULL-only partition next, HASH by (modulus,
// remainder), DEFAULT last; a table without a readable key keeps the catalog order.
// The expected orders are PG 18.3's EXPLAIN member orders for the same DDL.
func TestPartitionDescOrder(t *testing.T) {
	atoi := func(s string) int {
		n, _ := strconv.Atoi(cmp.Or(s, "-900"))
		return n
	}
	intCol := []catalog.Column{{Name: "a", Type: catalog.Type{Name: "int4"}}, {Name: "b", Type: catalog.Type{Name: "text"}}}
	rng := func(name, from string, unb, max bool) *catalog.Table {
		return &catalog.Table{Name: name, PartitionBounds: []catalog.PartitionBound{{ChildName: name,
			FromValues: []string{from}, ToValues: []string{strconv.Itoa(atoi(from) + 200)}, FromUnbounded: []bool{unb}, FromUnboundMax: []bool{max}}}}
	}
	def := func(name string) *catalog.Table {
		return &catalog.Table{Name: name, PartitionBounds: []catalog.PartitionBound{{ChildName: name, IsDefault: true}}}
	}
	list := func(name string, raw, lit []string) *catalog.Table {
		return &catalog.Table{Name: name, PartitionBounds: []catalog.PartitionBound{{ChildName: name, InValues: raw, InValueLiterals: lit}}}
	}
	hash := func(name string, m, r int64) *catalog.Table {
		return &catalog.Table{Name: name, PartitionBounds: []catalog.PartitionBound{{ChildName: name, IsHash: true, Modulus: m, Remainder: r}}}
	}
	names := func(ts []*catalog.Table) string {
		var s []string
		for _, x := range ts {
			s = append(s, x.Name)
		}
		return strings.Join(s, ",")
	}
	for _, c := range []struct {
		name   string
		parent *catalog.Table
		kids   []*catalog.Table
		want   string
	}{
		{"range", &catalog.Table{PartitionKey: []string{"a"}, PartitionMethod: "RANGE", Columns: intCol},
			[]*catalog.Table{rng("p1", "0", false, false), rng("p3", "500", false, false), rng("p2", "250", false, false),
				def("d"), rng("m", "", true, false), rng("p10", "1000", false, false)},
			"m,p1,p2,p3,p10,d"},
		{"list", &catalog.Table{PartitionKey: []string{"b"}, PartitionMethod: "LIST", Columns: intCol},
			[]*catalog.Table{list("n", []string{"NULL"}, []string{"NULL"}), list("z", []string{"z", "a"}, []string{"'z'", "'a'"}),
				def("d"), list("m", []string{"m", "n"}, []string{"'m'", "'n'"}), list("txtnull", []string{"null"}, []string{"'null'"})},
			"z,m,txtnull,n,d"},
		{"hash", &catalog.Table{PartitionKey: []string{"a"}, PartitionMethod: "HASH", Columns: intCol},
			[]*catalog.Table{hash("h2", 4, 2), hash("h1", 4, 1), hash("h0", 2, 0)},
			"h0,h1,h2"},
		{"undecidable", &catalog.Table{PartitionKey: []string{"x"}, PartitionMethod: "RANGE",
			Columns: []catalog.Column{{Name: "x", Type: catalog.Type{Name: "inet"}}}},
			[]*catalog.Table{rng("b", "2", false, false), rng("a", "1", false, false)},
			"b,a"},
	} {
		var d *partition.Desc
		if c.name != "undecidable" {
			d = testPartitionDesc(t, c.parent, c.kids)
		}
		if got := names(partitionDescOrder(d, c.kids)); got != c.want {
			t.Errorf("%s: order %s, want %s", c.name, got, c.want)
		}
	}
}

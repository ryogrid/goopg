package partition

import (
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

func intCol() KeyCol {
	return KeyCol{
		Literal: func(v Value) string { return strconv.FormatInt(v.Int, 10) },
		Hash:    func(_ Env, v Value, seed uint64) (uint64, error) { return uint64(v.Int) * 0x9e3779b97f4a7c15, nil },
	}
}

func textCol() KeyCol {
	return KeyCol{
		Compare: func(_ Env, a, b any) (int, error) { return strings.Compare(a.(string), b.(string)), nil },
		Literal: func(v Value) string { return "'" + v.V.(string) + "'" },
	}
}

func n(i int64) Value  { return Value{Int: i} }
func s(t string) Value { return Value{V: t} }

var (
	null = Value{Kind: Null}
	lo   = Value{Kind: MinValue}
	hi   = Value{Kind: MaxValue}
)

func vals(v ...Value) []Value { return v }

func rng(l, u []Value) *Bound { return &Bound{Lower: l, Upper: u} }
func list(v ...Value) *Bound  { return &Bound{Values: v} }
func mod(m, r int64) *Bound   { return &Bound{Modulus: m, Remainder: r} }
func def() *Bound             { return &Bound{Default: true} }

// table builds a descriptor with partitions p0, p1, …; a nil bound is an
// unreadable one.
func table(t *testing.T, st Strategy, cols []KeyCol, bounds ...*Bound) *Desc {
	t.Helper()
	parts := make([]*catalog.Table, len(bounds))
	errs := make([]error, len(bounds))
	for i := range bounds {
		parts[i] = &catalog.Table{Name: fmt.Sprintf("p%d", i), OID: uint32(100 + i)}
		if bounds[i] == nil {
			errs[i] = errors.New("damaged")
		}
	}
	d, err := NewDesc(nil, &catalog.Table{Name: "t"}, &Key{Strategy: st, Cols: cols}, parts, bounds, errs)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func names(d *Desc) string {
	var out []string
	for _, p := range d.Parts {
		out = append(out, p.Name)
	}
	return strings.Join(out, " ")
}

func route(d *Desc, key ...Value) string {
	i, err := d.Route(nil, key)
	switch {
	case err != nil:
		return err.Error()
	case i < 0:
		return "-"
	}
	return d.Parts[i].Name
}

// keyWithHash finds a key whose hash has this remainder.
func keyWithHash(d *Desc, modulus, remainder uint64) int64 {
	for i := int64(0); ; i++ {
		if h, _ := d.Key.Hash(nil, vals(n(i))); h%modulus == remainder {
			return i
		}
	}
}

func TestRouteAndOrder(t *testing.T) {
	one, two := []KeyCol{intCol()}, []KeyCol{intCol(), textCol()}
	for _, c := range []struct {
		name  string
		desc  *Desc
		order string
		keys  [][]Value
		want  string
	}{
		{"range", table(t, Range, one, rng(vals(n(20)), vals(hi)), def(), rng(vals(lo), vals(n(0))), rng(vals(n(0)), vals(n(10)))),
			"p2 p3 p0 p1", [][]Value{{n(-5)}, {n(0)}, {n(9)}, {n(10)}, {n(19)}, {n(20)}, {n(99)}, {null}}, "p2 p3 p3 p1 p1 p0 p0 p1"},
		{"range without default", table(t, Range, one, rng(vals(n(0)), vals(n(10)))),
			"p0", [][]Value{{n(-1)}, {n(0)}, {n(10)}, {null}}, "- p0 - -"},
		{"range on two columns", table(t, Range, two,
			rng(vals(n(1), s("m")), vals(n(2), s("c"))), rng(vals(n(1), lo), vals(n(1), s("m"))), rng(vals(n(2), s("c")), vals(n(2), hi)), rng(vals(n(3), lo), vals(hi, hi))),
			"p1 p0 p2 p3", [][]Value{{n(1), s("")}, {n(1), s("m")}, {n(2), s("b")}, {n(2), s("c")}, {n(2), s("zz")}, {n(3), s("a")}, {n(0), s("z")}, {n(1), null}},
			"p1 p0 p0 p2 p2 p3 - -"},
		{"list", table(t, List, []KeyCol{textCol()}, list(s("c"), s("a")), def(), list(null), list(s("b"))),
			"p0 p3 p2 p1", [][]Value{{s("a")}, {s("b")}, {s("c")}, {s("d")}, {s("")}, {null}}, "p0 p3 p0 p1 p1 p2"},
		{"list without null", table(t, List, one, list(n(2)), list(n(1))),
			"p1 p0", [][]Value{{n(1)}, {n(2)}, {n(3)}, {null}}, "p1 p0 - -"},
	} {
		if got := names(c.desc); got != c.order {
			t.Errorf("%s: order %q, want %q", c.name, got, c.order)
		}
		var got []string
		for _, k := range c.keys {
			got = append(got, route(c.desc, k...))
		}
		if g := strings.Join(got, " "); g != c.want {
			t.Errorf("%s: routes %q, want %q", c.name, g, c.want)
		}
		if len(c.desc.Broken) > 0 {
			t.Errorf("%s: broken: %v", c.name, c.desc.Broken)
		}
	}
}

func TestHashRoute(t *testing.T) {
	d := table(t, Hash, []KeyCol{intCol(), intCol()}, mod(4, 3), mod(2, 0), mod(8, 1))
	if got := names(d); got != "p1 p0 p2" {
		t.Errorf("order %q", got)
	}
	want := func(h uint64) string {
		switch {
		case h%2 == 0:
			return "p1"
		case h%4 == 3:
			return "p0"
		case h%8 == 1:
			return "p2"
		}
		return "-"
	}
	for i := int64(0); i < 200; i++ {
		key := vals(n(i), null)
		h, _ := d.Key.Hash(nil, key)
		if got := route(d, key...); got != want(h) {
			t.Fatalf("key %d with hash %d: %s, want %s", i, h, got, want(h))
		}
	}
	// A modulus too large for the array of remainders.
	if got := route(table(t, Hash, []KeyCol{intCol()}), n(1)); got != "-" {
		t.Errorf("a table without partitions: %s", got)
	}
	big := table(t, Hash, []KeyCol{intCol()}, mod(1<<30, 5), mod(2, 0))
	if got := route(big, n(keyWithHash(big, 4, 0))); got != "p1" {
		t.Errorf("large modulus: %s", got)
	}
}

func TestBrokenBounds(t *testing.T) {
	one := []KeyCol{intCol()}
	overlap := table(t, Range, one, rng(vals(n(0)), vals(n(10))), rng(vals(n(5)), vals(n(20))), def())
	empty := table(t, Range, one, rng(vals(n(9)), vals(n(3))), rng(vals(n(0)), vals(n(10))), rng(vals(n(4)), vals(n(4))))
	unread := table(t, List, one, list(n(1)), nil, def())
	lists := table(t, List, one, list(n(1), n(2)), list(n(2), n(3)))
	hashes := table(t, Hash, one, mod(2, 0), mod(4, 0))
	for _, c := range []struct {
		desc *Desc
		key  int64
		want string
	}{
		{overlap, 2, "p0"},
		{overlap, 7, `partitions "p0" and "p1" of "t" both accept this row`},
		{overlap, 15, "p1"},
		{overlap, 30, "p2"},
		{empty, 4, "p1"},
		{empty, 10, "-"},
		{unread, 1, "p0"},
		{unread, 2, `could not read the bound of partition "p1" of "t", which may accept this row`},
		{lists, 1, "p0"},
		{lists, 2, `partitions "p0" and "p1" of "t" both accept this row`},
		{hashes, keyWithHash(hashes, 4, 0), `partitions "p0" and "p1" of "t" both accept this row`},
	} {
		if got := route(c.desc, n(c.key)); got != c.want {
			t.Errorf("%v: key %d goes to %s, want %s", c.desc.Broken, c.key, got, c.want)
		}
		if len(c.desc.Broken) == 0 || c.desc.Sound() {
			t.Errorf("%s: not reported as broken", names(c.desc))
		}
	}
	if got := fmt.Sprint(empty.Broken); got != `[the bound of partition "p0" contains no value the bound of partition "p2" contains no value]` {
		t.Error(got)
	}
	if err := CheckNewBound(nil, overlap, "n", rng(vals(n(8)), vals(n(9)))); err == nil {
		t.Error("a bound inside two overlapping ones was accepted")
	}
	if err := CheckNewBound(nil, overlap, "n", rng(vals(n(20)), vals(n(30)))); err != nil {
		t.Error(err)
	}
}

func TestCheckNewBound(t *testing.T) {
	one := []KeyCol{intCol()}
	r := table(t, Range, one, rng(vals(n(0)), vals(n(10))), rng(vals(n(20)), vals(n(30))), def())
	l := table(t, List, one, list(n(1), n(3)), list(null))
	h := table(t, Hash, one, mod(4, 0), mod(8, 2))
	pos := func(b *Bound) *Bound {
		b.Pos, b.LowerPos, b.UpperPos, b.ValuePos = 1, []int{10, 11}, []int{20, 21}, []int{30, 31, 32}
		return b
	}
	two := table(t, Range, []KeyCol{intCol(), intCol()}, rng(vals(n(1), n(1)), vals(n(1), n(10))))
	for _, c := range []struct {
		desc *Desc
		b    *Bound
		want string
	}{
		{r, rng(vals(n(10)), vals(n(20))), ""},
		{r, rng(vals(n(30)), vals(hi)), ""},
		{r, rng(vals(lo), vals(n(0))), ""},
		{r, rng(vals(lo), vals(n(1))), `42P17@20 partition "n" would overlap partition "p0"`},
		{r, rng(vals(n(5)), vals(n(12))), `42P17@10 partition "n" would overlap partition "p0"`},
		{r, rng(vals(n(12)), vals(n(40))), `42P17@20 partition "n" would overlap partition "p1"`},
		{r, rng(vals(n(20)), vals(n(21))), `42P17@10 partition "n" would overlap partition "p1"`},
		{r, rng(vals(n(5)), vals(n(5))), `42P17@10 empty range bound specified for partition "n" (Specified lower bound (5) is greater than or equal to upper bound (5).)`},
		{r, rng(vals(hi), vals(lo)), `42P17@10 empty range bound specified for partition "n" (Specified lower bound (MAXVALUE) is greater than or equal to upper bound (MINVALUE).)`},
		{r, def(), `42P17@1 partition "n" conflicts with existing default partition "p2"`},
		{two, rng(vals(n(1), n(9)), vals(n(1), n(12))), `42P17@11 partition "n" would overlap partition "p0"`},
		{two, rng(vals(n(1), n(0)), vals(n(1), n(2))), `42P17@21 partition "n" would overlap partition "p0"`},
		{two, rng(vals(n(1), n(10)), vals(n(1), n(12))), ""},
		{l, list(n(2), n(4)), ""},
		{l, list(n(2), n(3)), `42P17@31 partition "n" would overlap partition "p0"`},
		{l, list(n(2), n(4), null), `42P17@32 partition "n" would overlap partition "p1"`},
		{l, def(), ""},
		{h, mod(8, 6), ""},
		{h, mod(4, 1), ""},
		{h, mod(16, 10), `42P17@1 partition "n" would overlap partition "p1"`},
		{h, mod(2, 0), `42P17@1 partition "n" would overlap partition "p0"`},
		{h, mod(3, 0), `42P17@0 every hash partition modulus must be a factor of the next larger modulus (The new modulus 3 is not a factor of 4, the modulus of existing partition "p0".)`},
		{h, mod(6, 0), `42P17@0 every hash partition modulus must be a factor of the next larger modulus (The new modulus 6 is not divisible by 4, the modulus of existing partition "p0".)`},
		{h, mod(12, 1), `42P17@0 every hash partition modulus must be a factor of the next larger modulus (The new modulus 12 is not divisible by 8, the modulus of existing partition "p1".)`},
	} {
		got := ""
		if err := CheckNewBound(nil, c.desc, "n", pos(c.b)); err != nil {
			e := err.(*Error)
			got = fmt.Sprintf("%s@%d %s", e.Code, e.Pos, e.Message)
			if e.Detail != "" {
				got += " (" + e.Detail + ")"
			}
		}
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.desc.Key.Format(c.b), got, c.want)
		}
	}
}

// TestRouteAgreesWithTheBounds compares the binary search with a walk over all
// bounds, on random tables.
func TestRouteAgreesWithTheBounds(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	cols := []KeyCol{intCol(), intCol()}
	for round := 0; round < 300; round++ {
		for _, st := range []Strategy{Range, List} {
			d := table(t, st, cols[:1+int(st-List)/6])
			var bounds []*Bound
			for try := 0; try < 12; try++ {
				random := func() Value {
					switch r.Intn(12) {
					case 0:
						return lo
					case 1:
						return hi
					}
					return n(int64(r.Intn(12)))
				}
				b := list(n(int64(r.Intn(12))), n(int64(r.Intn(12))))
				if st == Range {
					b = rng(nil, nil)
					for range d.Key.Cols {
						b.Lower, b.Upper = append(b.Lower, random()), append(b.Upper, random())
					}
				}
				if CheckNewBound(nil, d, "n", b) == nil {
					bounds = append(bounds, b)
					d = table(t, st, d.Key.Cols, bounds...)
					if len(d.Broken) > 0 {
						t.Fatalf("CheckNewBound accepted a bound that gives %v", d.Broken)
					}
				}
			}
			for i := 0; i < 30; i++ {
				key := vals(n(int64(r.Intn(14)-1)), n(int64(r.Intn(14)-1)))[:len(d.Key.Cols)]
				a, _ := d.Route(nil, key)
				b, _ := d.routeBroken(nil, key)
				if a != b {
					t.Fatalf("key %v: %d by search, %d by walk", key, a, b)
				}
			}
		}
	}
}

func TestInterleaved(t *testing.T) {
	one := []KeyCol{intCol()}
	for _, c := range []struct {
		bounds []*Bound
		want   string
	}{
		{[]*Bound{list(n(1), n(2)), list(n(3))}, "map[]"},
		{[]*Bound{list(n(1), n(3)), list(n(2))}, "map[0:true]"},
		{[]*Bound{list(n(1), null), list(n(2))}, "map[0:true]"},
		{[]*Bound{list(n(1)), def()}, "map[1:true]"},
	} {
		if got := fmt.Sprint(table(t, List, one, c.bounds...).Bounds.Interleaved); got != c.want {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

func TestEqual(t *testing.T) {
	one := []KeyCol{intCol()}
	a := table(t, Range, one, rng(vals(n(0)), vals(n(10))), rng(vals(n(10)), vals(hi)))
	b := table(t, Range, one, rng(vals(n(10)), vals(hi)), rng(vals(n(0)), vals(n(10))))
	c := table(t, Range, one, rng(vals(n(0)), vals(n(10))), rng(vals(n(11)), vals(hi)))
	if eq, _ := Equal(nil, a, b); !eq {
		t.Error("the order of creation matters")
	}
	if eq, _ := Equal(nil, a, c); eq {
		t.Error("different bounds are equal")
	}
}

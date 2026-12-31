package executor

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"testing"
)

// groupKeyValues are values of all kinds that a group key can have, with neighbours that
// are equal in SQL though not in their form, or nearly equal.
func groupKeyValues() []Datum {
	vals := []Datum{NullDatum, NewBoolDatum(false), NewBoolDatum(true)}
	for _, v := range []int64{0, 1, -1, 10, 100, 256, 1 << 40, math.MaxInt64, math.MinInt64} {
		vals = append(vals, NewIntDatum(v), Datum{Kind: KindTime, Int: v})
		for _, scale := range []int16{0, 1, 2, 3, 20} {
			vals = append(vals, Datum{Kind: KindNumeric, Int: v, Scale: scale})
		}
	}
	for _, s := range []string{"1", "10", "-1", "9223372036854775807", "9223372036854775808", "-9223372036854775808", "123456789012345678901234567890"} {
		m, _ := new(big.Int).SetString(s, 10)
		for _, zeros := range []int{0, 1, 2, 25} {
			long := new(big.Int).Mul(m, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(zeros)), nil))
			for _, scale := range []int{0, 1, 2, 25} {
				vals = append(vals, newNumeric(long, scale))
			}
		}
	}
	for _, s := range []string{"", " ", "a", "a ", "a  ", "A", " a", "ä", "NaN", "Infinity", "-Infinity", "0", "-0", "1", "1.0", "n", "s:a", "m:1:0", "b:t",
		"{1,2}", "{1,NULL}", `{"a"}`, "(1,a)", "(1,)", `{"a": 1}`, `{"a": 1.0}`, "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "0/16B3748", "\x01\x01a"} {
		vals = append(vals, NewStringDatum(s), NewBytesDatum([]byte(s)), Datum{Kind: KindEnum, Buf: []byte(s)}, Datum{Kind: KindEnum, Buf: []byte(s), Int: 7})
	}
	for _, b := range [][]byte{{0}, {0, 0}, {0, 's', ':'}, {1, 'a'}} {
		vals = append(vals, NewBytesDatum(b))
	}
	const day = 24 * 3600 * 1000000
	for _, m := range []int32{0, 1, -1, math.MaxInt32, math.MinInt32} {
		for _, d := range []int32{0, 30, -30, 1, math.MaxInt32, math.MinInt32} {
			for _, us := range []int64{0, day, -day, 1, -1, 30 * day, math.MaxInt64, math.MinInt64} {
				vals = append(vals, NewIntervalDatumFull(m, d, us))
			}
		}
	}
	return vals
}

// The binary keys of two values, or of two rows, are equal exactly if the text keys are.
func TestBinaryGroupKeyEqualAsText(t *testing.T) {
	vals := groupKeyValues()
	for _, trim := range []bool{false, true} {
		o := &aggregateOp{gkForms: keyForms{{trim: trim}}}
		type keys struct{ text, bin []byte }
		all := make([]keys, len(vals))
		for i := range vals {
			row := Row{vals[i]}
			all[i] = keys{o.appendGroupKey(nil, 0, []int{0}, row, false), o.appendBinaryGroupKey(nil, 0, []int{0}, rowRefs(row), false)}
		}
		same := 0
		for i, a := range all {
			for j, b := range all {
				if text, bin := bytes.Equal(a.text, b.text), bytes.Equal(a.bin, b.bin); text != bin {
					t.Fatalf("trim %v, %v and %v: text keys %q %q, binary %x %x", trim, vals[i], vals[j], a.text, b.text, a.bin, b.bin)
				} else if text && i != j {
					same++
				}
				if i != j && len(a.bin) < len(b.bin) && bytes.HasPrefix(b.bin, a.bin) {
					t.Fatalf("%v: the key %x begins with %x of %v", vals[j], b.bin, a.bin, vals[i])
				}
			}
		}
		if same < 100 {
			t.Fatalf("only %d pairs are equal", same)
		}
	}

	rng := rand.New(rand.NewSource(8))
	forms := keyForms{{trim: true}, {}, {trim: true}, {}}
	o := &aggregateOp{gkForms: forms}
	sets := [][]int{nil, {0}, {1}, {0, 1}, {1, 2}, {0, 1, 2, 3}}
	for _, multi := range []bool{false, true} {
		byText, byBin := map[string]string{}, map[string]string{}
		merged := 0
		for range 60000 {
			row := make(Row, 4)
			for i := range row {
				row[i] = vals[rng.Intn(len(vals))]
				if rng.Intn(2) == 0 {
					row[i] = vals[rng.Intn(40)]
				}
			}
			si := rng.Intn(len(sets))
			if !multi {
				si = 5
			}
			text := string(o.appendGroupKey(nil, si, sets[si], row, multi))
			bin := string(o.appendBinaryGroupKey(nil, si, sets[si], rowRefs(row), multi))
			if was, ok := byText[text]; ok && was != bin {
				t.Fatalf("set %d, row %v: text key %q has the binary keys %x and %x", si, row, text, was, bin)
			} else if ok {
				merged++
			}
			if was, ok := byBin[bin]; ok && was != text {
				t.Fatalf("set %d, row %v: binary key %x has the text keys %q and %q", si, row, bin, was, text)
			}
			byText[text], byBin[bin] = bin, text
		}
		if merged < 100 {
			t.Fatalf("only %d rows with a known key", merged)
		}
	}
}

func rowRefs(row Row) []*Datum {
	refs := make([]*Datum, len(row))
	for i := range row {
		refs[i] = &row[i]
	}
	return refs
}

// The table finds each group by its key, and no other, also after it has grown and after
// a key that is not an integer. The hash of an integer stays the same then.
func TestGroupTable(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	o := &aggregateOp{}
	for name, key := range map[string]func(i int) Datum{
		"integers": func(int) Datum { return NewIntDatum(int64(rng.Intn(30000)) << 40) },
		"a fraction later": func(i int) Datum {
			return Datum{Kind: KindNumeric, Int: int64(rng.Intn(20000)), Scale: int16(i / 40000)}
		},
		"strings": func(int) Datum { return NewStringDatum(fmt.Sprint("key", rng.Intn(20000))) },
		"extremes": func(int) Datum {
			return NewIntDatum([]int64{0, -1, 1, math.MinInt64, math.MaxInt64, math.MaxInt64 - 1}[rng.Intn(6)])
		},
	} {
		table, want, hashes := newGroupTable(true), map[string]*groupRuntime{}, map[string]uint32{}
		for i := range 80000 {
			vals := Row{key(i)}
			e := table.find(o, 0, []int{0}, rowRefs(vals), false)
			text := datumKey(vals[0])
			switch g := want[text]; {
			case g == nil && e == nil:
				g = &groupRuntime{}
				if e = table.add(g); e.g != g {
					t.Fatalf("%s: another group was added", name)
				}
				want[text], hashes[text] = g, table.hash()
			case e == nil || e.g != g:
				t.Fatalf("%s, row %d, key %s: the wrong group", name, i, text)
			case table.hash() != hashes[text]:
				t.Fatalf("%s, row %d, key %s: another hash", name, i, text)
			}
		}
		if table.n != len(want) || 3*table.n > 2*len(table.entries) {
			t.Errorf("%s: %d groups in %d entries, not %d", name, table.n, len(table.entries), len(want))
		}
	}
}

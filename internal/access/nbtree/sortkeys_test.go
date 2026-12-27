package nbtree

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/storage"
)

var enumPlaces = []uint64{3, 1, 0, 5, 2, 4}

func enumLike(a, b []byte) int { return cmp.Compare(enumPlaces[a[0]], enumPlaces[b[0]]) }

func enumRank(known int) func() func([]byte) (uint64, bool) {
	return func() func([]byte) (uint64, bool) {
		return func(v []byte) (uint64, bool) { return enumPlaces[v[0]], int(v[0]) < known }
	}
}

// A sort with abbreviated keys gives the order of the comparator alone.
func TestSortBulkEntriesOrder(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	short := func(b []byte) []byte {
		if len(b) < 127 {
			return append([]byte{byte(len(b)+1)<<1 | 1}, b...)
		}
		return append(binary.LittleEndian.AppendUint32(nil, uint32(len(b)+4)<<2), b...)
	}
	text := func() []byte {
		b := make([]byte, rnd.Intn(14))
		for i := range b {
			b[i] = "ab \x00\xff"[rnd.Intn(5)]
		}
		return b
	}
	numeric := func() []byte {
		s := fmt.Sprintf("%.*f", rnd.Intn(12), rnd.NormFloat64()*[]float64{1e-9, 1, 1e4, 1e12, 1e30}[rnd.Intn(5)])
		switch rnd.Intn(30) {
		case 0:
			s = []string{"NaN", "Infinity", "-Infinity", "0", "0.00"}[rnd.Intn(5)]
		case 1:
			s = []string{"-", ""}[rnd.Intn(2)] + "1" + fmt.Sprintf("%0*d", 300+rnd.Intn(80), rnd.Intn(3))
		case 2:
			s = []string{"-", ""}[rnd.Intn(2)] + "0." + fmt.Sprintf("%0*d", 150+rnd.Intn(80), 1+rnd.Intn(3))
		case 3, 4, 5:
			s = fmt.Sprint(rnd.Intn(5) - 2)
		}
		body, err := nodes.NumericBodyFromText(s)
		if err != nil {
			t.Fatal(s, err)
		}
		return short(body)
	}
	fixed := func(n int) func() []byte {
		return func() []byte {
			v := uint64(rnd.Int63()>>(rnd.Intn(63))) * uint64(1-2*rnd.Intn(2))
			return binary.LittleEndian.AppendUint64(nil, v)[:n]
		}
	}
	varlena := PGIndexAttr{Len: -1, AlignBy: 4, Storage: 'x'}
	for name, c := range map[string]struct {
		att   PGKeyAttr
		value func() []byte
	}{
		"numeric": {PGKeyAttr{PGIndexAttr: varlena, Compare: PGCompareNumeric, Abbrev: PGAbbrevNumeric}, numeric},
		"text":    {PGKeyAttr{PGIndexAttr: varlena, Compare: PGCompareTextC, Abbrev: PGAbbrevText}, func() []byte { return short(text()) }},
		"bpchar":  {PGKeyAttr{PGIndexAttr: varlena, Compare: PGCompareBpcharC, Abbrev: PGAbbrevBpchar}, func() []byte { return short(text()) }},
		"uuid": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 16, AlignBy: 1}, Compare: PGCompareUUID, Abbrev: PGAbbrevUUID}, func() []byte {
			b := make([]byte, 16)
			b[rnd.Intn(16)] = byte(rnd.Intn(256))
			return b
		}},
		"rank": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 4, ByVal: true, AlignBy: 4}, Compare: enumLike, Rank: enumRank(6)}, func() []byte { return []byte{byte(rnd.Intn(6)), 0, 0, 0} }},
		"hole": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 4, ByVal: true, AlignBy: 4}, Compare: enumLike, Rank: enumRank(5)}, func() []byte { return []byte{byte(rnd.Intn(6)), 0, 0, 0} }}, // a value without a number
		"int2": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 2, ByVal: true, AlignBy: 2}, Compare: PGCompareInt2, IntWidth: 2}, fixed(2)},
		"int4": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 4, ByVal: true, AlignBy: 4}, Compare: PGCompareInt4, IntWidth: 4}, fixed(4)},
		"int8": {PGKeyAttr{PGIndexAttr: PGIndexAttr{Len: 8, ByVal: true, AlignBy: 8}, Compare: PGCompareInt8, IntWidth: 8}, fixed(8)},
	} {
		for option := range 4 {
			att := c.att
			att.Desc, att.NullsFirst = option&1 != 0, option&2 != 0
			desc := &PGIndexKeyDesc{Attrs: []PGKeyAttr{att}}
			var entries []BulkEntry
			for i := range 4000 {
				ptr := storage.ItemPointer{Block: storage.BlockNumber(i / 100), Offset: uint16(i%100 + 1)}
				null := rnd.Intn(20) == 0
				var v []byte
				if !null {
					v = c.value()
				}
				key, err := FormPGIndexTuple(desc.Physical(), [][]byte{v}, []bool{null}, ptr)
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, BulkEntry{Key: key, Ptr: ptr})
			}
			rnd.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
			want := slices.Clone(entries)
			slices.SortFunc(want, func(a, b BulkEntry) int {
				res, err := ComparePGIndexTuples(desc, a.Key, b.Key)
				if err != nil {
					t.Fatal(err)
				}
				return res
			})
			SortBulkEntries(desc, entries)
			for i := range want {
				if entries[i].Ptr != want[i].Ptr {
					t.Errorf("%s desc=%v nullsFirst=%v: another order from entry %d", name, att.Desc, att.NullsFirst, i)
					break
				}
			}
		}
	}
}

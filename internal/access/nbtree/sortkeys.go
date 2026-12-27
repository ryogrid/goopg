package nbtree

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"

	"github.com/goopg/goopg/internal/storage"
)

// SortBulkEntries sorts the entries of an index build into index order, equal
// keys by TID. A nil desc stands for keys that are ordered by their bytes.
func SortBulkEntries(desc *PGIndexKeyDesc, entries []BulkEntry) {
	sortByKey(indexFormat{desc: desc}, entries, func(e *BulkEntry) ([]byte, storage.ItemPointer) { return e.Key, e.Ptr })
}

// sortKey is what a sort looks at: mostly abbrev alone decides.
type sortKey struct {
	abbrev uint64
	key    []byte
	ptr    storage.ItemPointer
	at     int
}

func sortByKey[T any](f indexFormat, items []T, key func(*T) ([]byte, storage.ItemPointer)) {
	compare := func(aKey, bKey []byte, a, b storage.ItemPointer) int {
		if c := f.compare(aKey, bKey); c != 0 {
			return c
		}
		return compareItemPointers(a, b)
	}
	// A build with a uniqueness check has them in order already.
	sorted := true
	for i := 1; i < len(items) && sorted; i++ {
		aKey, a := key(&items[i-1])
		bKey, b := key(&items[i])
		sorted = compare(aKey, bKey, a, b) <= 0
	}
	if sorted {
		return
	}
	abbrev, exact := f.abbreviation()
	keys := make([]sortKey, len(items))
	for i := range items {
		k, ptr := key(&items[i])
		keys[i] = sortKey{0, k, ptr, i}
		if abbrev == nil {
			continue
		}
		var ok bool
		if keys[i].abbrev, ok = abbrev(k); !ok {
			abbrev, exact = nil, false
			for j := range i + 1 {
				keys[j].abbrev = 0
			}
		}
	}
	slices.SortFunc(keys, func(a, b sortKey) int {
		if a.abbrev != b.abbrev {
			return cmp.Compare(a.abbrev, b.abbrev)
		}
		if exact {
			return compareItemPointers(a.ptr, b.ptr)
		}
		return compare(a.key, b.key, a.ptr, b.ptr)
	})
	out := make([]T, len(items))
	for i := range keys {
		out[i] = items[keys[i].at]
	}
	copy(items, out)
}

// abbreviation gives the abbreviated key of the first attribute, or nil. Two keys
// whose abbreviations are equal have to be compared unless they are exact.
func (f indexFormat) abbreviation() (abbrev func(key []byte) (x uint64, ok bool), exact bool) {
	if !f.tupleKeys() {
		return func(key []byte) (uint64, bool) { return abbrevBytes(key), true }, false
	}
	att := &f.desc.Attrs[0]
	var value func([]byte) (uint64, bool)
	switch {
	case att.Rank != nil:
		value = att.Rank()
	case att.IntWidth == 0 && att.Abbrev == nil:
		return nil, false
	}
	// The numbers of an int8 can be those of NULL.
	exact = len(f.desc.Attrs) == 1 && (att.Rank != nil || att.IntWidth == 2 || att.IntWidth == 4)
	return func(key []byte) (uint64, bool) { return abbrevAttr(att, value, key) }, exact
}

func abbrevAttr(att *PGKeyAttr, value func([]byte) (uint64, bool), key []byte) (x uint64, ok bool) {
	var w pgIndexTupleWalk
	if w.init(key) != nil {
		return 0, false
	}
	v, null, err := w.next(0, att.PGIndexAttr)
	switch {
	case err != nil:
		return 0, false
	case null && att.NullsFirst:
		return 0, true
	case null:
		return math.MaxUint64, true
	}
	switch {
	case value != nil:
		if x, ok = value(v); !ok {
			return 0, false
		}
		x++ // 0 is NULL
	case att.IntWidth == 0:
		x = att.Abbrev(v)
	case att.IntWidth == 2:
		x = uint64(int64(int16(binary.LittleEndian.Uint16(v)))) ^ 1<<63
	case att.IntWidth == 4:
		x = uint64(int64(int32(binary.LittleEndian.Uint32(v)))) ^ 1<<63
	default:
		x = binary.LittleEndian.Uint64(v) ^ 1<<63
	}
	if att.Desc {
		x = ^x
	}
	return x, true
}

func abbrevBytes(b []byte) uint64 {
	if len(b) >= 8 {
		return binary.BigEndian.Uint64(b)
	}
	var first [8]byte
	copy(first[:], b)
	return binary.BigEndian.Uint64(first[:])
}

// PGAbbrevText belongs to PGCompareTextC and PGCompareBytea.
func PGAbbrevText(v []byte) uint64 {
	p, _ := pgVarlenaPayload(v)
	return abbrevBytes(p)
}

// PGAbbrevBpchar belongs to PGCompareBpcharC.
func PGAbbrevBpchar(v []byte) uint64 {
	p, _ := pgVarlenaPayload(v)
	return abbrevBytes(bcTruelen(p))
}

// PGAbbrevUUID belongs to PGCompareUUID.
func PGAbbrevUUID(v []byte) uint64 { return abbrevBytes(v) }

// PGAbbrevNumeric belongs to PGCompareNumeric: the weight and the first four
// digits, as in numeric_abbrev_convert_var.
func PGAbbrevNumeric(v []byte) uint64 {
	const zero = 1 << 63
	n, ok := decodeNumericParts(v)
	switch {
	case !ok:
		return zero
	case n.special == numNInf:
		return 0
	case n.special != 0:
		return math.MaxUint64
	}
	var x uint64
	switch {
	case n.ndig() == 0 || n.weight < -44:
		return zero
	case n.weight > 83:
		x = zero - 1
	default:
		x = uint64(n.weight+44) << 56
		for i := range min(n.ndig(), 4) {
			x |= uint64(n.dig(i)) << (42 - 14*i)
		}
	}
	if n.negative {
		return zero - x
	}
	return zero + x
}

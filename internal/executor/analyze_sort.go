package executor

import (
	"cmp"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// statGroup is the values of a sample that are equal.
type statGroup struct {
	val   Datum // the first one of the sample
	count int
	rank  int // position of the first one among the sorted values
}

// statKey is a value that ANALYZE sorts: an image whose order is that of the value, and
// its position in the sample. Unequal images of text can be of unequal values only, equal
// ones need a comparison.
type statKey struct {
	image uint64
	pos   int32
}

// signedImage has the order of v.
func signedImage(v int64) uint64 { return uint64(v) ^ 1<<63 }

// statKeys are the images of values. texts is not nil if equal images need a comparison
// of the texts. ok is false if a value has no image; the comparison of its type is needed.
func statKeys(values []Datum, colType catalog.Type) (keys []statKey, texts []string, ok bool) {
	kind := values[0].Kind
	scale := int16(0) // of numeric values
	switch kind {
	case KindInt, KindTime:
	case KindNumeric:
		for i := range values {
			if values[i].Kind == KindNumeric {
				scale = max(scale, values[i].Scale)
			}
		}
		if scale > 18 {
			return nil, nil, false
		}
	case KindString:
		if !isCharacterStringType(colType) {
			return nil, nil, false
		}
		texts = make([]string, len(values))
	default:
		return nil, nil, false
	}
	var powers [19]int64
	powers[0] = 1
	for i := 1; i < len(powers); i++ {
		powers[i] = powers[i-1] * 10
	}
	blankPadded := bpcharCatalogType(colType)
	keys = make([]statKey, len(values))
	for i := range values {
		d := &values[i]
		if d.Kind != kind {
			return nil, nil, false
		}
		k := &keys[i]
		k.pos = int32(i)
		switch kind {
		case KindInt:
			k.image = signedImage(d.Int)
		case KindTime:
			if d.TimeTZOffsetSecs() != 0 {
				return nil, nil, false
			}
			k.image = signedImage(d.Int)
		case KindNumeric:
			if isBigNumeric(*d) || d.Scale < 0 {
				return nil, nil, false
			}
			m, p := d.NumericMantissaValue(), powers[scale-d.Scale]
			if m == math.MinInt64 {
				return nil, nil, false
			}
			if hi, lo := bits.Mul64(uint64(max(m, -m)), uint64(p)); hi != 0 || lo > math.MaxInt64 {
				return nil, nil, false
			}
			k.image = signedImage(m * p)
		case KindString:
			s := d.StringValue()
			if blankPadded {
				s = bcTrimRight(s) // bpcharcmp and hashbpchar do not see the padding
			}
			texts[i] = s
			var b [8]byte
			copy(b[:], s)
			k.image = binary.BigEndian.Uint64(b[:])
		}
	}
	return keys, texts, true
}

// sortStatKeys sorts as compare_scalars does, equal values by their position, and returns
// the groups of equal values in the order of the values.
func sortStatKeys(values []Datum, keys []statKey, texts []string) []statGroup {
	equal := func(a, b statKey) bool {
		return a.image == b.image && (texts == nil || texts[a.pos] == texts[b.pos])
	}
	if texts == nil {
		slices.SortFunc(keys, func(a, b statKey) int {
			if a.image != b.image {
				return cmp.Compare(a.image, b.image)
			}
			return int(a.pos) - int(b.pos)
		})
	} else {
		slices.SortFunc(keys, func(a, b statKey) int {
			if a.image != b.image {
				return cmp.Compare(a.image, b.image)
			}
			if c := strings.Compare(texts[a.pos], texts[b.pos]); c != 0 {
				return c
			}
			return int(a.pos) - int(b.pos)
		})
	}
	var groups []statGroup
	for i, k := range keys {
		if i == 0 || !equal(keys[i-1], k) {
			groups = append(groups, statGroup{val: values[k.pos], rank: i})
		}
		groups[len(groups)-1].count++
	}
	return groups
}

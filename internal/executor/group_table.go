package executor

import (
	"encoding/binary"
	"math/big"
	"math/bits"
	"unsafe"
)

// The first byte of a column in the key of a group.
const (
	groupKeyNull byte = iota
	groupKeyFalse
	groupKeyTrue
	groupKeyInt     // 8 bytes
	groupKeyDecimal // 2 bytes of scale and 8 of mantissa, which does not end in 0
	groupKeyBig     // the same with a longer mantissa: scale, length, sign and digits
	groupKeyString  // length and bytes
	groupKeyBytes   // length and bytes
	groupKeyTime    // 8 bytes
	groupKeyTimeTZ  // 8 bytes and 4 of the zone, which is not UTC
	groupKeyOther   // length and the text of datumKey
)

// appendBinaryGroupKey appends the key of a row in grouping set si, which has the columns
// set. Two of these keys are equal exactly if those of appendGroupKey are: each column has
// a tag and a length that follows from it, so that no two rows give the same bytes by chance.
func (o *aggregateOp) appendBinaryGroupKey(buf []byte, si int, set []int, vals []*Datum, multiSet bool) []byte {
	if multiSet {
		buf = binary.AppendUvarint(buf, uint64(si))
	}
	for _, ci := range set {
		v := vals[ci]
		if ci < len(o.gkForms) && v.Kind == KindString {
			if o.gkForms[ci].trim {
				buf = appendGroupKeyText(buf, groupKeyString, bcTrimRight(v.StringValue()))
				continue
			}
			formed := o.gkForms[ci].of(o.ctx, *v)
			v = &formed
		}
		buf = appendBinaryDatumKey(buf, v)
	}
	return buf
}

// appendBinaryDatumKey is appendDatumKey in binary form.
func appendBinaryDatumKey(buf []byte, d *Datum) []byte {
	switch d.Kind {
	case KindNull:
		return append(buf, groupKeyNull)
	case KindBool:
		if d.BoolValue() {
			return append(buf, groupKeyTrue)
		}
		return append(buf, groupKeyFalse)
	case KindInt:
		return appendGroupKeyInt(buf, d.Int)
	case KindNumeric:
		if d.Flags&flagBigNumeric != 0 {
			return appendBinaryBigNumericKey(buf, numericMant(*d), int(d.Scale))
		}
		return appendBinaryNumericKey(buf, d.NumericMantissaValue(), int(d.Scale))
	case KindString:
		return appendGroupKeyText(buf, groupKeyString, d.StringValue())
	case KindEnum: // as the label, see datumKey
		return appendGroupKeyText(buf, groupKeyString, string(d.Buf))
	case KindBytes:
		b := d.BytesValue()
		buf = binary.AppendUvarint(append(buf, groupKeyBytes), uint64(len(b)))
		return append(buf, b...)
	case KindTime:
		if zone := d.TimeTZOffsetSecs(); zone != 0 {
			buf = binary.LittleEndian.AppendUint64(append(buf, groupKeyTimeTZ), uint64(d.Int))
			return binary.LittleEndian.AppendUint32(buf, uint32(zone))
		}
		return binary.LittleEndian.AppendUint64(append(buf, groupKeyTime), uint64(d.Int))
	}
	return appendGroupKeyText(buf, groupKeyOther, datumKey(*d))
}

func appendGroupKeyInt(buf []byte, v int64) []byte {
	return binary.LittleEndian.AppendUint64(append(buf, groupKeyInt), uint64(v))
}

func appendGroupKeyText(buf []byte, tag byte, s string) []byte {
	buf = binary.AppendUvarint(append(buf, tag), uint64(len(s)))
	return append(buf, s...)
}

func appendBinaryNumericKey(buf []byte, mantissa int64, scale int) []byte {
	if mantissa == 0 {
		scale = 0
	}
	for scale > 0 && mantissa%10 == 0 {
		mantissa /= 10
		scale--
	}
	if scale == 0 {
		return appendGroupKeyInt(buf, mantissa)
	}
	buf = binary.LittleEndian.AppendUint16(append(buf, groupKeyDecimal), uint16(scale))
	return binary.LittleEndian.AppendUint64(buf, uint64(mantissa))
}

func appendBinaryBigNumericKey(buf []byte, m *big.Int, scale int) []byte {
	m, scale = stripBigNumeric(m, scale)
	if m.IsInt64() {
		return appendBinaryNumericKey(buf, m.Int64(), scale)
	}
	buf = binary.LittleEndian.AppendUint16(append(buf, groupKeyBig), uint16(scale))
	digits := m.Text(62)
	buf = binary.AppendUvarint(buf, uint64(len(digits)))
	return append(buf, digits...)
}

// groupTable finds the groups of a hashed aggregation, as the simplehash table of
// execGrouping.c does: linear probing in an array of a power of two. As long as the only
// key is an integer, the entry has it (datumToInt64Key). Otherwise it has the hash of the
// binary key, which is in the group.
type groupTable struct {
	entries []groupTableEntry
	shift   uint
	n       int
	ints    bool

	word uint64 // of the last key that find was asked for
	key  []byte // the same in binary form, except for an integer
	keys []byte // free memory for the keys of the groups
}

type groupTableEntry struct {
	word  uint64        // the integer or the hash
	g     *groupRuntime // nil if the entry is free
	plain *plainAggState
}

func newGroupTable(ints bool) *groupTable {
	t := &groupTable{ints: ints}
	t.resize(64)
	return t
}

// find returns the group of a row in grouping set si, or nil.
func (t *groupTable) find(o *aggregateOp, si int, set []int, vals []*Datum, multiSet bool) *groupTableEntry {
	if t.ints {
		v := vals[set[0]]
		k, ok := v.Int, v.Kind == KindInt
		if !ok {
			k, ok = datumToInt64Key(*v)
		}
		if ok {
			t.word = uint64(k)
			for i, mask := t.slot(t.word), len(t.entries)-1; ; i = (i + 1) & mask {
				if e := &t.entries[i]; e.g == nil {
					return nil
				} else if e.word == t.word {
					return e
				}
			}
		}
		t.keysAreBytes()
	}
	t.key = o.appendBinaryGroupKey(t.key[:0], si, set, vals, multiSet)
	t.word = hashGroupKey(t.key)
	for i, mask := t.slot(t.word), len(t.entries)-1; ; i = (i + 1) & mask {
		if e := &t.entries[i]; e.g == nil {
			return nil
		} else if e.word == t.word && e.g.key == string(t.key) {
			return e
		}
	}
}

// add adds a group for the last key that find has not found.
func (t *groupTable) add(g *groupRuntime) *groupTableEntry {
	if t.n++; 3*t.n > 2*len(t.entries) {
		t.resize(2 * len(t.entries))
	}
	if !t.ints {
		g.key = t.keep(t.key)
	}
	return t.place(groupTableEntry{t.word, g, g.plain})
}

// hash is that of the last key, the same whether the table has integers or not.
func (t *groupTable) hash() uint32 {
	if t.ints {
		t.key = appendGroupKeyInt(t.key[:0], int64(t.word))
		return uint32(hashGroupKey(t.key) >> 32)
	}
	return uint32(t.word >> 32)
}

func (t *groupTable) slot(word uint64) int {
	return int(intKeySlot(word, t.shift))
}

// intKeySlot gives 8 successive integers entries side by side: neighbours often come together,
// as the rows of an order do in lineitem. The rest is mixed twice, as the products of some
// strides with one number are neighbours too, and make long chains. The table has 1<<(64-shift)
// entries, at least 8.
func intKeySlot(word uint64, shift uint) uint64 {
	return mixGroupKey(word>>3)*0x9E3779B97F4A7C15>>shift ^ word&7
}

func (t *groupTable) place(e groupTableEntry) *groupTableEntry {
	i, mask := t.slot(e.word), len(t.entries)-1
	for t.entries[i].g != nil {
		i = (i + 1) & mask
	}
	t.entries[i] = e
	return &t.entries[i]
}

func (t *groupTable) resize(size int) {
	old := t.entries
	t.entries = make([]groupTableEntry, size)
	t.shift = uint(64 - bits.TrailingZeros(uint(size)))
	for _, e := range old {
		if e.g != nil {
			t.place(e)
		}
	}
}

// keysAreBytes changes to binary keys, as there is one that is not an integer.
func (t *groupTable) keysAreBytes() {
	for i := range t.entries {
		if e := &t.entries[i]; e.g != nil {
			t.key = appendGroupKeyInt(t.key[:0], int64(e.word))
			e.g.key, e.word = t.keep(t.key), hashGroupKey(t.key)
		}
	}
	t.ints = false
	t.resize(len(t.entries))
}

// keep copies a key to memory that many keys share.
func (t *groupTable) keep(key []byte) string {
	if len(key) == 0 {
		return ""
	}
	if len(key) > len(t.keys) {
		t.keys = make([]byte, max(min(16*t.n, 64<<10), 512, len(key)))
	}
	k := t.keys[:len(key)]
	t.keys = t.keys[len(key):]
	copy(k, key)
	return unsafe.String(&k[0], len(k))
}

// hashGroupKey takes 8 bytes at a time and mixes them by the two halves of a product.
func hashGroupKey(key []byte) uint64 {
	h := uint64(len(key)) ^ 0xA0761D6478BD642F
	for ; len(key) > 8; key = key[8:] {
		h = mixGroupKey(h ^ binary.LittleEndian.Uint64(key))
	}
	var last uint64
	if len(key) == 8 {
		last = binary.LittleEndian.Uint64(key)
	} else {
		for i, c := range key {
			last |= uint64(c) << (8 * i)
		}
	}
	return mixGroupKey(h ^ last)
}

func mixGroupKey(h uint64) uint64 {
	hi, lo := bits.Mul64(h, 0xE7037ED1A0B428DB)
	return hi ^ lo
}

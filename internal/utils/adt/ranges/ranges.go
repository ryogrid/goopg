// Package ranges has the stored form of the range and multirange types
// (range_serialize in rangetypes.c, write_multirange_data in multirangetypes.c)
// and the text of a range.
package ranges

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// The flags of a range (rangetypes.h).
const (
	Empty byte = 0x01
	LbInc byte = 0x02
	UbInc byte = 0x04
	LbInf byte = 0x08
	UbInf byte = 0x10
)

func HasLower(flags byte) bool { return flags&(Empty|LbInf) == 0 }
func HasUpper(flags byte) bool { return flags&(Empty|UbInf) == 0 }

// Part is a stored range, or one of a multirange. All offsets count from behind the OID
// of the type, which is aligned for any type. Bounds has
// the bounds that exist, as the attributes of a tuple.
type Part struct {
	Flags  byte
	Bounds []byte
}

// Bitmap says as the null bitmap of a tuple which of the bounds, lower and upper, exist.
func (p *Part) Bitmap() (b byte) {
	if HasLower(p.Flags) {
		b = 1
	}
	if HasUpper(p.Flags) {
		b |= 2
	}
	return b
}

const (
	itemOffset    = 0x80000000 // the item is an offset, not a length
	offsetStride  = 4
	flagsMask     = Empty | LbInc | UbInc | LbInf | UbInf
	maxRangeCount = 1 << 27
)

// Read gives the ranges of a stored value of a type with that OID, without its length.
// align is that of the subtype.
func Read(value []byte, multi bool, oid uint32, align int) ([]Part, error) {
	bad := fmt.Errorf("invalid range value")
	if len(value) < 5 {
		return nil, bad
	}
	if got := binary.LittleEndian.Uint32(value); got != oid {
		return nil, fmt.Errorf("a range value has the type OID %d, not %d", got, oid)
	}
	value = value[4:]
	if !multi {
		flags := value[len(value)-1]
		if flags&^flagsMask != 0 {
			return nil, bad
		}
		return []Part{{Flags: flags, Bounds: value[:len(value)-1]}}, nil
	}
	if len(value) < 4 {
		return nil, bad
	}
	n := int(binary.LittleEndian.Uint32(value))
	if n == 0 {
		return nil, nil
	}
	if n > maxRangeCount || len(value) < 4+4*(n-1)+n {
		return nil, bad
	}
	flags := value[4+4*(n-1):]
	bounds := value[min(alignUp(4+4*(n-1)+n, align), len(value)):]
	parts := make([]Part, n)
	at := 0
	for i := range parts {
		prev := at
		if i > 0 {
			item := int(binary.LittleEndian.Uint32(value[4*i:]))
			if at += item; item&itemOffset != 0 {
				at = item &^ itemOffset
			}
		}
		if at < prev || at > len(bounds) || flags[i]&^flagsMask != 0 {
			return nil, bad
		}
		if i > 0 {
			parts[i-1].Bounds = bounds[prev:at]
		}
		parts[i] = Part{Flags: flags[i], Bounds: bounds[at:]}
	}
	return parts, nil
}

// Write is the reverse of Read, with a length of four bytes.
func Write(parts []Part, multi bool, oid uint32, align int) []byte {
	out := binary.LittleEndian.AppendUint32(make([]byte, 4, 64), oid)
	if !multi {
		out = append(append(out, parts[0].Bounds...), parts[0].Flags)
	} else {
		n := len(parts)
		out = binary.LittleEndian.AppendUint32(out, uint32(n))
		at, prev := 0, 0
		for i := 1; i < n; i++ {
			at = alignUp(at+len(parts[i-1].Bounds), align)
			if i%offsetStride == 0 {
				out = binary.LittleEndian.AppendUint32(out, uint32(at)|itemOffset)
			} else {
				out = binary.LittleEndian.AppendUint32(out, uint32(at-prev))
			}
			prev = at
		}
		for i := range parts {
			out = append(out, parts[i].Flags)
		}
		out = pad(out, align)
		for i := range parts {
			out = pad(append(out, parts[i].Bounds...), align)
		}
	}
	binary.LittleEndian.PutUint32(out, uint32(len(out))<<2)
	return out
}

func alignUp(n, align int) int { return (n + align - 1) &^ (align - 1) }

func pad(b []byte, align int) []byte {
	for len(b)%align != 0 {
		b = append(b, 0)
	}
	return b
}

// AppendText is range_deparse.
func AppendText(out []byte, flags byte, lower, upper string) []byte {
	if flags&Empty != 0 {
		return append(out, "empty"...)
	}
	open, end := byte('('), byte(')')
	if flags&LbInc != 0 {
		open = '['
	}
	if flags&UbInc != 0 {
		end = ']'
	}
	if out = append(out, open); HasLower(flags) {
		out = appendBound(out, lower)
	}
	if out = append(out, ','); HasUpper(flags) {
		out = appendBound(out, upper)
	}
	return append(out, end)
}

// appendBound is range_bound_escape.
func appendBound(out []byte, s string) []byte {
	if s != "" && !strings.ContainsAny(s, "\"\\()[], \t\n\v\f\r") {
		return append(out, s...)
	}
	out = append(out, '"')
	for i := range len(s) {
		if s[i] == '"' || s[i] == '\\' {
			out = append(out, s[i])
		}
		out = append(out, s[i])
	}
	return append(out, '"')
}

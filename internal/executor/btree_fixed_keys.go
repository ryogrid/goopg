package executor

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/access/nbtree"
)

// B-tree keys for macaddr, macaddr8, pg_lsn, xid8 and tid (M0150-0043). Each
// reproduces the ordering of the type's default btree operator class in
// PostgreSQL 18.3:
//
//	macaddr  (macaddr_cmp, mac.c)    — the six bytes in order. The stored
//	         value is macaddr_out's canonical text, fixed-width lower-case hex
//	         ("08:00:2b:01:02:03"), whose byte order is the bytes' order, so the
//	         key is the varchar key of that text (as for uuid).
//	macaddr8 (macaddr8_cmp, mac8.c)  — the same with eight bytes.
//	pg_lsn   (pg_lsn_cmp, pg_lsn.c)  — UNSIGNED 64-bit compare.
//	xid8     (xid8cmp, xid.c)        — UNSIGNED 64-bit compare.
//	tid      (bttidcmp, tid.c)       — block number, then offset number, both
//	         unsigned (ItemPointerCompare).
//
// An unsigned 64-bit value u is keyed as the int8 key of u with the sign bit
// flipped, which maps 0..2^64-1 monotonically onto the int64 range. A tid is
// keyed as the int8 key of block<<16 | offset, which is non-negative and
// orders by block first.
//
// M0150-0144 adds:
//
//	bit, varbit (bitcmp, varbit.c) — memcmp of the bytes over the shorter
//	         length, then the bit length. The stored value is the '0'/'1' digit
//	         text, and the text's lexicographic order is the same order (a
//	         shorter string that is a prefix is less, as a shorter bit string
//	         whose bytes match is), so the key is the varchar key of the digits.
//	oidvector (btoidvectorcmp, oid.c) — the element count first, then the
//	         elements as unsigned 32-bit values: count and elements big-endian.
//	int2vector (btarraycmp over array_ops; int2vector has no opclass of its
//	         own) — the elements in order, a prefix being less: each element is
//	         0x01 then its int2 key, and the key ends with 0x00.

func isFixedBTreeKeyType(name string) bool {
	switch name {
	case "macaddr", "macaddr8", "pg_lsn", "xid8", "tid",
		"bit", "varbit", "bit varying", "oidvector", "int2vector":
		return true
	}
	return false
}

const unsignedKeyFlip = uint64(1) << 63

func unsignedBTreeKey(u uint64) []byte { return nbtree.EncodeInt8(int64(u ^ unsignedKeyFlip)) }

func invalidKeyInput(typ, s string, pos int) *ExecError {
	return &ExecError{Code: "22P02", Pos: pos,
		Message: fmt.Sprintf("invalid input syntax for type %s: \"%s\"", typ, s)}
}

// encodeFixedBTreeKey is encodeScalarBTreeKey's arm for these types; a string
// probe (an unknown literal) goes through the type's input function first, so
// '08-00-2b-01-02-03' finds the row stored as 08:00:2b:01:02:03.
func encodeFixedBTreeKey(v Datum, typ string, pos int) (key []byte, handled bool, encErr *ExecError) {
	switch typ {
	case "macaddr":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not macaddr at runtime"}
		}
		a, b, c, d, e, f, err := parseMacaddrLiteral(v.StringValue())
		if err != nil {
			return nil, true, err
		}
		return nbtree.EncodeVarchar([]byte(macaddrCanonicalText(a, b, c, d, e, f))), true, nil
	case "macaddr8":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not macaddr8 at runtime"}
		}
		a, b, c, d, e, f, g, h, err := parseMacaddr8Literal(v.StringValue())
		if err != nil {
			return nil, true, err
		}
		return nbtree.EncodeVarchar([]byte(macaddr8CanonicalText(a, b, c, d, e, f, g, h))), true, nil
	case "pg_lsn":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not pg_lsn at runtime"}
		}
		u, err := parsePgLSN(strings.TrimSpace(v.StringValue()))
		if err != nil {
			return nil, true, invalidKeyInput("pg_lsn", v.StringValue(), pos)
		}
		return unsignedBTreeKey(u), true, nil
	case "xid8":
		switch v.Kind {
		case KindInt:
			return unsignedBTreeKey(uint64(v.Int)), true, nil
		case KindString:
			u, err := parseXid8(strings.TrimSpace(v.StringValue()))
			if err != nil {
				return nil, true, invalidKeyInput("xid8", v.StringValue(), pos)
			}
			return unsignedBTreeKey(u), true, nil
		}
		return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not xid8 at runtime"}
	case "tid":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not tid at runtime"}
		}
		block, offset, ok := parseTidInput(strings.TrimSpace(v.StringValue()))
		if !ok {
			return nil, true, invalidKeyInput("tid", v.StringValue(), pos)
		}
		return nbtree.EncodeInt8(int64(block)<<16 | int64(offset)), true, nil
	case "bit", "varbit", "bit varying":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not a bit string at runtime"}
		}
		digits := v.StringValue()
		if strings.Trim(digits, "01") != "" { // an unknown literal: bit_in first
			d, err := scanBitInput(digits)
			if err != nil {
				err.Pos = pos
				return nil, true, err
			}
			digits = d
		}
		return nbtree.EncodeVarchar([]byte(digits)), true, nil
	case "oidvector", "int2vector":
		if v.Kind != KindString {
			return nil, true, &ExecError{Code: "42804", Pos: pos, Message: "index key is not " + typ + " at runtime"}
		}
		fields := strings.Fields(v.StringValue())
		if typ == "oidvector" { // the layout of key_image.go's oidVectorKey
			key, err := oidVectorKey(nil, nil, v)
			if err != nil {
				return nil, true, invalidKeyInput(typ, v.StringValue(), pos)
			}
			return key, true, nil
		}
		key := make([]byte, 0, 3*len(fields)+1)
		for _, f := range fields {
			n, err := strconv.ParseInt(f, 10, 16)
			if err != nil {
				return nil, true, invalidKeyInput(typ, v.StringValue(), pos)
			}
			key = binary.BigEndian.AppendUint16(append(key, 0x01), uint16(n)^0x8000)
		}
		return append(key, 0x00), true, nil
	}
	return nil, false, nil
}

// decodeFixedBTreeKey inverts encodeFixedBTreeKey, for index-only scans and
// the composite key walk; the datum has the kind the heap decode gives.
func decodeFixedBTreeKey(key []byte, typ string) (d Datum, n int, handled bool, err error) {
	switch typ {
	case "macaddr", "macaddr8", "bit", "varbit", "bit varying":
		raw, n, derr := nbtree.DecodeVarcharLen(key)
		if derr != nil {
			return NullDatum, 0, true, derr
		}
		return NewStringDatum(string(raw)), n, true, nil
	case "pg_lsn", "xid8", "tid":
		if len(key) < 8 {
			return NullDatum, 0, true, fmt.Errorf("btree: %s key truncated, got %d bytes", typ, len(key))
		}
		v, derr := nbtree.DecodeInt8(key[:8])
		if derr != nil {
			return NullDatum, 0, true, derr
		}
		switch typ {
		case "pg_lsn":
			return NewStringDatum(formatPgLSN(uint64(v) ^ unsignedKeyFlip)), 8, true, nil
		case "xid8":
			return NewIntDatum(int64(uint64(v) ^ unsignedKeyFlip)), 8, true, nil
		}
		return NewStringDatum(fmt.Sprintf("(%d,%d)", uint64(v)>>16, uint64(v)&0xFFFF)), 8, true, nil
	case "oidvector":
		if len(key) < 4 {
			return NullDatum, 0, true, fmt.Errorf("btree: oidvector key truncated")
		}
		cnt := int(binary.BigEndian.Uint32(key))
		if len(key) < 4+4*cnt {
			return NullDatum, 0, true, fmt.Errorf("btree: oidvector key truncated")
		}
		out := make([]byte, 0, 6*cnt)
		for i := 0; i < cnt; i++ {
			if i > 0 {
				out = append(out, ' ')
			}
			out = strconv.AppendUint(out, uint64(binary.BigEndian.Uint32(key[4+4*i:])), 10)
		}
		return NewStringDatum(string(out)), 4 + 4*cnt, true, nil
	case "int2vector":
		var out []byte
		i := 0
		for ; i < len(key) && key[i] == 0x01; i += 3 {
			if i+3 > len(key) {
				return NullDatum, 0, true, fmt.Errorf("btree: int2vector key truncated")
			}
			if len(out) > 0 {
				out = append(out, ' ')
			}
			out = strconv.AppendInt(out, int64(int16(binary.BigEndian.Uint16(key[i+1:])^0x8000)), 10)
		}
		if i >= len(key) || key[i] != 0x00 {
			return NullDatum, 0, true, fmt.Errorf("btree: int2vector key truncated")
		}
		return NewStringDatum(string(out)), i + 1, true, nil
	}
	return NullDatum, 0, false, nil
}

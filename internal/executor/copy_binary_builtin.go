package executor

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

func invalidBinary(format string, args ...any) *ExecError {
	return &ExecError{Code: "22P03", Message: fmt.Sprintf(format, args...)}
}

// sendFromText is the send function of the types whose values goopg carries as text but
// PostgreSQL does not. ok is false for other types.
func sendFromText(name string, d Datum) (b []byte, ok bool, err error) {
	switch name {
	case "bit", "varbit", "bit varying":
		s := d.Format()
		out := make([]byte, 4+(len(s)+7)/8)
		binary.BigEndian.PutUint32(out, uint32(len(s)))
		for i := 0; i < len(s); i++ {
			if s[i] == '1' {
				out[4+i/8] |= 0x80 >> (i % 8)
			}
		}
		return out, true, nil
	case "inet", "cidr":
		family, addr, bits, err := parseInetKeyText(d.Format(), name == "cidr")
		if err != nil {
			return nil, true, err
		}
		isCidr := byte(0)
		if name == "cidr" {
			isCidr = 1
		}
		return append([]byte{family, byte(bits), isCidr, byte(len(addr))}, addr...), true, nil
	case "macaddr", "macaddr8":
		out, err := hex.DecodeString(strings.ReplaceAll(d.Format(), ":", ""))
		return out, true, err
	case "pg_lsn":
		v, err := parsePgLSN(d.Format())
		return binary.BigEndian.AppendUint64(nil, v), true, err
	case "jsonpath":
		return append([]byte{1}, d.Format()...), true, nil
	}
	return nil, false, nil
}

// recvToText is the receive function of the types of sendFromText.
func recvToText(t catalog.Type, payload []byte) (d Datum, ok bool, err error) {
	m := message{buf: payload}
	switch t.Name {
	case "bit", "varbit", "bit varying":
		n := int(m.int32())
		if n < 0 || n > 0x7fffffff-7 {
			return NullDatum, true, invalidBinary("invalid length in external bit string")
		}
		b := m.bytes((n + 7) / 8)
		if err := m.end(); err != nil {
			return NullDatum, true, err
		}
		s := make([]byte, n)
		for i := range s {
			s[i] = '0' + b[i/8]>>(7-i%8)&1
		}
		return NewStringDatum(string(s)), true, nil
	case "inet", "cidr":
		head := m.bytes(4)
		if m.err != nil {
			return NullDatum, true, &ExecError{Code: "08P01", Message: "no data left in message"}
		}
		size := 4
		switch head[0] {
		case 2:
		case 3:
			size = 16
		default:
			return NullDatum, true, invalidBinary("invalid address family in external \"%s\" value", t.Name)
		}
		bits := int(head[1])
		if bits > 8*size {
			return NullDatum, true, invalidBinary("invalid bits in external \"%s\" value", t.Name)
		}
		if int(head[3]) != size {
			return NullDatum, true, invalidBinary("invalid length in external \"%s\" value", t.Name)
		}
		addr := m.bytes(size)
		if err := m.end(); err != nil {
			return NullDatum, true, err
		}
		if t.Name == "cidr" && string(maskInetAddr(addr, bits)) != string(addr) {
			e := invalidBinary("invalid external \"cidr\" value")
			e.Detail = "Value has bits set to right of mask."
			return NullDatum, true, e
		}
		return NewStringDatum(formatInetAddr(head[0], addr, bits, t.Name == "cidr")), true, nil
	case "macaddr", "macaddr8":
		b := payload
		if t.Name == "macaddr8" && len(payload) == 6 {
			b = append(append(append([]byte(nil), payload[:3]...), 0xff, 0xfe), payload[3:]...)
		} else if t.Name == "macaddr8" {
			b = m.bytes(8)
		} else {
			b = m.bytes(6)
		}
		if len(b) != len(payload)+2 {
			if err := m.end(); err != nil {
				return NullDatum, true, err
			}
		}
		parts := make([]string, len(b))
		for i := range b {
			parts[i] = hex.EncodeToString(b[i : i+1])
		}
		return NewStringDatum(strings.Join(parts, ":")), true, nil
	case "pg_lsn":
		b := m.bytes(8)
		if err := m.end(); err != nil {
			return NullDatum, true, err
		}
		return NewStringDatum(formatPgLSN(binary.BigEndian.Uint64(b))), true, nil
	case "jsonpath":
		b := m.bytes(1)
		if m.err != nil {
			return NullDatum, true, m.err
		}
		if b[0] != 1 {
			return NullDatum, true, &ExecError{Code: "XX000", Message: fmt.Sprintf("unsupported jsonpath version number: %d", b[0])}
		}
		d, err := evalCast(NewStringDatum(string(m.buf)), "jsonpath", 0, nil)
		return d, true, err
	}
	return NullDatum, false, nil
}

// The sign field of numeric_send.
const (
	numericSendNeg  = 0x4000
	numericSendNaN  = 0xC000
	numericSendPInf = 0xD000
	numericSendNInf = 0xF000
)

// encodeNumericBinary is numeric_send: the number of digits to base 10000, the weight of
// the first one, the sign, the display scale and the digits.
func encodeNumericBinary(d Datum) ([]byte, error) {
	switch numericSpecialOf(d) {
	case numNaN:
		return []byte{0, 0, 0, 0, numericSendNaN >> 8, 0, 0, 0}, nil
	case numPInf:
		return []byte{0, 0, 0, 0, numericSendPInf >> 8, 0, 0, 0x20}, nil
	case numNInf:
		return []byte{0, 0, 0, 0, numericSendNInf >> 8, 0, 0, 0x20}, nil
	}
	var text string
	switch d.Kind {
	case KindNumeric, KindInt:
		text = d.Format()
	case KindString: // an element of an array
		text = strings.TrimSpace(d.StringValue())
	default:
		return nil, fmt.Errorf("cannot encode kind %d as numeric", d.Kind)
	}
	sign := uint16(0)
	if s, ok := strings.CutPrefix(text, "-"); ok {
		sign, text = numericSendNeg, s
	}
	whole, frac, _ := strings.Cut(text, ".")
	dscale := len(frac)
	whole = strings.Repeat("0", (4-len(whole)%4)%4) + whole
	all := whole + frac + strings.Repeat("0", (4-len(frac)%4)%4)
	weight := len(whole)/4 - 1
	digits := make([]uint16, len(all)/4)
	for i := range digits {
		for _, c := range []byte(all[4*i : 4*i+4]) {
			if c < '0' || c > '9' {
				return nil, fmt.Errorf("not a numeric: %s", text)
			}
			digits[i] = digits[i]*10 + uint16(c-'0')
		}
	}
	for len(digits) > 0 && digits[0] == 0 {
		digits, weight = digits[1:], weight-1
	}
	for len(digits) > 0 && digits[len(digits)-1] == 0 {
		digits = digits[:len(digits)-1]
	}
	if len(digits) == 0 {
		weight, sign = 0, 0
	}
	out := make([]byte, 0, 8+2*len(digits))
	for _, v := range append([]uint16{uint16(len(digits)), uint16(weight), sign, uint16(dscale)}, digits...) {
		out = binary.BigEndian.AppendUint16(out, v)
	}
	return out, nil
}

// decodeNumericBinary is numeric_recv.
func decodeNumericBinary(payload []byte) (Datum, error) {
	m := message{buf: payload}
	head := m.bytes(8)
	if m.err != nil {
		return NullDatum, m.err
	}
	n, weight := int(binary.BigEndian.Uint16(head)), int(int16(binary.BigEndian.Uint16(head[2:])))
	sign, dscale := binary.BigEndian.Uint16(head[4:]), int(binary.BigEndian.Uint16(head[6:]))
	switch sign {
	case 0, numericSendNeg, numericSendNaN, numericSendPInf, numericSendNInf:
	default:
		return NullDatum, invalidBinary("invalid sign in external \"numeric\" value")
	}
	if dscale > 0x3fff {
		return NullDatum, invalidBinary("invalid scale in external \"numeric\" value")
	}
	digits := m.bytes(2 * n)
	for i := 0; i < len(digits); i += 2 {
		if binary.BigEndian.Uint16(digits[i:]) >= 10000 {
			return NullDatum, invalidBinary("invalid digit in external \"numeric\" value")
		}
	}
	if err := m.end(); err != nil {
		return NullDatum, err
	}
	switch sign {
	case numericSendNaN:
		return NewStringDatum("NaN"), nil
	case numericSendPInf:
		return NewStringDatum("Infinity"), nil
	case numericSendNInf:
		return NewStringDatum("-Infinity"), nil
	}
	if n == 0 {
		return newNumeric(new(big.Int), dscale), nil
	}
	text := make([]byte, 0, 4*n)
	for i := 0; i < len(digits); i += 2 {
		v := binary.BigEndian.Uint16(digits[i:])
		text = append(text, byte('0'+v/1000), byte('0'+v/100%10), byte('0'+v/10%10), byte('0'+v%10))
	}
	// The value is text times 10 to the power of 4*(weight+1-n). What the display scale
	// hides is cut off.
	move := 4*(weight+1-n) + dscale
	if move < 0 {
		text = text[:max(0, len(text)+move)]
	}
	v := new(big.Int)
	if len(text) > 0 {
		v.SetString(string(text), 10)
	}
	if move > 0 {
		v.Mul(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(move)), nil))
	}
	if sign == numericSendNeg {
		v.Neg(v)
	}
	return newNumeric(v, dscale), nil
}

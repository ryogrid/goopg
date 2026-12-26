package executor

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"strings"
)

func invalidBinary(format string, args ...any) *ExecError {
	return &ExecError{Code: "22P03", Message: fmt.Sprintf(format, args...)}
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
	if len(payload) < 8 {
		return NullDatum, binaryLengthError(len(payload), 8)
	}
	head, digits := payload[:8], payload[8:]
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
	if len(digits) != 2*n {
		return NullDatum, binaryLengthError(len(digits), 2*n)
	}
	for i := 0; i < len(digits); i += 2 {
		if binary.BigEndian.Uint16(digits[i:]) >= 10000 {
			return NullDatum, invalidBinary("invalid digit in external \"numeric\" value")
		}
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

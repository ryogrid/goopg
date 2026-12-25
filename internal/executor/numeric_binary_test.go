package executor

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// The bytes are numeric_send's of PostgreSQL 18.3.
func TestNumericBinaryMatchesPostgres(t *testing.T) {
	col := catalog.Type{Name: "numeric"}
	for _, tc := range []struct{ text, wire string }{
		{"0", "0000000000000000"},
		{"0.00", "0000000000000002"},
		{"1", "00010000000000000001"},
		{"-1", "00010000400000000001"},
		{"9999", "0001000000000000270f"},
		{"10000", "00010001000000000001"},
		{"10001", "000200010000000000010001"},
		{"-70000000", "00010001400000001b58"},
		{"100000000", "00010002000000000001"},
		{"123450000", "000200020000000000010929"},
		{"1000000000000", "00010003000000000001"},
		{"10000.0000", "00010001000000040001"},
		{"10000.5", "0003000100000001000100001388"},
		{"0.1", "0001ffff0000000103e8"},
		{"0.0001", "0001ffff000000040001"},
		{"0.00001", "0001fffe0000000503e8"},
		{"-0.00000001", "0001fffe400000080001"},
		{"0.000000000001", "0001fffd0000000c0001"},
		{"0.10000", "0001ffff0000000503e8"},
		{"1.50", "000200000000000200011388"},
		{"12345678.87654321", "000400010000000804d2162e223d10e1"},
		{"-99999.0001", "00030001400000040009270f0001"},
		{"20000.00020000", "0003000100000008000200000002"},
		{"100000000000000000000", "00010005000000000001"},
		{"0.00000000000000000001", "0001fffb000000140001"},
		{"10000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000", "00010019000000000001"},
		{"-0.0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001", "0001ffe7400000640001"},
		{"99999999999999999999999999999999999999.99999", "000c0009000000050063270f270f270f270f270f270f270f270f270f270f2328"},
		{"NaN", "00000000c0000000"},
		{"Infinity", "00000000d0000020"},
		{"-Infinity", "00000000f0000020"},
	} {
		wire, err := hex.DecodeString(tc.wire)
		if err != nil {
			t.Fatal(err)
		}
		d, err := copyBinaryToDatum(col, wire)
		if err != nil || d.Format() != tc.text {
			t.Errorf("%s was read as %s, %v", tc.text, d.Format(), err)
			continue
		}
		if got, err := datumToCopyBinary(col, d); err != nil || !bytes.Equal(got, wire) {
			t.Errorf("%s was sent as %x, %v, want %s", tc.text, got, err, tc.wire)
		}
		// An array holds its elements as text.
		arr := col
		arr.IsArray = true
		b, err := datumToCopyBinary(arr, NewStringDatum("{"+tc.text+"}"))
		if err != nil || !bytes.Equal(b[24:], wire) {
			t.Errorf("{%s} was sent as %x, %v", tc.text, b, err)
			continue
		}
		if d, err := copyBinaryToDatum(arr, b); err != nil || d.Format() != "{"+tc.text+"}" {
			t.Errorf("{%s} was read as %s, %v", tc.text, d.Format(), err)
		}
		if d, err := ReceiveBindParam(nil, 0, col, wire); err != nil || d.Format() != tc.text {
			t.Errorf("parameter %s was read as %s, %v", tc.text, d.Format(), err)
		}
	}
}

// numericWire makes the message of numeric_send from its fields.
func numericWire(fields ...uint16) (b []byte) {
	for _, f := range fields {
		b = binary.BigEndian.AppendUint16(b, f)
	}
	return b
}

func TestNumericRecv(t *testing.T) {
	// One digit at each weight, and digits that the scale hides or that are zero.
	for weight := -8; weight <= 8; weight++ {
		scale := max(0, -4*weight)
		d, err := decodeNumericBinary(numericWire(1, uint16(weight), 0, uint16(scale), 7))
		want := "7"
		for i := 0; i < weight; i++ {
			want += "0000"
		}
		if weight < 0 {
			want = "0."
			for i := 0; i < scale-1; i++ {
				want += "0"
			}
			want += "7"
		}
		if err != nil || d.Format() != want {
			t.Errorf("weight %d: %s, %v, want %s", weight, d.Format(), err, want)
		}
	}
	for _, tc := range []struct {
		wire []byte
		want string
	}{
		{numericWire(2, 0, 0, 2, 1, 2399), "1.23"},
		{numericWire(1, 0xffff, 0, 0, 5000), "0"},
		{numericWire(1, 0xfffe, 0x4000, 2, 5000), "0.00"},
		{numericWire(3, 1, 0, 0, 1, 0, 0), "10000"},
		{numericWire(3, 1, 0, 1, 0, 0, 5000), "0.5"},
	} {
		if d, err := decodeNumericBinary(tc.wire); err != nil || d.Format() != tc.want {
			t.Errorf("%x: %s, %v, want %s", tc.wire, d.Format(), err, tc.want)
		}
	}
	for _, tc := range []struct {
		wire       []byte
		code, want string
	}{
		{numericWire(0, 0, 0x1000, 0), "22P03", "invalid sign in external \"numeric\" value"},
		{numericWire(0, 0, 0, 0x4000), "22P03", "invalid scale in external \"numeric\" value"},
		{numericWire(1, 0, 0, 0, 10000), "22P03", "invalid digit in external \"numeric\" value"},
		{numericWire(2, 0, 0, 0, 1), "08P01", "insufficient data left in message"},
		{numericWire(0, 0, 0), "08P01", "insufficient data left in message"},
		{numericWire(0, 0, 0, 0, 1), "22P03", "incorrect binary data format"},
	} {
		var ee *ExecError
		if _, err := decodeNumericBinary(tc.wire); !errors.As(err, &ee) || ee.Code != tc.code || ee.Message != tc.want {
			t.Errorf("%x: %v, want %s", tc.wire, err, tc.want)
		}
	}
}

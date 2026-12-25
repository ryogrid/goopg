package executor

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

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

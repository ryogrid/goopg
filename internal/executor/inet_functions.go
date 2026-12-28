package executor

import (
	"bytes"
	"math"
	"math/bits"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// The functions and operators of network.c for inet and cidr.

type inetValue struct {
	family byte // as parseInetKeyText returns it: 2 or 3
	addr   []byte
	bits   int
}

func (v inetValue) maxBits() int { return len(v.addr) * 8 }

func (v inetValue) datum(isCidr bool) Datum {
	return NewStringDatum(formatInetAddr(v.family, v.addr, v.bits, isCidr))
}

// networkShow is network_show for the text of an inet.
func networkShow(s string) string {
	v, err := inetArg(NewStringDatum(s))
	if err != nil {
		return s
	}
	return v.datum(true).StringValue()
}

func inetArg(d Datum) (inetValue, error) {
	text := d.StringValue()
	family, addr, n, err := parseInetKeyText(text, false)
	if err != nil {
		return inetValue{}, &ExecError{Code: "22P02", Message: `invalid input syntax for type inet: "` + text + `"`}
	}
	return inetValue{family, addr, n}, nil
}

// oneInet and twoInets wrap a function of one or two addresses.
func oneInet(f func(v inetValue) Datum) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		v, err := inetArg(args[0])
		if err != nil {
			return NullDatum, err
		}
		return f(v), nil
	}}
}

func twoInets(f func(a, b inetValue) (Datum, error)) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		a, err := inetArg(args[0])
		if err != nil {
			return NullDatum, err
		}
		b, err := inetArg(args[1])
		if err != nil {
			return NullDatum, err
		}
		return f(a, b)
	}}
}

// ownAddress is the function for an address of the connection, or its port: NULL for
// a Unix socket.
func ownAddress(client, port bool) builtinProc {
	return builtinProc{typed: func(ctx *Context, _ *optimizer.FuncCall, _ []Datum) (Datum, error) {
		addr, clientPort, serverAddr, serverPort := ctx.Activity.Addresses(ctx.ProcNum)
		p := clientPort
		if !client {
			addr, p = serverAddr, serverPort
		}
		if addr == "" {
			return NullDatum, nil
		}
		if !port {
			return NewStringDatum(addr), nil
		}
		n, err := strconv.ParseInt(p, 10, 32)
		return NewIntDatum(n), err
	}}
}

var inetProcs = map[uint32]builtinProc{
	2196: ownAddress(true, false), // inet_client_addr
	2197: ownAddress(true, true),
	2198: ownAddress(false, false), // inet_server_addr
	2199: ownAddress(false, true),

	598: oneInet(func(v inetValue) Datum { return v.datum(false) }), // inet_abbrev
	599: oneInet(func(v inetValue) Datum { return NewStringDatum(cidrAbbrev(v)) }),
	605: {fn: setMasklen(false)}, // inet_set_masklen
	635: {fn: setMasklen(true)},
	683: oneInet(func(v inetValue) Datum { // network
		v.addr = maskInetAddr(v.addr, v.bits)
		return v.datum(true)
	}),
	696: oneInet(func(v inetValue) Datum { // netmask
		all := bytes.Repeat([]byte{0xff}, len(v.addr))
		return inetValue{v.family, maskInetAddr(all, v.bits), v.maxBits()}.datum(false)
	}),
	697: oneInet(func(v inetValue) Datum { return NewIntDatum(int64(v.bits)) }), // masklen
	698: oneInet(func(v inetValue) Datum { // broadcast
		return inetValue{v.family, hostBits(v, func(a, m byte) byte { return a | ^m }), v.bits}.datum(false)
	}),
	699: oneInet(func(v inetValue) Datum { // host
		v.bits = v.maxBits()
		return v.datum(false)
	}),
	711: oneInet(func(v inetValue) Datum { // family
		if v.family == 2 {
			return NewIntDatum(4)
		}
		return NewIntDatum(6)
	}),
	730: oneInet(func(v inetValue) Datum { return v.datum(true) }), // network_show
	1362: oneInet(func(v inetValue) Datum { // hostmask
		return inetValue{v.family, hostBits(v, func(_, m byte) byte { return ^m }), v.maxBits()}.datum(false)
	}),
	2627: oneInet(func(v inetValue) Datum { // inetnot
		out := inetValue{v.family, make([]byte, len(v.addr)), v.bits}
		for i, a := range v.addr {
			out.addr[i] = ^a
		}
		return out.datum(false)
	}),
	2628: twoInets(combineInets("AND", func(a, b byte) byte { return a & b })),
	2629: twoInets(combineInets("OR", func(a, b byte) byte { return a | b })),
	2630: {fn: func(args []Datum) (Datum, error) { return addToInet(args[0], args[1].Int) }},  // inetpl
	2631: {fn: func(args []Datum) (Datum, error) { return addToInet(args[1], args[0].Int) }},  // int8pl_inet
	2632: {fn: func(args []Datum) (Datum, error) { return addToInet(args[0], -args[1].Int) }}, // inetmi_int8
	2633: twoInets(subtractInets),
	927:  containInets(func(a, b inetValue) bool { return a.bits > b.bits && within(a, b) }), // network_sub
	928:  containInets(func(a, b inetValue) bool { return a.bits >= b.bits && within(a, b) }),
	929:  containInets(func(a, b inetValue) bool { return a.bits < b.bits && within(b, a) }), // network_sup
	930:  containInets(func(a, b inetValue) bool { return a.bits <= b.bits && within(b, a) }),
	3551: containInets(func(a, b inetValue) bool { return commonBits(a, b) >= min(a.bits, b.bits) }),       // network_overlap
	4071: twoInets(func(a, b inetValue) (Datum, error) { return NewBoolDatum(a.family == b.family), nil }), // inet_same_family
	4063: twoInets(func(a, b inetValue) (Datum, error) { // inet_merge
		if a.family != b.family {
			return NullDatum, &ExecError{Code: "22023", Message: "cannot merge addresses from different families"}
		}
		n := min(commonBits(a, b), a.bits, b.bits)
		return inetValue{a.family, maskInetAddr(a.addr, n), n}.datum(true), nil
	}),
}

func containInets(f func(a, b inetValue) bool) builtinProc {
	return twoInets(func(a, b inetValue) (Datum, error) { return NewBoolDatum(a.family == b.family && f(a, b)), nil })
}

// commonBits is bitncommon over the whole addresses of one family.
func commonBits(a, b inetValue) int {
	for i := range a.addr {
		if x := a.addr[i] ^ b.addr[i]; x != 0 {
			return i*8 + bits.LeadingZeros8(x)
		}
	}
	return a.maxBits()
}

func within(a, network inetValue) bool { return commonBits(a, network) >= network.bits }

// hostBits applies f to each byte of the address and of its netmask.
func hostBits(v inetValue, f func(a, mask byte) byte) []byte {
	mask := maskInetAddr(bytes.Repeat([]byte{0xff}, len(v.addr)), v.bits)
	out := make([]byte, len(v.addr))
	for i, a := range v.addr {
		out[i] = f(a, mask[i])
	}
	return out
}

func setMasklen(isCidr bool) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		v, err := inetArg(args[0])
		if err != nil {
			return NullDatum, err
		}
		n := args[1].Int
		if n == -1 {
			n = int64(v.maxBits())
		}
		if n < 0 || n > int64(v.maxBits()) {
			return NullDatum, &ExecError{Code: "22023", Message: "invalid mask length: " + strconv.FormatInt(n, 10)}
		}
		if v.bits = int(n); isCidr {
			v.addr = maskInetAddr(v.addr, v.bits)
		}
		return v.datum(isCidr), nil
	}
}

func combineInets(what string, f func(a, b byte) byte) func(a, b inetValue) (Datum, error) {
	return func(a, b inetValue) (Datum, error) {
		if a.family != b.family {
			return NullDatum, &ExecError{Code: "22023", Message: "cannot " + what + " inet values of different sizes"}
		}
		out := inetValue{a.family, make([]byte, len(a.addr)), max(a.bits, b.bits)}
		for i := range a.addr {
			out.addr[i] = f(a.addr[i], b.addr[i])
		}
		return out.datum(false), nil
	}
}

var errInetRange = &ExecError{Code: "22003", Message: "result is out of range"}

// addToInet is internal_inetpl.
func addToInet(d Datum, addend int64) (Datum, error) {
	v, err := inetArg(d)
	if err != nil {
		return NullDatum, err
	}
	out := inetValue{v.family, make([]byte, len(v.addr)), v.bits}
	carry := 0
	for i := len(v.addr) - 1; i >= 0; i-- {
		carry += int(v.addr[i]) + int(addend&0xff)
		out.addr[i] = byte(carry)
		carry >>= 8
		addend >>= 8
	}
	if !(addend == 0 && carry == 0 || addend == -1 && carry == 1) {
		return NullDatum, errInetRange
	}
	return out.datum(false), nil
}

func subtractInets(a, b inetValue) (Datum, error) {
	if a.family != b.family {
		return NullDatum, &ExecError{Code: "22023", Message: "cannot subtract inet values of different sizes"}
	}
	var res uint64
	carry := 1
	for i, n := len(a.addr)-1, 0; i >= 0; i, n = i-1, n+1 {
		carry += int(a.addr[i]) + int(^b.addr[i])
		low := byte(carry)
		if n < 8 {
			res |= uint64(low) << (n * 8)
		} else if low != 0 && int64(res) >= 0 || low != 0xff && int64(res) < 0 {
			return NullDatum, errInetRange
		}
		carry >>= 8
	}
	if carry == 0 && len(a.addr) < 8 {
		res |= math.MaxUint64 << (len(a.addr) * 8)
	}
	return NewIntDatum(int64(res)), nil
}

// cidrAbbrev is pg_inet_cidr_ntop: the network without its trailing zeros.
func cidrAbbrev(v inetValue) string {
	addr, mask := maskInetAddr(v.addr, v.bits), "/"+itoa(v.bits)
	if v.family == 2 {
		if v.bits == 0 {
			return "0" + mask
		}
		var parts []string
		for _, b := range addr[:(v.bits+7)/8] {
			parts = append(parts, itoa(int(b)))
		}
		return strings.Join(parts, ".") + mask
	}
	if v.bits == 0 {
		return "::" + mask
	}
	words := max((v.bits+15)/16, 2)
	word := func(i int) int { return int(addr[2*i])<<8 | int(addr[2*i+1]) }
	start, length, from, run := 0, 0, 0, 0 // the longest run of zeros
	for i := 0; i <= words; i++ {
		if i < words && word(i) == 0 {
			if run == 0 {
				from = i
			}
			run++
			continue
		}
		// As in C, a run that is not longer than the longest is not reset.
		if run > length {
			start, length = from, run
			run = 0
		}
	}
	ipv4 := length != words && start == 0 && (length == 6 || length == 5 && word(5) == 0xffff || length == 7 && addr[14] != 0 && addr[15] != 1)
	var out strings.Builder
	for p := 0; p < words; p++ {
		switch {
		case length != 0 && p >= start && p < start+length:
			if p == start {
				out.WriteByte(':')
			}
			if p == words-1 {
				out.WriteByte(':')
			}
		case ipv4 && p > 5:
			if p == 6 {
				out.WriteByte(':')
			} else {
				out.WriteByte('.')
			}
			out.WriteString(itoa(int(addr[2*p])))
			if p != 7 || v.bits > 120 {
				out.WriteString("." + itoa(int(addr[2*p+1])))
			}
		default:
			if out.Len() > 0 {
				out.WriteByte(':')
			}
			out.WriteString(strconv.FormatInt(int64(word(p)), 16))
		}
	}
	return out.String() + mask
}

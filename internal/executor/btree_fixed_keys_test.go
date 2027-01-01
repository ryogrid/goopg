package executor

import (
	"bytes"
	"testing"
)

// TestFixedBTreeKeysOrderAndRoundTrip: the btree keys of macaddr, macaddr8,
// pg_lsn, xid8 and tid sort as the types' default operator classes do in
// PostgreSQL 18.3 (unsigned for pg_lsn / xid8, block then offset for tid,
// byte order for the MAC addresses), and decode back to the value. Each list
// is in ascending order; values above 2^63 catch a signed key. M0150-0043.
func TestFixedBTreeKeysOrderAndRoundTrip(t *testing.T) {
	cases := []struct {
		typ  string
		vals []Datum
		want []string // decoded text, in order
	}{
		{"macaddr", []Datum{NewStringDatum("00:00:00:00:00:01"), NewStringDatum("08-00-2B-01-02-03"), NewStringDatum("ff:00:00:00:00:00")},
			[]string{"00:00:00:00:00:01", "08:00:2b:01:02:03", "ff:00:00:00:00:00"}},
		{"macaddr8", []Datum{NewStringDatum("00:00:00:00:00:00:00:01"), NewStringDatum("08:00:2b:01:02:03:04:05"), NewStringDatum("ff:00:00:00:00:00:00:00")},
			[]string{"00:00:00:00:00:00:00:01", "08:00:2b:01:02:03:04:05", "ff:00:00:00:00:00:00:00"}},
		{"pg_lsn", []Datum{NewStringDatum("0/10"), NewStringDatum("7FFFFFFF/FFFFFFFF"), NewStringDatum("80000000/1"), NewStringDatum("FFFFFFFF/0")},
			[]string{"0/10", "7FFFFFFF/FFFFFFFF", "80000000/1", "FFFFFFFF/0"}},
		{"xid8", []Datum{NewIntDatum(5), NewStringDatum("9223372036854775807"), NewStringDatum("9223372036854775808"), NewIntDatum(-1)},
			[]string{"5", "9223372036854775807", "-9223372036854775808", "-1"}},
		{"tid", []Datum{NewStringDatum("(0,2)"), NewStringDatum("(0,10)"), NewStringDatum("(1,1)"), NewStringDatum("(4294967295,65535)")},
			[]string{"(0,2)", "(0,10)", "(1,1)", "(4294967295,65535)"}},
	}
	for _, c := range cases {
		var prev []byte
		for i, v := range c.vals {
			key, handled, err := encodeFixedBTreeKey(v, c.typ, 0)
			if !handled || err != nil {
				t.Fatalf("%s %v: handled=%v err=%v", c.typ, v, handled, err)
			}
			if prev != nil && bytes.Compare(prev, key) >= 0 {
				t.Errorf("%s: key of %v does not sort after the one before it", c.typ, v)
			}
			prev = key
			d, n, handled, derr := decodeScalarBTreeKey(key, c.typ)
			if !handled || derr != nil || n != len(key) {
				t.Fatalf("%s decode: handled=%v n=%d/%d err=%v", c.typ, handled, n, len(key), derr)
			}
			// xid8 decodes to the int64 image of the uint64, as the heap does.
			if got := d.Format(); got != c.want[i] {
				t.Errorf("%s decode: %q, want %q", c.typ, got, c.want[i])
			}
		}
	}
	if _, _, err := encodeFixedBTreeKey(NewStringDatum("not a lsn"), "pg_lsn", 0); err == nil || err.Code != "22P02" {
		t.Errorf("a bad pg_lsn probe: %v, want 22P02", err)
	}
}

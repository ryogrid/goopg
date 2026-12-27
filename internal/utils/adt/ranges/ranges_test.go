package ranges

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func image(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The images are those of PostgreSQL 18.3 , read from the file of a table, with a length of four bytes.
func TestStoredForm(t *testing.T) {
	int4 := func(vals ...byte) (b []byte) {
		for _, v := range vals {
			b = append(b, v, 0, 0, 0)
		}
		return b
	}
	for name, tc := range map[string]struct {
		parts []Part
		multi bool
		oid   uint32
		align int
		want  string
	}{
		"int4range [1,5)":   {[]Part{{LbInc, int4(1, 5)}}, false, 3904, 4, "44000000 400f0000 01000000 05000000 02"},
		"int4range empty":   {[]Part{{Empty, nil}}, false, 3904, 4, "24000000 400f0000 01"},
		"int4range (,)":     {[]Part{{LbInf | UbInf, nil}}, false, 3904, 4, "24000000 400f0000 18"},
		"int4multirange {}": {nil, true, 4451, 4, "30000000 63110000 00000000"},
		"int4multirange of six": {[]Part{{LbInc, int4(1, 3)}, {LbInc, int4(5, 8)}, {LbInc, int4(10, 12)}, {LbInc, int4(20, 22)}, {LbInc, int4(30, 32)}, {LbInc, int4(40, 42)}},
			true, 4451, 4, "60010000 63110000 06000000 08000000 08000000 08000000 20000080 08000000 020202020202 0000" +
				"01000000 03000000 05000000 08000000 0a000000 0c000000 14000000 16000000 1e000000 20000000 28000000 2a000000"},
	} {
		got := Write(tc.parts, tc.multi, tc.oid, tc.align)
		if want := image(t, tc.want); !bytes.Equal(got, want) {
			t.Errorf("%s: written as\n%x, want\n%x", name, got, want)
		}
		back, err := Read(got[4:], tc.multi, tc.oid, tc.align)
		if err != nil || len(back) != len(tc.parts) {
			t.Fatalf("%s: read as %v, %v", name, back, err)
		}
		for i := range back {
			if back[i].Flags != tc.parts[i].Flags || !bytes.HasPrefix(back[i].Bounds, tc.parts[i].Bounds) {
				t.Errorf("%s: part %d read as %v", name, i, back[i])
			}
		}
		for n := range len(got) - 4 {
			_, _ = Read(got[4:4+n], tc.multi, tc.oid, tc.align) // must not read past the end
		}
		if _, err := Read(got[4:], tc.multi, 1, tc.align); err == nil {
			t.Errorf("%s: read as another type", name)
		}
	}
}

func TestAppendText(t *testing.T) {
	for _, tc := range []struct {
		flags        byte
		lower, upper string
		want         string
	}{
		{Empty, "", "", "empty"},
		{LbInc, "1", "5", "[1,5)"},
		{LbInf | UbInc, "", "b c", `(,"b c"]`},
		{UbInf, "", "", `("",)`},
		{LbInc, `a"\`, "(x", `["a""\\","(x")`},
	} {
		if got := string(AppendText(nil, tc.flags, tc.lower, tc.upper)); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

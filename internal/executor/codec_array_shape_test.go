package executor

import (
	"encoding/binary"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestArrayCodecShape checks the layout of ArrayType for several dimensions and for
// lower bounds other than 1: ndim, all dimensions, all bounds, the null bitmap, the data.
func TestArrayCodecShape(t *testing.T) {
	int4arr := catalog.Type{Name: "int4", IsArray: true}
	le := binary.LittleEndian
	blob, err := encodeArrayValuePG(int4arr, NewStringDatum("[0:1][3:4]={{5,NULL},{7,8}}"))
	if err != nil {
		t.Fatal(err)
	}
	var got []uint32
	for i := 4; i < 32; i += 4 {
		got = append(got, le.Uint32(blob[i:]))
	}
	// ndim, dataoffset MAXALIGN(16+2*8+1), elemtype, dims, lower bounds
	for i, want := range []uint32{2, 40, 23, 2, 2, 0, 3} {
		if got[i] != want {
			t.Errorf("header word %d = %d, want %d", i+1, got[i], want)
		}
	}
	if len(blob) != 52 || blob[32] != 0b1101 || le.Uint32(blob[40:]) != 5 || le.Uint32(blob[48:]) != 8 {
		t.Errorf("bitmap and data = %x", blob[32:])
	}

	text := catalog.Type{Name: "text", IsArray: true}
	for _, tc := range []struct {
		typ      catalog.Type
		in, want string
	}{
		{text, `{{a,"b,c"},{NULL,"NULL"}}`, `{{a,"b,c"},{NULL,"NULL"}}`},
		{text, `[3:3]={"x y"}`, `[3:3]={"x y"}`},
		{text, `[1:2]={a,b}`, `{a,b}`},
		{int4arr, `{{{1,2}},{{3,4}}}`, `{{{1,2}},{{3,4}}}`},
		{int4arr, `[-2:-1]={1,2}`, `[-2:-1]={1,2}`},
	} {
		b, err := encodeArrayValuePG(tc.typ, NewStringDatum(tc.in))
		if err != nil {
			t.Fatalf("encode %s: %v", tc.in, err)
		}
		d, _, err := decodeArrayValuePG(tc.typ, b)
		if err != nil || d.StringValue() != tc.want {
			t.Errorf("%s came back as %q, %v", tc.in, d.StringValue(), err)
		}
	}
}

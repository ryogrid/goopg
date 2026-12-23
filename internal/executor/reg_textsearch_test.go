package executor

import (
	"encoding/binary"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestRegBinaryCopy: every reg* type is four bytes in the binary format.
func TestRegBinaryCopy(t *testing.T) {
	for _, c := range []struct {
		typ string
		in  Datum
		oid uint32
	}{
		{"regclass", NewIntDatum(1259), 1259}, {"regnamespace", NewIntDatum(11), 11},
		{"regoper", NewIntDatum(96), 96}, {"regoperator", NewIntDatum(0), 0},
		{"regconfig", NewIntDatum(13228), 13228}, {"regdictionary", NewIntDatum(3765), 3765},
	} {
		typ := catalog.Type{Name: c.typ}
		b, err := datumToCopyBinary(typ, c.in)
		if err != nil || len(b) != 4 || binary.BigEndian.Uint32(b) != c.oid {
			t.Errorf("%s %s: sent %v %v, want %d", c.typ, c.in.Format(), b, err, c.oid)
			continue
		}
		if back, err := copyBinaryToDatum(typ, b); err != nil || back.Kind != c.in.Kind || back.Format() != c.in.Format() {
			t.Errorf("%s %s: received %s %v", c.typ, c.in.Format(), back.Format(), err)
		}
	}
}

// TestRegColumnDecode: columns written before the input function ran hold
// what the statement said.
func TestRegColumnDecode(t *testing.T) {
	for _, c := range []struct {
		typ, stored string
		kind        DatumKind
	}{{"regnamespace", "11", KindInt}, {"regnamespace", "public", KindString}, {"regoper", "96", KindInt}, {"regoper", "||/", KindString}, {"regoperator", "551", KindInt},
		{"regconfig", "13228", KindInt}, {"regconfig", "s.mine", KindString}} {
		typ := catalog.Type{Name: c.typ}
		b, err := encodeValuePG(typ, NewStringDatum(c.stored))
		if err != nil {
			t.Fatal(err)
		}
		d, _, err := decodePhysicalPGValueMctx(typ, b, nil)
		if err != nil || d.Kind != c.kind || d.Format() != c.stored {
			t.Errorf("%s %s: %v %s %v", c.typ, c.stored, d.Kind, d.Format(), err)
		}
	}
	b, _ := encodeValuePG(catalog.Type{Name: "regdictionary"}, NewStringDatum("english_stem"))
	if d, _, err := decodePhysicalPGValueMctx(catalog.Type{Name: "regdictionary"}, b, nil); err != nil || d.Kind != KindInt || d.Int != 13227 {
		t.Errorf("english_stem: %s %v", d.Format(), err)
	}
}

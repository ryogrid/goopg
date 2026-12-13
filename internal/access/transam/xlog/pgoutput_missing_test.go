package xlog

import (
	"bytes"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestPgoTupleMissingAttribute pins M0149-0073d against PG 18.3's
// logicalrep_write_tuple over heap_getattr: a stored tuple shorter than the
// relation (a row inserted before ALTER TABLE ... ADD COLUMN ... DEFAULT)
// sends the column's attmissingval, not NULL — with REPLICA IDENTITY FULL
// the old tuple of such a row went out with NULL and a PG subscriber found
// no row to update (100_bugs.pl). A column with no missing value is still
// NULL, and in a key-only old tuple a non-identity column stays NULL.
func TestPgoTupleMissingAttribute(t *testing.T) {
	cols := []ColumnDef{
		{Name: "a", Type: catalog.Type{Name: "int4"}, ReplIdent: true},
		{Name: "b", Type: catalog.Type{Name: "bool"}, ReplIdent: true, Missing: "f", HasMissing: true},
		{Name: "c", Type: catalog.Type{Name: "int4"}, ReplIdent: false, Missing: "7", HasMissing: true},
		{Name: "d", Type: catalog.Type{Name: "int4"}, ReplIdent: true},
	}
	body := []byte{1, 0, 0, 0} // a = 1, the only stored attribute
	want := func(keyOnly bool) []byte {
		out := appendUint16(nil, 4)
		out = append(out, pgoColText)
		out = appendUint32(out, 1)
		out = append(out, '1')
		out = append(out, pgoColText)
		out = appendUint32(out, 1)
		out = append(out, 'f')
		if keyOnly {
			out = append(out, pgoColNull)
		} else {
			out = append(out, pgoColText)
			out = appendUint32(out, 1)
			out = append(out, '7')
		}
		return append(out, pgoColNull)
	}
	for _, keyOnly := range []bool{false, true} {
		got, err := encodePgoTuplePhysical(cols, body, nil, 1, nil, keyOnly)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want(keyOnly)) {
			t.Errorf("keyOnly=%v: % x\nwant % x", keyOnly, got, want(keyOnly))
		}
	}
}

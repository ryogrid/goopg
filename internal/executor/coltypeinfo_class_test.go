package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// A value of a user's type that is read without the type is an error, never a
// text, and with it is a value in the order of the type.
func TestDecodeColumnOfUserType(t *testing.T) {
	im := catalog.NewInMemory()
	et, err := im.RegisterEnum("en", []string{"z", "a"})
	if err != nil {
		t.Fatal(err)
	}
	cols := []catalog.Column{{Name: "e", Type: catalog.Type{Name: "en"}}}
	cols[0].Type.Class = im.TypeClass(cols[0].Type, catalog.DefaultDBOid)
	if cols[0].Type.Class != catalog.ClassEnum {
		t.Fatalf("class %q", cols[0].Type.Class)
	}
	ctx := &Context{Catalog: im, CurrentDatabaseOid: catalog.DefaultDBOid}
	data, err := appendRowPGCtx(nil, cols, Row{NewEnumDatum(et.Values[1].SortOrder, "a")}, ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tup := storage.HeapTuple{Data: data}
	tup.Header.Infomask2 = 1
	if _, err := DecodeHeapTupleRow(cols, tup, nil); err == nil || !strings.Contains(err.Error(), "is not resolved") {
		t.Errorf("without the type: %v", err)
	}
	if _, err := encodeValuePG(cols[0].Type, NewStringDatum("a")); err == nil {
		t.Error("encoded without a catalog")
	}
	row, err := ctx.decodeHeapTuple(cols, tup)
	if err != nil || row[0].Kind != KindEnum || row[0].StringValue() != "a" {
		t.Errorf("with the type: %v %v", row, err)
	}
}

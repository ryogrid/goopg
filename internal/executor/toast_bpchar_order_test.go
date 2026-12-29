package executor

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// TestToastPadsBpcharBeforeDeciding pins M0143-0007b slice 2: a width-carrying
// bpchar is blank-padded BEFORE the TOAST decision, which is upstream's order
// and not merely a detail.
//
// PostgreSQL pads at input (`bpchar_input`,
// postgres/src/backend/utils/adt/varchar.c), so by the time it decides whether
// to toast, the padding is part of the value and a wide `char(N)` compresses
// like any other oversized datum. goopg pads in `coerceTextLikeDatum`, which
// runs inside `encodeValuePGCtx` — AFTER this decision — so slice 1 left a
// short datum skipping the check and the encoder then writing the full padded
// width inline.
//
// Measured against PG 18.3, 200 rows of `char(3000)` holding 'x':
//
//	PG 18.3            heap 16384 bytes   (pg_column_size 45 — padding compresses)
//	goopg, slice 1     heap 819200 bytes  (50x PG, stored raw inline)
//	goopg, slice 2     heap 16384 bytes   (exact match)
//
// A unit test is the right witness because no corpus gate sees this: the
// SF0.25 sweep, tpch-spotcheck and TPC-H acceptance arm were all green at
// 819 KB, since the VALUES were correct throughout — only the bytes on disk
// were wrong, and that is what R23 is about.
func TestToastPadsBpcharBeforeDeciding(t *testing.T) {
	ctx, cleanup := newToastFixture(t)
	defer cleanup()

	cols := []catalog.Column{
		{Name: "id", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "c", Type: catalog.Type{Name: "char", Args: []int64{3000}}, Ordinal: 1},
	}
	rel := storage.RelFileNode{DBOid: 1, RelOid: 917, Fork: storage.MainFork}
	if err := ctx.MaterializeWriterXID(); err != nil {
		t.Fatalf("MaterializeWriterXID: %v", err)
	}

	row := Row{{Kind: KindInt, Int: 1}, NewStringDatum("x")}
	data, external, err := formHeapData(ctx, rel, cols, row, make([]byte, 24))
	if err != nil {
		t.Fatal(err)
	}
	// 4 bytes of id and the 45 of pg_column_size(c).
	if len(data) != 24+4+45 || external {
		t.Fatalf("char(3000) holding 'x' takes %d bytes, external %v; the padding is not compressed", len(data)-24, external)
	}
	if out, err := DecodeRow(cols, data[24:]); err != nil || out[1].StringValue() != fmt.Sprintf("%-3000s", "x") {
		t.Fatalf("read back %v, %v", out, err)
	}

	// The input row must not be mutated — every other caller of this function
	// relies on copy-on-write, and padding in place would be a silent
	// aliasing bug rather than a loud one.
	if row[1].StringValue() != "x" {
		t.Errorf("input row was mutated to %q", row[1].StringValue())
	}
}

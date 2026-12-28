package executor

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

func tableWithToast(t *testing.T, ctx *Context, name, with string) *toastFiles {
	t.Helper()
	for _, q := range []string{
		"CREATE TABLE " + name + " (id int, v text) " + with,
		"ALTER TABLE " + name + " ALTER v SET STORAGE EXTERNAL",
		"INSERT INTO " + name + " SELECT g, repeat(chr(64 + g), 5000) FROM generate_series(1, 20) g",
	} {
		runSQL(t, ctx, q)
	}
	commitTx(t, ctx)
	beginTx(t, ctx)
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: name})
	if !ok {
		t.Fatal("no table " + name)
	}
	toast, err := ctx.openToast(ctx.Catalog.RelFileNode(tbl))
	if err != nil {
		t.Fatal(err)
	}
	return toast
}

// A worker takes the TOAST relation alone if only that has dead rows, and with the
// table's options if it has none.
func TestAutovacuumOfToast(t *testing.T) {
	was := storage.HeapLinePointerLifecycle()
	storage.SetHeapLinePointerLifecycle(true)
	defer storage.SetHeapLinePointerLifecycle(was)
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	for _, c := range []struct {
		with string
		want []string
	}{
		{"", []string{"autovacuum: VACUUM pg_toast.pg_toast_%d"}},
		{"WITH (autovacuum_enabled = false)", nil},
		{"WITH (autovacuum_enabled = false, toast.autovacuum_enabled = true)", []string{"autovacuum: VACUUM pg_toast.pg_toast_%d"}},
		{"WITH (toast.autovacuum_enabled = false)", nil},
	} {
		name := fmt.Sprintf("avt%d", len(c.with))
		toast := tableWithToast(t, ctx, name, c.with)
		runSQL(t, ctx, "DELETE FROM "+name)
		commitTx(t, ctx)
		SetDeadRowsForTest(ctx, toast.oid, 60)
		tbl, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: name})
		SetDeadRowsForTest(ctx, tbl.OID, 0)
		var want []string
		for _, w := range c.want {
			want = append(want, fmt.Sprintf(w, tbl.OID))
		}
		if did := runAutovacuum(t, ctx); !slices.Equal(did, want) {
			t.Errorf("%q: the worker did %q, expected %q", c.with, did, want)
		}
		n, err := ctx.Pool.NBlocks(toast.rel)
		if err != nil || (n == 0) != (want != nil) {
			t.Errorf("%q: the TOAST relation has %d blocks (%v)", c.with, n, err)
		}
		beginTx(t, ctx)
	}
}

// verify_heapam reports the chunks of a value that are not what the row says.
func TestVerifyHeapamToastedValues(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	toast := tableWithToast(t, ctx, "vt", "")
	// The first value has chunks 0, 1, 2 in the lines 1, 2, 3.
	change := func(line uint16, f func(data []byte)) {
		s, err := ctx.Pool.Pin(storage.BufferTag{Rel: toast.rel})
		if err != nil {
			t.Fatal(err)
		}
		defer ctx.Pool.Unpin(s)
		tup, err := storage.PageGetHeapTupleNoCopy(s.Page(), line)
		if err != nil {
			t.Fatal(err)
		}
		f(tup.Data)
		ctx.Pool.MarkDirty(s)
	}
	var first uint32
	change(1, func(data []byte) { first = binary.LittleEndian.Uint32(data) })
	seq := func(n uint32) func([]byte) {
		return func(data []byte) { binary.LittleEndian.PutUint32(data[4:], n) }
	}
	id := func(n uint32) func([]byte) {
		return func(data []byte) { binary.LittleEndian.PutUint32(data, n) }
	}
	for _, c := range []struct {
		name         string
		change, back map[uint16]func([]byte)
		want         []string
	}{
		{name: "nothing"},
		{"another number", map[uint16]func([]byte){2: seq(7)}, map[uint16]func([]byte){2: seq(1)}, []string{
			"index scan returned chunk 7 when expecting chunk 1", "chunk 7 follows last expected chunk 2", "index scan returned chunk 2 when expecting chunk 8"}},
		{"the last one missing", map[uint16]func([]byte){3: id(99)}, map[uint16]func([]byte){3: id(first)}, []string{
			"was expected to end at chunk 2, but ended while expecting chunk 2"}},
		{"a size", map[uint16]func([]byte){3: func(d []byte) { binary.LittleEndian.PutUint32(d[8:], (1000+4)<<2) }},
			map[uint16]func([]byte){3: func(d []byte) { binary.LittleEndian.PutUint32(d[8:], (1008+4)<<2) }}, []string{
				"chunk 2 has size 1000, but expected size 1008"}},
		{"all missing", map[uint16]func([]byte){1: id(99), 2: id(99), 3: id(99)}, nil, []string{"not found in toast table"}},
	} {
		for line, f := range c.change {
			change(line, f)
		}
		var got, want []string
		for _, r := range runQuery(t, ctx, "SELECT blkno, offnum, attnum, msg FROM verify_heapam('vt', check_toast => true)") {
			got = append(got, fmt.Sprint(r[0].Int, r[1].Int, r[2].Int, r[3].StringValue()))
		}
		for _, w := range c.want {
			want = append(want, fmt.Sprint(0, 1, 1, fmt.Sprintf("toast value %d %s", first, w)))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, expected %q", c.name, got, want)
		}
		if rows := runQuery(t, ctx, "SELECT * FROM verify_heapam('vt')"); len(rows) != 0 {
			t.Errorf("%s: %d reports without check_toast", c.name, len(rows))
		}
		for line, f := range c.back {
			change(line, f)
		}
	}
}

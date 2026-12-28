package xlog

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// toastFixture drives a Decoder with a real PgOutput over table t (id int4,
// the replica identity; body text or another type; n int4) and records each
// message it writes.
type toastFixture struct {
	t    *testing.T
	d    *Decoder
	rel  *RelationDef
	msgs [][]byte
	lsn  uint64
}

func (f *toastFixture) Write(b []byte) (int, error) {
	f.msgs = append(f.msgs, append([]byte(nil), b...))
	return len(b), nil
}

const toastTestRel = 20000

func newToastFixture(t *testing.T, bodyType string, ident byte) *toastFixture {
	f := &toastFixture{t: t}
	full := ident == 'f'
	f.rel = &RelationDef{Schema: "public", Name: "t", OID: toastTestRel, ReplIdent: ident, Columns: []ColumnDef{
		{Name: "id", Type: catalog.Type{Name: "int4"}, Typmod: -1, ReplIdent: true},
		{Name: "body", Type: catalog.Type{Name: bodyType}, Typmod: -1, ReplIdent: full},
		{Name: "n", Type: catalog.Type{Name: "int4"}, Typmod: -1, ReplIdent: full},
	}}
	f.d = NewDecoder(NewPgOutput(&CatalogSnapshot{rels: map[uint32]*RelationDef{toastTestRel: f.rel}}, f))
	return f
}

func toastTuple(t *testing.T, natts int, body []byte) []byte {
	t.Helper()
	tup := storage.NewHeapTuple(7, storage.InvalidTransactionID, body)
	tup.Header.SetNatts(natts)
	raw, err := tup.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// row is a tuple of t whose body is the pointer ptr.
func (f *toastFixture) row(id int32, ptr []byte, n int32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(id))
	b = append(b, ptr...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return toastTuple(f.t, 3, binary.LittleEndian.AppendUint32(b, uint32(n)))
}

func (f *toastFixture) change(xid storage.TransactionID, kind ChangeKind, rel uint32, oldT, newT []byte) {
	f.t.Helper()
	f.lsn += 8
	f.d.ApplyChange(xid, Change{Kind: kind, LSN: f.lsn, Rel: storage.RelFileNode{RelOid: rel}, OldTuple: oldT, NewTuple: newT})
	if err := f.d.takeStreamErr(); err != nil {
		f.t.Fatal(err)
	}
}

// noChunks points to a value of which the transaction has no chunk.
var noChunks = varatt.NewPointer(5000, 5000, false, 1, 0).Append(nil)

// store queues the chunks of stored, except those in skip, and returns the
// pointer to it.
func (f *toastFixture) store(xid storage.TransactionID, id uint32, stored []byte, compressed bool, skip ...int) []byte {
	f.t.Helper()
	const chunk = 1996
	count, rawSize := 0, len(stored)
	if compressed {
		stored = stored[4:] // the length word is not in the relation
		rawSize = int(binary.LittleEndian.Uint32(stored) & (1<<30 - 1))
	}
	for off := 0; off < len(stored); off += chunk {
		data := stored[off:min(off+chunk, len(stored))]
		b := binary.LittleEndian.AppendUint32(nil, id)
		b = binary.LittleEndian.AppendUint32(b, uint32(count))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(data)+4)<<2)
		skipped := false
		for _, s := range skip {
			skipped = skipped || s == count
		}
		if !skipped {
			f.change(xid, ChangeInsert, catalog.ToastRelOID(toastTestRel), nil, toastTuple(f.t, 3, append(b, data...)))
		}
		count++
	}
	return varatt.NewPointer(rawSize, len(stored), compressed, id, catalog.ToastRelOID(toastTestRel)).Append(nil)
}

// sent lists the row changes written, as "I 1 <body> 5": a value as its
// text, NULL as "null", an unchanged one as "unchanged".
func (f *toastFixture) sent() []string {
	f.t.Helper()
	var out []string
	for _, m := range f.msgs {
		if len(m) == 0 || !strings.ContainsRune("IUD", rune(m[0])) {
			continue
		}
		dm, err := DecodeMessage(m)
		if err != nil {
			f.t.Fatal(err)
		}
		cols := dm.NewTuple
		if dm.Kind == 'D' {
			cols = dm.OldTuple
		}
		s := string(rune(dm.Kind))
		for _, c := range cols {
			switch c.Status {
			case pgoColText:
				s += " " + string(c.Bytes)
			case pgoColNull:
				s += " null"
			default:
				s += " unchanged"
			}
		}
		out = append(out, s)
	}
	return out
}

func (f *toastFixture) want(want ...string) {
	f.t.Helper()
	got := f.sent()
	if len(got) != len(want) {
		f.t.Fatalf("%d row changes sent, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			f.t.Errorf("change %d (%d bytes) = %.60q, want (%d bytes) %.60q", i, len(got[i]), got[i], len(want[i]), want[i])
		}
	}
}

func (f *toastFixture) commit(xid storage.TransactionID) {
	f.t.Helper()
	f.lsn += 8
	if err := f.d.ApplyCommit(xid, f.lsn); err != nil {
		f.t.Fatal(err)
	}
}

// TestToastDecodeValues: a value is rebuilt from its chunks, raw or
// compressed, bytea in its hex form; a second change of the row in the same
// transaction, or a later transaction, sends it as unchanged
// (ReorderBufferToastReset). M0149-0080f.
func TestToastDecodeValues(t *testing.T) {
	big := strings.Repeat("xyzzy", 2000)
	comp := pglz.Compress([]byte(big))
	if comp == nil {
		t.Fatal("test value did not compress")
	}
	for _, c := range []struct {
		name, typ  string
		stored     []byte
		compressed bool
		text       string
	}{
		{"raw", "text", []byte(big), false, big},
		{"compressed", "text", pglz.BuildCompressedVarlena(comp, len(big)), true, big},
		{"bytea", "bytea", []byte(big), false, "\\x" + fmt.Sprintf("%x", big)},
		{"jsonb", "jsonb", []byte(big), false, big},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newToastFixture(t, c.typ, 'd')
			ptr := f.store(10, 77, c.stored, c.compressed)
			f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, ptr, 5))
			f.change(10, ChangeUpdate, toastTestRel, nil, f.row(1, ptr, 6))
			f.commit(10)
			f.change(11, ChangeUpdate, toastTestRel, nil, f.row(1, ptr, 7))
			f.commit(11)
			f.want("I 1 "+c.text+" 5", "U 1 unchanged 6", "U 1 unchanged 7")
		})
	}
}

// TestToastDecodeOrder: the chunks of a batch of rows may all precede the
// rows, and chunks between the DELETE and INSERT of an UPDATE do not keep
// the two from becoming one message.
func TestToastDecodeOrder(t *testing.T) {
	a, b, c := strings.Repeat("a", 5000), strings.Repeat("b", 5000), strings.Repeat("c", 5000)
	f := newToastFixture(t, "text", 'd')
	pa, pb := f.store(10, 1, []byte(a), false), f.store(10, 2, []byte(b), false)
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, pa, 1))
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(2, pb, 2))
	f.change(10, ChangeDelete, toastTestRel, f.row(1, pa, 1), nil)
	pc := f.store(10, 3, []byte(c), false)
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, pc, 3))
	f.commit(10)
	f.want("I 1 "+a+" 1", "I 2 "+b+" 2", "U 1 "+c+" 3")
}

// TestToastDecodeStreaming: with every change streamed at once, a segment
// ends after each chunk. The value still goes out with its row, no segment
// is empty, and nothing is kept afterwards. The same holds when the chunks
// and the row are queued under a transaction and its subtransaction.
func TestToastDecodeStreaming(t *testing.T) {
	a, b := strings.Repeat("a", 9000), strings.Repeat("b", 9000)
	f := newToastFixture(t, "text", 'd')
	f.d.plugin.(*PgOutput).SetStreaming(true, false)
	f.d.SetStreaming(1<<20, true)
	pa := f.store(10, 1, []byte(a), false)
	if len(f.msgs) != 0 {
		t.Fatalf("%d messages sent for chunks alone", len(f.msgs))
	}
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, pa, 1))
	f.change(10, ChangeDelete, toastTestRel, f.row(1, pa, 1), nil)
	pb := f.store(10, 2, []byte(b), false)
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, pb, 2))
	if set := f.d.buf.txns[10].toast; set == nil || len(set.values) != 0 {
		t.Errorf("values kept after their rows were sent: %+v", set)
	}
	if f.d.buf.size != 0 || f.d.buf.txns[10].size != 0 {
		t.Errorf("buffer size %d, transaction size %d after everything was streamed", f.d.buf.size, f.d.buf.txns[10].size)
	}
	var kinds []byte
	for _, m := range f.msgs {
		kinds = append(kinds, m[0])
	}
	if bytes.Contains(kinds, []byte("SE")) {
		t.Errorf("an empty stream segment was sent: %q", kinds)
	}
	if n := bytes.Count(kinds, []byte("I")); n != 1 {
		t.Errorf("%d INSERT messages in %q, want 1", n, kinds)
	}
	if n := bytes.Count(kinds, []byte("U")); n != 1 {
		t.Errorf("%d UPDATE messages in %q, want 1", n, kinds)
	}
	all := bytes.Join(f.msgs, nil)
	if !bytes.Contains(all, []byte(a)) || !bytes.Contains(all, []byte(b)) {
		t.Error("a streamed value is incomplete")
	}

	f = newToastFixture(t, "text", 'd')
	ptr := f.store(20, 3, []byte(a), false)
	f.change(21, ChangeInsert, toastTestRel, nil, f.row(1, ptr, 1))
	if err := f.d.ApplyCommitSubxactsAt(20, []storage.TransactionID{21}, 0, f.lsn+8, 0); err != nil {
		t.Fatal(err)
	}
	f.want("I 1 " + a + " 1")
}

// TestToastDecodeUnpublished: a row that is not published still releases
// its value, so a streamed transaction does not keep it.
func TestToastDecodeUnpublished(t *testing.T) {
	f := newToastFixture(t, "text", 'd')
	p := f.d.plugin.(*PgOutput)
	p.SetFilter(denyAll{})
	ptr := f.store(10, 1, bytes.Repeat([]byte("a"), 5000), false)
	f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, ptr, 1))
	changes, _, _ := f.d.buf.Commit(10)
	if len(changes) != 1 || len(changes[0].toast.values) != 1 {
		t.Fatalf("replayed changes %d, want the row with its value", len(changes))
	}
	if err := p.Change(changes[0]); err != nil {
		t.Fatal(err)
	}
	if n := len(changes[0].toast.values); n != 0 || len(f.sent()) != 0 {
		t.Errorf("%d values kept, %d changes sent, want none", n, len(f.sent()))
	}
}

type denyAll struct{}

func (denyAll) Allows(*RelationDef, ChangeKind) bool { return false }

// TestToastDecodeOldTuple: a key-only old tuple has NULL for an out-of-line
// column outside the key. Under REPLICA IDENTITY FULL the subscriber needs
// the value, which goopg does not log, so it is an error and never
// "unchanged", which would match no row.
func TestToastDecodeOldTuple(t *testing.T) {
	f := newToastFixture(t, "text", 'd')
	ptr := noChunks
	f.change(10, ChangeDelete, toastTestRel, f.row(1, ptr, 9), nil)
	f.commit(10)
	f.want("D 1 null null")

	f = newToastFixture(t, "text", 'f')
	f.change(10, ChangeDelete, toastTestRel, f.row(1, ptr, 9), nil)
	if err := f.d.ApplyCommit(10, 100); err == nil || !strings.Contains(err.Error(), "old row") {
		t.Errorf("FULL old tuple: %v, want an error", err)
	}
}

// TestToastDecodeErrors: what cannot be rebuilt is an error, never a short,
// NULL or wrongly unchanged value.
func TestToastDecodeErrors(t *testing.T) {
	val := bytes.Repeat([]byte("a"), 5000) // three chunks
	for _, c := range []struct {
		name, want string
		queue      func(f *toastFixture)
	}{
		{"missing chunk", "got sequence entry 2", func(f *toastFixture) {
			f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, f.store(10, 1, val, false, 1), 1))
		}},
		{"wrong sequence", "got sequence entry", func(f *toastFixture) {
			f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, f.store(10, 1, val, false, 0), 1))
		}},
		{"wrong size", "bytes instead of", func(f *toastFixture) {
			ptr := f.store(10, 1, val, false)
			binary.LittleEndian.PutUint32(ptr[6:], 4999)
			f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, ptr, 1))
		}},
		{"insert without chunks", "no chunks", func(f *toastFixture) {
			f.change(10, ChangeInsert, toastTestRel, nil, f.row(1, noChunks, 1))
		}},
		{"unreadable chunk", "toast relation", func(f *toastFixture) {
			f.change(10, ChangeInsert, catalog.ToastRelOID(toastTestRel), nil, toastTuple(t, 3, []byte{1, 2}))
			f.change(10, ChangeUpdate, toastTestRel, nil, f.row(1, noChunks, 1))
		}},
		{"unchanged identity column", "replica identity", func(f *toastFixture) {
			f.rel.Columns[1].ReplIdent = true
			f.change(10, ChangeUpdate, toastTestRel, nil, f.row(1, noChunks, 1))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newToastFixture(t, "text", 'd')
			c.queue(f)
			if err := f.d.ApplyCommit(10, 1000); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if got := f.sent(); len(got) != 0 {
				t.Errorf("%d row changes sent", len(got))
			}
		})
	}
}

package xlog

// toast_decode.go — out-of-line (TOAST) values in logical decoding
// (reorderbuffer.c ReorderBufferToast*). M0149-0080f.
//
// A row that stores a value out of line holds only a pointer; the value is
// in chunks, rows of the table's TOAST relation that the same transaction
// inserts first. The reorder buffer collects those chunks per transaction
// and hands them to the output plugin with the row, which rebuilds the
// value. A pointer without chunks belongs to a value the transaction did
// not write: an UPDATE sends it as unchanged.
//
// PG forgets the chunks after each row, except within a multi-insert, whose
// chunks all precede its rows. goopg's batched inserts look the same in
// WAL but are logged row by row, so a value is dropped when its own row has
// been handled instead.

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

const (
	// toastPointerSize is the stored pointer: the external marker byte
	// (VARATT_IS_1B_E), then value id, stored length and chunk count, each
	// 4 bytes big-endian (executor toastStore).
	toastPointerSize = 13
	// toastPointerCompressed marks, in the chunk count, stored bytes that
	// are a PGLZ-compressed inline varlena (executor toastCompressedFlag).
	toastPointerCompressed = uint32(1) << 31
)

// toastKey names an out-of-line value: its TOAST relation and value id.
type toastKey struct{ rel, id uint32 }

// toastSet is a transaction's toast_hash: the chunks it wrote for values
// whose row has not been handled yet, in WAL order.
type toastSet struct {
	values map[toastKey][]toastChunk
	err    error // the first chunk that could not be decoded
}

type toastChunk struct {
	seq  int32
	data []byte
}

// add is ReorderBufferToastAppendChunk: a chunk row is (chunk_id int4,
// chunk_seq int4, chunk_data bytea). The sequence is checked when the value
// is rebuilt, where the error can be reported.
func (s *toastSet) add(c Change) {
	tup, err := storage.ParseHeapTuple(c.NewTuple)
	if err == nil && len(tup.Data) < 9 {
		err = fmt.Errorf("chunk row has %d bytes", len(tup.Data))
	}
	var data []byte
	if err == nil {
		data, _, err = pgoDecodePhysicalVarlena(tup.Data[8:])
	}
	if err != nil {
		if s.err == nil {
			s.err = fmt.Errorf("toast relation %d: %w", c.Rel.RelOid, err)
		}
		return
	}
	k := toastKey{c.Rel.RelOid, binary.LittleEndian.Uint32(tup.Data[0:4])}
	s.values[k] = append(s.values[k], toastChunk{int32(binary.LittleEndian.Uint32(tup.Data[4:8])), data})
}

// value rebuilds the value ptr (the 12 bytes after the marker) points to
// (ReorderBufferToastReplace). ok is false when the transaction wrote no
// chunk of it. Missing or extra chunks are an error, never a short value.
func (s *toastSet) value(toastRel uint32, ptr []byte) (val []byte, ok bool, err error) {
	if s == nil {
		return nil, false, nil
	}
	id := binary.BigEndian.Uint32(ptr[0:4])
	size := binary.BigEndian.Uint32(ptr[4:8])
	count := binary.BigEndian.Uint32(ptr[8:12])
	compressed := count&toastPointerCompressed != 0
	count &^= toastPointerCompressed

	chunks, found := s.values[toastKey{toastRel, id}]
	if !found {
		return nil, false, s.err
	}
	if uint32(len(chunks)) != count {
		return nil, false, fmt.Errorf("got %d chunks for toast value %d instead of %d", len(chunks), id, count)
	}
	var total uint64
	for i, c := range chunks {
		if c.seq != int32(i) {
			return nil, false, fmt.Errorf("got sequence entry %d for toast chunk %d instead of seq %d", c.seq, id, i)
		}
		total += uint64(len(c.data))
	}
	if total != uint64(size) {
		return nil, false, fmt.Errorf("toast value %d has %d bytes instead of %d", id, total, size)
	}
	val = make([]byte, 0, total)
	for _, c := range chunks {
		val = append(val, c.data...)
	}
	if compressed {
		if val, _, err = pglz.DecodeInlineCompressed(val); err != nil {
			return nil, false, fmt.Errorf("toast value %d: %w", id, err)
		}
	}
	return val, true, nil
}

// replay prepares queued changes for the output plugin: TOAST relation
// changes move into t.toast instead of being sent, the rows that may need
// them get a reference to it, and UPDATE pairs are folded. t.toast outlives
// the call, so a stream segment may end between a value's chunks and its
// row. Dropping the TOAST changes first also keeps a DELETE and its INSERT
// adjacent when chunks were logged between them.
func (t *txn) replay(in []Change) []Change {
	hasToast := t.toast != nil
	for i := 0; i < len(in) && !hasToast; i++ {
		hasToast = catalog.IsToastRelOID(in[i].Rel.RelOid)
	}
	if !hasToast {
		return foldChanges(in)
	}
	if t.toast == nil {
		t.toast = &toastSet{values: map[toastKey][]toastChunk{}}
	}
	out := make([]Change, 0, len(in))
	for _, c := range in {
		if catalog.IsToastRelOID(c.Rel.RelOid) {
			if c.Kind == ChangeInsert {
				t.toast.add(c)
			}
			continue
		}
		if c.Kind == ChangeInsert || c.Kind == ChangeUpdate {
			c.toast = t.toast
		}
		out = append(out, c)
	}
	return foldChanges(out)
}

// mergeToast moves the values of a subtransaction's set into t.
func (t *txn) mergeToast(from *toastSet) {
	if from == nil {
		return
	}
	if t.toast == nil {
		t.toast = from
		return
	}
	for k, v := range from.values {
		t.toast.values[k] = append(t.toast.values[k], v...)
	}
	if t.toast.err == nil {
		t.toast.err = from.err
	}
}

// externalFunc decides what an out-of-line column of a tuple is sent as: a
// pgoutput status byte and, for pgoColText, the value's text. ptr is the 12
// pointer bytes.
type externalFunc func(col ColumnDef, ptr []byte) (status byte, text []byte, err error)

// newTupleExternal handles a new tuple: the rebuilt value, or unchanged
// (logicalrep_write_tuple's VARATT_IS_EXTERNAL_ONDISK arm).
//
// Two cases stay errors, because the subscriber would lose data without
// noticing. An INSERT always writes its own chunks, and a subscriber stores
// an unchanged column of one as NULL. An unchanged replica identity column
// leaves the subscriber unable to find the row, or a row filter testing
// NULL: PG logs that column, flattened, in the old tuple
// (ExtractReplicaIdentity), and goopg does not (M0149-0118).
func (p *PgOutput) newTupleExternal(c Change) externalFunc {
	toastRel := catalog.ToastRelOID(c.Rel.RelOid)
	return func(col ColumnDef, ptr []byte) (byte, []byte, error) {
		val, ok, err := c.toast.value(toastRel, ptr)
		switch {
		case err != nil:
			return 0, nil, err
		case ok:
			return pgoColText, toastValueText(col.Type, val), nil
		case c.Kind != ChangeUpdate:
			return 0, nil, fmt.Errorf("no chunks for an out-of-line value of an inserted row")
		case col.ReplIdent:
			return 0, nil, fmt.Errorf("unchanged out-of-line value in a replica identity column is not supported")
		}
		return pgoColUnchanged, nil, nil
	}
}

// oldTupleExternal handles an old tuple. PG logs old tuples with their
// out-of-line values flattened; goopg logs the pointer (M0149-0118), so a
// column the subscriber identifies the row by is an error. The others are
// NULL in a key-only old tuple.
func oldTupleExternal(keyOnly bool) externalFunc {
	return func(col ColumnDef, _ []byte) (byte, []byte, error) {
		if keyOnly && !col.ReplIdent {
			return pgoColNull, nil, nil
		}
		return 0, nil, fmt.Errorf("out-of-line value in an old row is not supported")
	}
}

// toastValueText is the text form of a rebuilt value. The executor stores
// bytea's bytes out of line and every other type's text
// (ToastLargeColumnsIfNeeded, detoastedDatumForType).
func toastValueText(t catalog.Type, val []byte) []byte {
	if !t.IsArray && strings.EqualFold(t.Name, "bytea") {
		out := make([]byte, 2+hex.EncodedLen(len(val)))
		out[0], out[1] = '\\', 'x'
		hex.Encode(out[2:], val)
		return out
	}
	return val
}

// dropToast forgets the values c's new tuple points to once c has been
// handled, whether or not it was published (ReorderBufferToastReset). A
// later change of the row in the same transaction then sends them as
// unchanged, as PG does, and a streamed transaction does not keep them.
func (p *PgOutput) dropToast(leaf *RelationDef, c Change) {
	if c.toast == nil || len(c.toast.values) == 0 || len(c.NewTuple) == 0 {
		return
	}
	toastRel := catalog.ToastRelOID(c.Rel.RelOid)
	// The walk's output is not used, and a tuple it cannot decode has
	// already been reported by the encoder if it was published.
	_, _ = encodePgoTupleMasked(leaf.Columns, c.NewTuple, nil, nil, func(_ ColumnDef, ptr []byte) (byte, []byte, error) {
		delete(c.toast.values, toastKey{toastRel, binary.BigEndian.Uint32(ptr[0:4])})
		return pgoColUnchanged, nil, nil
	})
}

package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// ToastThreshold is the value length above which a column is stored
// out-of-line in the TOAST relation. Mirrors PostgreSQL's
// TOAST_TUPLE_THRESHOLD (≈ 2 KB). Values smaller than this limit are
// stored inline in the main heap page.
const ToastThreshold = 2000

// ToastMaxChunkSize is the maximum payload size per TOAST chunk row.
// Each chunk carries at most this many bytes of the original value.
const ToastMaxChunkSize = 1996

// toastCompressedFlag marks, in the high bit of a TOAST pointer's
// num_chunks word, that the out-of-line bytes are a PGLZ-compressed inline
// varlena (VARATT_IS_4B_C, built by pglz.BuildCompressedVarlena) rather
// than the raw value, and must be run through pglz.DecodeInlineCompressed
// on detoast. Free to steal because num_chunks is bounded by
// maxDetoastChunks (1<<20) and never approaches 2^31.
const toastCompressedFlag = uint32(1) << 31

// Detoast sanity bounds reject corrupted or accidental TOAST pointers before
// they can trigger unbounded allocations during reassembly.
const (
	maxDetoastChunks   = 1 << 20
	maxDetoastTotalLen = maxDetoastChunks * ToastMaxChunkSize
)

// detoastValueCalls counts DetoastValue invocations process-wide (EX1-03).
// The cost model is honest only when measured: each resolved pointer costs
// one TOAST-relation sequential scan (no chunk index), so the win is purely
// fewer resolutions (proportional to referenced columns), never faster
// resolution. The witness matrix asserts these counts, not just time.
// Tests reset via ResetDetoastValueCalls and read via DetoastValueCalls.
var detoastValueCalls atomic.Int64

// DetoastValueCalls returns the process-wide DetoastValue invocation count.
func DetoastValueCalls() int64 {
	return detoastValueCalls.Load()
}

// ResetDetoastValueCalls zeroes the DetoastValue invocation count (tests).
func ResetDetoastValueCalls() {
	detoastValueCalls.Store(0)
}

// toastRelOIDOffset is added to the main-heap RelOid to derive the TOAST
// table's RelOid. Keeps the TOAST file separate from the main heap without
// requiring a full catalog entry.
const toastRelOIDOffset = uint32(100_000_000)

// toastCols is the fixed column schema for every TOAST table.
// chunk_id  oid  — identifies the TOAST value (its OID)
// chunk_seq int4 — sequence number within the value, starting at 0
// chunk_data bytea — the raw payload bytes for this chunk
var toastCols = []catalog.Column{
	{Name: "chunk_id", Type: catalog.Type{Name: "oid"}, Ordinal: 0},
	{Name: "chunk_seq", Type: catalog.Type{Name: "int4"}, Ordinal: 1},
	{Name: "chunk_data", Type: catalog.Type{Name: "bytea"}, Ordinal: 2},
}

// toastRelOverrides maps a main relation (database, relfilenode) to the
// relfilenode of a real TOAST relation its pg_class row names — a PG-origin
// table replayed onto a goopg standby. Set by the catalog reload
// (RegisterToastRelOverride); everything else uses the synthetic offset.
// M0149-0029c slice 1.
var toastRelOverrides sync.Map // toastOverrideKey -> uint32

type toastOverrideKey struct{ db, rel uint32 }

// RegisterToastRelOverride records that the TOAST data of mainRel lives in the
// relation file toastFileOID of the same database (0 clears the override).
func RegisterToastRelOverride(mainRel storage.RelFileNode, toastFileOID uint32) {
	k := toastOverrideKey{mainRel.DBOid, mainRel.RelOid}
	if toastFileOID == 0 {
		toastRelOverrides.Delete(k)
		return
	}
	toastRelOverrides.Store(k, toastFileOID)
}

// ToastRelFor returns the RelFileNode of the TOAST table for mainRel.
func ToastRelFor(mainRel storage.RelFileNode) storage.RelFileNode {
	if v, ok := toastRelOverrides.Load(toastOverrideKey{mainRel.DBOid, mainRel.RelOid}); ok {
		return storage.RelFileNode{TblOid: mainRel.TblOid, DBOid: mainRel.DBOid, RelOid: v.(uint32), Fork: storage.MainFork}
	}
	return storage.RelFileNode{
		DBOid:  mainRel.DBOid,
		RelOid: mainRel.RelOid + toastRelOIDOffset,
		Fork:   storage.MainFork,
	}
}

// isToastableType reports whether the text or the bytes of a value are what is
// stored. For other types see longValueText.
func isToastableType(typeName string) bool {
	switch typeName {
	case "text", "varchar", "character varying",
		"char", "character", "bpchar",
		"bytea", "unknown", "json", "jsonb", "xml":
		return true
	}
	return false
}

// needsDetoast reports whether any datum in row is an unresolved TOAST pointer.
func needsDetoast(row Row) bool {
	for _, d := range row {
		if d.Kind == KindToastPointer {
			return true
		}
	}
	return false
}

// scanNeedsDetoast is needsDetoastPrefix for a row a scan decoded from a heap
// tuple: a tuple without HEAP_HASEXTERNAL cannot hold an external TOAST
// pointer — the decoder yields KindToastPointer only for an external varlena,
// and every writer sets the bit from pgRowHasExternal, as PG's heap_fill_tuple
// does — so the per-column walk runs only for a tuple that carries it. PG guards
// its toast handling the same way (HeapTupleHasExternal). TPC-H Q17 spent ~3 %
// walking lineitem's prefix on every row (M0122-0012 C51). With the deform
// poison armed (tests), a tuple without the bit is still walked, and a TOAST
// pointer in it panics: a writer that forgot the bit would be a wrong result.
func scanNeedsDetoast(hasExternal bool, row Row, n int) bool {
	if hasExternal {
		return needsDetoastPrefix(row, n)
	}
	if seqScanDeformPoison && needsDetoastPrefix(row, n) {
		panic("executor: a heap tuple without HEAP_HASEXTERNAL decoded to a TOAST pointer")
	}
	return false
}

// needsDetoastPrefix is needsDetoast over row[0:n], for callers holding a
// partially-deformed row whose tail is stale (seqScanOp's prefilter path).
// Scanning the whole row there would test the previous tuple's columns.
func needsDetoastPrefix(row Row, n int) bool {
	if n > len(row) {
		n = len(row)
	}
	for i := 0; i < n; i++ {
		if row[i].Kind == KindToastPointer {
			return true
		}
	}
	return false
}

// ToastLargeColumnsIfNeeded stores the values of row that are longer than
// ToastThreshold in the TOAST relation and puts a KindToastPointer datum in
// their place. The result is row itself if there are none.
func ToastLargeColumnsIfNeeded(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row) (Row, error) {
	if ctx == nil || ctx.Pool == nil {
		return row, nil
	}
	out := row
	for i := range cols {
		if fitsInline(&cols[i], &row[i]) {
			continue
		}
		d, _, err := toastDatum(ctx, rel, cols[i], row[i], ToastThreshold)
		if err != nil {
			return nil, err
		}
		if d.Kind != row[i].Kind || d.Kind == KindString && len(d.StringValue()) != len(row[i].StringValue()) {
			if &out[0] == &row[0] {
				out = slices.Clone(row)
			}
			out[i] = d
		}
	}
	return out, nil
}

// fitsInline reports the usual values that toastDatum would leave as they are, but for the
// blanks of a bpchar, which the encoder adds too.
func fitsInline(col *catalog.Column, d *Datum) bool {
	switch d.Kind {
	case KindBytes:
		return false
	case KindNumeric:
		return !isBigNumeric(*d)
	case KindString:
		const short = ToastThreshold / 32
		return !col.Type.IsArray && len(d.StringValue()) <= short && (len(col.Type.Args) == 0 || col.Type.Args[0] <= short)
	}
	return true
}

// toastDatum stores a value that takes more than limit bytes in the TOAST
// relation of rel and returns the pointer to it. A bpchar comes back padded.
func toastDatum(ctx *Context, rel storage.RelFileNode, col catalog.Column, d Datum, limit int) (Datum, bool, error) {
	switch d.Kind {
	case KindString, KindBytes:
	case KindNumeric:
		if !isBigNumeric(d) {
			return d, false, nil
		}
	default:
		return d, false, nil
	}
	if col.Type.Name == "bytea" && !col.Type.IsArray && d.Kind == KindString {
		// COPY and the apply worker give the text.
		if len(d.StringValue()) <= limit {
			return d, false, nil
		}
		b, err := byteaIn(d.StringValue(), 0)
		if err != nil {
			return d, false, err
		}
		d = NewBytesDatum(b)
	}
	var data []byte
	if isToastableType(col.Type.Name) && !col.Type.IsArray && col.Type.Class == 0 {
		switch d.Kind {
		case KindString:
			// M0143-0007b slice 2: a width-carrying bpchar is stored
			// BLANK-PADDED, and upstream pads at INPUT (`bpchar_input`,
			// postgres/src/backend/utils/adt/varchar.c) — so by the time
			// PostgreSQL decides whether to toast, the padding is already part
			// of the value and a wide `char(N)` is compressed like any other
			// oversized datum.
			//
			// goopg pads in `coerceTextLikeDatum`, which runs inside
			// `encodeValuePGCtx` — i.e. AFTER this decision. Measured against
			// PG 18.3 on 200 rows of `char(3000)` holding 'x': PG's heap is
			// 16 KB (`pg_column_size` 45, the padding compresses away) while
			// goopg's was 819 KB, because the short datum skipped this check
			// and the encoder then wrote 3000 raw bytes inline. Padding here
			// restores upstream's ORDER: pad, then decide.
			//
			// The padded value is written back into the row so the later
			// encode finds it already full width (`PadBpchar` is idempotent)
			// and so a toast pointer, when one is taken, covers the same bytes
			// upstream would have externalised.
			if padded := catalog.PadBpchar(col.Type, d.StringValue()); padded != d.StringValue() {
				d = NewStringDatum(padded)
			}
			data = []byte(d.StringValue())
		case KindBytes:
			data = d.BytesValue()
		default:
			return d, false, nil
		}
		if len(data) <= limit {
			return d, false, nil
		}
		if d.Kind == KindString {
			// COPY and the apply worker leave the check of the text to the codec,
			// which a value stored out of line does not reach.
			text, err := coerceTextLikeDatum(col.Type, d)
			if err != nil {
				return d, false, err
			}
			data = []byte(text)
		}
	} else {
		long, ok, err := longValue(ctx, col, d, limit)
		if err != nil || !ok {
			return d, false, err
		}
		data = long
	}
	if effectiveAttStorage(&col) == 'p' {
		return d, false, nil
	}
	// PG's toast_tuple_try_compression: before pushing an oversized
	// value out-of-line, try to PGLZ-compress it, unless the column's
	// STORAGE is EXTERNAL (which forbids compression). Keep the
	// compressed form only when it is strictly smaller than the raw
	// bytes, mirroring toast_compress_datum's "VARSIZE(tmp) <
	// VARSIZE(value)" acceptance test — an incompressible value is
	// stored raw exactly as before.
	storeData, compressed := data, false
	if col.Storage != "external" {
		if comp := pglz.Compress(data); comp != nil {
			blob := pglz.BuildCompressedVarlena(comp, len(data))
			if len(blob) < len(data) {
				storeData, compressed = blob, true
			}
		}
	}
	ptr, err := toastStore(ctx, ToastRelFor(rel), storeData, compressed)
	if err != nil {
		return d, false, fmt.Errorf("TOAST %s: %w", col.Name, err)
	}
	return NewToastPointerDatum(ptr), true, nil
}

// longValue returns the text of an array, a numeric or another value whose
// stored form is not its text, if that form takes more than limit bytes. The
// value is encoded for it, which also checks it, and read back, so that the text
// is the one that a scan gives. The chunks hold text because logical decoding
// sends it as it is (toastValueText). A value with OIDs of the user's types is
// stored as in the row, without the length.
func longValue(ctx *Context, col catalog.Column, d Datum, limit int) ([]byte, bool, error) {
	name := col.Type.Name
	switch {
	case !pgPhysicalTypeIsVarlena(col.Type):
		return nil, false, nil
	case col.Type.IsArray:
		if d.Kind != KindString || arrayStoredBound(col.Type, len(d.StringValue())) <= limit {
			return nil, false, nil
		}
	case name == "numeric" || name == "decimal":
		if d.Kind == KindString && len(d.StringValue()) <= limit {
			return nil, false, nil
		}
	default:
		if v := storedValueOf(&d); v != nil && len(v.stored)+4 <= limit && v.isOf(ctx, &col.Type) {
			return nil, false, nil
		}
		// The fields of a row can take more bytes than their text.
		if d.Kind != KindString || len(d.StringValue()) <= limit/32 {
			return nil, false, nil
		}
	}
	enc, err := encodeValuePGCtx(col.Type, d, ctx, 0)
	if err != nil {
		return nil, false, err
	}
	if len(enc) <= limit {
		return nil, false, nil
	}
	if col.Type.Class != 0 {
		payload, _, err := decodePhysicalPGVarlena(enc)
		return payload, err == nil, err
	}
	v, err := ctx.decodeValue(col.Type, enc, array.DefaultOutputStyle())
	if err != nil {
		return nil, false, err
	}
	if v.Kind != KindString && v.Kind != KindNumeric {
		return nil, false, nil
	}
	return []byte(v.Format()), true, nil
}

// arrayStoredBound is an upper bound of the size of a stored array whose text
// has n bytes: an element takes a separator and a character at least.
func arrayStoredBound(t catalog.Type, n int) int {
	if t.Class != 0 && t.Class != catalog.ClassEnum {
		return arrayHeaderSize + 32*n // "()" has a header too
	}
	_, size, _, varlena, ok := arrayElemTypeInfo(t.Name)
	if varlena || !ok {
		return arrayHeaderSize + n + 8*(n/2+1)
	}
	return arrayHeaderSize + (size+8)*(n/2+1)
}

// toastWidest is the last resort of heap_toast_insert_or_update: a row that is
// too long although none of its values is gets the widest one stored out of
// line. ok is false if there is none left.
func toastWidest(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row) (Row, bool, error) {
	if ctx == nil || ctx.Pool == nil {
		return row, false, nil
	}
	widest, size := -1, 13 // the size of a pointer
	for i, col := range cols {
		d := row[i]
		if d.IsNull() || d.Kind == KindToastPointer || !pgPhysicalTypeIsVarlena(col.Type) || effectiveAttStorage(&col) == 'p' {
			continue
		}
		enc, err := encodeValuePGCtx(col.Type, d, ctx, 0)
		if err != nil {
			return nil, false, err
		}
		if len(enc) > size {
			widest, size = i, len(enc)
		}
	}
	if widest < 0 {
		return row, false, nil
	}
	d, ok, err := toastDatum(ctx, rel, cols[widest], row[widest], 0)
	if err != nil || !ok {
		return row, false, err
	}
	out := slices.Clone(row)
	out[widest] = d
	return out, true, nil
}

// toastAndEncodeRow gives the data area of the tuple that stores row, with long
// values out of line, and the row with the pointers to them. The data area begins at
// position room of the buffer.
func toastAndEncodeRow(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row, room int) (Row, []byte, error) {
	fail := func(err error) (Row, []byte, error) {
		// Keep an ExecError (22P02 invalid input, 22003 out of range) as it is.
		var ee *ExecError
		if errors.As(err, &ee) {
			return nil, nil, ee
		}
		return nil, nil, &ExecError{Code: "XX000", Message: err.Error()}
	}
	row, err := ToastLargeColumnsIfNeeded(ctx, rel, cols, row)
	if err != nil {
		return fail(err)
	}
	for {
		body, err := appendRowPGCtx(make([]byte, room, room+256), cols, row, ctx, 0)
		if err != nil {
			return fail(err)
		}
		size := (23+len(NullBitmapPG(row))+7)&^7 + len(body) - room
		if size <= storage.MaxHeapTupleSize {
			return row, body, nil
		}
		var ok bool
		if row, ok, err = toastWidest(ctx, rel, cols, row); err != nil {
			return fail(err)
		} else if !ok {
			return fail(&ExecError{Code: "54000", Message: fmt.Sprintf("row is too big: size %d, maximum size %d", (size+7)&^7, storage.MaxHeapTupleSize)})
		}
	}
}

// toastStore slices data into ToastMaxChunkSize chunks, writes each chunk
// as a tuple in the TOAST relation, and returns the 12-byte pointer that
// will be embedded in the main heap tuple.
func toastStore(ctx *Context, toastRel storage.RelFileNode, data []byte, compressed bool) ([]byte, error) {
	oid, err := toastNewID(ctx, toastRel)
	if err != nil {
		return nil, err
	}
	var seq int32
	for off := 0; off < len(data); off += ToastMaxChunkSize {
		end := off + ToastMaxChunkSize
		if end > len(data) {
			end = len(data)
		}
		chunkData := append([]byte(nil), data[off:end]...)
		chunkRow := Row{
			{Kind: KindInt, Int: int64(oid)},
			{Kind: KindInt, Int: int64(seq)},
			NewBytesDatum(chunkData),
		}
		// PG-native physical format (M0111-0002): TOAST chunks are a normal
		// heap table, so they follow the single unified row format. The three
		// columns (oid, seq, bytea) are never NULL, so no bitmap is needed;
		// natts marks the tuple PG-physical for the header-driven decoder.
		body, err := EncodeRowPG(toastCols, chunkRow)
		if err != nil {
			return nil, err
		}
		tuple := storage.NewHeapTuple(effectiveWriterXID(ctx), storage.InvalidTransactionID, body)
		tuple.Header.SetNatts(len(toastCols))
		tuple.Header.Infomask |= storage.HeapXmaxInvalid
			// M0129-S8.3c: stamp the inserting command id (cmin).
			tuple.Header.SetCmin(ctx.outputCommandID())
			if err := writeHeapTupleToRel(ctx, toastRel, tuple); err != nil {
			return nil, err
		}
		seq++
	}
	// 12-byte pointer: toast_oid(4) | total_len(4) | num_chunks(4).
	// total_len/num_chunks describe the bytes physically stored in the
	// TOAST relation (the compressed varlena blob when compressed==true);
	// the high bit of the num_chunks word carries the compressed flag so
	// DetoastValue knows to decode the reassembled blob.
	chunkWord := uint32(seq)
	if compressed {
		chunkWord |= toastCompressedFlag
	}
	ptr := make([]byte, 12)
	binary.BigEndian.PutUint32(ptr[0:4], oid)
	binary.BigEndian.PutUint32(ptr[4:8], uint32(len(data)))
	binary.BigEndian.PutUint32(ptr[8:12], chunkWord)
	return ptr, nil
}

// writeHeapTupleToRel appends tuple to the last (or new) page of rel.
// Lightweight version of writeHeapRowReturning that skips TOAST recursion
// and FSM/VM updates (TOAST tables are not tracked in those maps).
func writeHeapTupleToRel(ctx *Context, rel storage.RelFileNode, tuple storage.HeapTuple) error {
	raw, err := tuple.MarshalBinary()
	if err != nil {
		return err
	}
	// Mirror markHeapInsertDirty/operators_storage.go's per-insert WAL
	// discipline (not a bare ctx.Pool.MarkDirty): MarkDirty's FPI-on-
	// first-dirty-only behaviour means the 2nd-4th TOAST chunk written
	// into an already-dirty page in the same checkpoint epoch would
	// otherwise produce zero WAL output, losing those chunks on an
	// unclean crash before the next checkpoint even though the pointer
	// in the (WAL-protected) main tuple survives. See deferral-ledger
	// row appended by root-0022.
	logHeap := ctx.Pool.LogHeapInsert()
	tryAppend := func(blk storage.BlockNumber) (bool, error) {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return false, err
		}
		slot.Lock()
		if storage.IsNew(slot.Page()) {
			if err := storage.InitPage(slot.Page()); err != nil {
				slot.Unlock()
				ctx.Pool.Unpin(slot)
				return false, err
			}
		}
		lineSlot, addErr := storage.PageAddHeapTuple(slot.Page(), tuple)
		if addErr == nil {
			derr := markHeapInsertDirty(ctx.Pool, slot, logHeap, rel, blk, lineSlot, raw)
			// M0146-0063b: an insert leaves the page no longer all-visible
			// (heap_insert's visibilitymap_clear).
			if ctx.VM != nil {
				ctx.VM.ClearBlockNoWAL(rel, blk)
			}
			slot.Unlock()
			ctx.Pool.Unpin(slot)
			if derr != nil {
				return false, derr
			}
			return true, nil
		}
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		if addErr.Error() == storage.ErrNoSpaceInPage.Error() {
			return false, nil
		}
		return false, addErr
	}
loop:
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return err
	}
	if nBlocks > 0 {
		ok, err := tryAppend(nBlocks - 1)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	slot, blk, err := ctx.Pool.PinNewWithXID(rel, ctx.Tx.XID)
	if err != nil {
		return err
	}
	slot.Lock()
	lineSlot, err := storage.PageAddHeapTuple(slot.Page(), tuple)
	if err != nil {
		retry := filledByOthers(slot.Page(), err)
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		if retry {
			goto loop
		}
		return err
	}
	derr := markHeapInsertDirty(ctx.Pool, slot, logHeap, rel, blk, lineSlot, raw)
	// M0146-0063b: as above.
	if ctx.VM != nil {
		ctx.VM.ClearBlockNoWAL(rel, blk)
	}
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	return derr
}

// DetoastValue reads a TOAST pointer and reassembles the original value
// by scanning the TOAST relation for chunks with the matching OID.
func DetoastValue(ctx *Context, toastRel storage.RelFileNode, pointer []byte) ([]byte, error) {
	detoastValueCalls.Add(1)
	if len(pointer) != 12 {
		return nil, fmt.Errorf("invalid TOAST pointer: %d bytes (want 12)", len(pointer))
	}
	oid := binary.BigEndian.Uint32(pointer[0:4])
	totalLen := int(binary.BigEndian.Uint32(pointer[4:8]))
	chunkWord := binary.BigEndian.Uint32(pointer[8:12])
	compressed := chunkWord&toastCompressedFlag != 0
	numChunks := int(chunkWord &^ toastCompressedFlag)
	if totalLen < 0 || totalLen > maxDetoastTotalLen {
		return nil, fmt.Errorf("invalid TOAST pointer: implausible total length %d", totalLen)
	}
	if numChunks <= 0 {
		if totalLen == 0 {
			return []byte{}, nil
		}
		return nil, fmt.Errorf("invalid TOAST pointer: total length %d with non-positive chunk count %d", totalLen, numChunks)
	}
	if numChunks > maxDetoastChunks {
		return nil, fmt.Errorf("invalid TOAST pointer: implausible chunk count %d", numChunks)
	}
	if totalLen > numChunks*ToastMaxChunkSize {
		return nil, fmt.Errorf("invalid TOAST pointer: total length %d exceeds %d chunks", totalLen, numChunks)
	}
	chunks := make([][]byte, numChunks)
	// review/260831 ES-17: the scan stops as soon as this value's chunks have
	// all been seen. goopg's TOAST relation has no chunk index yet (upstream
	// reads chunks through pg_toast_<rel>_index on (chunk_id, chunk_seq)), so
	// this is still a sequential scan — but it no longer keeps reading the
	// whole relation after the value has been reassembled.
	found := 0

	nBlocks, err := ctx.Pool.NBlocks(toastRel)
	if err != nil {
		return nil, fmt.Errorf("TOAST detoast NBlocks: %w", err)
	}
	for blk := storage.BlockNumber(0); blk < nBlocks && found < numChunks; blk++ {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: toastRel, Block: blk})
		if err != nil {
			return nil, err
		}
		slot.RLock()
		page := slot.Page()
		if storage.IsNew(page) {
			slot.RUnlock()
			ctx.Pool.Unpin(slot)
			continue
		}
		count, _ := storage.PageLinePointerCount(page)
		for s := uint16(1); s <= uint16(count); s++ {
			t, err := storage.PageGetHeapTuple(page, s)
			if err != nil {
				continue
			}
			if !ctx.tupleVisible(&t.Header) {
				continue
			}
			row, err := DecodeHeapTupleRow(toastCols, t, nil)
			if err != nil {
				slot.RUnlock()
				ctx.Pool.Unpin(slot)
				return nil, unreadableTuple(toastRel, storage.ItemPointer{Block: blk, Offset: s}, err)
			}
			if row[0].Kind != KindInt || uint32(row[0].Int) != oid {
				continue
			}
			seq := int(row[1].Int)
			if seq < 0 || seq >= numChunks {
				continue
			}
			// decodeValue's default case returns KindString for varlen
			// types (even bytea). Accept both kinds so chunk data
			// stored as either bytes or string is correctly captured.
			var chunk []byte
			switch row[2].Kind {
			case KindBytes:
				chunk = row[2].BytesValue()
			case KindString:
				chunk = []byte(row[2].StringValue())
			default:
				continue
			}
			// A chunk_seq is unique per chunk_id, so a second sighting would be
			// a duplicate (or an older, invisible version already filtered
			// above); count each sequence once.
			if chunks[seq] == nil {
				found++
			}
			chunks[seq] = chunk
			if found == numChunks {
				break
			}
		}
		slot.RUnlock()
		ctx.Pool.Unpin(slot)
	}
	result := make([]byte, 0, totalLen)
	for seq, c := range chunks {
		if c == nil {
			return nil, &ExecError{Code: "XX001", Message: fmt.Sprintf("missing chunk number %d for toast value %d in pg_toast_%d", seq, oid, toastRel.RelOid-toastRelOIDOffset)}
		}
		result = append(result, c...)
	}
	if compressed {
		// The reassembled bytes are the inline-compressed varlena built by
		// pglz.BuildCompressedVarlena at store time; decode back to the raw
		// value (the length is self-described in the varlena's va_tcinfo).
		orig, _, err := pglz.DecodeInlineCompressed(result)
		if err != nil {
			return nil, fmt.Errorf("detoast decompress oid %d: %w", oid, err)
		}
		return orig, nil
	}
	return result, nil
}

// detoastedDatum makes the value of a column from the bytes that toastDatum
// has stored.
func detoastedDatum(ctx *Context, col catalog.Column, data []byte) (Datum, error) {
	if col.Type.Class != 0 {
		stored := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(data)), uint32(4+len(data))<<2)
		return ctx.decodeValue(col.Type, append(stored, data...), array.DefaultOutputStyle())
	}
	if !col.Type.IsArray {
		switch col.Type.Name {
		case "bytea":
			return NewBytesDatum(data), nil
		case "numeric", "decimal":
			enc, err := encodeValuePG(col.Type, NewStringDatum(string(data)))
			if err != nil {
				return Datum{}, err
			}
			d, _, err := decodePhysicalPGValueMctx(col.Type, enc, nil)
			return d, err
		}
	} else if strings.HasPrefix(col.Type.Name, "reg") {
		// The names of the objects are those of now.
		enc, err := encodeArrayValuePG(col.Type, NewStringDatum(string(data)))
		if err != nil {
			return Datum{}, err
		}
		d, _, err := decodeArrayValuePGStyled(col.Type, enc, arrayOutputStyle(ctx))
		return d, err
	}
	return NewStringDatum(string(data)), nil
}

// DetoastAttr resolves a single KindToastPointer attribute, replacing it
// with the original (detoasted) string/bytes (EX1-03b). A non-pointer datum
// is returned unchanged; sibling attributes are never touched — the caller
// owns the row copy discipline. mainRel is the heap relation the datum came
// from; the TOAST relation is derived from it via ToastRelFor.
func DetoastAttr(ctx *Context, mainRel storage.RelFileNode, col catalog.Column, d Datum) (Datum, error) {
	if d.Kind != KindToastPointer {
		return d, nil
	}
	if ctx == nil || ctx.Pool == nil {
		return d, nil
	}
	data, err := DetoastValue(ctx, ToastRelFor(mainRel), d.BytesValue())
	if err != nil {
		return Datum{}, fmt.Errorf("detoast column %s: %w", col.Name, err)
	}
	return detoastedDatum(ctx, col, data)
}

// DetoastRow resolves any KindToastPointer datums in row, replacing them
// with the original (detoasted) string/bytes. Returns the row unchanged
// if no detoasting is needed. mainRel is the heap relation the row came
// from; the TOAST relation is derived from it via ToastRelFor.
func DetoastRow(ctx *Context, mainRel storage.RelFileNode, cols []catalog.Column, row Row) (Row, error) {
	return DetoastRowBound(ctx, mainRel, cols, row, len(row))
}

// DetoastRowBound resolves KindToastPointer datums at positions i < bound
// only (EX1-03a). Narrowed detoast is sound IFF the reference walk is
// complete — the scan's deform/survivor bound already excludes exactly the
// columns no consumer reads ("walk-completeness is the whole safety story";
// there is no independent guard). Positions at/past bound keep whatever the
// caller left there (stale or poisoned); callers must therefore pair this
// with prefix-scoped needsDetoastPrefix scanning, never whole-row
// needsDetoast — a stale tail pointer would otherwise false-positive the
// skip-undetoastable path and skip a LIVE tuple. A bound at/above the row
// width behaves exactly as DetoastRow. Whole-row DetoastRow survives only
// where no bound exists (DML/EPQ/COPY paths — untouched).
func DetoastRowBound(ctx *Context, mainRel storage.RelFileNode, cols []catalog.Column, row Row, bound int) (Row, error) {
	if bound > len(row) {
		bound = len(row)
	}
	if bound < 0 {
		bound = 0
	}
	if ctx == nil || ctx.Pool == nil || !needsDetoastPrefix(row, bound) {
		return row, nil
	}
	toastRel := ToastRelFor(mainRel)
	newRow := make(Row, len(row))
	copy(newRow, row)
	for i := 0; i < bound; i++ {
		d := newRow[i]
		if d.Kind != KindToastPointer {
			continue
		}
		data, err := DetoastValue(ctx, toastRel, d.BytesValue())
		if err != nil {
			colName := ""
			if i < len(cols) {
				colName = cols[i].Name
			}
			return nil, fmt.Errorf("detoast column %s: %w", colName, err)
		}
		if i < len(cols) {
			if newRow[i], err = detoastedDatum(ctx, cols[i], data); err != nil {
				return nil, fmt.Errorf("detoast column %s: %w", cols[i].Name, err)
			}
		} else {
			newRow[i] = NewStringDatum(string(data))
		}
	}
	return newRow, nil
}

// wholeHeapRow decodes all of a tuple of rel, with its out-of-line values.
func wholeHeapRow(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, tup storage.HeapTuple) (Row, error) {
	row, err := ctx.decodeHeapTuple(cols, tup)
	if err != nil {
		return nil, scanDecodeError(err)
	}
	if needsDetoast(row) {
		if row, err = DetoastRow(ctx, rel, cols, row); err != nil {
			return nil, err
		}
	}
	return row, nil
}

// updateSetRefCols collects the scanned-row column ordinals read by the
// UPDATE SET-clause expressions (EX1-03b). It mirrors deformScanRefs'
// positively-understood set (plain column reads, constants, and the
// transparent comparison/arithmetic/boolean/cast/is-null wrappers): any
// other shape — FuncCall, subqueries, LIKE...ESCAPE patterns, whole-row
// refs — declines (fullRow=true) and the caller falls back to whole-row
// detoast. A missed arm costs performance, never correctness; an
// unattributed read would be silent corruption, so the default is decline.
// Out-of-range ordinals decline too: evalExpr would not read the scanned
// row for them, but attributing them to a sibling would be wrong.
// A (non-nil-empty, false) result means no SET expression reads any
// scanned column, so the eval row needs no detoasting at all.
func updateSetRefCols(set []optimizer.Expr, ncols int) (refs []int, fullRow bool) {
	seen := make(map[int]bool)
	out := []int{}
	for _, e := range set {
		if e == nil {
			continue
		}
		if !collectToastRefCols(e, &out, seen, ncols) {
			return nil, true
		}
	}
	return out, false
}

func collectToastRefCols(e optimizer.Expr, out *[]int, seen map[int]bool, ncols int) bool {
	switch x := e.(type) {
	case nil:
		// Diverges from deformScanRefs (which declines nil): a nil SET
		// arm reads nothing, so attributing it as ref-free is exact.
		return true
	case *optimizer.ColumnRef:
		if x.Index < 0 || x.Index >= ncols {
			return false
		}
		if !seen[x.Index] {
			seen[x.Index] = true
			*out = append(*out, x.Index)
		}
		return true
	case *optimizer.IntegerConst, *optimizer.StringConst, *optimizer.NumericConst,
		*optimizer.TypedStringLit, *optimizer.IntervalLit, *optimizer.NullConst,
		*optimizer.BooleanConst:
		return true
	case *optimizer.BinaryOp:
		return collectToastRefCols(x.Left, out, seen, ncols) &&
			collectToastRefCols(x.Right, out, seen, ncols)
	case *optimizer.UnaryOp:
		return collectToastRefCols(x.Operand, out, seen, ncols)
	case *optimizer.CastExpr:
		return collectToastRefCols(x.Operand, out, seen, ncols)
	case *optimizer.IsNullExpr:
		return collectToastRefCols(x.Operand, out, seen, ncols)
	case *optimizer.IsBoolExpr:
		return collectToastRefCols(x.Operand, out, seen, ncols)
	case *optimizer.IsDistinctFromExpr:
		return collectToastRefCols(x.Left, out, seen, ncols) &&
			collectToastRefCols(x.Right, out, seen, ncols)
	default:
		return false
	}
}

// detoastUpdateEvalRow builds the UPDATE SET-clause evaluation row
// (EX1-03b): when the SET expressions' column reads are fully attributed,
// only those attributes are resolved via DetoastAttr and siblings keep
// their raw TOAST pointer — mirroring PG's behaviour of leaving an
// unchanged TOASTed datum alone instead of needlessly re-toasting it on
// write. When fullRow is set (some SET shape declined) it falls back to
// whole-row DetoastRow, the exact pre-EX1-03 behaviour. With no attributed
// reads at all the row is returned untouched: no SET expression observes
// it, so there is nothing to resolve.
func detoastUpdateEvalRow(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row, refs []int, fullRow bool) (Row, error) {
	if len(refs) == 0 && !fullRow {
		return row, nil
	}
	// Full-width invariant: scanMatching hands this a full-width row, so
	// whole-row needsDetoast is exact here. Never call this with a
	// narrowed row — pair narrowed rows with needsDetoastPrefix.
	if !needsDetoast(row) {
		return row, nil
	}
	if fullRow {
		return DetoastRow(ctx, rel, cols, row)
	}
	out := make(Row, len(row))
	copy(out, row)
	for _, ci := range refs {
		if ci < 0 || ci >= len(out) || ci >= len(cols) {
			// Unreachable: updateSetRefCols declines out-of-range
			// ordinals to fullRow. Loud (not silent-skip): an
			// unattributed read would be silent corruption.
			return nil, fmt.Errorf("detoast UPDATE eval row: ref %d out of range (row %d, cols %d)", ci, len(out), len(cols))
		}
		if out[ci].Kind != KindToastPointer {
			continue
		}
		dd, err := DetoastAttr(ctx, rel, cols[ci], out[ci])
		if err != nil {
			return nil, err
		}
		out[ci] = dd
	}
	return out, nil
}

// sortChunks orders a slice of (seq, data) pairs by seq for deterministic
// reassembly. Used when chunks arrive out of order.
func sortChunks(seqs []int, chunks [][]byte) {
	type pair struct {
		seq  int
		data []byte
	}
	pairs := make([]pair, len(seqs))
	for i := range seqs {
		pairs[i] = pair{seqs[i], chunks[i]}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].seq < pairs[j].seq })
	for i, p := range pairs {
		seqs[i] = p.seq
		chunks[i] = p.data
	}
}

var _ = sortChunks // suppress unused warning; chunks already arrive in order

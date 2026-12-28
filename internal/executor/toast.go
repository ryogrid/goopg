package executor

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// ToastMaxChunkSize is the maximum payload size per TOAST chunk row.
// Each chunk carries at most this many bytes of the original value.
const ToastMaxChunkSize = 1996

// detoastValueCalls counts DetoastValue invocations process-wide (EX1-03).
// The witness matrix asserts these counts, not just time.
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
var toastCols = catalog.ToastCols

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
		TblOid: mainRel.TblOid,
		DBOid:  mainRel.DBOid,
		RelOid: mainRel.RelOid + toastRelOIDOffset,
		Fork:   storage.MainFork,
	}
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

// writeHeapTupleToRel appends tuple to the last (or new) page of rel.
// Lightweight version of writeHeapRowReturning that skips TOAST recursion
// and FSM/VM updates (TOAST tables are not tracked in those maps).
func writeHeapTupleToRel(ctx *Context, rel storage.RelFileNode, tuple storage.HeapTuple) (tid storage.ItemPointer, err error) {
	raw, err := tuple.MarshalBinary()
	if err != nil {
		return tid, err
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
			tid = storage.ItemPointer{Block: blk, Offset: lineSlot}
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
		return tid, err
	}
	if nBlocks > 0 {
		ok, err := tryAppend(nBlocks - 1)
		if err != nil || ok {
			return tid, err
		}
	}
	slot, blk, err := ctx.Pool.PinNewWithXID(rel, ctx.Tx.XID)
	if err != nil {
		return tid, err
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
		return tid, err
	}
	derr := markHeapInsertDirty(ctx.Pool, slot, logHeap, rel, blk, lineSlot, raw)
	// M0146-0063b: as above.
	if ctx.VM != nil {
		ctx.VM.ClearBlockNoWAL(rel, blk)
	}
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	return storage.ItemPointer{Block: blk, Offset: lineSlot}, derr
}

// DetoastValue returns the bytes, without a length word, of the value that a TOAST
// pointer in a row of mainRel names.
func DetoastValue(ctx *Context, mainRel storage.RelFileNode, pointer []byte) ([]byte, error) {
	stored, err := detoastStored(ctx, mainRel, pointer)
	if err != nil {
		return nil, err
	}
	return stored[4:], nil
}

// detoastStored is detoast_attr: the value with a length word of 4 bytes.
func detoastStored(ctx *Context, mainRel storage.RelFileNode, pointer []byte) ([]byte, error) {
	detoastValueCalls.Add(1)
	ptr, err := varatt.ParsePointer(pointer)
	if err != nil {
		return nil, &ExecError{Code: "XX001", Message: err.Error()}
	}
	if !ptr.Compressed() {
		stored := binary.LittleEndian.AppendUint32(make([]byte, 0, ptr.RawSize), uint32(ptr.RawSize)<<2)
		return fetchToastSlice(ctx, mainRel, ptr, 0, ptr.Size(), stored)
	}
	data, err := fetchToastSlice(ctx, mainRel, ptr, 0, ptr.Size(), nil)
	if err != nil {
		return nil, err
	}
	stored, err := varatt.Decompress(data, 4)
	if err != nil {
		return nil, &ExecError{Code: "XX001", Message: fmt.Sprintf("compressed data of toast value %d is corrupt: %v", ptr.ValueID, err)}
	}
	binary.LittleEndian.PutUint32(stored, uint32(len(stored))<<2)
	return stored, nil
}

// detoastedDatum makes the value of a column from the stored form of its type.
func detoastedDatum(ctx *Context, col catalog.Column, stored []byte) (Datum, error) {
	if col.Type.Class == 0 && !col.Type.IsArray {
		switch col.Type.Name {
		case "text", "varchar", "bpchar", "json", "xml":
			return NewStringDatum(string(stored[4:])), nil
		case "bytea":
			return NewBytesDatum(stored[4:]), nil
		}
	}
	return ctx.decodeValue(col.Type, stored, arrayOutputStyle(ctx))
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
	stored, err := detoastStored(ctx, mainRel, d.BytesValue())
	if err != nil {
		return Datum{}, fmt.Errorf("detoast column %s: %w", col.Name, err)
	}
	value, err := detoastedDatum(ctx, col, stored)
	value.Hi = d.Hi // storedNote
	return value, err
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
	newRow := make(Row, len(row))
	copy(newRow, row)
	for i := 0; i < bound; i++ {
		d := newRow[i]
		if d.Kind != KindToastPointer {
			continue
		}
		stored, err := detoastStored(ctx, mainRel, d.BytesValue())
		if err != nil {
			colName := ""
			if i < len(cols) {
				colName = cols[i].Name
			}
			return nil, fmt.Errorf("detoast column %s: %w", colName, err)
		}
		if i < len(cols) {
			if newRow[i], err = detoastedDatum(ctx, cols[i], stored); err != nil {
				return nil, fmt.Errorf("detoast column %s: %w", cols[i].Name, err)
			}
		} else {
			newRow[i] = NewStringDatum(string(stored[4:]))
		}
		newRow[i].Hi = d.Hi // storedNote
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

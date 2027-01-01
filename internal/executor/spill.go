package executor

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"os"

	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/optimizer"
)

// spillWriter writes Row slices to a temporary file using a binary
// format. Each row is prefixed with a 4-byte little-endian length.
type spillWriter struct {
	f    *os.File
	bw   *bufio.Writer
	path string
	buf  []byte // reusable encode buffer

	// Cached activity registry reference and procNum for IO wait-event
	// recording. Populated once at construction via LookupCurrentGoroutine;
	// safe because the spillWriter is single-goroutine and the goroutine
	// is registered (SetCurrentGoroutine in server.go) before any spill
	// writer is created. See docs/design/tpch-round5-fixes/01.
	reg     *activity.ActivityRegistry
	procNum int32
	hasReg  bool

	// lenBuf is the 4-byte frame header. It is a field rather than a
	// local because it is handed to w.f.Write as an io.Writer argument,
	// which makes a local array escape and cost one allocation per
	// spilled row.
	lenBuf [4]byte
}

// countTempWrites counts the blocks of temporary files, as temp_blks_written of
// pgBufferUsage (buffile.c), if the statement counts.
type countTempWrites struct {
	f *os.File
	u *storage.BufferUsage
}

func (c countTempWrites) Write(p []byte) (int, error) {
	n, err := c.f.Write(p)
	if c.u != nil {
		c.u.TempWritten.Add(int64(n+storage.BlockSize-1) / storage.BlockSize)
	}
	return n, err
}

type countTempReads struct {
	f *os.File
	u *storage.BufferUsage
}

func (c countTempReads) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	if c.u != nil {
		c.u.TempRead.Add(int64(n+storage.BlockSize-1) / storage.BlockSize)
	}
	return n, err
}

// newSpillWriter creates one spill file for ctx's statement.
//
// M0127-P3.3: the directory and the file name both come from PG's convention
// now (`<datadir>/base/pgsql_tmp/pgsql_tmp<pid>.*`, see internal/pgtemp) and
// the path is registered with ctx so the statement's end unlinks it even if
// this writer's owner never reaches Close. A nil ctx — unit-test operators
// built without one — keeps the old behaviour: the OS temp directory and no
// registration, so the caller stays responsible for its own file.
func newSpillWriter(ctx *Context) (*spillWriter, error) {
	dir, err := ctx.spillDir()
	if err != nil {
		return nil, err
	}
	w, err := newCountedSpillWriter(dir, ctx.bufferUsage())
	if err != nil {
		return nil, err
	}
	ctx.registerSpillFile(w.path, w.f)
	return w, nil
}

// newSpillWriterInDir is the directory-explicit form. It exists for the
// registry itself (which resolves the directory once per statement) and for
// tests that want a t.TempDir() with no Context at all.
func newSpillWriterInDir(dir string) (*spillWriter, error) { return newCountedSpillWriter(dir, nil) }

func newCountedSpillWriter(dir string, u *storage.BufferUsage) (*spillWriter, error) {
	f, err := os.CreateTemp(dir, file.FilePattern(os.Getpid()))
	if err != nil {
		return nil, fmt.Errorf("spillWriter: create temp file: %w", err)
	}
	// M0127-P3.2: the write buffer hashsize's walk-back already assumes.
	// hashsize.FileBufferBytes prices one BLCKSZ-sized buffer per batch file
	// when it decides whether more batches are worth their I/O (P3.1's
	// deferral row noted the buffer did not exist yet); sizing the buffer at
	// exactly that constant makes the assumption true instead of aspirational.
	// It also collapses the two write syscalls WriteRow used to make per row.
	w := &spillWriter{f: f, path: f.Name(), bw: bufio.NewWriterSize(countTempWrites{f, u}, hashsize.FileBufferBytes)}
	// Cache the registry reference once at construction time instead
	// of calling LookupCurrentGoroutine (→ runtime.Stack) on every
	// spilled row.  See docs/design/tpch-round5-fixes/01.
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
		w.reg = reg
		w.procNum = procNum
		w.hasReg = true
	}
	return w, nil
}

func (w *spillWriter) WriteRow(row Row) error {
	w.buf = w.buf[:0]
	w.buf = appendRowPayload(w.buf, row)
	return w.writeFrame()
}

// WriteRowHashed writes a row preceded by its 32-bit join hash value
// (M0127-P3.2; design leftdeep-joins/06 §2.2). It is the analogue of PG's
// ExecHashJoinSaveTuple (nodeHashjoin.c:1414), which stores the hashvalue
// ahead of the MinimalTuple so a reloaded tuple never has to re-evaluate the
// join keys to learn which batch it belongs to.
//
// The two writers share appendRowPayload/writeFrame on purpose: a hashed frame
// is a plain frame with four leading bytes, and the encode/decode pair here is
// exactly the sibling-path class that has to change together.
func (w *spillWriter) WriteRowHashed(hashValue uint32, row Row) error {
	w.buf = w.buf[:0]
	w.buf = binary.LittleEndian.AppendUint32(w.buf, hashValue)
	w.buf = appendRowPayload(w.buf, row)
	return w.writeFrame()
}

// ── E-14: keyed INNER frames ────────────────────────────────────────────────
//
// A spilled INNER (build-side) row is reloaded by loadInnerBatch, which used
// to recover the row's hash-table key by RE-EVALUATING the build key
// expression against the reloaded row (buildKeyOfRow). That makes the key
// columns permanently live in every retained build row, which is exactly the
// dead weight E-14 set out to remove (design
// docs/design/executor-e14-build-half/DESIGN.md §2: 6 of 15 retained columns
// on the Q9 fixture are this join's own key columns that nothing above reads).
// It is also redundant work: the key was already computed once, at build time.
//
// PG stores the hash value ahead of the tuple for the same reason —
// "so that we needn't recompute it" (ExecHashJoinSaveTuple,
// postgres/src/backend/executor/nodeHashjoin.c) — and its bucket search needs
// nothing else, because PG's buckets ARE hash buckets. goopg's table is keyed
// by the key's CANONICAL FORM (an int64 for the int lane, a datumKey string
// otherwise), so the 32-bit hash alone does not identify a bucket here; the
// canonical key has to ride along too.
//
// The frame is therefore [4B hash][1B tag][key][payload] where the payload is
// exactly appendRowPayload's, unchanged. encode and decode are the sibling
// pair this file's header names: they change together, and the test is the
// ROUND TRIP (spill_keyed_frame_test.go), in both directions and at width 0.

const (
	// spillKeyNone is a row whose join key was NULL. It cannot be filed in
	// the table at all; the reload path routes it the way the build loop
	// does. Never produced by today's writers (the build loop diverts NULL
	// keys before they can spill) — decoded defensively so a future writer
	// cannot make it a silent mis-file.
	spillKeyNone uint8 = 0
	// spillKeyInt is the int64 fast-path key (o.lazyIntHash).
	spillKeyInt uint8 = 1
	// spillKeyStr is the canonical datumKey string (o.lazyHash).
	spillKeyStr uint8 = 2
)

// spillRowKey is the hash-table key carried beside a spilled inner row. It is
// the CANONICAL form the map is keyed by, not the key Datum: the two lanes
// canonicalise differently and demoteIntHash's re-key is defined over the
// canonical forms, so carrying those is what makes a reload land in the same
// bucket as the original insert.
type spillRowKey struct {
	tag uint8
	i   int64
	s   string
}

// spillIntKey / spillStrKey are the two constructors, named so a call site
// reads as the lane it belongs to.
func spillIntKey(v int64) spillRowKey  { return spillRowKey{tag: spillKeyInt, i: v} }
func spillStrKey(s string) spillRowKey { return spillRowKey{tag: spillKeyStr, s: s} }

// WriteRowKeyed writes an inner-batch frame: the 32-bit routing hash, the
// canonical hash-table key, then the row payload.
func (w *spillWriter) WriteRowKeyed(hashValue uint32, k spillRowKey, row Row) error {
	w.buf = w.buf[:0]
	w.buf = binary.LittleEndian.AppendUint32(w.buf, hashValue)
	w.buf = appendSpillRowKey(w.buf, k)
	w.buf = appendRowPayload(w.buf, row)
	return w.writeFrame()
}

// appendSpillRowKey encodes the key. The int lane is fixed-width (the key is
// a full-range int64, so a varint would cost a byte on negatives for nothing);
// the string lane is length-prefixed because datumKey strings are binary.
func appendSpillRowKey(buf []byte, k spillRowKey) []byte {
	buf = append(buf, k.tag)
	switch k.tag {
	case spillKeyInt:
		buf = binary.LittleEndian.AppendUint64(buf, uint64(k.i))
	case spillKeyStr:
		buf = binary.AppendUvarint(buf, uint64(len(k.s)))
		buf = append(buf, k.s...)
	}
	return buf
}

// ReadRowKeyedInto is ReadRowHashedInto for frames written by WriteRowKeyed.
// The returned key's string field, when present, is a fresh string — the row
// itself keeps ReadRowInto's "valid until the next read" contract, but a map
// key must outlive the buffer it was decoded from.
func (r *spillReader) ReadRowKeyedInto(dst Row) (uint32, spillRowKey, Row, error) {
	data, err := r.readFrame()
	if err != nil {
		return 0, spillRowKey{}, nil, err
	}
	if len(data) < 5 {
		return 0, spillRowKey{}, nil, fmt.Errorf("spillReader: keyed frame shorter than its hash+tag prefix")
	}
	hashValue := binary.LittleEndian.Uint32(data[:4])
	k, n, err := decodeSpillRowKey(data[4:])
	if err != nil {
		return 0, spillRowKey{}, nil, err
	}
	row, err := decodeRowPayload(data[4+n:], dst)
	if err != nil {
		return 0, spillRowKey{}, nil, err
	}
	return hashValue, k, row, nil
}

// decodeSpillRowKey decodes one key, returning the bytes consumed.
func decodeSpillRowKey(data []byte) (spillRowKey, int, error) {
	if len(data) < 1 {
		return spillRowKey{}, 0, fmt.Errorf("spillReader: keyed frame missing key tag")
	}
	switch tag := data[0]; tag {
	case spillKeyNone:
		return spillRowKey{tag: spillKeyNone}, 1, nil
	case spillKeyInt:
		if len(data) < 9 {
			return spillRowKey{}, 0, fmt.Errorf("spillReader: truncated int64 spill key")
		}
		return spillIntKey(int64(binary.LittleEndian.Uint64(data[1:9]))), 9, nil
	case spillKeyStr:
		n, adv := binary.Uvarint(data[1:])
		if adv <= 0 {
			return spillRowKey{}, 0, fmt.Errorf("spillReader: invalid spill key length")
		}
		start := 1 + adv
		if uint64(len(data)-start) < n {
			return spillRowKey{}, 0, fmt.Errorf("spillReader: truncated string spill key")
		}
		return spillStrKey(string(data[start : start+int(n)])), start + int(n), nil
	default:
		return spillRowKey{}, 0, fmt.Errorf("spillReader: unknown spill key tag %d", tag)
	}
}

// appendRowPayload encodes one Row (column count + datums) onto buf.
func appendRowPayload(buf []byte, row Row) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(row)))
	for i := 0; i < len(row); {
		n := i
		for n < len(row) && row[n].Kind == KindNull {
			n++
		}
		if n > i {
			// A joined row has a cell for each column of its tables, and most are not read.
			buf = binary.AppendUvarint(append(buf, spillNulls), uint64(n-i))
			i = n
			continue
		}
		buf = encodeDatum(row[i], buf)
		i++
	}
	return buf
}

// These follow the kinds of Datum as the first byte of a value.
const (
	spillNulls        = 0xff // and their number
	spillSmallNumeric = 0xfe // the mantissa in 8 bytes, the scale in 2
	spillNoted        = 0xfd // the storedNote in 8 bytes, the value
)

// writeFrame emits w.buf prefixed by its little-endian 4-byte length.
func (w *spillWriter) writeFrame() error {
	binary.LittleEndian.PutUint32(w.lenBuf[:], uint32(len(w.buf)))
	waits := w.hasReg && w.bw.Available() < len(w.lenBuf)+len(w.buf)
	if waits {
		w.reg.WaitEventStart(w.procNum, activity.WaitTypeIO, activity.WaitBuffileWrite)
	}
	_, err1 := w.bw.Write(w.lenBuf[:])
	_, err2 := w.bw.Write(w.buf)
	if waits {
		w.reg.WaitEventEnd(w.procNum)
	}
	if err1 != nil {
		return err1
	}
	return err2
}

// Flush pushes the write buffer to the file without closing it. It exists for
// materialBuffer (M0127-P4.3), whose writer stays open across replays: a
// Materialize can be rescanned and then asked to grow, so the reader on the
// same path has to be able to see rows the buffer has not yet handed to the
// OS. Every other spill user writes the whole file, closes it, then reads.
func (w *spillWriter) Flush() error { return w.bw.Flush() }

func (w *spillWriter) Close() error {
	if err := w.bw.Flush(); err != nil {
		w.f.Close()
		return err
	}
	return w.f.Close()
}

func (w *spillWriter) Path() string { return w.path }

// spillReader reads rows written by spillWriter.
type spillReader struct {
	usage *storage.BufferUsage
	f    *os.File
	br   *bufio.Reader
	path string

	// M0054-0005b: reusable byte buffer for ReadRow's per-row
	// payload. The pre-fix path called `make([]byte, dataLen)`
	// per row, contributing to the cumulative byte-buffer churn
	// the M0054-0004 pprof survey flagged. The buffer grows
	// monotonically to fit the largest row seen and is never
	// shrunk — typical TPC-H rows are well-bounded so the steady
	// state is small.
	dataBuf []byte

	// Cached activity registry reference and procNum (mirrors spillWriter).
	// See docs/design/tpch-round5-fixes/01.
	reg     *activity.ActivityRegistry
	procNum int32
	hasReg  bool
}

// openSpillFile reads a file that newSpillWriter has made.
func (c *Context) openSpillFile(path string) (*spillReader, error) {
	return newCountedSpillReader(path, c.bufferUsage())
}

func newSpillReader(path string) (*spillReader, error) { return newCountedSpillReader(path, nil) }

func newCountedSpillReader(path string, u *storage.BufferUsage) (*spillReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("spillReader: open %s: %w", path, err)
	}
	r := &spillReader{f: f, path: path, usage: u, br: bufio.NewReaderSize(countTempReads{f, u}, hashsize.FileBufferBytes)}
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
		r.reg = reg
		r.procNum = procNum
		r.hasReg = true
	}
	return r, nil
}

func (r *spillReader) ReadRow() (Row, error) {
	// Backwards-compatible thin wrapper around ReadRowInto: allocate
	// a fresh Row and fill. Used by callers that need an OwnedRow
	// (e.g., parent retains the row).
	row, err := r.ReadRowInto(nil)
	if err != nil {
		return nil, err
	}
	return row, nil
}

// ReadRowInto (M0054-0005b-followup) decodes the next spilled row
// into the caller-provided `dst` slice when its capacity is
// sufficient; otherwise allocates a fresh slice and returns it.
// Either way, the returned Row's contents are invalidated by the
// next ReadRowInto call, so callers that retain rows must clone
// the result. Pipeline-pass callers pass a single reusable `dst`
// across calls.
func (r *spillReader) ReadRowInto(dst Row) (Row, error) {
	data, err := r.readFrame()
	if err != nil {
		return nil, err
	}
	return decodeRowPayload(data, dst)
}

// ReadRowHashedInto is ReadRowInto for frames written by WriteRowHashed
// (M0127-P3.2): it returns the stored 32-bit hash value alongside the row.
// The hash is what lets a reloaded batch tuple be re-routed to a later batch
// (design leftdeep-joins/06 §2.3, PG's nodeHashjoin.c:1172-1202 rules 2 and 3)
// without evaluating a single key expression.
func (r *spillReader) ReadRowHashedInto(dst Row) (uint32, Row, error) {
	data, err := r.readFrame()
	if err != nil {
		return 0, nil, err
	}
	if len(data) < 4 {
		return 0, nil, fmt.Errorf("spillReader: hashed frame shorter than its hash prefix")
	}
	hashValue := binary.LittleEndian.Uint32(data[:4])
	row, err := decodeRowPayload(data[4:], dst)
	if err != nil {
		return 0, nil, err
	}
	return hashValue, row, nil
}

// readFrame reads one length-prefixed frame into r.dataBuf and returns it.
// The returned slice is only valid until the next readFrame call.
func (r *spillReader) readFrame() ([]byte, error) {
	var lenBuf [4]byte
	waits := r.hasReg && r.br.Buffered() < len(lenBuf)
	if waits {
		r.reg.WaitEventStart(r.procNum, activity.WaitTypeIO, activity.WaitBuffileRead)
	}
	_, errLen := io.ReadFull(r.br, lenBuf[:])
	if waits {
		r.reg.WaitEventEnd(r.procNum)
	}
	if errLen != nil {
		return nil, errLen
	}
	dataLen := binary.LittleEndian.Uint32(lenBuf[:])
	// M0054-0005b: reuse r.dataBuf across calls to avoid the
	// per-row `make([]byte, dataLen)` allocation.
	if cap(r.dataBuf) < int(dataLen) {
		r.dataBuf = make([]byte, dataLen)
	} else {
		r.dataBuf = r.dataBuf[:dataLen]
	}
	data := r.dataBuf
	waits = r.hasReg && r.br.Buffered() < len(data)
	if waits {
		r.reg.WaitEventStart(r.procNum, activity.WaitTypeIO, activity.WaitBuffileRead)
	}
	_, errData := io.ReadFull(r.br, data)
	if waits {
		r.reg.WaitEventEnd(r.procNum)
	}
	if errData != nil {
		return nil, fmt.Errorf("spillReader: truncated row: %w", errData)
	}
	return data, nil
}

// decodeRowPayload decodes a column count + datums payload into dst when dst
// has the capacity, else into a fresh Row.
func decodeRowPayload(data []byte, dst Row) (Row, error) {
	nCols, n := binary.Uvarint(data)
	if n <= 0 {
		return nil, fmt.Errorf("spillReader: invalid column count")
	}
	// M0054-0005b-followup: reuse the caller-provided Row slot
	// when it has sufficient capacity. Saves the per-row
	// `make(Row, nCols)` allocation that the M0054-0004 in-use
	// heap pprof flagged as 1.65 GB live in Q9.
	row := dst
	if cap(row) < int(nCols) {
		row = make(Row, nCols)
	} else {
		row = row[:nCols]
	}
	pos := n
	for i := uint64(0); i < nCols; i++ {
		if pos < len(data) && data[pos] == spillNulls {
			nulls, n2 := binary.Uvarint(data[pos+1:])
			if n2 <= 0 || nulls == 0 || nulls > nCols-i {
				return nil, fmt.Errorf("spillReader: invalid number of nulls at col %d", i)
			}
			clear(row[i : i+nulls])
			pos += 1 + n2
			i += nulls - 1
			continue
		}
		d, n2, err := decodeDatum(data[pos:])
		if err != nil {
			return nil, fmt.Errorf("spillReader: decode col %d: %w", i, err)
		}
		row[i] = d
		pos += n2
	}
	return row, nil
}

func (r *spillReader) Close() error {
	err := r.f.Close()
	os.Remove(r.path)
	return err
}

// rewind repositions the reader on the first frame so the same file can be
// replayed more than once. M0127-P4.1 (07 §2): a merge join whose inner
// equal-key group overflowed to disk re-reads that file once per outer row of
// the group — the analogue of PG's ExecRestrPos, which rewinds the inner side
// to the marked position instead (nodeMergejoin.c EXEC_MJ_TESTOUTER).
func (r *spillReader) rewind() error {
	if _, err := r.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// The buffered reader may hold prefetched bytes from before the seek;
	// discard them so the replay starts at frame zero.
	r.br.Reset(countTempReads{r.f, r.usage})
	return nil
}

// closeKeepFile closes the descriptor WITHOUT unlinking. Close's unlink is the
// right default for a file a single reader consumes, but a caller that manages
// the path itself — because it opened several readers over one file, or
// because it deregisters the path from the statement registry
// (Context.removeSpillFile) — must not have the path removed out from under
// that bookkeeping.
func (r *spillReader) closeKeepFile() error { return r.f.Close() }

// encodeDatum serialises one Datum into buf, returning the extended slice.
func encodeDatum(d Datum, buf []byte) []byte {
	if d.Hi != 0 && hasStoredNote(d) {
		buf = binary.LittleEndian.AppendUint64(append(buf, spillNoted), d.Hi)
	}
	if d.Kind == KindNumeric && d.Flags == 0 {
		buf = binary.LittleEndian.AppendUint64(append(buf, spillSmallNumeric), uint64(d.Int))
		return binary.LittleEndian.AppendUint16(buf, uint16(d.Scale))
	}
	// Kind byte.
	buf = append(buf, byte(d.Kind))
	switch d.Kind {
	case KindNull:
		// nothing else
	case KindBool:
		if d.BoolValue() {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
	case KindInt:
		buf = binary.LittleEndian.AppendUint64(buf, uint64(d.Int))
	case KindString:
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(d.StringValue())))
		buf = append(buf, d.StringValue()...)
	case KindBytes:
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(d.BytesValue())))
		buf = append(buf, d.BytesValue()...)
	case KindTime:
		buf = binary.LittleEndian.AppendUint64(buf, uint64(d.Int))
		// The SQL subtype travels WITH the value, because nothing downstream
		// can re-derive it: a spilled row is read back as a bare `Row` with no
		// column types in reach, and TimeSubDate is what `date + integer`
		// (expr.go — upstream `date_pli`), `Format()`'s MDY rendering and the
		// `date`-typed cast arms all dispatch on.
		//
		// M0127-P5.9-s found it the expensive way: TPC-DS Q72's
		// `d3.d_date > d1.d_date + 5` failed with `operator + requires integer
		// operands` once the searched prefix put a spilling hash join under the
		// join that evaluates it, and the SAME query at `work_mem = '2GB'`
		// answered correctly — the type, not the value, was what the round trip
		// dropped. A comparison of two spilled dates still worked, which is why
		// the loss had gone unmeasured: `Int` survives and only the TYPE is
		// forgotten.
		//
		// Scale is written for the same reason and was the SECOND casualty,
		// found by M0127-P5.9-u's audit rather than by a query: a `timetz`
		// carries its offset east of UTC there (NewTimeTZDatum, minutes), and
		// compareDatum normalises to UTC through it. Dropping it silently
		// re-sorted spilled timetz values by local time and rendered them in
		// the wrong zone.
		//
		// Datum.Flags is deliberately NOT written. Its one remaining bit,
		// flagBigNumeric, describes a REPRESENTATION the numeric arm below
		// re-establishes for itself (`newNumeric` picks the fast/big path from
		// the mantissa it decodes), so carrying it across would let a decoded
		// numeric claim an arena mantissa it does not have.
		buf = append(buf, byte(d.TimeSub))
		buf = binary.LittleEndian.AppendUint16(buf, uint16(d.Scale))
		if d.TimeSub == TimeSubTimeTZ { // the zone to the second
			buf = binary.LittleEndian.AppendUint32(buf, uint32(d.TimeTZOffsetSecs()))
		}
	case KindInterval:
		buf = binary.LittleEndian.AppendUint32(buf, uint32(d.IntervalMonthsValue()))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(d.IntervalDaysValue()))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(d.IntervalMicrosValue()))
	case KindNumeric:
		// 2-byte int16 scale + length-prefixed signed-magnitude
		// big.Int bytes (1 sign byte + magnitude). Per-query
		// spill files have no on-disk back-compat constraint,
		// so the wider layout is safe; fits-int64 values still
		// pack into 2 + 4 + 1 + ≤8 bytes ≈ 15 bytes.
		buf = binary.LittleEndian.AppendUint16(buf, uint16(d.Scale))
		mant := numericMant(d)
		signByte := byte(0)
		if mant.Sign() < 0 || d.Flags&flagNegativeZero != 0 {
			signByte = 1
		}
		if d.Flags&flagFloatExp != 0 {
			signByte |= 2
		}
		mag := new(big.Int).Abs(mant).Bytes()
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(mag)))
		buf = append(buf, signByte)
		buf = append(buf, mag...)
	case KindEnum:
		// Int is the sort order (compareDatum orders by it); Buf is the label
		// (Format/StringValue render it). Both are needed — an enum that came
		// back with only one of them would either sort wrong or print wrong.
		// M0127-P5.9-u: this arm and KindToastPointer's were MISSING, so
		// encodeDatum wrote a bare kind byte and decodeDatum then failed the
		// whole spill with "unknown datum kind". Loud rather than silent, but a
		// query grouping or sorting an enum column simply could not spill.
		buf = binary.LittleEndian.AppendUint64(buf, uint64(d.Int))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(d.Buf)))
		buf = append(buf, d.Buf...)
	case KindToastPointer, KindStored:
		b := d.BytesValue()
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(b)))
		buf = append(buf, b...)
	}
	return buf
}

// decodeDatum reads one Datum from data, returning the value, bytes consumed, and error.
func decodeDatum(data []byte) (Datum, int, error) {
	if len(data) == 0 {
		return Datum{}, 0, fmt.Errorf("empty data")
	}
	kind := DatumKind(data[0])
	pos := 1
	switch kind {
	case spillNoted:
		if len(data) < 10 {
			return Datum{}, 0, fmt.Errorf("truncated note at %d", pos)
		}
		d, n, err := decodeDatum(data[9:])
		d.Hi = binary.LittleEndian.Uint64(data[1:])
		return d, 9 + n, err
	case spillSmallNumeric:
		if len(data) < 11 {
			return Datum{}, 0, fmt.Errorf("truncated numeric at %d", pos)
		}
		return Datum{Kind: KindNumeric, Int: int64(binary.LittleEndian.Uint64(data[1:])),
			Scale: int16(binary.LittleEndian.Uint16(data[9:]))}, 11, nil
	case KindNull:
		return NullDatum, pos, nil
	case KindBool:
		if pos >= len(data) {
			return Datum{}, 0, fmt.Errorf("truncated bool at %d", pos)
		}
		return NewBoolDatum(data[pos] != 0), pos + 1, nil
	case KindInt:
		if pos+8 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated int at %d", pos)
		}
		return Datum{Kind: KindInt, Int: int64(binary.LittleEndian.Uint64(data[pos:]))}, pos + 8, nil
	case KindString:
		if pos+4 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated string len at %d", pos)
		}
		slen := binary.LittleEndian.Uint32(data[pos:])
		pos += 4
		if pos+int(slen) > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated string body at %d (want %d)", pos, slen)
		}
		s := string(data[pos : pos+int(slen)])
		return NewStringDatum(s), pos + int(slen), nil
	case KindBytes:
		if pos+4 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated bytes len at %d", pos)
		}
		blen := binary.LittleEndian.Uint32(data[pos:])
		pos += 4
		if pos+int(blen) > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated bytes body at %d (want %d)", pos, blen)
		}
		b := make([]byte, blen)
		copy(b, data[pos:pos+int(blen)])
		return NewBytesDatum(b), pos + int(blen), nil
	case KindTime:
		if pos+11 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated time at %d", pos)
		}
		n := int64(binary.LittleEndian.Uint64(data[pos:]))
		d := Datum{Kind: KindTime, Int: n}
		// The subtype byte and Scale the encoder wrote; see there for why they
		// travel with the value. An out-of-range subtype is REJECTED rather
		// than clamped: a frame written by a future encoder that knows a
		// subtype this reader does not must fail loudly, because the quiet
		// alternative — decoding it as TimeSubTimestamp — is exactly the
		// wrong-answer mode this whole arm exists to close.
		sub := TimeSubtype(data[pos+8])
		if sub >= timeSubtypeCount {
			return Datum{}, 0, fmt.Errorf("unknown time subtype %d at %d", sub, pos+8)
		}
		d.TimeSub = sub
		d.Scale = int16(binary.LittleEndian.Uint16(data[pos+9:]))
		pos += 11
		if sub == TimeSubTimeTZ {
			if pos+4 > len(data) {
				return Datum{}, 0, fmt.Errorf("truncated zone at %d", pos)
			}
			d.Hi = uint64(int64(int32(binary.LittleEndian.Uint32(data[pos:]))))
			pos += 4
		}
		return d, pos, nil
	case KindInterval:
		if pos+16 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated interval at %d", pos)
		}
		months := int32(binary.LittleEndian.Uint32(data[pos:]))
		days := int32(binary.LittleEndian.Uint32(data[pos+4:]))
		micros := int64(binary.LittleEndian.Uint64(data[pos+8:]))
		return NewIntervalDatumFull(months, days, micros), pos + 16, nil
	case KindNumeric:
		if pos+6 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated numeric at %d", pos)
		}
		s := int16(binary.LittleEndian.Uint16(data[pos:]))
		pos += 2
		mlen := int(binary.LittleEndian.Uint32(data[pos:]))
		pos += 4
		if pos+1+mlen > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated numeric body at %d (want %d)", pos, mlen)
		}
		signByte := data[pos]
		pos++
		mag := new(big.Int).SetBytes(data[pos : pos+mlen])
		if signByte&1 != 0 {
			mag.Neg(mag)
		}
		pos += mlen
		if signByte&1 != 0 && mlen == 0 {
			return negativeZero, pos, nil
		}
		d := newNumeric(mag, int(s))
		if signByte&2 != 0 {
			d.Flags |= flagFloatExp
		}
		return d, pos, nil
	case KindEnum:
		if pos+12 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated enum at %d", pos)
		}
		order := int64(binary.LittleEndian.Uint64(data[pos:]))
		pos += 8
		llen := int(binary.LittleEndian.Uint32(data[pos:]))
		pos += 4
		if pos+llen > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated enum label at %d (want %d)", pos, llen)
		}
		label := make([]byte, llen)
		copy(label, data[pos:pos+llen])
		return Datum{Kind: KindEnum, Int: order, Buf: label}, pos + llen, nil
	case KindToastPointer, KindStored:
		if pos+4 > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated toast pointer len at %d", pos)
		}
		plen := int(binary.LittleEndian.Uint32(data[pos:]))
		pos += 4
		if pos+plen > len(data) {
			return Datum{}, 0, fmt.Errorf("truncated toast pointer at %d (want %d)", pos, plen)
		}
		ptr := make([]byte, plen)
		copy(ptr, data[pos:pos+plen])
		return Datum{Kind: kind, Buf: ptr}, pos + plen, nil
	default:
		return Datum{}, 0, fmt.Errorf("unknown datum kind %d", kind)
	}
}

// estimatedRowBytes returns a rough size estimate for a Row.
// EX3-03 Cut 1-step-1: counts enum-label bytes and big-numeric body bytes,
// mirroring the stats ruler datumVariablePayloadWidth
// (operators_analyze.go). Runtime ruler only — planner untouched.
//
// This is the IN-MEMORY footprint, the same quantity hashsize.EntryBytes
// models for the planner — hence hashsize.DatumBytes below rather than a
// second literal 48, which is what DatumBytes' own comment asks for and what
// this function was quietly doing instead. It is NOT the on-disk size; that is
// hashsize.SpillBytes, and the two differ by up to 5x on narrow rows.
//
// Note the asymmetry in what callers add on top: the hash-join batch state
// (join_batch.go) adds hashsize.RowSliceBytes per row, matching EntryBytes,
// while sortOp (operators.go), the merge-stream chunker and materialBuffer do
// not. That is pre-existing and deliberately not changed here — every one of
// those sums feeds a spill THRESHOLD, so moving it moves when those operators
// spill, which is a gated behaviour change and not a comment's business.
func estimatedRowBytes(row Row) int64 {
	n := int64(len(row)) * hashsize.DatumBytes // Datum struct fixed overhead
	for _, d := range row {
		switch d.Kind {
		case KindString:
			n += int64(len(d.StringValue()))
		case KindBytes:
			n += int64(len(d.BytesValue()))
		case KindEnum:
			if d.ArenaID != 0 {
				n += int64(uint32(d.Int & 0xFFFFFFFF))
			} else {
				n += int64(len(d.Buf))
			}
		case KindNumeric:
			if d.Flags&flagBigNumeric != 0 {
				n += int64(uint32(d.Int & 0xFFFFFFFF))
			}
		}
	}
	return n
}

// drainRowsBounded is like drainRows but enforces a memory budget.
// When accumulated rows exceed maxBytes, they are spilled to a temp
// file and the in-memory slice is freed. Returns an operator that
// yields rows either from memory (if no spill occurred) or from the
// spill file.
func drainRowsBounded(ctx *Context, op Operator, maxBytes int64) (Operator, error) {
	if maxBytes <= 0 {
		return drainRowsToOp(op)
	}
	rows := make([]Row, 0, 1024)
	var totalBytes int64
	spilled := false
	var w *spillWriter

	for {
		slot, err := op.Next()
		if err == EOF {
			break
		}
		if err != nil {
			if w != nil {
				w.Close()
				ctx.removeSpillFile(w.Path())
			}
			return nil, err
		}
		row := slotRow(slot)
		totalBytes += estimatedRowBytes(row)
		if totalBytes > maxBytes && !spilled {
			// Flush accumulated rows to spill file.
			var werr error
			w, werr = newSpillWriter(ctx)
			if werr != nil {
				return nil, werr
			}
			for _, r := range rows {
				if werr = w.WriteRow(r); werr != nil {
					w.Close()
					ctx.removeSpillFile(w.Path())
					return nil, werr
				}
			}
			rows = nil // free memory
			spilled = true
		}
		if spilled {
			if err := w.WriteRow(row); err != nil {
				w.Close()
				ctx.removeSpillFile(w.Path())
				return nil, err
			}
			continue
		}
		// M0073-0004 retention boundary: arena-backed Datums must
		// be promoted to owned []byte before we accumulate, since
		// the producer's next Next may trigger arena.Reset and
		// invalidate the previous page's bytes. The non-arena
		// fast path preserves the legacy O(width) struct copy.
		var dup Row
		if rowHasArena(row) {
			dup = cloneRowOwned(row)
		} else {
			dup = make(Row, len(row))
			copy(dup, row)
		}
		rows = append(rows, dup)
	}

	if spilled {
		if err := w.Close(); err != nil {
			ctx.removeSpillFile(w.Path())
			return nil, err
		}
		r, err := ctx.openSpillFile(w.Path())
		if err != nil {
			ctx.removeSpillFile(w.Path())
			return nil, err
		}
		// The spillOp inherits the file: its Close unlinks it (M0127-P3.3
		// — before this it closed the reader and left the file behind for
		// the OS tempdir cleaner, which is the leak 06 §3 names).
		return &spillOp{r: r, ctx: ctx}, nil
	}
	// No spill — return a simple in-memory operator.
	return &rowsOp{rows: rows}, nil
}

// drainRowsToOp is the legacy path: drains all rows into memory.
func drainRowsToOp(op Operator) (Operator, error) {
	rs, err := drainRows(op)
	if err != nil {
		return nil, err
	}
	return &rowsOp{rows: rs}, nil
}

// rowsOp implements Operator over a pre-drained []Row.
type rowsOp struct {
	rows   []Row
	idx    int
	schema optimizer.Schema
}

func (o *rowsOp) Open(*Context) error    { o.idx = 0; return nil }
func (o *rowsOp) Schema() optimizer.Schema { return o.schema } // schema comes from joinOp/upstream
func (o *rowsOp) Next() (TupleSlot, error) {
	if o.idx >= len(o.rows) {
		return nil, EOF
	}
	r := o.rows[o.idx]
	o.idx++
	return asSlot(o.schema, r), nil
}
func (o *rowsOp) Close() error {
	o.rows = nil
	return nil
}

// spillOp implements Operator over a spillReader. M0071-0015 Stage E:
// always cloneRow; consumers materialize via the slot pipeline.
type spillOp struct {
	r   *spillReader
	ctx *Context
	out Row
}

func (o *spillOp) Open(*Context) error    { return nil }
func (o *spillOp) Schema() optimizer.Schema { return nil }

func (o *spillOp) Next() (TupleSlot, error) {
	row, err := o.r.ReadRowInto(o.out)
	if err == io.EOF {
		return nil, EOF
	}
	if err != nil {
		return nil, err
	}
	o.out = row // re-cap for the next call
	return asSlot(nil, cloneRow(row)), nil
}
func (o *spillOp) Close() error {
	// M0127-P3.3: unlink, not just close. The file is this operator's
	// alone — drainRowsBounded handed it over — and before the fix the
	// reader was closed while the file stayed on disk until the OS
	// tempdir cleaner (or never, once the files moved into the datadir).
	// The registry would still reclaim it at statement end; doing it here
	// keeps a long statement from accumulating one file per bounded drain.
	path := o.r.path
	o.r.Close()
	o.r = nil
	o.ctx.removeSpillFile(path)
	return nil
}

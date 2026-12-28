package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// walSource gives the bytes of the WAL by their address. A read ends before
// len(p) bytes only at the end of a segment or of the WAL; n == 0 without an
// error is the end of the WAL.
type walSource interface {
	readAt(addr uint64, p []byte) (n int, err error)
	// limit is the address behind the last byte that can belong to WAL in
	// use, for a look behind the end of the records from addr.
	limit(addr uint64) uint64
}

// walMem is WAL in memory that begins at base.
type walMem struct {
	data []byte
	base uint64
}

func (m walMem) readAt(addr uint64, p []byte) (int, error) {
	if addr < m.base || addr >= m.base+uint64(len(m.data)) {
		return 0, nil
	}
	return copy(p, m.data[addr-m.base:]), nil
}

func (m walMem) limit(uint64) uint64 { return m.base + uint64(len(m.data)) }

// walFiles reads the segment files, one open at a time.
type walFiles struct {
	dir     string
	segSize int64
	// find names the file of a segment; "" is a missing segment. The default
	// is the file of the newest timeline. Archive recovery restores it here.
	find func(segNo uint64) (path string, err error)
	f    *os.File
	seg  uint64
}

func newWALFiles(dir string, segSize int64) *walFiles {
	return &walFiles{dir: dir, segSize: segSize, find: func(segNo uint64) (string, error) {
		path, _, err := newestSegmentPath(dir, segNo, ^uint32(0))
		return path, err
	}}
}

func (w *walFiles) close() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

func (w *walFiles) open(segNo uint64) (bool, error) {
	if w.f != nil && w.seg == segNo {
		return true, nil
	}
	w.close()
	path, err := w.find(segNo)
	if err != nil || path == "" {
		return false, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("wal: %w", err)
	}
	st, err := f.Stat()
	if err == nil && st.Size() > w.segSize {
		err = fmt.Errorf("segment %s too large: %d > %d", path, st.Size(), w.segSize)
	}
	if err != nil {
		_ = f.Close()
		return false, fmt.Errorf("wal: %w", err)
	}
	w.f, w.seg = f, segNo
	return true, nil
}

func (w *walFiles) readAt(addr uint64, p []byte) (int, error) {
	seg := uint64(w.segSize)
	ok, err := w.open(addr / seg)
	if !ok || err != nil {
		return 0, err
	}
	off := addr % seg
	if room := seg - off; uint64(len(p)) > room {
		p = p[:room]
	}
	n, err := w.f.ReadAt(p, int64(off))
	if err != nil && err != io.EOF {
		return 0, fmt.Errorf("wal: read %s: %w", w.f.Name(), err)
	}
	return n, nil // a short file is the end of the WAL
}

// limit is the end of the last segment whose first page has its own address.
// Later files are recycled ones.
func (w *walFiles) limit(addr uint64) uint64 {
	seg := uint64(w.segSize)
	end := (addr/seg + 1) * seg
	if w.segSize < SizeOfXLogLongPHD {
		return end
	}
	hdr := make([]byte, SizeOfXLogLongPHD)
	for segNo := addr/seg + 1; ; segNo++ {
		path, err := w.find(segNo)
		if err != nil || path == "" {
			return end
		}
		f, err := os.Open(path)
		if err != nil {
			return end
		}
		n, _ := f.ReadAt(hdr, 0)
		_ = f.Close()
		v := xlogPageValidator{segSize: w.segSize}
		if n == len(hdr) && v.check(hdr, segNo*seg) == nil {
			end = (segNo + 1) * seg
		}
	}
}

// walReaderWindow is how much is read at once.
const walReaderWindow = 32 * XLOGBlockSize

// walReader returns the records of the WAL one after the other and keeps only
// the pages of the present one, as xlogreader.c does.
type walReader struct {
	src     walSource
	segSize int64
	window  int

	buf  []byte // whole pages from base, the last one can be cut
	base uint64
	off  int
	eof  bool

	pv          xlogPageValidator
	overwritten uint64 // start of a dropped partial record (M0149-0017b)
	last        Record // without its contents
	done        bool
	// noLookBehind is set in archive recovery: segments behind the end are
	// not there yet.
	noLookBehind bool
}

// newWALReader returns a reader at the first record that begins in the page of
// start or, if that page only continues a record, after it.
func newWALReader(src walSource, segSize int64, start uint64) (*walReader, error) {
	return newWALReaderWindow(src, segSize, start, walReaderWindow)
}

func newWALReaderWindow(src walSource, segSize int64, start uint64, window int) (*walReader, error) {
	r := pageReader(src, segSize, start, window)
	return r, r.skipContRecord()
}

// pageReader returns a reader at the page of lsn.
func pageReader(src walSource, segSize int64, lsn uint64, window int) *walReader {
	return &walReader{src: src, segSize: segSize, window: window, base: lsn - lsn%XLOGBlockSize, pv: xlogPageValidator{segSize: segSize}}
}

// fill makes n bytes from off available, unless the WAL ends before.
func (r *walReader) fill(n int) error {
	for len(r.buf)-r.off < n && !r.eof {
		if drop := r.off - r.off%XLOGBlockSize; drop > 0 {
			keep := r.buf[drop:]
			if cap(r.buf) > 4*r.window && len(keep)+n < r.window {
				r.buf = append(make([]byte, 0, r.window), keep...)
			} else {
				r.buf = r.buf[:copy(r.buf, keep)]
			}
			r.base += uint64(drop)
			r.off -= drop
		}
		have := len(r.buf)
		want := max(have+r.window, r.off+n)
		want += (XLOGBlockSize - want%XLOGBlockSize) % XLOGBlockSize
		if cap(r.buf) < want {
			r.buf = append(make([]byte, 0, want), r.buf...)
		}
		got, err := r.src.readAt(r.base+uint64(have), r.buf[have:want])
		if err != nil {
			return err
		}
		r.buf = r.buf[:have+got]
		if got == 0 {
			r.eof = true
		}
	}
	return nil
}

func (r *walReader) addr() uint64 { return r.base + uint64(r.off) }

// skipContRecord passes over the rest of a record that began before the first
// page, over as many pages as it has (XLogFindNextRecord).
func (r *walReader) skipContRecord() error {
	for first := true; ; first = false {
		hsize := pageHeaderSizeAt(int64(r.addr()), r.segSize)
		if err := r.fill(hsize); err != nil {
			return err
		}
		if len(r.buf)-r.off < hsize {
			return nil
		}
		hdrBuf := r.buf[r.off : r.off+hsize]
		if isZeroBytes(hdrBuf) {
			return nil
		}
		if err := r.pv.check(hdrBuf, r.addr()); err != nil {
			if first {
				return r.stop("invalid page header", err)
			}
			return nil // next reports it
		}
		hdr, err := DecodeXLogPageHeader(hdrBuf)
		if err != nil || hdr.Info&XLPFirstIsContRecord == 0 {
			return nil
		}
		rest := maxAlignXLog(int(hdr.RemLen))
		if rest < XLOGBlockSize-hsize {
			r.off += hsize + rest
			return r.fill(0)
		}
		if err := r.fill(XLOGBlockSize); err != nil {
			return err
		}
		if len(r.buf)-r.off < XLOGBlockSize {
			r.off = len(r.buf)
			return nil
		}
		r.off += XLOGBlockSize
	}
}

// fillRecord reads the pages of a record of total bytes at off. It stops at a
// page that cannot continue it, so a damaged length does not read on; the
// error says why. The caller finds the record cut then.
func (r *walReader) fillRecord(total int) (broken, err error) {
	have := int(XLOGBlockSize - r.addr()%XLOGBlockSize)
	if err := r.fill(min(total, have)); err != nil {
		return nil, err
	}
	span := have
	pv := r.pv
	for total > have {
		hsize := pageHeaderSizeAt(int64(r.addr())+int64(span), r.segSize)
		if err := r.fill(span + hsize); err != nil {
			return nil, err
		}
		if len(r.buf)-r.off < span+hsize {
			return nil, nil
		}
		hdrBuf := r.buf[r.off+span : r.off+span+hsize]
		if isZeroBytes(hdrBuf) {
			return nil, nil
		}
		if err := pv.check(hdrBuf, r.addr()+uint64(span)); err != nil {
			return err, nil
		}
		hdr, derr := DecodeXLogPageHeader(hdrBuf)
		if derr != nil {
			return derr, nil
		}
		if hdr.Info&XLPFirstIsContRecord == 0 {
			return fmt.Errorf("there is no contrecord flag at %d", r.addr()+uint64(span)), nil
		}
		part := min(total-have, XLOGBlockSize-hsize)
		if err := r.fill(span + hsize + part); err != nil {
			return nil, err
		}
		have += part
		span += XLOGBlockSize
	}
	return nil, nil
}

// next returns the next record, or ok == false at the end of the WAL. An error
// is WAL that must not be passed over: a record goopg cannot decode although it
// is complete, or a file that cannot be read.
func (r *walReader) next() (rec Record, ok bool, err error) {
	for !r.done {
		if err := r.fill(xlogRecordHeaderSize + SizeOfXLogLongPHD); err != nil {
			return Record{}, false, err
		}
		if r.off >= len(r.buf) {
			break
		}
		pos := int64(r.addr())
		if pos%XLOGBlockSize == 0 {
			hsize := pageHeaderSizeAt(pos, r.segSize)
			if r.off+hsize > len(r.buf) {
				break
			}
			hdr := r.buf[r.off : r.off+hsize]
			if isZeroBytes(hdr) {
				return Record{}, false, r.stop("", errPreallocatedPage)
			}
			if err := r.pv.check(hdr, uint64(pos)); err != nil {
				return Record{}, false, r.stop("invalid page header", err)
			}
			r.off += hsize
			continue
		}
		header, _ := extractRecordBytes(r.buf[r.off:], pos, r.segSize, xlogRecordHeaderSize)
		// M0131-S30.1: the writer leaves the end of a segment unused when it is
		// too short for a record header, but it can also begin a record there.
		// Only the CRC tells.
		if rest := r.segSize - pos%r.segSize; r.segSize >= XLOGBlockSize && rest < xlogRecordHeaderSize {
			starts, err := r.recordAtOffset(header)
			if err != nil {
				return Record{}, false, err
			}
			if !starts {
				r.off += int(rest)
				if err := r.fill(0); err != nil {
					return Record{}, false, err
				}
				if r.off > len(r.buf) {
					break
				}
				continue
			}
		}
		if len(header) < xlogRecordHeaderSize || isZeroXLogRecordHeader(header) {
			break
		}
		broken, err := r.fillRecord(int(binary.LittleEndian.Uint32(header[0:4])))
		if err != nil {
			return Record{}, false, err
		}
		// M0149-0017b: a continuation replaced by XLOG_OVERWRITE_CONTRECORD
		// drops the partial record. Checked before the header is.
		if next, ok := overwritePageWithin(r.buf, r.off, pos, int(binary.LittleEndian.Uint32(header[0:4])), r.segSize); ok {
			r.overwritten = uint64(pos)
			r.off = next
			continue
		}
		if r.last.EndLSN != 0 {
			if err := prevLinkError(header, r.last.StartLSN-1); err != nil {
				return Record{}, false, r.stop("incorrect prev-link", err)
			}
		}
		h, err := DecodeXLogRecordHeader(header)
		if err != nil {
			// M0131-S16.2: with a valid CRC it is a record goopg does not know,
			// and the WAL does not end here.
			if derr := durableUnknownRecord(r.buf, r.off, pos, r.segSize, header, err); derr != nil {
				r.done = true
				return Record{}, false, fmt.Errorf("wal: lsn %d: %w", pos+1, derr)
			}
			return Record{}, false, r.stop("invalid record header", err)
		}
		total := int(h.TotLen)
		if total < xlogRecordHeaderSize {
			return Record{}, false, r.stop("bad xlog total length", fmt.Errorf("xl_tot_len=%d", total))
		}
		if broken != nil {
			return Record{}, false, r.stop("record is not continued", broken)
		}
		if err := r.fill(r.span(maxAlignXLog(total))); err != nil {
			return Record{}, false, err
		}
		full, consumed := extractRecordBytes(r.buf[r.off:], pos, r.segSize, maxAlignXLog(total))
		if len(full) < total {
			break
		}
		if err := r.pv.checkSpan(r.buf, r.off, consumed, r.base); err != nil {
			return Record{}, false, r.stop("invalid page header", err)
		}
		decoded, err := decodeRecordXLogDetailed(full)
		if errors.Is(err, ErrUnsupportedRecord) {
			// M0131-S16.5: raised after the CRC was right.
			r.done = true
			return Record{}, false, fmt.Errorf("wal: lsn %d: %w", pos+1, err)
		}
		if err != nil {
			return Record{}, false, r.stop("record failed to decode", err)
		}
		if decoded.Consumed != len(full) {
			return Record{}, false, r.stop("record size mismatch", fmt.Errorf("decoded %d of %d bytes", decoded.Consumed, len(full)))
		}
		rec = Record{StartLSN: uint64(pos) + 1, EndLSN: uint64(pos) + uint64(consumed), Payload: decoded.Payload, XLog: decoded.XLog, OverwrittenRecPtr: r.overwritten}
		r.overwritten = 0
		r.off += consumed
		// The next record begins in the next segment (XLogDecodeNextRecord).
		if isXLogSwitchHeader(h) && r.segSize > 0 {
			if rem := int64(r.addr()) % r.segSize; rem != 0 {
				if err := r.skipTo(int(r.segSize - rem)); err != nil {
					return Record{}, false, err
				}
			}
		}
		r.last = Record{StartLSN: rec.StartLSN, EndLSN: endOfRecord(rec, r.segSize)}
		return rec, true, nil
	}
	r.done = true
	return Record{}, false, nil
}

// skipTo moves n bytes on without reading them.
func (r *walReader) skipTo(n int) error {
	to := r.addr() + uint64(n)
	if to < r.base+uint64(len(r.buf)) {
		r.off += n
		return nil
	}
	r.base, r.off, r.buf = to, 0, r.buf[:0] // a segment boundary
	return nil
}

// span is the number of bytes from off that hold n bytes of a record.
func (r *walReader) span(n int) int {
	pos := int64(r.addr())
	span := 0
	for n > 0 {
		if pos%XLOGBlockSize == 0 {
			h := pageHeaderSizeAt(pos, r.segSize)
			span += h
			pos += int64(h)
		}
		part := min(n, int(XLOGBlockSize-pos%XLOGBlockSize))
		n -= part
		span += part
		pos += int64(part)
	}
	return span
}

// recordAtOffset reports whether a complete record with a right CRC begins at
// off.
func (r *walReader) recordAtOffset(header []byte) (bool, error) {
	if len(header) < xlogRecordHeaderSize || isZeroXLogRecordHeader(header) {
		return false, nil
	}
	if broken, err := r.fillRecord(int(binary.LittleEndian.Uint32(header[0:4]))); broken != nil || err != nil {
		return false, err
	}
	return recordStartsAt(r.buf, r.off, int64(r.addr()), r.segSize), nil
}

// stop ends the reading at off. Behind the end of the WAL everything is zero
// or older than it; a valid record there means that the writer has left a hole
// (M0131-S30.2).
func (r *walReader) stop(reason string, cause error) error {
	r.done = true
	at := r.addr()
	if r.noLookBehind {
		if reason != "" {
			endOfWAL(at, reason, cause)
		}
		return nil
	}
	zero, lsn, err := r.lookBehind(at)
	if err != nil {
		return err
	}
	if zero {
		return nil
	}
	if reason != "" {
		endOfWAL(at, reason, cause)
	} else {
		reason = "zero page header"
	}
	if lsn != 0 {
		return earlyEndOfWAL(at, lsn, reason, cause)
	}
	return nil
}

// lookBehind reports whether only zeros follow at, and otherwise the position
// of the first complete record on a later page, or 0.
func (r *walReader) lookBehind(at uint64) (zero bool, lsn uint64, err error) {
	zero = true
	end := r.src.limit(at)
	buf := make([]byte, r.window)
	for addr := at; addr < end; {
		n, err := r.src.readAt(addr, buf[:min(uint64(len(buf))-addr%XLOGBlockSize, end-addr)])
		if err != nil {
			return false, 0, err
		}
		if n == 0 {
			break
		}
		got := buf[:n]
		if !isPreallocatedTail(got) {
			zero = false
			// The rest of the first page is what was rejected.
			p := int((XLOGBlockSize - addr%XLOGBlockSize) % XLOGBlockSize)
			for ; p < n; p += XLOGBlockSize {
				page := addr + uint64(p)
				if lsn, err = r.recordOnPage(page, got[p:]); lsn != 0 || err != nil {
					return false, lsn, err
				}
			}
		}
		addr += uint64(n)
	}
	return zero, 0, nil
}

// recordOnPage returns the position of the first record that begins on a page
// if the page has its own address and the record is complete. Both together
// are what tells a record from the old contents of a recycled segment.
func (r *walReader) recordOnPage(page uint64, buf []byte) (uint64, error) {
	hsize := pageHeaderSizeAt(int64(page), r.segSize)
	if r.segSize < XLOGBlockSize || len(buf) < hsize || isZeroBytes(buf[:hsize]) {
		return 0, nil
	}
	v := xlogPageValidator{segSize: r.segSize}
	if v.check(buf[:hsize], page) != nil {
		return 0, nil
	}
	hdr, err := DecodeXLogPageHeader(buf[:hsize])
	if err != nil {
		return 0, nil
	}
	off := hsize
	if hdr.Info&XLPFirstIsContRecord != 0 {
		off += maxAlignXLog(int(hdr.RemLen))
	}
	if off >= XLOGBlockSize {
		return 0, nil
	}
	sub := &walReader{src: r.src, segSize: r.segSize, window: XLOGBlockSize, base: page, off: off, pv: v}
	if err := sub.fill(xlogRecordHeaderSize + SizeOfXLogLongPHD); err != nil || sub.off >= len(sub.buf) {
		return 0, err
	}
	header, _ := extractRecordBytes(sub.buf[sub.off:], int64(sub.addr()), r.segSize, xlogRecordHeaderSize)
	if ok, err := sub.recordAtOffset(header); !ok || err != nil {
		return 0, err
	}
	return sub.addr() + 1, nil
}

// end returns, for the position behind the last record, the reason
// PostgreSQL gives for the end of the WAL, and the record whose continuation is
// missing if it is one (abortedRecPtr and missingContrecPtr of xlogreader.c).
func (r *walReader) end() (msg string, mc MissingContrecord, missing bool, err error) {
	if r.last.EndLSN == 0 {
		return "", mc, false, nil
	}
	next := r.last.EndLSN
	page := next - next%XLOGBlockSize
	at := &walReader{src: r.src, segSize: r.segSize, window: XLOGBlockSize, base: page, off: int(next - page), pv: xlogPageValidator{segSize: r.segSize}}
	if err := at.fill(xlogRecordHeaderSize + SizeOfXLogLongPHD); err != nil {
		return "", mc, false, err
	}
	if len(at.buf) == 0 {
		return "", mc, false, nil
	}
	if at.off+4 <= len(at.buf) && next%XLOGBlockSize != 0 {
		if _, err := at.fillRecord(int(binary.LittleEndian.Uint32(at.buf[at.off:]))); err != nil {
			return "", mc, false, err
		}
	}
	// The timeline of the file, and the system of the segment.
	seg := next - next%uint64(r.segSize)
	first := make([]byte, SizeOfXLogLongPHD)
	n, err := r.src.readAt(seg, first)
	if err != nil {
		return "", mc, false, err
	}
	tli, sysID := uint32(1), uint64(0)
	if n >= 8 {
		if t := binary.LittleEndian.Uint32(first[4:8]); t != 0 {
			tli = t
		}
	}
	if long, lerr := DecodeXLogLongPageHeader(first[:n]); lerr == nil {
		sysID = long.SysID
	}
	msg = pgDecodeFailure(at.buf, at.off, r.segSize, at.base, r.last.StartLSN-1, tli)
	mc, missing = missingContrecord(at.buf, at.base, r.segSize, next, r.last.StartLSN-1)
	mc.TLI, mc.SysID = tli, sysID
	return msg, mc, missing, nil
}

// walDirSegment returns the first segment of the WAL in walDir, -1 if there is
// none, and the size of the segments. segSize 0 is the size in the headers.
func walDirSegment(walDir string, segSize int64) (int64, int64, error) {
	first, err := firstAvailableSegment(walDir)
	if err != nil || first < 0 {
		return first, segSize, err
	}
	if segSize <= 0 {
		segSize = detectSegmentSizeAt(walDir, uint64(first))
	}
	if segSize <= 0 {
		segSize = WALSegmentSize()
	}
	return first, segSize, nil
}

// readRecordsOf collects all records of src from start.
func readRecordsOf(src walSource, segSize int64, start uint64) ([]Record, error) {
	r, err := newWALReader(src, segSize, start)
	if err != nil {
		return nil, err
	}
	var records []Record
	for {
		rec, ok, err := r.next()
		if !ok || err != nil {
			return records, err
		}
		records = append(records, rec)
	}
}

// HasSegments reports whether walDir has a WAL segment.
func HasSegments(walDir string) bool {
	first, err := firstAvailableSegment(walDir)
	return err == nil && first >= 0
}

// HasSegmentOf reports whether the segment with lsn is in walDir.
func HasSegmentOf(walDir string, lsn uint64) bool {
	first, segSize, err := walDirSegment(walDir, 0)
	if err != nil || first < 0 {
		return false
	}
	path, _, err := newestSegmentPath(walDir, lsn/uint64(segSize), ^uint32(0))
	return err == nil && path != ""
}

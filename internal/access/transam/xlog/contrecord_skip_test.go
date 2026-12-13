package xlog

import (
	"os"
	"path/filepath"
	"testing"
)

// M0149-0120 regression. A full-page image (8 KB) that starts 32 bytes before a
// segment boundary leaves the next segment opening with a continuation tail
// longer than one page: page 0 carries XLP_FIRST_IS_CONTRECORD with
// xlp_rem_len = (8192-40)+9, page 1 carries it again with xlp_rem_len = 9, and
// the first record that STARTS in the segment sits at page 1 + 24 +
// MAXALIGN(9) = 0x2028 — what pg_waldump reports for the failing data
// directory. Both the replay walk and the writer's resume scan used
// `hsize + MAXALIGN(xlp_rem_len)` of page 0 alone, landing at 0x2010 (inside
// page 1's header) and decoding xlp_rem_len as a record header:
// "early end of WAL ... bad xlog total length: xl_tot_len=9" after a clean
// shutdown, so the server refused to start.
func buildSegmentOpeningWithMultiPageTail(t *testing.T, segSize int64, segNo uint64) (seg []byte, recStart int, recBytes []byte) {
	t.Helper()
	base := uint64(segNo) * uint64(segSize)
	seg = make([]byte, 3*XLOGBlockSize)
	const tailOnPage1 = 9
	rem0 := uint32(XLOGBlockSize-SizeOfXLogLongPHD) + tailOnPage1
	if err := EncodeXLogLongPageHeader(seg[:SizeOfXLogLongPHD], XLogLongPageHeader{
		Std:        XLogPageHeader{Magic: XLOGPageMagic, Info: XLPFirstIsContRecord, TLI: 1, PageAddr: base, RemLen: rem0},
		SegSize:    uint32(segSize),
		XLogBlcksz: uint32(XLOGBlockSize),
	}); err != nil {
		t.Fatal(err)
	}
	for i := SizeOfXLogLongPHD; i < XLOGBlockSize; i++ {
		seg[i] = 0xAB // the straddling record's body; never decoded
	}
	p1 := XLOGBlockSize
	if err := EncodeXLogPageHeader(seg[p1:p1+SizeOfXLogShortPHD], XLogPageHeader{
		Magic: XLOGPageMagic, Info: XLPFirstIsContRecord, TLI: 1, PageAddr: base + uint64(p1), RemLen: tailOnPage1,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < tailOnPage1; i++ {
		seg[p1+SizeOfXLogShortPHD+i] = 0xAB
	}
	recStart = p1 + SizeOfXLogShortPHD + maxAlignXLog(tailOnPage1)
	payload := make([]byte, 96)
	for i := range payload {
		payload[i] = byte(i + 1)
	}
	rec, _, err := encodeRecordXLog(payload, base-32)
	if err != nil {
		t.Fatal(err)
	}
	copy(seg[recStart:], rec)
	return seg, recStart, rec
}

func TestSkipLeadingContRecordSpansPages(t *testing.T) {
	const segSize = int64(64 * 1024)
	seg, recStart, _ := buildSegmentOpeningWithMultiPageTail(t, segSize, 3)
	pv := xlogPageValidator{segSize: segSize}
	if got := skipLeadingContRecord(seg, 3*segSize, segSize, &pv); got != recStart {
		t.Fatalf("skip landed at %#x, want %#x (first record after a two-page tail)", got, recStart)
	}
	if recStart != 0x2028 {
		t.Fatalf("fixture: first record at %#x, want 0x2028 (pg_waldump's lsn for the failing directory)", recStart)
	}
	// A tail that ends on the first page keeps the single-page arithmetic.
	short := make([]byte, XLOGBlockSize)
	_ = EncodeXLogLongPageHeader(short[:SizeOfXLogLongPHD], XLogLongPageHeader{
		Std:     XLogPageHeader{Magic: XLOGPageMagic, Info: XLPFirstIsContRecord, TLI: 1, PageAddr: uint64(3 * segSize), RemLen: 30},
		SegSize: uint32(segSize), XLogBlcksz: uint32(XLOGBlockSize),
	})
	if got, want := skipLeadingContRecord(short, 3*segSize, segSize, &pv), SizeOfXLogLongPHD+maxAlignXLog(30); got != want {
		t.Fatalf("single-page tail: skip landed at %d, want %d", got, want)
	}
}

func TestReplayAfterSegmentOpeningWithMultiPageTail(t *testing.T) {
	const segSize = int64(64 * 1024)
	const segNo = 3
	seg, recStart, _ := buildSegmentOpeningWithMultiPageTail(t, segSize, segNo)
	recs, err := readAllPageAware(seg, segSize, uint64(segNo)*uint64(segSize))
	if err != nil {
		t.Fatalf("replay over a two-page continuation tail: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if want := uint64(segNo)*uint64(segSize) + uint64(recStart) + 1; recs[0].StartLSN != want {
		t.Fatalf("record start = %d, want %d", recs[0].StartLSN, want)
	}
}

// The writer-side twin: scanLastSegmentEnd decides where a reopened writer
// resumes. Landing inside page 1's header made it append over durable records.
func TestScanLastSegmentEndAfterMultiPageTail(t *testing.T) {
	const segSize = int64(64 * 1024)
	const segNo = 3
	seg, recStart, rec := buildSegmentOpeningWithMultiPageTail(t, segSize, segNo)
	full := make([]byte, segSize)
	copy(full, seg)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FormatSegmentNameTLI(segNo, 1)), full, 0o600); err != nil {
		t.Fatal(err)
	}
	end, last, err := scanLastSegmentEnd(dir, segNo, 1, segSize, segSize, true)
	if err != nil {
		t.Fatalf("scanLastSegmentEnd: %v", err)
	}
	if want := int64(recStart + len(rec)); end != want {
		t.Fatalf("resume offset = %#x, want %#x (after the first record, not inside page 1's header)", end, want)
	}
	if last == 0 {
		t.Fatalf("no last record found")
	}
}

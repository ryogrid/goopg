package xlog

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const recycleSegSize = int64(1 << 20)

// newRecycleWriter returns a writer whose segments 1.. are recycled ones, full
// of records of the same size as those that the test appends next, so that an old
// record stands at each place where the next new one will begin.
func newRecycleWriter(t *testing.T) (w *Writer, walDir string, add func() uint64) {
	t.Helper()
	walDir = filepath.Join(t.TempDir(), "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: recycleSegSize, MinWALSize: 8 * recycleSegSize})
	if err != nil {
		t.Fatal(err)
	}
	add = func() uint64 {
		payload, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, make([]byte, 100), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, end, err := w.Append(payload)
		if err != nil {
			t.Fatal(err)
		}
		return end
	}
	for add() < uint64(4*recycleSegSize)+100000 {
	}
	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	if _, recycled, err := w.RemoveOldSegments(uint64(4*recycleSegSize) + 1); err != nil || recycled != 4 {
		t.Fatalf("recycled = %d, err = %v, want 4", recycled, err)
	}
	return w, walDir, add
}

// All readers end where the new records end, although a recycled segment goes on
// with old ones: at every state of a page.
func TestRecycledSegmentEndOfWAL(t *testing.T) {
	w, walDir, add := newRecycleWriter(t)
	defer w.Close()
	for add() < uint64(5*recycleSegSize) {
	}
	waldump, lookErr := exec.LookPath("pg_waldump")
	last := uint64(0)
	for i := range 150 { // two pages
		end := add()
		if err := w.FlushUpTo(end); err != nil {
			t.Fatal(err)
		}
		pos, prev, err := detectWritePos(walDir, recycleSegSize, true)
		if err != nil || uint64(pos) != end {
			t.Fatalf("record %d: detectWritePos = %d, %v, want %d", i, pos, err, end)
		}
		recs, err := ReadAll(walDir, recycleSegSize)
		if err != nil || recs[len(recs)-1].EndLSN != end {
			t.Fatalf("record %d: ReadAll ends at %d, %v, want %d", i, recs[len(recs)-1].EndLSN, err, end)
		}
		if start := recs[len(recs)-1].StartLSN - 1; prev != start {
			t.Fatalf("record %d: detectWritePos found the last record at %d, ReadAll at %d", i, prev, start)
		}
		last = recs[len(recs)-1].StartLSN - 1
		// The rest of the page is zero, as PostgreSQL's.
		seg, err := os.ReadFile(filepath.Join(walDir, formatSegmentName(end/uint64(recycleSegSize))))
		if err != nil {
			t.Fatal(err)
		}
		off := int(end % uint64(recycleSegSize))
		if rest := seg[off : (off+XLOGBlockSize-1)/XLOGBlockSize*XLOGBlockSize]; !isZeroBytes(rest) {
			t.Fatalf("record %d: old bytes follow in the page", i)
		}
	}
	if lookErr != nil {
		t.Log("no pg_waldump")
		return
	}
	first := filepath.Join(walDir, formatSegmentName(5))
	out, _ := exec.Command(waldump, first).CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if n := len(lines); n < 100 || !strings.Contains(lines[n-1], "error in WAL record at") {
		t.Fatalf("pg_waldump: %q", lines[max(0, len(lines)-2):])
	} else if want := fmt.Sprintf("%X/%08X", last>>32, uint32(last)); !strings.Contains(lines[n-2], "lsn: "+want) {
		t.Fatalf("pg_waldump's last record is %q, want the one at %s", lines[n-2], want)
	}
}

// A crash of the machine can leave an old record right behind the last one. Its
// CRC and the address of its page are right, only xl_prev is not.
func TestStaleRecordEndsWAL(t *testing.T) {
	walDir, lastEnd := writeRecycledWAL(t, []string{"alpha", "beta", "gamma"})
	path := filepath.Join(walDir, formatSegmentName(0))
	seg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := ReadAll(walDir, recycledSegSize)
	if err != nil {
		t.Fatal(err)
	}
	r := recs[len(recs)-1]
	copy(seg[lastEnd:], seg[r.StartLSN-1:r.EndLSN]) // an intact record, linked to another one
	if err := os.WriteFile(path, seg, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAll(walDir, recycledSegSize)
	if err != nil || len(got) != len(recs) {
		t.Errorf("ReadAll = %d records, %v, want %d", len(got), err, len(recs))
	}
	if pos, _, err := detectWritePos(walDir, recycledSegSize, true); err != nil || uint64(pos) != lastEnd {
		t.Errorf("detectWritePos = %d, %v, want %d", pos, err, lastEnd)
	}
}

// The number for a recycled segment may have been taken since the directory was
// read; the segment with it is not replaced.
func TestRecycleKeepsNewSegment(t *testing.T) {
	w, walDir, _ := newRecycleWriter(t)
	defer w.Close()
	s := w.stateRef
	old, taken := filepath.Join(walDir, "old"), filepath.Join(walDir, formatSegmentName(20))
	for _, f := range []string{old, taken} {
		if err := os.WriteFile(f, []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	target := uint64(20)
	if ok, err := s.retireSegment(0, old, &target, true); !ok || err != nil {
		t.Fatalf("retireSegment = %v, %v", ok, err)
	}
	for f, want := range map[string]string{taken: taken, filepath.Join(walDir, formatSegmentName(21)): old} {
		if got, err := os.ReadFile(f); err != nil || string(got) != want {
			t.Errorf("%s holds %q, %v, want %q", f, got, err, want)
		}
	}
	if target != 22 {
		t.Errorf("next number = %d, want 22", target)
	}
}

// The last segment can hold only the end of a record. The next one is linked to it.
func TestDetectWritePosPrevInEarlierSegment(t *testing.T) {
	const segSize = recycledSegSize
	rec, _, _ := encodeTestPGHeapInsertRecord(t)
	first := appendLinked(t, make([]byte, SizeOfXLogLongPHD), rec)
	start := len(first)
	main := make([]byte, int(segSize)) // reaches into segment 1
	body, err := assembleXLogRecordInto(nil, main, nil)
	if err != nil {
		t.Fatal(err)
	}
	long, realLen, err := encodeAssembledXLog(body, RmgrXLog, xlogXLogNoop, 0, SizeOfXLogLongPHD)
	if err != nil {
		t.Fatal(err)
	}
	stream := first
	stream = append(stream[:0:0], buildPageHeader(0, segSize, 1, 1, false, 0)...)
	stream = append(stream, first[SizeOfXLogLongPHD:]...)
	tail, _ := emitWithPageHeaders(long, realLen, int64(start), segSize, 1, 1)
	stream = append(stream, tail...)
	end := len(stream)
	stream = append(stream, make([]byte, 2*int(segSize)-end)...)
	walDir := t.TempDir()
	for i := range 2 {
		if err := os.WriteFile(filepath.Join(walDir, formatSegmentName(uint64(i))), stream[i*int(segSize):(i+1)*int(segSize)], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if h, err := DecodeXLogPageHeader(stream[segSize:]); err != nil || h.Info&XLPFirstIsContRecord == 0 {
		t.Fatalf("segment 1 does not continue a record: %+v, %v", h, err)
	}
	pos, prev, err := detectWritePos(walDir, segSize, true)
	if err != nil || int(pos) != end || prev != uint64(start) {
		t.Errorf("detectWritePos = %d, %d, %v, want %d, %d", pos, prev, err, end, start)
	}
	if got := binary.LittleEndian.Uint32(stream[start:]); int(got) < len(main) {
		t.Fatalf("xl_tot_len = %d", got)
	}
}

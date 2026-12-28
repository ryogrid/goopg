package xlog

import (
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// randomWAL writes records of random size and returns the bytes of its
// segments, the last one zero filled.
func randomWAL(t *testing.T, rnd *rand.Rand, segSize int64) []byte {
	t.Helper()
	dir := t.TempDir()
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: segSize, PageHeaders: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 20 + rnd.Intn(60) {
		body := make([]byte, rnd.Intn(300))
		switch rnd.Intn(10) {
		case 0:
			body = make([]byte, rnd.Intn(5*XLOGBlockSize))
		case 1:
			if _, err := w.SwitchSegment(); err != nil {
				t.Fatal(err)
			}
		}
		rnd.Read(body)
		payload, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.Append(payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var all []byte
	for seg := uint64(0); ; seg++ {
		b, err := os.ReadFile(filepath.Join(dir, FormatSegmentNameTLI(seg, 1)))
		if errors.Is(err, os.ErrNotExist) {
			return all
		}
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, append(b, make([]byte, segSize-int64(len(b)))...)...)
	}
}

// damage changes some of the WAL behind its first page.
func damage(rnd *rand.Rand, wal []byte) {
	pages := len(wal) / XLOGBlockSize
	for range rnd.Intn(3) {
		p := (1 + rnd.Intn(pages-1)) * XLOGBlockSize
		switch rnd.Intn(5) {
		case 0:
			wal[p+rnd.Intn(XLOGBlockSize)] ^= byte(1 + rnd.Intn(255))
		case 1: // a page not written
			clear(wal[p : p+XLOGBlockSize])
		case 2: // a page of another place
			copy(wal[p:p+XLOGBlockSize], wal[rnd.Intn(pages)*XLOGBlockSize:])
		case 3: // cut
			clear(wal[p+rnd.Intn(XLOGBlockSize):])
		case 4:
			wal[p+rnd.Intn(48)] = byte(rnd.Intn(256))
		}
	}
}

// TestWALReaderWindow: how much is read at once must not matter, also for
// damaged WAL.
func TestWALReaderWindow(t *testing.T) {
	const segSize = 8 * XLOGBlockSize
	ends := map[bool]int{}
	for seed := range int64(150) {
		rnd := rand.New(rand.NewSource(seed))
		wal := randomWAL(t, rnd, segSize)
		if seed%5 != 0 {
			damage(rnd, wal)
		}
		read := func(window int) (records []Record, msg string, mc MissingContrecord, failed string) {
			r, err := newWALReaderWindow(walMem{data: wal}, segSize, 0, window)
			for err == nil {
				var rec Record
				var ok bool
				if rec, ok, err = r.next(); !ok || err != nil {
					break
				}
				records = append(records, rec)
			}
			if err != nil {
				failed = err.Error()
			}
			msg, mc, _, err = r.end()
			if err != nil {
				t.Fatal(err)
			}
			return records, msg, mc, failed
		}
		records, msg, mc, failed := read(len(wal))
		ends[failed != ""]++
		for _, window := range []int{XLOGBlockSize, 3 * XLOGBlockSize, walReaderWindow} {
			records2, msg2, mc2, failed2 := read(window)
			if !reflect.DeepEqual(records, records2) || msg != msg2 || mc != mc2 || failed != failed2 {
				t.Fatalf("seed %d window %d: %d records, %q, %+v, %q; whole: %d records, %q, %+v, %q",
					seed, window, len(records2), msg2, mc2, failed2, len(records), msg, mc, failed)
			}
		}
	}
	if ends[true] == 0 || ends[false] == 0 {
		t.Fatalf("the damage is not varied: %v", ends)
	}
}

// TestRedoRecordDamaged: the start fails if no record is at the redo point,
// also if the WAL behind it, with the checkpoint record, is valid.
func TestRedoRecordDamaged(t *testing.T) {
	const segSize = 4 * XLOGBlockSize
	for _, header := range []bool{false, true} {
		dir := t.TempDir()
		w, err := NewWriter(Config{WALDir: dir, SegmentSize: segSize, PageHeaders: true})
		if err != nil {
			t.Fatal(err)
		}
		noop, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, make([]byte, 100), nil)
		if err != nil {
			t.Fatal(err)
		}
		redo := uint64(0)
		for end := uint64(0); end < 5*XLOGBlockSize; {
			var start uint64
			if start, end, err = w.Append(noop); err != nil {
				t.Fatal(err)
			}
			if redo == 0 && start > 2*XLOGBlockSize {
				redo = start - 1
			}
		}
		checkpoint, err := EncodeCheckpointPG(false, redo, 1, 3, 16384, 0)
		if err != nil {
			t.Fatal(err)
		}
		cp, _, err := w.Append(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		o := RedoOptions{SegmentSize: segSize, RedoLSN: redo, CheckpointLSN: cp - 1}
		if _, err := Redo(nil, dir, o); err != nil {
			t.Fatal(err)
		}
		at := int64(redo) + 30
		if header {
			at = int64(redo - redo%XLOGBlockSize)
		}
		f, err := os.OpenFile(filepath.Join(dir, FormatSegmentNameTLI(0, 1)), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{0x55, 0xaa}, at); err != nil {
			t.Fatal(err)
		}
		f.Close()
		var fatal *RecoveryFatalError
		if _, err := Redo(nil, dir, o); !errors.As(err, &fatal) {
			t.Errorf("header %v: err = %v", header, err)
		}
	}
}

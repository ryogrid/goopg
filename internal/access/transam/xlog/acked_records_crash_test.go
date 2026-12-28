package xlog

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/port/gls"
)

// walEvents records what the writer does to the files, so that a test can
// make the files of any moment.
type walEvents struct {
	mu     sync.Mutex
	writes []walWrite
	synced int // so many of the writes are durable
	during int
	log    []walMoment
}

type walWrite struct {
	name string
	off  int64
	data []byte
}

// walMoment is taken when a record is confirmed.
type walMoment struct {
	writes, synced int
	end            uint64
}

type walEventHandle struct {
	n   int
	err error
}

func (h walEventHandle) Wait() (int, error) { return h.n, h.err }

func (e *walEvents) Submit(op AIOSubmitOp) AIOHandle {
	e.mu.Lock()
	e.writes = append(e.writes, walWrite{filepath.Base(op.Target), op.Offset, append([]byte(nil), op.Buffer...)})
	e.mu.Unlock()
	n, err := op.File.WriteAt(op.Buffer, op.Offset)
	return walEventHandle{n, err}
}

// crash returns the records found after a crash when n writes were begun. All
// that were synced are there. Of the others the kernel has all but a part of
// the last one after kill -9, and any pages after a loss of power.
func (e *walEvents) crash(t *testing.T, rnd *rand.Rand, segSize int64, n, synced int, power bool) ([]Record, error) {
	t.Helper()
	files := map[string][]byte{}
	for i, w := range e.writes[:n] {
		f := files[w.name]
		if f == nil {
			f = make([]byte, segSize)
			files[w.name] = f
		}
		data := w.data
		if i == n-1 && i >= synced {
			data = data[:rnd.Intn(len(data)+1)]
		}
		if !power || i < synced {
			copy(f[w.off:], data)
			continue
		}
		for off := int64(0); off < int64(len(data)); {
			end := min(off+XLOGBlockSize-(w.off+off)%XLOGBlockSize, int64(len(data)))
			if rnd.Intn(2) == 0 {
				copy(f[w.off+off:], data[off:end])
			}
			off = end
		}
	}
	dir := t.TempDir()
	for name, f := range files {
		if err := os.WriteFile(filepath.Join(dir, name), f, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ReadAll(dir, segSize)
}

// TestAckedRecordsSurviveCrash: when FlushUpTo has returned, the record and all
// before it are found after a crash at any later moment. After kill -9 no
// complete record stands behind the end either; that would be a hole made by
// the writer.
func TestAckedRecordsSurviveCrash(t *testing.T) {
	const segSize = 4 * XLOGBlockSize
	e := &walEvents{}
	w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: segSize, PageHeaders: true, WALBuffers: 3 * XLOGBlockSize, AIO: e})
	if err != nil {
		t.Fatal(err)
	}
	w.OnWALSync = func() { e.mu.Lock(); e.during = len(e.writes); e.mu.Unlock() }
	w.OnWALSyncDone = func() { e.mu.Lock(); e.synced = e.during; e.mu.Unlock() }
	var wg sync.WaitGroup
	for backend := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gls.SetBackendID(int32(backend))
			rnd := rand.New(rand.NewSource(int64(backend)))
			for i := range 60 {
				body := make([]byte, 8+rnd.Intn(400))
				if rnd.Intn(8) == 0 {
					body = make([]byte, 8+rnd.Intn(2*segSize))
				}
				binary.LittleEndian.PutUint64(body, uint64(i))
				payload, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, body, nil)
				if err != nil {
					t.Error(err)
					return
				}
				_, end, err := w.Append(payload)
				if err != nil {
					t.Error(err)
					return
				}
				if rnd.Intn(3) == 0 {
					continue
				}
				for {
					if err = w.FlushUpTo(end); !errors.Is(err, ErrLSNNotWritten) {
						break
					}
				}
				if err != nil {
					t.Error(err)
					return
				}
				// The LSN is published just before OnWALSyncDone is called.
				w.stateRef.writeMu.lock()
				w.stateRef.writeMu.release()
				e.mu.Lock()
				e.log = append(e.log, walMoment{len(e.writes), e.synced, end})
				e.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	rnd := rand.New(rand.NewSource(1))
	holes := 0
	for range 120 {
		at := rnd.Intn(len(e.log))
		m := e.log[at]
		acked := uint64(0)
		for _, l := range e.log[:at+1] {
			acked = max(acked, l.end)
		}
		n := m.writes + rnd.Intn(min(4, len(e.writes)-m.writes)+1)
		for _, power := range []bool{false, true} {
			records, err := e.crash(t, rnd, segSize, n, m.synced, power)
			if errors.Is(err, ErrEarlyEndOfWAL) {
				if !power {
					t.Fatalf("a hole after kill -9: %v", err)
				}
				holes++
			} else if err != nil {
				t.Fatal(err)
			}
			end := uint64(0)
			if len(records) > 0 {
				end = records[len(records)-1].EndLSN
			}
			if end < acked {
				t.Fatalf("power %v: the WAL ends at %d, %d was confirmed (%d writes, %d synced)", power, end, acked, n, m.synced)
			}
		}
	}
	t.Logf("%d confirmed records, %d writes; %d times WAL behind the end after a loss of power", len(e.log), len(e.writes), holes)
	_ = w.Close()
}

// TestRecordNotEncodedLeavesNoHole: the place of a record that cannot be
// encoded is taken by an empty one, so the records behind it are found.
func TestRecordNotEncodedLeavesNoHole(t *testing.T) {
	dir := t.TempDir()
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: 1 << 20, PageHeaders: true, WALBuffers: 1 << 18})
	if err != nil {
		t.Fatal(err)
	}
	good, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, make([]byte, 100), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Append(good); err != nil {
		t.Fatal(err)
	}
	bad := errors.New("not encoded")
	encodeReserved = func([]byte, uint64) ([]byte, int, error) { return nil, 0, bad }
	_, _, err = w.Append(good)
	encodeReserved = encodeRecordXLog
	if !errors.Is(err, bad) {
		t.Fatalf("err = %v", err)
	}
	_, end, err := w.Append(good)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.FlushUpTo(end); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	records, err := ReadAll(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 || records[2].EndLSN != end {
		t.Fatalf("%d records, end %d", len(records), end)
	}
}

// TestSyncFailurePanics: after a failed sync nothing may be confirmed.
func TestSyncFailurePanics(t *testing.T) {
	w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: 1 << 20, PageHeaders: true, WALBuffers: 1 << 18})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := framedAssemble(RmgrXLog, xlogXLogNoop, 0, make([]byte, 100), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, end, err := w.Append(payload)
	if err != nil {
		t.Fatal(err)
	}
	w.OnWALSync = func() {
		for _, f := range w.stateRef.files {
			f.Close()
		}
	}
	var panicked error
	old := walPanic
	walPanic = func(err error) { panicked = err }
	defer func() {
		_ = w.Close() // syncs again
		walPanic = old
	}()
	if err := w.FlushUpTo(end); err == nil || panicked == nil {
		t.Fatalf("err = %v, panic = %v", err, panicked)
	}
	if w.stateRef.flushedLSN >= end {
		t.Fatal("the record counts as flushed")
	}
}

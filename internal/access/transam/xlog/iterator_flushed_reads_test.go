package xlog

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestNextRawFlushedReads pins SetFlushedReads, the physical walsender's
// XLogSendPhysical: a raw chunk never runs past the flush position, a flush
// wakes the reader, and WAL still in memory is no file read. M0149-0111.
func TestNextRawFlushedReads(t *testing.T) {
	dir := t.TempDir()
	const segSize = 4 * XLOGBlockSize
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: segSize, PageHeaders: true,
		WALBuffers: 16 * XLOGBlockSize, SenderMemoryBuffer: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	it, err := NewRecordIterator(w, dir, segSize, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	reads := 0
	it.SetFlushedReads(func(int) { reads++ })

	appendRec := func(p string) {
		t.Helper()
		if _, _, err := w.Append([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	appendRec("flushed")
	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	flushed := w.FlushedLSN()
	appendRec("not flushed")
	if w.WrittenLSN() <= flushed || w.FlushedLSN() != flushed {
		t.Fatalf("written %d, flushed %d: the second record must be unflushed", w.WrittenLSN(), w.FlushedLSN())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chunk, err := it.NextRaw(ctx, XLOGBlockSize)
	if err != nil || chunk.EndLSN != flushed {
		t.Fatalf("first chunk ends at %d, %v; want the flush position %d", chunk.EndLSN, err, flushed)
	}
	short, cancelShort := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelShort()
	if c, err := it.NextRaw(short, XLOGBlockSize); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a chunk of unflushed WAL was returned: %d..%d, %v", c.StartLSN, c.EndLSN, err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond) // let NextRaw block
		_ = w.FlushUpTo(w.WrittenLSN())
	}()
	if chunk, err = it.NextRaw(ctx, XLOGBlockSize); err != nil || chunk.StartLSN != flushed || chunk.EndLSN != w.WrittenLSN() {
		t.Fatalf("after the flush: %d..%d, %v; want %d..%d", chunk.StartLSN, chunk.EndLSN, err, flushed, w.WrittenLSN())
	}
	if reads != 0 {
		t.Errorf("%d file reads for WAL that is in memory", reads)
	}
}

package xlog

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// TestRecordIteratorFlushedPageReads pins SetFlushedPageReads, the logical
// walsender's logical_read_xlog_page: unflushed WAL is held back although
// it sits in the WAL buffer and the sender ring, a flush with no append
// wakes the reader, and the bytes come from the segment files a page at a
// time, each read reported. M0149-0080b.
func TestRecordIteratorFlushedPageReads(t *testing.T) {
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
	var reads, readBytes int
	it.SetFlushedPageReads(func(n int) { reads++; readBytes += n })

	if _, _, err := w.Append([]byte("alpha")); err != nil {
		t.Fatal(err)
	}
	if f, wr := w.FlushedLSN(), w.WrittenLSN(); f >= wr {
		t.Fatalf("flushed %d, written %d: the record is already flushed, nothing to test", f, wr)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelShort()
	if rec, err := it.Next(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Next before the flush = %q, %v; want it to wait", rec.Payload, err)
	}
	if reads != 0 {
		t.Fatalf("%d file reads before anything was flushed", reads)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type result struct {
		rec Record
		err error
	}
	got := make(chan result, 1)
	go func() {
		rec, err := it.Next(ctx)
		got <- result{rec, err}
	}()
	time.Sleep(50 * time.Millisecond) // let Next block
	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	if r := <-got; r.err != nil || string(r.rec.Payload) != "alpha" {
		t.Fatalf("Next after the flush = %q, %v; want alpha", r.rec.Payload, r.err)
	}
	if reads == 0 || readBytes == 0 {
		t.Fatalf("reads=%d bytes=%d: the record did not come from the file", reads, readBytes)
	}

	// Records spanning pages and segments, flushed together.
	var want [][]byte
	for i := 0; i < 20; i++ {
		p := bytes.Repeat([]byte{byte('a' + i)}, 5000+i)
		if _, _, err := w.Append(p); err != nil {
			t.Fatal(err)
		}
		want = append(want, p)
	}
	end := w.WrittenLSN()
	if end < 2*segSize {
		t.Fatalf("only %d bytes written: no segment boundary crossed", end)
	}
	if err := w.FlushUpTo(end); err != nil {
		t.Fatal(err)
	}
	reads, readBytes = 0, 0
	for i, p := range want {
		rec, err := it.Next(ctx)
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if !bytes.Equal(rec.Payload, p) {
			t.Fatalf("record %d: payload differs (%d bytes, want %d)", i, len(rec.Payload), len(p))
		}
	}
	pages := int(end/XLOGBlockSize) + 1
	if reads == 0 || readBytes > reads*XLOGBlockSize {
		t.Fatalf("reads=%d bytes=%d: not page reads", reads, readBytes)
	}
	// The first page was partly flushed at first, so it may be read again.
	if reads > pages+1 {
		t.Fatalf("%d reads for %d pages: pages are not reused", reads, pages)
	}
	t.Logf("%d reads, %d bytes for %d pages", reads, readBytes, pages)
}

package xlog

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestNextRawCutsAtPageEnd: WAL that does not fit into one message is cut at a
// page end. A PostgreSQL walreceiver relies on that: the reader of the standby
// takes the first part of a record up to the page end as soon as it has the
// record's header (XLogSendPhysical, XLogDecodeNextRecord). P17-211.
func TestNextRawCutsAtPageEnd(t *testing.T) {
	dir := t.TempDir()
	const segSize = 64 * XLOGBlockSize
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: segSize, PageHeaders: true,
		WALBuffers: 16 * XLOGBlockSize, SenderMemoryBuffer: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := range 60 {
		if _, _, err := w.Append(bytes.Repeat([]byte{byte(i)}, 100+i*997%30000)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	flushed := w.FlushedLSN()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, maxBytes := range []int{XLOGBlockSize, 16 * XLOGBlockSize} {
		// The start of a stream need not be a page.
		it, err := NewRecordIterator(w, dir, segSize, 1001)
		if err != nil {
			t.Fatal(err)
		}
		it.SetFlushedReads(nil)
		for pos := uint64(1000); pos < flushed; {
			c, err := it.NextRaw(ctx, maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			if c.StartLSN != pos || c.EndLSN <= pos || len(c.Payload) > maxBytes {
				t.Fatalf("chunk %d..%d after %d", c.StartLSN, c.EndLSN, pos)
			}
			if c.EndLSN != flushed && c.EndLSN%XLOGBlockSize != 0 {
				t.Errorf("max %d: cut at %d, inside a page", maxBytes, c.EndLSN)
			}
			pos = c.EndLSN
		}
		_ = it.Close()
	}
}

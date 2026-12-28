package xlog

import "testing"

// TestFlushOfRecordNotYetInWrittenLSN: a flush includes the records that are
// published, also one whose writer has not come to move WrittenLSN yet. It
// failed with "requested LSN is beyond written WAL", for the commit of another
// session. P17-212.
func TestFlushOfRecordNotYetInWrittenLSN(t *testing.T) {
	w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: 64 * XLOGBlockSize, PageHeaders: true,
		WALBuffers: 16 * XLOGBlockSize, SenderMemoryBuffer: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, mine, err := w.Append([]byte("mine"))
	if err != nil {
		t.Fatal(err)
	}
	// The other session's tryAppend up to PublishUpTo.
	st := w.stateRef
	start, _, total, _, err := st.core.AppendXLogPayload(1, []byte("other"), st.cfg.SegmentSize, st.sysID, st.tli.Load())
	if err != nil {
		t.Fatal(err)
	}
	other := start + uint64(total)
	st.core.PublishUpTo(int64(other))
	if w.WrittenLSN() != mine {
		t.Fatalf("written %d, want %d", w.WrittenLSN(), mine)
	}
	if err := w.FlushUpTo(mine); err != nil {
		t.Fatal(err)
	}
	if w.FlushedLSN() != other || w.WrittenLSN() != other {
		t.Errorf("flushed %d, written %d, want %d", w.FlushedLSN(), w.WrittenLSN(), other)
	}
}

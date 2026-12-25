package libpq

import (
	"bytes"
	"testing"
)

// TestFrameWriterHooksPerSocketWrite: the wait event of a result belongs to the
// writes to the socket, not to each of its messages.
func TestFrameWriterHooksPerSocketWrite(t *testing.T) {
	var out bytes.Buffer
	before, after := 0, 0
	w := NewFrameWriter(&out)
	w.OnBeforeWrite = func() { before++ }
	w.OnAfterWrite = func() { after++ }
	row := bytes.Repeat([]byte("x"), 59)
	for range 1024 { // 64 bytes each
		if err := w.WriteFrame('D', row); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 64<<10 || before != 2 || after != 2 {
		t.Fatalf("%d bytes, %d and %d calls of the hooks, want 65536, 2 and 2", out.Len(), before, after)
	}
}

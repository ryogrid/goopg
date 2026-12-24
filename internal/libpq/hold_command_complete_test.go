package libpq

import (
	"bytes"
	"testing"
)

// frameTypes returns the type bytes of the frames in b.
func frameTypes(t *testing.T, b []byte) string {
	t.Helper()
	var out []byte
	for len(b) > 0 {
		n := int(b[1])<<24 | int(b[2])<<16 | int(b[3])<<8 | int(b[4])
		out = append(out, b[0])
		b = b[1+n:]
	}
	return string(out)
}

// TestHoldCommandComplete: a held CommandComplete goes out at release or before
// ReadyForQuery, and never after an ErrorResponse; OnErrorSent runs between the
// ErrorResponse and whatever follows it.
func TestHoldCommandComplete(t *testing.T) {
	notice := []ErrorField{{Code: FieldSeverity, Value: "NOTICE"}, {Code: FieldMessage, Value: "n"}}
	for _, c := range []struct {
		name, want string
		run        func(w *FrameWriter)
	}{
		{"released", "NCZ", func(w *FrameWriter) {
			w.HoldCommandComplete()
			_ = w.WriteCommandComplete("X")
			_ = w.WriteNoticeResponse(notice)
			_ = w.ReleaseCommandComplete()
			_ = w.ReadyForQuery()
		}},
		{"ready releases", "NCZ", func(w *FrameWriter) {
			w.HoldCommandComplete()
			_ = w.WriteCommandComplete("X")
			_ = w.WriteNoticeResponse(notice)
			_ = w.ReadyForQuery()
		}},
		{"error discards", "ENZCZ", func(w *FrameWriter) {
			w.OnErrorSent = func() { _ = w.WriteNoticeResponse(notice) }
			w.HoldCommandComplete()
			_ = w.WriteCommandComplete("X")
			_ = w.WriteErrorResponse(notice)
			_ = w.ReadyForQueryAfterError()
			_ = w.WriteCommandComplete("Y") // no longer held
			_ = w.ReadyForQuery()
		}},
	} {
		var buf bytes.Buffer
		w := NewFrameWriter(&buf)
		c.run(w)
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := frameTypes(t, buf.Bytes()); got != c.want {
			t.Errorf("%s: frames %s, want %s", c.name, got, c.want)
		}
	}
}

// TestErrorResponseIsSentBeforeAbort: the client sees the error before the abort
// has done its work.
func TestErrorResponseIsSentBeforeAbort(t *testing.T) {
	var buf bytes.Buffer
	w := NewFrameWriter(&buf)
	seen := ""
	w.OnErrorSent = func() { seen = frameTypes(t, buf.Bytes()) }
	if err := w.WriteErrorResponse([]ErrorField{{Code: FieldMessage, Value: "m"}}); err != nil {
		t.Fatal(err)
	}
	if seen != "E" {
		t.Errorf("sent before the abort: %q", seen)
	}
}

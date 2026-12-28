package executor

import "testing"

// A value that was compressed or out of line keeps the note of it through a sort
// that spills and through a copy out of the arena of the scan.
func TestStoredNoteIsKept(t *testing.T) {
	const note = 77<<32 | noteCompressed | 1200
	for _, d := range []Datum{NewStringDatum("value"), NewBytesDatum([]byte("value")), {Kind: KindNumeric, Int: 12, Scale: 1}} {
		d.Hi = note
		got, n, err := decodeDatum(encodeDatum(d, nil))
		if err != nil || got.Hi != note || got.Format() != d.Format() {
			t.Errorf("%s: %s with the note %x after %d bytes, %v", d.Format(), got.Format(), got.Hi, n, err)
		}
	}
	interval := NewIntervalDatumFull(1, 2, 3)
	if note, err := noteOf(nil, interval); note != 0 || err != nil {
		t.Errorf("an interval has the note %x, %v", note, err)
	}
}

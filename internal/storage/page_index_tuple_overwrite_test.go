package storage

import (
	"bytes"
	"testing"
)

// TestPageIndexTupleOverwriteCompacts pins bufpage.c's PageIndexTupleOverwrite
// (M0149-0029h): shrinking a tuple in place moves the tuples stored below it
// by the MAXALIGNed difference and raises pd_upper, so the freed bytes are
// free space again — the in-place branch of PageReplaceItemRaw left them as a
// hole, and a goopg standby's index page filled up where the PG primary's did
// not. The other items must read back unchanged; a growing overwrite that does
// not fit returns ErrNoSpaceInPage.
func TestPageIndexTupleOverwriteCompacts(t *testing.T) {
	p := make(Page, BlockSize)
	if err := InitPage(p); err != nil {
		t.Fatal(err)
	}
	items := [][]byte{bytes.Repeat([]byte{1}, 40), bytes.Repeat([]byte{2}, 40), bytes.Repeat([]byte{3}, 40)}
	for _, it := range items {
		if _, err := PageAddItemRaw(p, it); err != nil {
			t.Fatal(err)
		}
	}
	h, _ := Header(p)
	upperBefore := h.Upper()

	// Shrink item 2 from 40 to 16 bytes: 24 bytes come back.
	small := bytes.Repeat([]byte{9}, 16)
	if err := PageIndexTupleOverwrite(p, 2, small); err != nil {
		t.Fatal(err)
	}
	if got := h.Upper(); got != upperBefore+24 {
		t.Fatalf("pd_upper = %d, want %d (24 freed bytes returned)", got, upperBefore+24)
	}
	for slot, want := range map[uint16][]byte{1: items[0], 2: small, 3: items[2]} {
		got, err := PageGetItemRaw(p, slot)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("item %d = % x, want % x", slot, got[:4], want[:4])
		}
	}
	// Grow item 1 back past what the page can hold.
	if err := PageIndexTupleOverwrite(p, 1, make([]byte, BlockSize)); err != ErrNoSpaceInPage {
		t.Fatalf("oversized overwrite: err = %v, want ErrNoSpaceInPage", err)
	}
}

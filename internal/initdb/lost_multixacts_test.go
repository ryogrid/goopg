package initdb

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

func TestCtidRangesNamesEveryRow(t *testing.T) {
	var rows []storage.ItemPointer
	for off := uint16(75); off <= 226; off++ {
		rows = append(rows, storage.ItemPointer{Block: 1, Offset: off})
	}
	rows = append(rows, storage.ItemPointer{Block: 2, Offset: 227}, storage.ItemPointer{Block: 2, Offset: 229}, storage.ItemPointer{Block: 2, Offset: 230})
	if got, want := ctidRanges(rows), "(1,75)-(1,226) (2,227) (2,229)-(2,230)"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// TestIndexOnlyScanReadsPageByPage: the scan holds the rows of one leaf page, and goes
// to the next page when it is asked for more.
func TestIndexOnlyScanReadsPageByPage(t *testing.T) {
	o := &indexOnlyScanOp{plan: &optimizer.IndexOnlyScan{}, step: 1}
	pages := 0
	o.nextLeaf = func() (bool, error) {
		pages++
		switch pages {
		case 1, 3:
			for i := range 3 {
				o.addRow(Row{{Kind: KindInt, Int: int64(10*pages + i)}}, storage.ItemPointer{})
			}
		case 4:
			return false, nil
		}
		return true, nil // page 2 has no row for the scan
	}
	var got []int64
	for {
		slot, err := o.Next()
		if err == EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, slot.Row()[0].Int)
		if len(got) <= 3 && pages != 1 {
			t.Fatalf("%d pages were read for %d rows", pages, len(got))
		}
	}
	if want := []int64{10, 11, 12, 30, 31, 32}; len(got) != 6 || got[0] != want[0] || got[5] != want[5] {
		t.Errorf("rows %v, want %v", got, want)
	}
	if _, err := o.Next(); err != EOF || pages != 4 {
		t.Errorf("after the end: %v, %d pages", err, pages)
	}
}

// TestIndexOnlyScanKeepsSQLSTATE: a serialization failure that the scan finds at a heap
// tuple is not an internal error.
func TestIndexOnlyScanKeepsSQLSTATE(t *testing.T) {
	o := &indexOnlyScanOp{plan: &optimizer.IndexOnlyScan{}, step: 1}
	o.nextLeaf = func() (bool, error) { return false, &ExecError{Code: "40001", Message: "could not serialize access"} }
	_, err := o.Next()
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != "40001" {
		t.Errorf("got %v", err)
	}
}

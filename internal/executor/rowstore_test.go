package executor

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// rowStoreScan is a scan whose current row is number n of table 7.
type rowStoreScan struct {
	Operator
	n int
}

func (s *rowStoreScan) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	return storage.RelFileNode{RelOid: 1}, storage.ItemPointer{Block: storage.BlockNumber(s.n), Offset: 3}, true
}

// TestRowStore reads rows and what they were made of in every order, in memory and
// from the file, also after the first ones are gone.
func TestRowStore(t *testing.T) {
	const n = 3000
	for _, workMem := range []int64{0, 20000} {
		dir := t.TempDir()
		ctx := NewPortalContext(&Context{WorkMem: workMem, DataDir: dir})
		scan := &rowStoreScan{}
		tables := &CursorTables{scans: scan, byRel: map[storage.RelFileNode]uint32{{RelOid: 1}: 7}}
		st := NewRowStore(ctx, 2)
		fill := func(from, to int) {
			for scan.n = from; scan.n < to; scan.n++ {
				if err := st.Append(SlotFromRow(nil, Row{NewIntDatum(int64(scan.n)), NewStringDatum("row " + strconv.Itoa(scan.n))}), tables); err != nil {
					t.Fatal(err)
				}
			}
		}
		check := func(i int) {
			t.Helper()
			row, err := st.Row(i)
			if err != nil || len(row) != 2 || row[0].Int != int64(i) || row[1].StringValue() != "row "+strconv.Itoa(i) {
				t.Fatalf("work_mem %d: row %d is %v, %v", workMem, i, row, err)
			}
			from, err := st.MadeOf(i)
			if err != nil || len(from) != 1 || from[0] != (CursorRow{7, storage.ItemPointer{Block: storage.BlockNumber(i), Offset: 3}}) {
				t.Fatalf("work_mem %d: row %d is made of %v, %v", workMem, i, from, err)
			}
		}
		fill(0, n)
		if st.OnDisk() != (workMem > 0) {
			t.Fatalf("work_mem %d: on disk %t", workMem, st.OnDisk())
		}
		for i := range n {
			check(i)
		}
		for i := n - 1; i >= 0; i-- {
			check(i)
		}
		for i := range n {
			check(i * 7919 % n)
		}
		if err := st.Trim(n - 1); err != nil {
			t.Fatal(err)
		}
		if st.First() != n-1 || st.Count() != n || st.OnDisk() {
			t.Fatalf("work_mem %d: rows %d to %d, on disk %t after Trim", workMem, st.First(), st.Count(), st.OnDisk())
		}
		check(n - 1)
		fill(n, 2*n)
		for i := 2*n - 1; i >= n-1; i-- {
			check(i)
		}
		st.Close()
		if st.Count() != 0 || st.First() != 0 {
			t.Fatalf("rows %d to %d after Close", st.First(), st.Count())
		}
		fill(0, n)
		check(5)
		st.Close()
		_ = filepath.WalkDir(dir, func(path string, _ os.DirEntry, _ error) error {
			if strings.Contains(filepath.Base(path), "pgsql_tmp") && !strings.HasSuffix(path, "pgsql_tmp") {
				t.Errorf("%s is left", path)
			}
			return nil
		})
	}
}

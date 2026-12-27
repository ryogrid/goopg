package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
)

// TestCursorDropPassed: only a cursor that can go back keeps the rows it has
// returned; the other keeps the current one, for WHERE CURRENT OF.
func TestCursorDropPassed(t *testing.T) {
	for option, kept := range map[parser.CursorOptions]int{parser.CursorNoScroll: 1, parser.CursorScroll: 1000} {
		cur := &cursorEntry{options: option, Rows: executor.NewRowStore(nil, 1)}
		drop := func() {
			if err := cur.dropPassed(); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 1000 {
			if err := cur.Rows.Append(executor.SlotFromRow(nil, executor.Row{executor.NewIntDatum(int64(i))}), nil); err != nil {
				t.Fatal(err)
			}
			cur.Pos++
			if i%7 == 0 {
				drop()
			}
		}
		drop()
		last, err := cur.Rows.Row(cur.Pos - 1)
		if err != nil {
			t.Fatal(err)
		}
		if n := cur.pulled() - cur.Rows.First(); n != kept || cur.pulled() != 1000 || last[0].Int != 999 {
			t.Errorf("options %d: %d rows kept, want %d; %d pulled, current row %d", option, n, kept, cur.pulled(), last[0].Int)
		}
	}
}

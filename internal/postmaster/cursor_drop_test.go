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
		cur := &cursorEntry{options: option}
		for i := range 1000 {
			cur.Rows = append(cur.Rows, executor.Row{executor.NewIntDatum(int64(i))})
			cur.madeOf = append(cur.madeOf, nil)
			cur.Pos++
			if i%7 == 0 {
				cur.dropPassed()
			}
		}
		cur.dropPassed()
		last := cur.Rows[cur.Pos-1-cur.dropped][0].Int
		if len(cur.Rows) != kept || len(cur.madeOf) != kept || cur.pulled() != 1000 || last != 999 {
			t.Errorf("options %d: %d rows kept, want %d; %d pulled, current row %d", option, len(cur.Rows), kept, cur.pulled(), last)
		}
	}
}

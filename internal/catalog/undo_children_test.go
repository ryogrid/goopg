package catalog

import (
	"slices"
	"testing"
)

func TestUndoChildren(t *testing.T) {
	l := func(oids ...uint32) []uint32 { return oids }
	for _, c := range []struct{ old, now, cur, want []uint32 }{
		{l(1, 2, 3), l(2, 3), l(2, 3), l(1, 2, 3)},
		{l(1, 2, 3), l(2, 3), l(2), l(1, 2)}, // 3 was dropped by another undo
		{l(1, 2), l(1, 2, 3), l(1, 2, 3), l(1, 2)},
		{l(1, 2), l(1, 2, 3), l(1, 2), l(1, 2)},
		{l(1, 2), l(2), l(2, 4), l(1, 2, 4)}, // 4 is of another transaction
		{nil, l(1), l(1), nil},
		{l(1), nil, nil, l(1)},
	} {
		if got := undoChildren(c.old, c.now, c.cur); !slices.Equal(got, c.want) {
			t.Errorf("undoChildren(%v, %v, %v) = %v, want %v", c.old, c.now, c.cur, got, c.want)
		}
	}
}

package executor

import "testing"

// TestBorrowForeignRows: a nested loop lets each foreign scan of its inner side
// reuse the memory of its rows, below projections and as members of an Append.
func TestBorrowForeignRows(t *testing.T) {
	a, b, c := &foreignScanOp{}, &foreignScanOp{}, &foreignScanOp{}
	borrowForeignRows(&projectOp{child: a})
	borrowForeignRows(&asyncAppendOp{members: []asyncAppendMember{{op: b}, {op: &filterOp{child: c}}}})
	if !a.borrowRows || !b.borrowRows || !c.borrowRows {
		t.Errorf("borrowRows = %v, %v, %v", a.borrowRows, b.borrowRows, c.borrowRows)
	}
}

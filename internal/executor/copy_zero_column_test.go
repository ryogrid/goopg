package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestCopyFromZeroColumnTable pins M0149-0080a against PG 18.3's
// CopyReadAttributesText / CopyReadAttributesCSV (copyfromparse.c): for a
// table with no columns an empty line is one row — also with a CR line
// end — and anything else is 22P04 "extra data after last expected column".
// goopg's text reader saw one empty field ("row has 1 fields, expected 0"),
// so a subscription's table sync could never copy such a table
// (001_rep_changes.pl tab_no_col).
func TestCopyFromZeroColumnTable(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, "CREATE TABLE zc ()"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "zc"})
	if !ok {
		t.Fatal("zc not found")
	}
	newCopy := func() *CopyFromExecutor {
		cf, err := NewCopyFromExecutor(ctx, &optimizer.Copy{
			Direction: optimizer.CopyFrom, Table: tbl, ColumnIndex: []int{}, Endpoint: optimizer.CopyEndpointStdin,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cf
	}
	cf := newCopy()
	for _, line := range []string{"", "\r"} {
		if err := cf.PushLine([]byte(line)); err != nil {
			t.Fatalf("empty line %q: %v", line, err)
		}
	}
	if err := cf.Finish(); err != nil {
		t.Fatal(err)
	}
	if n := cf.RowsInserted(); n != 2 {
		t.Errorf("rows inserted = %d, want 2", n)
	}
	rows, err := runSQLCtxErr(t, ctx, "SELECT count(*) FROM zc")
	if err != nil || len(rows) != 1 || rows[0][0].Int != 2 {
		t.Errorf("stored rows = %v (err %v), want 2", rows, err)
	}

	err = newCopy().PushLine([]byte("x"))
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != "22P04" || ee.Message != "extra data after last expected column" {
		t.Errorf("non-empty line: %v, want 22P04 extra data after last expected column", err)
	}

	// The CSV reader has the same special case.
	if row, err := DecodeCopyCsvRow(nil, nil, copyToFormat{}, ""); err != nil || len(row) != 0 {
		t.Errorf("CSV empty line: row %v err %v", row, err)
	}
	if _, err := DecodeCopyCsvRow([]byte("x"), nil, copyToFormat{}, ""); !errors.Is(err, errCopyExtraData) {
		t.Errorf("CSV non-empty line: %v, want %v", err, errCopyExtraData)
	}
}

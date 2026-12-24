package postmaster

import "testing"

// TestChangeRows: UPDATE and DELETE of local tables change the rows that their plan
// returns. testdata/change_rows.txt is what PostgreSQL answers; see
// TestPostgresFdwScan for how to record it.
func TestChangeRows(t *testing.T) {
	runFdwLoopback(t, "testdata/change_rows")
}

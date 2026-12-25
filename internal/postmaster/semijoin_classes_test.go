package postmaster

import "testing"

// TestSemijoinClasses has semijoins and antijoins whose conditions equate several
// columns of one relation: the rows are those of PostgreSQL, also where merge joins
// and index scans check only one equality of each class.
func TestSemijoinClasses(t *testing.T) {
	runFdwScriptTest(t, "testdata/semijoin_classes", nil, nil)
}

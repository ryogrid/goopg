package postmaster

import "testing"

// TestPostgresFdwSubPlanRescans compares the statements that a server gets from
// a SubPlan that runs for each outer row: its scans go on with their cursors
// (postgresReScanForeignScan), they do not begin again with others.
func TestPostgresFdwSubPlanRescans(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_subplan_rescans", nil, nil)
}

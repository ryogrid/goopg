package executor

import (
	"strings"
	"testing"
)

// TestReindexDatabaseSystemName pins M0150-0107: since PG 15 the name of
// REINDEX DATABASE / SYSTEM is optional (gram.y reindex_target_all
// opt_single_name) and means the current database; a name that is not the
// current database's is refused with 0A000 "can only reindex the currently
// open database" for SYSTEM as well as DATABASE (ReindexMultipleTables),
// after SYSTEM CONCURRENTLY's own refusal. REINDEX DATABASE; used to be a
// syntax error and REINDEX SYSTEM other used to succeed.
func TestReindexDatabaseSystemName(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	runDDL(t, ctx, "CREATE TABLE rdn (a int PRIMARY KEY)")
	for _, sql := range []string{"REINDEX DATABASE", "REINDEX SYSTEM", "REINDEX DATABASE CONCURRENTLY", "REINDEX (VERBOSE) SYSTEM"} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	for _, c := range []struct{ sql, msg string }{
		{"REINDEX SYSTEM no_such_db", "can only reindex the currently open database"},
		{"REINDEX DATABASE no_such_db", "can only reindex the currently open database"},
		{"REINDEX SYSTEM CONCURRENTLY", "cannot reindex system catalogs concurrently"},
		{"REINDEX SYSTEM CONCURRENTLY no_such_db", "cannot reindex system catalogs concurrently"},
	} {
		err := runDDL(t, ctx, c.sql)
		ee, ok := err.(*ExecError)
		if !ok || ee.Code != "0A000" || !strings.Contains(ee.Message, c.msg) {
			t.Errorf("%s: got %v, want 0A000 %s", c.sql, err, c.msg)
		}
	}
}

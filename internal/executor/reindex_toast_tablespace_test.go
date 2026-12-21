package executor

import (
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestReindexToastWithTablespaceIsRefused pins M0095-0004n4: a TOAST
// relation is a system relation, so REINDEX … (TABLESPACE x) of a pg_toast
// table or index fails 0A000 "cannot move system relation" — naming the
// TOAST index for the plain forms (reindex_index) and the TOAST table for
// CONCURRENTLY (ReindexRelationConcurrently). The TABLESPACE option is
// resolved first (42704 for an unknown one), and the database's default
// tablespace is no move at all (ExecReindex). scripts/t/090_reindexdb.pl
// tests 42-49.
func TestReindexToastWithTablespaceIsRefused(t *testing.T) {
	ctx, _, cleanup := tablespaceFixture(t)
	defer cleanup()
	for _, sql := range []string{"CREATE TABLESPACE ts1 LOCATION ''", "CREATE TABLE rtt (a text)"} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "rtt"})
	if !ok {
		t.Fatal("rtt not found")
	}
	toast := "pg_toast_" + strconv.Itoa(int(tbl.OID))
	for _, c := range []struct{ sql, name string }{
		{"REINDEX (TABLESPACE ts1) TABLE pg_toast." + toast, toast + "_index"},
		{"REINDEX (TABLESPACE ts1) INDEX pg_toast." + toast + "_index", toast + "_index"},
		{"REINDEX (TABLESPACE ts1) TABLE CONCURRENTLY pg_toast." + toast, toast},
		{"REINDEX (TABLESPACE ts1) INDEX CONCURRENTLY pg_toast." + toast + "_index", toast},
	} {
		err := runDDL(t, ctx, c.sql)
		ee, ok := err.(*ExecError)
		want := `cannot move system relation "` + c.name + `"`
		if !ok || ee.Code != "0A000" || ee.Message != want {
			t.Fatalf("%s: got %v, want 0A000 %s", c.sql, err, want)
		}
	}
	if err := runDDL(t, ctx, "REINDEX (TABLESPACE pg_default) TABLE pg_toast."+toast); err != nil {
		t.Fatalf("the default tablespace is no move: %v", err)
	}
	err := runDDL(t, ctx, "REINDEX (TABLESPACE nosuch) TABLE pg_toast."+toast)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42704" || !strings.Contains(ee.Message, "nosuch") {
		t.Fatalf("unknown tablespace: got %v, want 42704", err)
	}
}

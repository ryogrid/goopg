package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestTableAccessMethodRelam pins M0110-0001d: a TABLE access method whose
// handler is heap_tableam_handler is recorded as pg_class.relam by CREATE
// TABLE ... USING and ALTER TABLE ... SET ACCESS METHOD (the latter failed
// 0A000 for every AM but heap), a partitioned table records it without
// storage, a partition without USING inherits the parent's relam
// (DefineRelation), SET ACCESS METHOD DEFAULT resets a partitioned table to
// InvalidOid, and get_table_am_oid's 42704 / 42809 / multiple-subcommand
// 42601 errors match PostgreSQL. 002_pg_dump builds exactly this shape.
func TestTableAccessMethodRelam(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	relam := func(name string) uint32 {
		t.Helper()
		tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: name})
		if !ok {
			t.Fatalf("table %s not found", name)
		}
		return catalog.TableRelam(tbl, catalog.TableRelkind(tbl))
	}
	mustDDL := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustDDL("CREATE ACCESS METHOD regress_table_am TYPE TABLE HANDLER heap_tableam_handler")
	im := ctx.Catalog.(*catalog.InMemory)
	am := im.FindAccessMethod("regress_table_am", catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if am == nil {
		t.Fatal("regress_table_am not registered")
	}
	mustDDL("CREATE TABLE am_parent (id int) PARTITION BY LIST (id)")
	if got := relam("am_parent"); got != 0 {
		t.Fatalf("partitioned table without USING: relam = %d, want 0", got)
	}
	mustDDL("ALTER TABLE am_parent SET ACCESS METHOD regress_table_am")
	if got := relam("am_parent"); got != am.OID {
		t.Fatalf("partitioned SET ACCESS METHOD: relam = %d, want %d", got, am.OID)
	}
	mustDDL("CREATE TABLE am_child_1 PARTITION OF am_parent FOR VALUES IN (1)")
	if got := relam("am_child_1"); got != am.OID {
		t.Fatalf("partition without USING: relam = %d, want the parent's %d", got, am.OID)
	}
	mustDDL("CREATE TABLE am_child_2 PARTITION OF am_parent FOR VALUES IN (2) USING heap")
	if got := relam("am_child_2"); got != catalog.HeapTableAMOID {
		t.Fatalf("partition USING heap: relam = %d, want 2", got)
	}
	mustDDL("CREATE TABLE am_plain (a int) USING regress_table_am")
	if got := relam("am_plain"); got != am.OID {
		t.Fatalf("CREATE TABLE USING: relam = %d, want %d", got, am.OID)
	}
	mustDDL("ALTER TABLE am_plain SET ACCESS METHOD heap")
	if got := relam("am_plain"); got != catalog.HeapTableAMOID {
		t.Fatalf("SET ACCESS METHOD heap: relam = %d, want 2", got)
	}
	mustDDL("ALTER TABLE am_parent SET ACCESS METHOD DEFAULT")
	if got := relam("am_parent"); got != 0 {
		t.Fatalf("partitioned SET ACCESS METHOD DEFAULT: relam = %d, want 0", got)
	}
	for _, c := range []struct{ sql, code string }{
		{"CREATE TABLE am_bad (a int) USING btree", "42809"},
		{"CREATE TABLE am_bad (a int) USING no_such_am", "42704"},
		{"ALTER TABLE am_plain SET ACCESS METHOD heap, SET ACCESS METHOD heap", "42601"},
	} {
		err := runDDL(t, ctx, c.sql)
		if ee, ok := err.(*ExecError); !ok || ee.Code != c.code {
			t.Fatalf("%s: got %v, want %s", c.sql, err, c.code)
		}
	}
}

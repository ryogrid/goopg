package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestConstraintIndexTablespace pins gram.y OptConsTableSpace on ALTER TABLE
// ADD PRIMARY KEY / UNIQUE: the constraint's index is created in the named
// tablespace (pgbench -i --index-tablespace). M0095-0004i7.
func TestConstraintIndexTablespace(t *testing.T) {
	ctx, _, cleanup := tablespaceFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLESPACE ts1 LOCATION ''"); err != nil {
		t.Fatalf("CREATE TABLESPACE: %v", err)
	}
	wantOID, _ := ctx.Catalog.LookupTablespaceOID("ts1")
	if err := runDDL(t, ctx, "CREATE TABLE t1 (a int, b int)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := runDDL(t, ctx, "ALTER TABLE t1 ADD PRIMARY KEY (a) USING INDEX TABLESPACE ts1"); err != nil {
		t.Fatalf("ADD PRIMARY KEY ... USING INDEX TABLESPACE: %v", err)
	}
	if err := runDDL(t, ctx, "ALTER TABLE t1 ADD CONSTRAINT t1_b_key UNIQUE (b) USING INDEX TABLESPACE ts1"); err != nil {
		t.Fatalf("ADD UNIQUE ... USING INDEX TABLESPACE: %v", err)
	}
	for _, name := range []string{"t1_pkey", "t1_b_key"} {
		idx, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: name})
		if !ok {
			t.Fatalf("index %s not found", name)
		}
		if idx.Tablespace != wantOID {
			t.Errorf("%s.Tablespace = %d, want %d", name, idx.Tablespace, wantOID)
		}
	}
	err := runDDL(t, ctx, "ALTER TABLE t1 ADD UNIQUE (a, b) USING INDEX TABLESPACE nope")
	if got := execErrCode(err); got != "42704" {
		t.Fatalf("unknown tablespace: want 42704, got %q (%v)", got, err)
	}
}

package initdb

import (
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestConstraintIndexTablespaceSurvivesRestart: the index built by ALTER TABLE
// ADD PRIMARY KEY / UNIQUE ... USING INDEX TABLESPACE keeps its tablespace
// across a close/reopen. A tablespace set after createBTreeIndex returned was
// lost (the CREATE INDEX WAL record had already been written with 0).
// M0095-0004i7.
func TestConstraintIndexTablespaceSurvivesRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Init(Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	rt1, err := Open(OpenOptions{DataDir: dir, PoolSlots: 64})
	if err != nil {
		t.Fatal(err)
	}
	runCreateTablespaceInPlace(t, rt1, "ts1")
	runDDL(t, rt1, "CREATE TABLE ck (a int4, b int4)")
	runDDL(t, rt1, "ALTER TABLE ck ADD PRIMARY KEY (a) USING INDEX TABLESPACE ts1")
	runDDL(t, rt1, "ALTER TABLE ck ADD UNIQUE (b) USING INDEX TABLESPACE ts1")
	wantOID, ok := rt1.Catalog.LookupTablespaceOID("ts1")
	if !ok {
		t.Fatal("ts1 not found before restart")
	}
	rt1.Close()

	rt2, err := Open(OpenOptions{DataDir: dir, PoolSlots: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Close()
	for _, name := range []string{"ck_pkey", "ck_b_key"} {
		idx, ok := rt2.Catalog.LookupIndex(parser.ObjectName{Name: name})
		if !ok {
			t.Fatalf("%s not found after restart", name)
		}
		if idx.Tablespace != wantOID {
			t.Errorf("after restart: %s.Tablespace = %d, want %d", name, idx.Tablespace, wantOID)
		}
	}
}

package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TestGenerateSeriesTuplestoreSpillsToTempTablespace: a FROM-clause
// generate_series is run to completion into a work_mem-bounded tuplestore
// before its first row (ExecMakeTableFunctionResult). Past work_mem the store
// spills to a temp file, in the temp_tablespaces tablespace
// (TempTablespacePath), that lives while the scan is open and goes when it
// closes. This is the temp file 031's tablespace conflict finds on a standby.
// M0149-0031d.
func TestGenerateSeriesTuplestoreSpillsToTempTablespace(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	ctx.DataDir = t.TempDir()
	ctx.WorkMem = 64 * 1024
	ctx.GetSetting = func(name string) (string, bool) {
		if name == "temp_tablespaces" {
			return "pg_default", true
		}
		return "", false
	}
	stmts, err := parser.Parse("SELECT x FROM generate_series(1, 6000) x")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	op, err := Build(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Open(ctx); err != nil {
		t.Fatal(err)
	}
	slot, err := op.Next()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := datumInt64(slot.Row()[0]); v != 1 {
		t.Fatalf("first row %d, want 1", v)
	}
	tmpDir := file.TablespaceDir(ctx.DataDir, 0, misc.TablespaceVersionDirectory)
	files, _ := os.ReadDir(tmpDir)
	if len(files) != 1 {
		t.Fatalf("temp files in %s after the first row: %d, want 1 (the spilled tuplestore)", tmpDir, len(files))
	}
	want := int64(2)
	for {
		slot, err := op.Next()
		if err == EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := datumInt64(slot.Row()[0]); v != want {
			t.Fatalf("row %d = %d", want, v)
		}
		want++
	}
	if want != 6001 {
		t.Fatalf("returned %d rows, want 6000", want-1)
	}
	_ = op.Close()
	if files, _ := os.ReadDir(tmpDir); len(files) != 0 {
		t.Fatalf("temp file %s left after the scan closed", filepath.Join(tmpDir, files[0].Name()))
	}
}

package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/utils/misc"
)

// TestDestroyTablespaceDirectoriesRedo: tblspc_redo removes only empty
// directories, so a standby backend's temp file in the tablespace's
// pgsql_tmp makes it report failure (the cue for the tablespace recovery
// conflict); once the file is gone it removes everything. M0149-0031d.
func TestDestroyTablespaceDirectoriesRedo(t *testing.T) {
	dataDir := t.TempDir()
	tmp := filepath.Join(dataDir, "pg_tblspc", "16385", misc.TablespaceVersionDirectory, "pgsql_tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(tmp, "pgsql_tmp1.0")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if DestroyTablespaceDirectoriesRedo(dataDir, 16385) {
		t.Fatal("removed a tablespace that still holds a temp file")
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("the temp file was removed: %v", err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if !DestroyTablespaceDirectoriesRedo(dataDir, 16385) {
		t.Fatal("an emptied tablespace was not removed")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "pg_tblspc", "16385")); !os.IsNotExist(err) {
		t.Fatalf("pg_tblspc/16385 still there: %v", err)
	}
}

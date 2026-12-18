package xlog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestApplyDbaseDropReleasesDatabaseFilesAndBuffers pins M0149-0029f
// (032_relfilenode_reuse): XLOG_DBASE_DROP replay must drop the database's
// buffers and close its open relation files before removing the directory,
// as dbase_redo does (DropDatabaseBuffers, PROCSIGNAL_BARRIER_SMGRRELEASE).
// An open handle kept the removed file alive with its cached length, so a
// database re-created under the same OID — same relfilenodes — was read
// through the dropped one's file: a goopg standby counted 7926 rows where the
// PG primary had 4000.
func TestApplyDbaseDropReleasesDatabaseFilesAndBuffers(t *testing.T) {
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	const db = 50001
	rel := storage.RelFileNode{DBOid: db, RelOid: 16385, Fork: storage.MainFork}
	page := make([]byte, storage.BlockSize)
	for i := 0; i < 4; i++ { // the dropped database's relation: 4 blocks
		page[100] = byte(i + 1)
		if _, err := mgr.Extend(rel, page); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := mgr.NBlocks(rel); err != nil || n != 4 {
		t.Fatalf("before drop: NBlocks = %d, %v", n, err)
	}

	var droppedBuffers []uint32
	SetDbaseRedoState(&DbaseRedoState{DropDatabaseBuffers: func(dbOID uint32) { droppedBuffers = append(droppedBuffers, dbOID) }})
	t.Cleanup(func() { SetDbaseRedoState(nil) })
	if err := applyDbaseDrop(mgr, db); err != nil {
		t.Fatal(err)
	}
	if len(droppedBuffers) != 1 || droppedBuffers[0] != db {
		t.Fatalf("DropDatabaseBuffers calls = %v, want [%d]", droppedBuffers, db)
	}

	// Re-create the database under the same OID with a 2-block file (the
	// template copy of 032): reads must see the new file, not the old one.
	if err := os.MkdirAll(filepath.Join(dir, "base", "50001"), 0o700); err != nil {
		t.Fatal(err)
	}
	fresh := make([]byte, 2*storage.BlockSize)
	fresh[100], fresh[storage.BlockSize+100] = 0xA1, 0xA2
	if err := os.WriteFile(filepath.Join(dir, "base", "50001", "16385"), fresh, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := mgr.NBlocks(rel); err != nil || n != 2 {
		t.Fatalf("after re-create: NBlocks = %d, %v; want 2 (the dropped file's length leaked)", n, err)
	}
	buf := make([]byte, storage.BlockSize)
	if err := mgr.ReadBlock(rel, 1, buf); err != nil {
		t.Fatal(err)
	}
	if buf[100] != 0xA2 {
		t.Fatalf("after re-create: block 1 byte = %#x, want 0xa2 (read the dropped database's file)", buf[100])
	}
}

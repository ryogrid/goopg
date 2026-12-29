package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A partial block at the end of a file, left by a crash during an extension, does
// not count and is overwritten by the next extension (_mdnblocks).
func TestPartialBlockAtEnd(t *testing.T) {
	dir := t.TempDir()
	rel := RelFileNode{DBOid: 5, RelOid: 16400, Fork: MainFork}
	page := bytes.Repeat([]byte{7}, BlockSize)
	path := filepath.Join(dir, "base", "5", "16400")
	open := func() *Manager { return NewManager(ManagerConfig{DataDir: dir}) }
	size := func() int64 {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	m := open()
	for range 2 {
		if _, err := m.Extend(rel, page); err != nil {
			t.Fatal(err)
		}
	}
	_ = m.Close()
	if err := os.Truncate(path, 2*BlockSize+100); err != nil {
		t.Fatal(err)
	}

	m = open()
	if n, err := m.NBlocks(rel); err != nil || n != 2 {
		t.Fatalf("NBlocks = %d, %v, want 2", n, err)
	}
	if blk, err := m.Extend(rel, page); err != nil || blk != 2 || size() != 3*BlockSize {
		t.Fatalf("Extend = %d, %v, file size %d", blk, err, size())
	}
	got := make([]byte, BlockSize)
	if err := m.ReadBlock(rel, 2, got); err != nil || !bytes.Equal(got, page) {
		t.Fatalf("the new block is wrong: %v", err)
	}
	_ = m.Close()

	// A truncation opens the file in another way.
	if err := os.Truncate(path, 3*BlockSize+1); err != nil {
		t.Fatal(err)
	}
	m = open()
	defer m.Close()
	if err := m.TruncateRelationTo(rel, 1); err != nil || size() != BlockSize {
		t.Fatalf("TruncateRelationTo: %v, file size %d", err, size())
	}
}

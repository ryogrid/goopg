package storage

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestForkWriterGroups(t *testing.T) {
	dir := t.TempDir()
	page := make([]byte, BlockSize)
	const n = 2*forkWriterGroup + 3
	w := forkWriter{checksums: true, sync: true}
	for i := range n {
		if err := w.write(filepath.Join(dir, strconv.Itoa(i)), [][]byte{page, page}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if st, err := os.Stat(filepath.Join(dir, strconv.Itoa(i))); err != nil || st.Size() != 2*BlockSize {
			t.Fatalf("file %d: %v", i, err)
		}
	}
	if files, _ := os.ReadDir(dir); len(files) != n {
		t.Fatalf("%d files, want %d", len(files), n)
	}
}

// A file that cannot take its place fails the flush, and no temporary file
// stays behind.
func TestForkWriterFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "1", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := forkWriter{sync: true}
	for i := range 3 {
		if err := w.write(filepath.Join(dir, strconv.Itoa(i)), [][]byte{make([]byte, BlockSize)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err == nil {
		t.Fatal("no error")
	}
	if tmp, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(tmp) != 0 {
		t.Fatalf("left: %v", tmp)
	}
}

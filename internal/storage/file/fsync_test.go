package file

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// With fsync = off, pg_fsync does nothing: a closed file shows whether the
// system call is made.
func TestSyncFollowsTheSetting(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "x"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	t.Cleanup(func() { SetFsync(true) })
	if err := Sync(f); err == nil {
		t.Error("fsync = on: no sync was tried")
	}
	SetFsync(false)
	if err := Sync(f); err != nil {
		t.Errorf("fsync = off: %v", err)
	}
}

// The server syncs through Sync alone. A direct call ignores fsync = off, and
// on a busy disk it held up the shutdown checkpoint for tens of seconds.
func TestNoDirectFsyncInTheServer(t *testing.T) {
	direct := regexp.MustCompile(`\b(f|d|fd|fh|tf|tmp|out|dst|dir|p\.tmp|r\.f)\.Sync\(\)`)
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if e.IsDir() {
			if rel == "testutil" || rel == "testport" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || rel == filepath.Join("storage", "file", "fsync.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, l := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(l, "//")
			if direct.MatchString(code) {
				t.Errorf("%s:%d: %s: use file.Sync", rel, i+1, strings.TrimSpace(code))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

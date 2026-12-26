package xlog

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A segment appears under its name only with its full size (XLogFileInitInternal
// fills a temporary file first): a failure or a crash while it is made leaves
// no short segment.
func TestSegmentAppearsComplete(t *testing.T) {
	const size = 1 << 20
	for _, zero := range []bool{true, false} {
		dir := t.TempDir()
		s := &state{cfg: Config{WALDir: dir, SegmentSize: size, Preallocate: zero}}
		path := filepath.Join(dir, FormatSegmentName(1))
		if err := s.createSegment(path); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != size {
			t.Fatalf("zero=%v: %v, %v", zero, fi, err)
		}
		// One that exists stays as it is.
		if err := os.WriteFile(path, []byte("used"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.createSegment(path); !errors.Is(err, os.ErrExist) {
			t.Errorf("zero=%v: second creation: %v", zero, err)
		}
		if b, _ := os.ReadFile(path); !bytes.Equal(b, []byte("used")) {
			t.Errorf("zero=%v: the segment was overwritten", zero)
		}
		// The size is not possible, as with a full disk.
		s.cfg.SegmentSize, s.cfg.Preallocate = -1, false
		if err := s.createSegment(filepath.Join(dir, FormatSegmentName(2))); err == nil {
			t.Error("no error")
		}
		if e, _ := os.ReadDir(dir); len(e) != 1 {
			t.Errorf("zero=%v: files left: %v", zero, e)
		}
	}
}

// The rest of an older version's crash: a short segment and unfinished files.
func TestShortSegmentAndTempFiles(t *testing.T) {
	const size = 1 << 20
	dir := t.TempDir()
	seg := FormatSegmentName(0)
	for _, n := range []string{seg, "xlogtemp.12", "xlogtemp.12.3", FormatSegmentName(1) + ".eager77.tmp", "00000002.history", FormatSegmentName(1) + ".partial"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveTempSegments(dir); err != nil {
		t.Fatal(err)
	}
	if e, _ := os.ReadDir(dir); len(e) != 3 {
		t.Errorf("files left: %v", e)
	}
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: size})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Append([]byte("record")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, seg)); err != nil || fi.Size() != size {
		t.Errorf("short segment: %v, %v", fi, err)
	}
}

package backup

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestCollectBaseEntriesSymlinks: the data directory walk treats symbolic links
// as sendDir does — a symlinked pg_wal or excluded directory is a directory
// without contents (convert_link_to_directory), any other link outside
// pg_tblspc is skipped with "skipping special file" — and the size estimate
// is sendDir's sizeonly arithmetic (a 512-byte header per member, contents
// padded to 512). M0150-0117.
func TestCollectBaseEntriesSymlinks(t *testing.T) {
	data, outside := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(data, "base", "1"), 0o700))
	must(os.WriteFile(filepath.Join(data, "base", "1", "1259"), make([]byte, 700), 0o600))
	must(os.MkdirAll(filepath.Join(outside, "wal"), 0o700))
	must(os.WriteFile(filepath.Join(outside, "wal", "000000010000000000000001"), []byte("x"), 0o600))
	must(os.MkdirAll(filepath.Join(outside, "stat"), 0o700))
	must(os.WriteFile(filepath.Join(outside, "file"), []byte("x"), 0o600))
	must(os.Symlink(filepath.Join(outside, "wal"), filepath.Join(data, "pg_wal")))
	must(os.Symlink(filepath.Join(outside, "stat"), filepath.Join(data, "pg_stat_tmp")))
	must(os.Symlink(filepath.Join(outside, "file"), filepath.Join(data, "stray")))

	var warnings []string
	entries, _, err := collectBaseEntries(data, nil, false, func(m string) { warnings = append(warnings, m) })
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]baseEntry{}
	for _, e := range entries {
		got[filepath.ToSlash(e.rel)] = e
	}
	for _, dir := range []string{"pg_wal", "pg_wal/archive_status", "pg_wal/summaries", "pg_stat_tmp", "base", "base/1"} {
		if e, ok := got[dir]; !ok || e.isFile || e.link != "" || !e.info.IsDir() {
			t.Errorf("%s: %+v, present %v; want a directory entry", dir, e, ok)
		}
	}
	for _, absent := range []string{"stray", "pg_wal/000000010000000000000001"} {
		if _, ok := got[absent]; ok {
			t.Errorf("%s was queued", absent)
		}
	}
	if want := []string{`skipping special file "./stray"`}; !slices.Equal(warnings, want) {
		t.Errorf("warnings %q, want %q", warnings, want)
	}
	// 6 directories and one 700-byte file (1024 bytes padded).
	if n, want := baseEntriesSize(entries), int64(6*512+512+1024); n != want {
		t.Errorf("size %d, want %d", n, want)
	}
}

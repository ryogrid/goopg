package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCollectTablespacesSymlinkAndInPlace: do_pg_backup_start's pg_tblspc
// scan. A symlink is an external tablespace (path = the link target, no
// rpath); a directory is an in-place one (path = rpath = pg_tblspc/<oid>);
// non-numeric names and other file types are skipped. M0095-0005c.
func TestCollectTablespacesSymlinkAndInPlace(t *testing.T) {
	data := t.TempDir()
	ext := t.TempDir()
	tblspc := filepath.Join(data, "pg_tblspc")
	if err := os.MkdirAll(filepath.Join(tblspc, "16390"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext, filepath.Join(tblspc, "16385")); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(data, "ts_inside")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, filepath.Join(tblspc, "16400")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tblspc, "16500"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(tblspc, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := collectInPlaceTablespaces(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []inPlaceTablespace{
		{oid: 16385, dir: ext, path: ext, rpath: "", relPath: "pg_tblspc/16385", isLink: true},
		{oid: 16390, dir: filepath.Join(tblspc, "16390"), path: "pg_tblspc/16390", rpath: "pg_tblspc/16390", relPath: "pg_tblspc/16390"},
		{oid: 16400, dir: inside, path: inside, rpath: "ts_inside", relPath: "pg_tblspc/16400", isLink: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("tablespace %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// tablespace_map lists the links only, the target escaped as
	// do_pg_backup_start escapes it.
	if m := string(buildTablespaceMap(got)); m != "16385 "+ext+"\n16400 "+inside+"\n" {
		t.Errorf("tablespace_map = %q", m)
	}
	esc := buildTablespaceMap([]inPlaceTablespace{{oid: 7, path: "/a\\b\nc", isLink: true}})
	if string(esc) != "7 /a\\\\b\\\nc\n" {
		t.Errorf("escaped tablespace_map = %q", esc)
	}
}

// TestBaseBackupOptionsTablespaceMap: TABLESPACE_MAP is a boolean option
// (opt->sendtblspcmapfile), absent = false.
func TestBaseBackupOptionsTablespaceMap(t *testing.T) {
	opts, err := parseBaseBackupOptions("(LABEL 'x', TABLESPACE_MAP)")
	if err != nil || !opts.TablespaceMap {
		t.Fatalf("TABLESPACE_MAP: %+v %v", opts, err)
	}
	opts, err = parseBaseBackupOptions("(LABEL 'x')")
	if err != nil || opts.TablespaceMap {
		t.Fatalf("no TABLESPACE_MAP: %+v %v", opts, err)
	}
}

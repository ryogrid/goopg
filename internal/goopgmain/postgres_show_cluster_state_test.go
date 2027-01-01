package goopgmain

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// TestPostgresShowDataChecksumsFromControlFile pins `postgres -C
// data_checksums` on an offline cluster: PG reads the control file before it
// answers -C, so the value follows pg_control's data_checksum_version, which
// pg_checksums --enable / --disable rewrite. pg_checksums/t/002_actions.pl
// "data_checksums=on is reported on an offline cluster". M0095-0004l2.
func TestPostgresShowDataChecksumsFromControlFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	var out, errOut bytes.Buffer
	if code := run([]string{"init", "-D", dir, "--no-sync", "--no-data-checksums"}, &out, &errOut); code != 0 {
		t.Fatalf("init: %d %s", code, errOut.String())
	}
	show := func() string {
		t.Helper()
		var o, e bytes.Buffer
		if code := runAsPostgres([]string{"-C", "data_checksums", "-D", dir}, &o, &e); code != 0 {
			t.Fatalf("postgres -C: %d %s", code, e.String())
		}
		return strings.TrimSpace(o.String())
	}
	if got := show(); got != "off" {
		t.Fatalf("before: %q, want off", got)
	}
	if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) { cd.DataChecksumVersion = 1 }); err != nil {
		t.Fatal(err)
	}
	if got := show(); got != "on" {
		t.Fatalf("after enabling in pg_control: %q, want on", got)
	}
}

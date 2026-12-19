package fileperm

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSetDataDirectoryCreatePerm checks file_perm.c's rule: the group modes
// apply only when the data directory has every PG_DIR_MODE_GROUP bit.
func TestSetDataDirectoryCreatePerm(t *testing.T) {
	defer SetDataDirectoryCreatePerm(DirModeOwner)
	for _, tc := range []struct {
		mode             os.FileMode
		file, dir, umask os.FileMode
	}{
		{0o700, 0o600, 0o700, 0o077},
		{0o750, 0o640, 0o750, 0o027},
		{0o740, 0o600, 0o700, 0o077}, // g+r without g+x is not group access
		{os.ModeDir | 0o750, 0o640, 0o750, 0o027},
	} {
		SetDataDirectoryCreatePerm(tc.mode)
		if File() != tc.file || Dir() != tc.dir || ModeMask() != tc.umask {
			t.Errorf("mode %o: got file %o dir %o mask %o, want %o %o %o",
				tc.mode, File(), Dir(), ModeMask(), tc.file, tc.dir, tc.umask)
		}
	}
}

func TestGetDataDirectoryCreatePerm(t *testing.T) {
	defer SetDataDirectoryCreatePerm(DirModeOwner)
	dir := filepath.Join(t.TempDir(), "data")
	if GetDataDirectoryCreatePerm(dir) {
		t.Fatal("a missing directory must report false")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if !GetDataDirectoryCreatePerm(dir) || File() != FileModeGroup {
		t.Fatalf("0750 directory: file mode %o, want %o", File(), FileModeGroup)
	}
}
